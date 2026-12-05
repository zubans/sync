#!/usr/bin/env python3
"""Изолированный стенд полного цикла PKI. Не принимает рабочие ключи."""
from __future__ import annotations
import argparse
import base64
import json
import os
import select
import socket
import socketserver
import threading
from pathlib import Path
import subprocess
import tempfile
import time


def run(*args: str, ok: bool = True) -> subprocess.CompletedProcess:
    result = subprocess.run(args, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=180)
    if ok and result.returncode:
        raise RuntimeError(f'{args[0]} failed: {result.stdout[-2000:]}')
    return result


def wait_for(check, seconds: int = 90) -> None:
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        if check():
            return
        time.sleep(0.5)
    raise RuntimeError('condition timeout')


def read(path: Path) -> dict:
    return json.loads(path.read_text())


class Stand:
    def __init__(self, args: argparse.Namespace) -> None:
        self.args = args
        self.root = Path(tempfile.mkdtemp(prefix='argon6-lifecycle-'))
        self.work = self.root / 'work'
        self.prefix = f'a6-life-{os.getpid()}'
        self.containers: list[str] = []
        self.results: list[dict] = []
        self.env = self.root / 'fixture.env'
        self.env.write_text('ARGON_MASTER_PASSWORD=isolated-lifecycle-test-password\nARGON_CA_PASSWORD=isolated-lifecycle-test-password\n')
        self.original_devices: dict[str, dict] = {}
        self.relay = None
        self.uid = f'{os.getuid()}:{os.getgid()}'

    def docker(self, *args: str, ok: bool = True) -> subprocess.CompletedProcess:
        return run('docker', *args, ok=ok)

    def command(self, binary: str, *args: str, ok: bool = True) -> subprocess.CompletedProcess:
        return self.docker('run', '--rm', '--network', 'none', '--user', self.uid,
                           '--env-file', str(self.env), '-v', f'{self.work}:/work', '--entrypoint', binary,
                           self.args.image, *args, ok=ok)

    def start(self, role: str, binary: str, options: list[str], args: list[str]) -> str:
        name = f'{self.prefix}-{role}'
        self.containers.append(name)
        self.docker('run', '-d', '--name', name, '--env-file', str(self.env), *options,
                    '--entrypoint', binary, self.args.image, *args)
        return name

    def client(self, state: str, *extra: str, user: str | None = None) -> str:
        return self.start(f'client-{len(self.containers)}', 'argon6-client',
                         ['--network', 'host', '--user', user or self.uid, '-v', f'{self.work / state}:/state'],
                         ['-state', '/state', '-identity', 'device.json', '-server', self.args.endpoint, *extra])

    def finished(self, name: str, success: bool = True) -> None:
        wait_for(lambda: self.docker('inspect', '-f', '{{.State.Running}}', name).stdout.strip() == 'false', 150)
        code = int(self.docker('inspect', '-f', '{{.State.ExitCode}}', name).stdout.strip())
        if (code == 0) != success:
            raise RuntimeError(self.docker('logs', '--tail', '20', name).stdout)
        self.docker('rm', name)
        time.sleep(1)

    def result(self, name: str, **details: object) -> None:
        self.results.append({'scenario': name, 'passed': True, **details})
        print(f'PASS: {name}', flush=True)

    def assert_renewed(self, state: str, expected: dict | None = None) -> None:
        old = read(self.work / state / 'before.json')
        disk = read(self.work / state / 'device.json')
        new = disk['Certificate']
        assert disk['P256'] == self.original_devices[state]['P256']
        assert new['NotAfter'] > old['NotAfter']
        for field in ('ID', 'Issuer', 'Kind', 'Roles', 'Public', 'Scope'):
            assert old[field] == new[field], field
        if expected is not None:
            assert new == expected
        assert (self.work / state / 'device.json').stat().st_mode & 0o777 == 0o600
        self.result(f'{state}: срок увеличен, субъект сохранён', before=old['NotAfter'], after=new['NotAfter'])

    def admin(self, *args: str, ok: bool = True) -> subprocess.CompletedProcess:
        return self.command('cep-ca', '-state', '/work/pki', *args, ok=ok)

    def prepare(self) -> None:
        self.docker('run', '--rm', '--network', 'none', '--user', self.uid,
                    '--env-file', str(self.env), '-v', f'{self.root}:/fixture', '--entrypoint', 'argon6-fixture',
                    self.args.image, '-output', '/fixture/work')
        for state in ('renew', 'lost', 'write', 'revoke', 'expired', 'crl'):
            self.original_devices[state] = read(self.work / state / 'device.json')
        for directory in ('issued', 'issuer-public', 'issuer-run', 'fault'):
            (self.work / directory).mkdir(mode=0o700)
        self.admin('-action', 'publish-trust', '-publish', '/work/issuer-public')
        self.start('proxy', 'python3', ['--network', 'none', '--user', self.uid,
                   '-v', f'{self.work / "fault"}:/fault', '-v', f'{self.work / "issuer-run"}:/issuer'],
                   ['/usr/local/bin/issuer-fault-proxy.py'])
        self.issuer = self.start('issuer', 'cep-ca-server', ['--network', 'none', '--read-only', '--cap-drop', 'ALL',
                   '--user', self.uid, '-v', f'{self.work / "pki/intermediate.enc"}:/key:ro',
                   '-v', f'{self.work / "issuer-public"}:/trust:ro', '-v', f'{self.work / "issued"}:/issued',
                   '-v', f'{self.work / "issuer-run"}:/issuer'],
                   ['-state', '/trust', '-authority', '/key', '-journal', '/issued', '-socket', '/issuer/issuer.sock'])
        self.start_gateway()
        wait_for(lambda: (self.work / 'fault/proxy.sock').exists() and (self.work / 'issuer-run/issuer.sock').exists())

    def start_gateway(self) -> None:
        self.gateway = self.start('gateway', 'argon6-gateway', ['--cap-add', 'NET_ADMIN', '--device', '/dev/net/tun',
                    '-p', f'{self.args.port}:51820', '-v', f'{self.work / "pki/runtime"}:/state:ro',
                    '-v', f'{self.work / "fault"}:/fault'], ['-state', '/state', '-issuer-socket', '/fault/proxy.sock'])
        wait_for(lambda: 'Argon6 gateway ready' in self.docker('logs', self.gateway).stdout)

    def dropped(self, state: str) -> tuple[str, dict]:
        for file in ('committed-response.json', 'committed-request.json'):
            (self.work / 'fault' / file).unlink(missing_ok=True)
        (self.work / 'fault/drop-next').touch(mode=0o600)
        client = self.client(state, '-renew-only')
        wait_for(lambda: (self.work / 'fault/committed-response.json').exists())
        response = read(self.work / 'fault/committed-response.json')
        identity = ''.join(f'{v:02x}' for v in response['Certificate']['ID'])
        assert read(self.work / 'issued' / f'{identity}.json') == response['Certificate']
        assert read(self.work / state / 'device.json')['Certificate'] == read(self.work / state / 'before.json')
        return client, response

    def denied_count(self) -> int:
        audit = self.work / 'fault/audit.jsonl'
        if not audit.exists():
            return 0
        return sum(json.loads(line)['status'] == 403 for line in audit.read_text().splitlines())

    def test(self) -> None:
        self.finished(self.client('renew', '-renew-only'))
        self.assert_renewed('renew')
        self.finished(self.client('renew', '-probe', '1.1.1.1'))
        self.result('перезапуск клиента: сохранённый сертификат, ICMP/TUN/NAT, epoch2')
        client, response = self.dropped('lost')
        self.docker('restart', self.issuer)
        self.finished(client)
        self.assert_renewed('lost', response['Certificate'])
        self.result('потеря ответа после commit и перезапуск CA: тот же сертификат')
        state = self.work / 'write'
        (state / '.client.lock').touch(mode=0o600)
        state.chmod(0o500)
        client = self.client('write', '-renew-only')
        wait_for(lambda: 'повторная попытка' in self.docker('logs', client).stdout)
        assert read(state / 'device.json')['Certificate'] == read(state / 'before.json')
        state.chmod(0o700)
        self.finished(client)
        self.assert_renewed('write')
        self.result('отказ записи: старое состояние цело, повтор сохраняет результат')
        client, response = self.dropped('revoke')
        identifier = ''.join(f'{v:02x}' for v in response['Certificate']['ID'])
        old_gateway = (self.work / 'pki/runtime/bundle.json').read_bytes()
        self.admin('-action', 'refresh-crl', '-revoke', identifier, '-publish', '/work/issuer-public')
        current_gateway = (self.work / 'pki/runtime/bundle.json').read_bytes()
        # Намеренно оставляем шлюзу старое доверие: отказ должен дать сам CA, включая кеш выдачи.
        (self.work / 'pki/runtime/bundle.json').write_bytes(old_gateway)
        denied_before = self.denied_count()
        self.finished(client, success=False)
        assert self.denied_count() > denied_before
        (self.work / 'pki/runtime/bundle.json').write_bytes(current_gateway)
        assert read(self.work / 'revoke/device.json')['Certificate'] == read(self.work / 'revoke/before.json')
        self.result('отзыв после commit: CA отклоняет повтор при устаревшем CRL шлюза')
        recovered = self.admin('-action', 'recover-client', '-certificate', '/work/revoke/before.json', '-output', '/work/revoked-recovery.json', ok=False)
        assert recovered.returncode != 0 and not (self.work / 'revoked-recovery.json').exists()
        self.result('административное восстановление отозванного ID запрещено')
        for state in ('renew', 'expired', 'crl'):
            self.command('argon6-client', '-state', f'/work/{state}', '-install-bundle', '/work/pki/runtime/bundle.json')
        self.finished(self.client('expired', '-renew-only'), success=False)
        self.admin('-action', 'recover-client', '-certificate', '/work/expired/before.json', '-output', '/work/recovered.json')
        self.command('argon6-client', '-state', '/work/expired', '-identity', 'device.json', '-install-certificate', '/work/recovered.json')
        self.finished(self.client('expired', '-renew-only'))
        self.assert_renewed('expired')
        self.result('просрочка: online отказ, административный импорт восстанавливает доступ')
        original = (self.work / 'issuer-public/bundle.json').read_bytes()
        (self.work / 'issuer-public/bundle.json').write_bytes((self.work / 'expired-crl.json').read_bytes())
        denied_before = self.denied_count()
        self.finished(self.client('crl', '-renew-only'), success=False)
        assert self.denied_count() > denied_before
        assert read(self.work / 'crl/device.json')['Certificate'] == read(self.work / 'crl/before.json')
        (self.work / 'issuer-public/bundle.json').write_bytes(original)
        self.finished(self.client('crl', '-renew-only'))
        self.assert_renewed('crl')
        self.result('истёкший CRL CA: отказ; восстановление доверия возвращает продление')
        self.rotation(identifier)

    def rotation(self, revoked: str) -> None:
        self.admin('-action', 'rotate-node', '-output', '/work/next-runtime')
        old = read(self.work / 'pki/runtime/bundle.json')
        new = read(self.work / 'next-runtime/bundle.json')
        assert old['Node']['ID'] == new['Node']['ID'] and old['Node']['Public'] != new['Node']['Public']
        self.docker('rm', '-f', self.gateway)
        self.docker('stop', self.issuer)
        (self.work / 'pki/runtime').rename(self.work / 'previous-runtime')
        (self.work / 'next-runtime').rename(self.work / 'pki/runtime')
        self.admin('-action', 'publish-trust', '-publish', '/work/issuer-public')
        self.command('argon6-client', '-state', '/work/renew', '-install-bundle', '/work/pki/runtime/bundle.json')
        self.docker('start', self.issuer)
        self.start_gateway()
        self.finished(self.client('renew', '-renew-only'))
        self.finished(self.client('renew', '-probe', '1.1.1.1'))
        self.result('ротация узла: новый ключ, стабильный ID, продление и ICMP')
        stale = self.command('argon6-client', '-state', '/work/renew', '-install-bundle', '/work/lost/bundle.json', ok=False)
        assert stale.returncode != 0
        assert bytes.fromhex(revoked) in base64.b64decode(read(self.work / 'renew/bundle.json')['Trust']['CRL']['Scope'])
        self.result('импорт старого bundle отклонён, новый отзыв сохранён')

        self.admin('-action', 'rollback-node', '-previous-runtime', '/work/previous-runtime', '-output', '/work/rollback-runtime')
        rollback = read(self.work / 'rollback-runtime/bundle.json')
        assert rollback['Node']['Public'] == old['Node']['Public']
        assert rollback['Trust']['CRL'] == new['Trust']['CRL']
        self.docker('rm', '-f', self.gateway)
        self.docker('stop', self.issuer)
        (self.work / 'pki/runtime').rename(self.work / 'rotated-runtime')
        (self.work / 'rollback-runtime').rename(self.work / 'pki/runtime')
        self.admin('-action', 'publish-trust', '-publish', '/work/issuer-public')
        self.command('argon6-client', '-state', '/work/renew', '-install-bundle', '/work/pki/runtime/bundle.json')
        self.docker('start', self.issuer)
        self.start_gateway()
        self.finished(self.client('renew', '-renew-only'))
        self.finished(self.client('renew', '-probe', '1.1.1.1'))
        self.result('откат узла: прежний ключ с новым сертификатом, текущие отзывы сохранены')

    def network_recovery(self) -> None:
        # Unix relay не зависит от INPUT firewall хоста; TCP-вход только в namespace клиента.
        host, port = self.args.endpoint.rsplit(':', 1)
        target = (host, int(port))
        relay_dir = self.work / 'relay'
        relay_dir.mkdir(mode=0o700)

        class Relay(socketserver.BaseRequestHandler):
            def handle(self) -> None:
                with socket.create_connection(target, timeout=10) as upstream:
                    upstream.settimeout(None)
                    peers = [self.request, upstream]
                    while True:
                        readable, _, _ = select.select(peers, [], [], 5)
                        for source in readable:
                            data = source.recv(65536)
                            if not data:
                                return
                            (upstream if source is self.request else self.request).sendall(data)

        class Server(socketserver.ThreadingUnixStreamServer):
            daemon_threads = True

        self.relay = Server(str(relay_dir / 'upstream.sock'), Relay)
        thread = threading.Thread(target=self.relay.serve_forever, daemon=True)
        thread.start()
        endpoint = '127.0.0.1:52824'
        client = self.start('persistent', 'argon6-client', ['--cap-add', 'NET_ADMIN', '--device', '/dev/net/tun',
                            '-v', f'{self.work / "renew"}:/state'],
                            ['-state', '/state', '-identity', 'device.json', '-server', endpoint,
                             '-route', '1.1.1.1/32', '-tun', 'a6test'])
        self.start('persistent-relay', 'python3', ['--network', f'container:{client}',
                   '-v', f'{relay_dir}:/relay',
                   '-v', f'{Path(__file__).resolve().with_name("stand-stream-relay.py")}:/relay.py:ro'], ['/relay.py'])
        def ready(count: int) -> None:
            wait_for(lambda: self.docker('logs', client).stdout.count('v6 client ready') >= count)
        ready(1)
        self.docker('exec', client, 'ping', '-c', '1', '-W', '5', '1.1.1.1')
        self.docker('restart', self.gateway)
        ready(2)
        self.docker('exec', client, 'ping', '-c', '1', '-W', '5', '1.1.1.1')
        self.result('gateway restart: автоматическое восстановление и ICMP через VLESS')
        if self.args.underlay_control:
            control = Path(self.args.underlay_control)
            if control.exists():
                raise RuntimeError('control directory must be new')
            control.mkdir(mode=0o700)
            (control / 'restart-request').touch(mode=0o600)
            print('WAIT: isolated underlay restart requested', flush=True)
            wait_for(lambda: (control / 'restart-complete').exists(), 120)
            ready(3)
            self.docker('exec', client, 'ping', '-c', '1', '-W', '5', '1.1.1.1')
            self.result('VLESS underlay restart: автоматическое восстановление и ICMP')
        self.docker('stop', '--time', '15', client)
        self.finished(client)
        # Постоянный TUN-клиент владеет состоянием как root; следующий процесс сохраняет владельца.
        self.finished(self.client('renew', '-renew-only', user='0:0'))
        self.result('после сетевых отказов обслуживание сертификата продолжается')

    def close(self) -> None:
        if self.relay is not None:
            self.relay.shutdown()
            self.relay.server_close()
        for name in reversed(self.containers):
            self.docker('rm', '-f', name, ok=False)
        self.docker('run', '--rm', '--network', 'none', '-v', f'{self.root}:/cleanup',
                    '--entrypoint', 'sh', self.args.image, '-c', 'rm -rf /cleanup/*', ok=False)
        self.root.rmdir()


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument('--image', required=True)
    parser.add_argument('--scenario', choices=('all', 'certificates', 'network'), default='all')
    parser.add_argument('--endpoint', default='127.0.0.1:52820')
    parser.add_argument('--port', type=int, default=52820)
    parser.add_argument('--report', required=True)
    parser.add_argument('--underlay-control', help='Новый каталог для обмена с внешним контроллером тестового underlay')
    args = parser.parse_args()
    os.umask(0o077)
    stand = Stand(args)
    completed = False
    try:
        stand.prepare()
        if args.scenario != 'network':
            stand.test()
        if args.scenario != 'certificates':
            stand.network_recovery()
        completed = True
    finally:
        Path(args.report).write_text(json.dumps({'image': args.image, 'endpoint': args.endpoint, 'completed': completed, 'scenario': args.scenario,
                                    'results': stand.results}, indent=2, ensure_ascii=False) + '\n')
        stand.close()


if __name__ == '__main__':
    main()
