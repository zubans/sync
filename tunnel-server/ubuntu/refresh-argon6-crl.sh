#!/usr/bin/env bash
set -euo pipefail
umask 077

# Ключ CA доступен только краткоживущему контейнеру без сети.
# Используем образ работающего шлюза, чтобы версии формата совпадали.
state_dir="${ARGON6_STATE_DIR:-/home/user/argon6-state}"
env_file="${ARGON6_ENV_FILE:-/home/user/sync-gateway/gateway.env}"
gateway="${ARGON6_CONTAINER:-sync-argon6-gateway-1}"

# Результат для check-argon6-pki.sh: сбой обновления — авария мониторинга.
record() {
    mkdir -p "$state_dir/.ops"
    printf '{"at":%d,"ok":%s,"message":"%s"}\n' "$(date +%s)" "$1" "$2" >"$state_dir/.ops/crl-refresh.json.next"
    mv -f "$state_dir/.ops/crl-refresh.json.next" "$state_dir/.ops/crl-refresh.json"
}

# Копия держит блокировку несколько минут: ждём, а не пропускаем обновление молча.
exec 9>"$state_dir/.crl-refresh.lock"
if ! flock -w "${ARGON6_LOCK_WAIT:-900}" 9; then
    record false "блокировка .crl-refresh.lock занята, обновление пропущено"
    exit 1
fi
trap 'record false "exit $?"' ERR

gateway_image="$(docker inspect --format '{{.Image}}' "$gateway")"
docker run --rm --network none --user "$(id -u):$(id -g)" \
    --env-file "$env_file" -v "$state_dir:/state" \
    --entrypoint /usr/local/bin/cep-ca "$gateway_image" \
    -action refresh-crl -state /state -publish /state/issuer-public
record true ""
