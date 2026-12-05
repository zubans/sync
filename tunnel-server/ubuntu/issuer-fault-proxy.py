#!/usr/bin/env python3
"""Стендовый Unix-прокси: теряет ответ только после успешной фиксации CA."""
from contextlib import closing
import http.client
import http.server
import json
import os
from pathlib import Path
import socket
import socketserver

ROOT = Path('/fault')


class UnixConnection(http.client.HTTPConnection):
    def connect(self) -> None:
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(8)
        self.sock.connect('/issuer/issuer.sock')


class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, fmt: str, *args: object) -> None:
        pass

    def do_POST(self) -> None:
        length = int(self.headers.get('Content-Length', '0'))
        if self.path != '/renew' or not 0 < length <= 65535:
            self.send_error(400)
            return
        body = self.rfile.read(length)
        try:
            with closing(UnixConnection('issuer', timeout=8)) as conn:
                conn.request('POST', '/renew', body, {'Content-Type': 'application/json'})
                response = conn.getresponse()
                data = response.read(65536)
                status = response.status
        except OSError:
            self.send_error(503)
            return
        with (ROOT / 'audit.jsonl').open('a') as audit:
            audit.write(json.dumps({'status': status}) + '\n')
        if status == 200 and (ROOT / 'drop-next').exists():
            # Ответ получен от настоящего CA после записи в журнал.
            (ROOT / 'drop-next').unlink()
            (ROOT / 'committed-response.json').write_bytes(data)
            (ROOT / 'committed-request.json').write_bytes(body)
            self.close_connection = True
            return
        self.send_response(status)
        self.send_header('Content-Length', str(len(data)))
        self.end_headers()
        self.wfile.write(data)


if __name__ == '__main__':
    os.umask(0o077)
    with socketserver.UnixStreamServer('/fault/proxy.sock', Handler) as server:
        server.serve_forever()
