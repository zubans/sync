#!/usr/bin/env bash
set -euo pipefail
umask 077
: "${CLIENT_IMAGE:?Set CLIENT_IMAGE to the Git-built client image}"
: "${GATEWAY_IMAGE:?Set GATEWAY_IMAGE to an existing v6 gateway image}"
# Все сетевые изменения выполняются только внутри отдельных Docker namespaces.
test_dir=$(mktemp -d /tmp/argon6-reconnect.XXXXXX)
test_id="a6-test-$$"
gateway="$test_id-gateway"
client="$test_id-client"
issuer="$test_id-issuer"
cleanup() {
    docker rm -f "$client" "$gateway" "$issuer" >/dev/null 2>&1 || true
    docker network rm "$test_id" >/dev/null 2>&1 || true
    docker run --rm --network none -v "$test_dir:/work" --entrypoint /bin/sh "$CLIENT_IMAGE" -c 'rm -rf /work/*' >/dev/null 2>&1 || true
    rmdir "$test_dir" 2>/dev/null || true
}
trap cleanup EXIT
printf 'ARGON_MASTER_PASSWORD=isolated-reconnect-fixture-password\nARGON_CA_PASSWORD=isolated-reconnect-fixture-password\n' > "$test_dir/test.env"
docker run --rm --network none --user "$(id -u):$(id -g)" --env-file "$test_dir/test.env" \
    -v "$test_dir:/work" --entrypoint /usr/local/bin/cep-ca "$GATEWAY_IMAGE" -action bootstrap -state /work/pki
mkdir "$test_dir/client" "$test_dir/issuer-public" "$test_dir/issuer-run" "$test_dir/issued"
cp "$test_dir/pki/runtime/bundle.json" "$test_dir/issuer-public/bundle.json"
cp "$test_dir/pki/runtime/bundle.json" "$test_dir/client/bundle.json"
cp "$test_dir/pki/probe-device.json" "$test_dir/client/device.json"
docker network create "$test_id" >/dev/null
docker run -d --name "$gateway" --network "$test_id" --cap-add NET_ADMIN --device /dev/net/tun \
    --env-file "$test_dir/test.env" -v "$test_dir/pki/runtime:/var/lib/argon6:ro" -v "$test_dir/issuer-run:/run/argon6-ca" "$GATEWAY_IMAGE" -issuer-socket /run/argon6-ca/issuer.sock >/dev/null
gateway_ip=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$gateway")
python3 - "$test_dir/profiles.json" "$gateway_ip" <<'PY'
import json,sys
with open(sys.argv[1],'w') as f:
 json.dump({'profiles':[{'id':'v6','name':'isolated v6','proto':'argon6','server':sys.argv[2]+':51820','password':'isolated-reconnect-fixture-password','argonState':'/state','argonIdentity':'device.json'}],'chains':[{'id':'test','name':'test','hops':['v6'],'dns':[],'blockIPv6':True}]},f)
PY
docker run -d --name "$client" --network "$test_id" --cap-add NET_ADMIN --device /dev/net/tun \
    -v "$test_dir/client:/state" -v "$test_dir/profiles.json:/profiles.json:ro" "$CLIENT_IMAGE" up -profiles /profiles.json -chain test >/dev/null
wait_ready() {
    local count="$1"
    for ((attempt=0;attempt<90;attempt++)); do
        actual=$(docker exec "$client" sh -c 'grep -c "v6 client ready" /run/cep-linux/hop1.log 2>/dev/null || true')
        if [[ "${actual:-0}" -ge "$count" ]]; then return 0; fi
        sleep 1
    done
    docker logs --tail 15 "$client"
    return 1
}
wait_ready 1
docker exec "$client" ping -c 1 -W 5 1.1.1.1 >/dev/null
before=$(docker exec "$client" cat /sys/class/net/cepa0/ifindex)
docker restart "$gateway" >/dev/null
wait_ready 2
after=$(docker exec "$client" cat /sys/class/net/cepa0/ifindex)
[[ "$before" == "$after" ]]
docker exec "$client" ping -c 1 -W 5 1.1.1.1 >/dev/null
printf 'PASS: gateway restart, automatic reconnect, same TUN, Internet traffic\n'
# CA был недоступен: пользовательский трафик продолжал работать.
docker run -d --name "$issuer" --network none --read-only --cap-drop ALL --user "$(id -u):$(id -g)" \
    --env-file "$test_dir/test.env" -v "$test_dir/pki/intermediate.enc:/var/lib/argon6-ca/intermediate.enc:ro" \
    -v "$test_dir/issuer-public:/var/lib/argon6:ro" -v "$test_dir/issued:/var/lib/argon6-ca/issued" \
    -v "$test_dir/issuer-run:/run/argon6-ca" --entrypoint /usr/local/bin/cep-ca-server "$GATEWAY_IMAGE" >/dev/null
for ((attempt=0;attempt<60;attempt++)); do
    if [[ -f "$test_dir/issued/trust.json" ]]; then break; fi
    sleep 1
done
[[ -f "$test_dir/issued/trust.json" ]]
docker exec "$client" ping -c 1 -W 5 1.1.1.1 >/dev/null
printf 'PASS: CA outage preserves traffic and renewal retries resume\n' 
# Второй процесс и административный импорт не могут захватить состояние.
if docker exec "$client" argon6-client -state /state -identity device.json -export-certificate /tmp/duplicate.json >/dev/null 2>&1; then
    echo 'FAIL: concurrent state writer accepted'; exit 1
fi
# Искусственно убираем маршруты VPN: firewall обязан запретить обычный выход и DNS.
docker exec "$client" ip route del 0.0.0.0/1
docker exec "$client" ip route del 128.0.0.0/1
if docker exec "$client" ping -c 1 -W 2 1.1.1.1 >/dev/null 2>&1; then
    echo 'FAIL: direct fallback'; exit 1
fi
printf 'PASS: no direct fallback after VPN routes disappear\n'
# Удаление процесса клиента восстанавливается supervisor; firewall не снимается.
docker exec "$client" sh -c 'kill -TERM $(pgrep -x argon6-client)'
wait_ready 3
docker exec "$client" ping -c 1 -W 5 1.1.1.1 >/dev/null
printf 'PASS: child restart and chain reconstruction\n'
original_gateway=$(docker exec "$client" sh -c 'ip route show default | cut -d " " -f 3')
docker exec "$client" ip route replace default via "$gateway_ip" dev eth0
wait_ready 4
docker exec "$client" ip route replace default via "$original_gateway" dev eth0
wait_ready 5
docker exec "$client" ping -c 1 -W 5 1.1.1.1 >/dev/null
printf 'PASS: physical default route changes recovered\n' 
# Остановка пользователем освобождает маршруты и только собственные правила.
docker stop --time 15 "$client" >/dev/null
[[ $(docker inspect --format '{{.State.ExitCode}}' "$client") == 0 ]]
printf 'PASS: clean user stop and isolated fixture cleanup\n'
