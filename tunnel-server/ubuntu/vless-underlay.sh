#!/usr/bin/env bash
set -euo pipefail

# Штатный CEP меняет маршруты только внутри контейнера. Правило не допускает
# прямой выход к шлюзу при остановке TUN или перезапуске дочернего процесса.
iptables -A OUTPUT -d 94.103.9.172/32 ! -o ceps0 -j REJECT
cep_pid=""
relay_pid=""
cleanup() {
    [[ -z "$relay_pid" ]] || kill "$relay_pid" 2>/dev/null || true
    [[ -z "$cep_pid" ]] || kill "$cep_pid" 2>/dev/null || true
    wait || true
}
trap cleanup EXIT
trap 'exit 0' TERM INT

cep-cli up -profiles /config/profiles.json -chain argon6-underlay -run-dir /run/cep-underlay &
cep_pid=$!
ready=0
for ((attempt=0; attempt<60; attempt++)); do
    kill -0 "$cep_pid" 2>/dev/null || exit 1
    if ip route get 94.103.9.172 | grep -q 'dev ceps0'; then
        ready=1
        break
    fi
    sleep 1
done
[[ "$ready" == 1 ]] || exit 1
socat TCP-LISTEN:51821,bind=0.0.0.0,reuseaddr,fork TCP:94.103.9.172:"${ARGON_TARGET_PORT:-51820}",connect-timeout=15 &
relay_pid=$!
wait -n "$cep_pid" "$relay_pid"
exit 1
