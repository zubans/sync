#!/usr/bin/env bash
set -euo pipefail
umask 077

# Ключ CA доступен только краткоживущему контейнеру без сети.
# Используем образ работающего шлюза, чтобы версии формата совпадали.
state_dir="${ARGON6_STATE_DIR:-/home/user/argon6-state}"
env_file="${ARGON6_ENV_FILE:-/home/user/sync-gateway/gateway.env}"
gateway="${ARGON6_CONTAINER:-sync-argon6-gateway-1}"
exec 9>"$state_dir/.crl-refresh.lock"
flock -n 9 || exit 0
gateway_image="$(docker inspect --format '{{.Image}}' "$gateway")"
docker run --rm --network none --user "$(id -u):$(id -g)" \
    --env-file "$env_file" -v "$state_dir:/state" \
    --entrypoint /usr/local/bin/cep-ca "$gateway_image" \
    -action refresh-crl -state /state -publish /state/issuer-public
