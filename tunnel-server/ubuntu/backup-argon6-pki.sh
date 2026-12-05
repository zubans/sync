#!/usr/bin/env bash
# Ежедневная зашифрованная копия PKI Argon6 (ключи CA, runtime узла, журналы выдачи).
# Копия проверяется расшифровкой и загрузкой ключей CA до записи. Хранение на том же
# хосте не защищает от его потери: задайте ARGON6_BACKUP_COPY_COMMAND для выноса копии.
set -euo pipefail
umask 077

state_dir="${ARGON6_STATE_DIR:-/home/user/argon6-state}"
env_file="${ARGON6_BACKUP_ENV_FILE:-${ARGON6_ENV_FILE:-/home/user/sync-gateway/gateway.env}}"
backup_dir="${ARGON6_BACKUP_DIR:-/home/user/argon6-backups}"
keep="${ARGON6_BACKUP_KEEP:-30}"
gateway="${ARGON6_CONTAINER:-sync-argon6-gateway-1}"
exec 9>"$state_dir/.crl-refresh.lock"
flock 9

record() {
    mkdir -p "$state_dir/.ops"
    printf '{"at":%d,"ok":%s,"message":"%s"}\n' "$(date +%s)" "$1" "$2" >"$state_dir/.ops/backup.json.next"
    mv -f "$state_dir/.ops/backup.json.next" "$state_dir/.ops/backup.json"
}
trap 'record false "exit $?"' ERR

mkdir -p "$backup_dir"
chmod 700 "$backup_dir"
name="argon6-pki-$(date -u +%Y%m%dT%H%M%SZ).a6bk"
gateway_image="$(docker inspect --format '{{.Image}}' "$gateway")"
# env-файл должен содержать ARGON_MASTER_PASSWORD и отдельный ARGON6_BACKUP_PASSWORD.
docker run --rm --network none --user "$(id -u):$(id -g)" \
    --env-file "$env_file" -v "$state_dir:/state" -v "$backup_dir:/backup" \
    --entrypoint /usr/local/bin/cep-ca "$gateway_image" \
    -action backup -state /state -output "/backup/$name" >"$backup_dir/$name.manifest.json"

if [ -n "${ARGON6_BACKUP_COPY_COMMAND:-}" ]; then
    # Например: rsync -a --chmod=F600 "$1" "$1.manifest.json" backup@host:/srv/argon6/
    bash -c "$ARGON6_BACKUP_COPY_COMMAND" _ "$backup_dir/$name"
fi
ls -1t "$backup_dir"/argon6-pki-*.a6bk 2>/dev/null | tail -n +"$((keep + 1))" | while read -r old; do
    rm -f -- "$old" "$old.manifest.json"
done
record true "$name"
