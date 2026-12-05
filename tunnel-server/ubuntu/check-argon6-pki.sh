#!/usr/bin/env bash
# Проверка PKI Argon6 по расписанию (cron раз в час). Пароль не нужен: читаются
# публичные сертификаты, runtime узла, журналы и статусы обслуживания.
# Итог — <state>/.ops/status.json (для админки и внешнего мониторинга).
# Уведомление при warning/critical: ARGON6_ALERT_COMMAND получает JSON на stdin
# и/или ARGON6_ALERT_WEBHOOK получает его POST-запросом. Повтор не чаще
# ARGON6_ALERT_REPEAT секунд (по умолчанию 6 ч), при смене уровня — сразу.
set -uo pipefail
umask 077

state_dir="${ARGON6_STATE_DIR:-/home/user/argon6-state}"
gateway="${ARGON6_CONTAINER:-sync-argon6-gateway-1}"
issuer="${ARGON6_ISSUER_CONTAINER:-sync-argon6-issuer-1}"
repeat="${ARGON6_ALERT_REPEAT:-21600}"
ops="$state_dir/.ops"
mkdir -p "$ops"

status_json=""
code=2
if gateway_image="$(docker inspect --format '{{.Image}}' "$gateway" 2>/dev/null)"; then
    status_json="$(docker run --rm --network none --user "$(id -u):$(id -g)" \
        -v "$state_dir:/state:ro" --entrypoint /usr/local/bin/cep-ca "$gateway_image" \
        -action status -json -state /state ${ARGON6_STATUS_FLAGS:-})"
    code=$?
fi
if [ -z "$status_json" ]; then
    status_json="$(printf '{"CheckedAt":%d,"Level":"critical","Items":[{"Name":"gateway","Level":"critical","Message":"контейнер %s не найден или проверка не запустилась"}]}' "$(date +%s)" "$gateway")"
    code=2
fi
# Остановленный CA не продлевает сертификаты: это авария, даже если сроки в порядке.
running="$(docker inspect --format '{{.State.Running}}' "$issuer" 2>/dev/null || echo false)"
if [ "$running" != "true" ]; then
    status_json="$(printf '%s' "$status_json" | python3 -c 'import json,sys
s=json.load(sys.stdin); s["Items"].append({"Name":"issuer","Level":"critical","Message":"контейнер CA не работает"}); s["Level"]="critical"; print(json.dumps(s, ensure_ascii=False))')"
    code=2
fi
printf '%s\n' "$status_json" >"$ops/status.json.next" && mv -f "$ops/status.json.next" "$ops/status.json"

level="$(printf '%s' "$status_json" | python3 -c 'import json,sys; print(json.load(sys.stdin)["Level"])')"
last_level="$(cat "$ops/alert.level" 2>/dev/null || echo ok)"
last_at="$(cat "$ops/alert.at" 2>/dev/null || echo 0)"
now="$(date +%s)"
if [ "$level" != "ok" ] && { [ "$level" != "$last_level" ] || [ $((now - last_at)) -ge "$repeat" ]; }; then
    sent=0
    if [ -n "${ARGON6_ALERT_COMMAND:-}" ]; then
        printf '%s\n' "$status_json" | bash -c "$ARGON6_ALERT_COMMAND" && sent=1
    fi
    if [ -n "${ARGON6_ALERT_WEBHOOK:-}" ]; then
        printf '%s\n' "$status_json" | curl -fsS --max-time 20 -H 'Content-Type: application/json' \
            --data-binary @- "$ARGON6_ALERT_WEBHOOK" >/dev/null && sent=1
    fi
    if [ "$sent" = 1 ]; then
        echo "$now" >"$ops/alert.at"
    else
        logger -t argon6-pki "PKI $level; канал уведомлений не настроен или недоступен" 2>/dev/null || true
    fi
fi
if [ "$level" = "ok" ] && [ "$last_level" != "ok" ] && [ -n "${ARGON6_ALERT_WEBHOOK:-}${ARGON6_ALERT_COMMAND:-}" ]; then
    # Сообщение о восстановлении — тем же каналом.
    if [ -n "${ARGON6_ALERT_COMMAND:-}" ]; then printf '%s\n' "$status_json" | bash -c "$ARGON6_ALERT_COMMAND" || true; fi
    if [ -n "${ARGON6_ALERT_WEBHOOK:-}" ]; then printf '%s\n' "$status_json" | curl -fsS --max-time 20 -H 'Content-Type: application/json' --data-binary @- "$ARGON6_ALERT_WEBHOOK" >/dev/null || true; fi
fi
echo "$level" >"$ops/alert.level"
exit "$code"
