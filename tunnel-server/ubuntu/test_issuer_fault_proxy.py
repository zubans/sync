"""Проверка прокси: upstream завершает запись до потери ответа."""
import http.client
import importlib.util
from pathlib import Path
import socket
import socketserver
import tempfile
import threading
import unittest
from contextlib import closing

spec = importlib.util.spec_from_file_location('proxy', Path(__file__).with_name('issuer-fault-proxy.py'))
proxy = importlib.util.module_from_spec(spec)
spec.loader.exec_module(proxy)


class ProxyTest(unittest.TestCase):
    def test_drop_after_upstream_response(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            proxy.ROOT = Path(directory)
            committed = threading.Event()

            class Upstream(proxy.http.server.BaseHTTPRequestHandler):
                def log_message(self, fmt, *args):
                    pass

                def do_POST(self):
                    self.rfile.read(int(self.headers['Content-Length']))
                    committed.set()
                    self.send_response(200)
                    self.send_header('Content-Length', '2')
                    self.end_headers()
                    self.wfile.write(b'{}')

            upstream = socketserver.UnixStreamServer(directory + '/ca.sock', Upstream)
            original = proxy.UnixConnection.connect

            def connect(connection):
                connection.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
                connection.sock.settimeout(3)
                connection.sock.connect(directory + '/ca.sock')

            proxy.UnixConnection.connect = connect
            server = socketserver.UnixStreamServer(directory + '/proxy.sock', proxy.Handler)
            threads = [threading.Thread(target=s.serve_forever) for s in (server, upstream)]
            for thread in threads:
                thread.start()
            try:
                (proxy.ROOT / 'drop-next').touch()
                for drop in (True, False):
                    with closing(http.client.HTTPConnection('test', timeout=3)) as conn:
                        conn.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
                        conn.sock.settimeout(3)
                        conn.sock.connect(directory + '/proxy.sock')
                        conn.request('POST', '/renew', b'{}')
                        if drop:
                            with self.assertRaises(http.client.RemoteDisconnected):
                                conn.getresponse()
                            self.assertTrue(committed.is_set())
                            self.assertEqual((proxy.ROOT / 'committed-response.json').read_bytes(), b'{}')
                        else:
                            response = conn.getresponse()
                            self.assertEqual(response.status, 200)
                            self.assertEqual(response.read(), b'{}')
            finally:
                proxy.UnixConnection.connect = original
                for item in (server, upstream):
                    item.shutdown()
                    item.server_close()
                for thread in threads:
                    thread.join()


if __name__ == '__main__':
    unittest.main()
