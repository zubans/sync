#!/usr/bin/env bash
set -euo pipefail
umask 077

# Контейнерный LAN-клиент Argon6: поднимает цепочку CEP (например, VLESS -> Argon6)
# в изолированном network namespace контейнера, не меняя маршруты хоста, и выпускает
# входящий из туннеля трафик только к явно перечисленным подсетям LAN_SUBNETS.

profiles_file="${CEP_PROFILES:-/config/profiles.json}"
chain_name="${CEP_CHAIN:-lan-bridge}"
run_dir="${CEP_RUN_DIR:-/run/cep-lan}"
lan_subnets_raw="${LAN_SUBNETS:-192.168.1.0/24}"

orig_line="$(ip -4 route show default | head -n 1)"
orig_gw="$(awk '{for(i=1;i<=NF;i++) if($i=="via") {print $(i+1); exit}}' <<<"$orig_line")"
orig_dev="$(awk '{for(i=1;i<=NF;i++) if($i=="dev") {print $(i+1); exit}}' <<<"$orig_line")"

if [[ -z "$orig_gw" || -z "$orig_dev" ]]; then
    echo "Не удалось определить шлюз контейнера из default route: $orig_line" >&2
    exit 1
fi

# Политика по умолчанию DROP в FORWARD: из удалённого шлюза доступны только LAN_SUBNETS.
iptables -w 5 -P FORWARD DROP
iptables -w 5 -F FORWARD
iptables -w 5 -A FORWARD -p tcp --tcp-flags SYN,RST SYN -j TCPMSS --clamp-mss-to-pmtu
iptables -w 5 -A FORWARD -i "$orig_dev" -o cepa+ -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT

IFS=', ' read -r -a lan_subnets <<<"$lan_subnets_raw"
for subnet in "${lan_subnets[@]}"; do
    [[ -n "$subnet" ]] || continue
    # Маршрут /24 точнее 0.0.0.0/1 и 128.0.0.0/1, которые cep-cli ставит в TUN.
    ip -4 route replace "$subnet" via "$orig_gw" dev "$orig_dev"
    iptables -w 5 -A FORWARD -i cepa+ -o "$orig_dev" -d "$subnet" -j ACCEPT
    iptables -w 5 -t nat -C POSTROUTING -o "$orig_dev" -d "$subnet" -j MASQUERADE 2>/dev/null || \
        iptables -w 5 -t nat -A POSTROUTING -o "$orig_dev" -d "$subnet" -j MASQUERADE
done

exec /usr/local/bin/cep-cli up -profiles "$profiles_file" -chain "$chain_name" -run-dir "$run_dir"
