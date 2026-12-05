#!/usr/bin/env python3
"""Тестовый loopback-вход в общий Unix-сокет; не требует host network."""
import select
import socket
import socketserver


class Relay(socketserver.BaseRequestHandler):
    def handle(self) -> None:
        try:
            with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as upstream:
                upstream.connect('/relay/upstream.sock')
                peers = [self.request, upstream]
                while True:
                    readable, _, _ = select.select(peers, [], [], 5)
                    for source in readable:
                        data = source.recv(65536)
                        if not data:
                            return
                        (upstream if source is self.request else self.request).sendall(data)
        except OSError:
            # Разрыв проверяемого транспорта ожидаем при перезапуске underlay.
            return


class Server(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True


if __name__ == '__main__':
    with Server(('127.0.0.1', 52824), Relay) as server:
        server.serve_forever()
