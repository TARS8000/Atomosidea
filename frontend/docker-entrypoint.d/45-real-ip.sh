#!/bin/sh
# 本当の接続元（Docs/AuroraLoginIdServerDeploy.md 1.4）：https の入口（Tailscale Funnel の tailscaled など）の後ろでは、
# nginx から見た接続元が全員その入口になり、IP ごとの上限（ログイン・登録・Aurora-Link の WebSocket の道）が鯖全体の
# 上限になってしまう。入口が付けるヘッダーの接続元を、決まった入口から来た依頼のときだけ使う。
# nginx の公式イメージの入口（/docker-entrypoint.sh）が、nginx を起動する前に毎回動かす。
#
#   NGINX_REAL_IP_FROM    入口の IP（そのアドレスから来た依頼のときだけヘッダーを信じる）。空白かカンマ区切りで 4 つまで。
#                         1 つの IP だけ（CIDR・0.0.0.0・:: は書けない。広く書くと誰でもヘッダーで接続元を偽れるため）。
#                         空なら何もしない（今までどおり、接続元は nginx から見た相手）。
#   NGINX_REAL_IP_HEADER  接続元が入るヘッダー（既定 X-Forwarded-For。英数字と "-" の 64 文字まで）。
#                         X-Forwarded-For なら、いちばん後ろの 1 つ（入口が足したもの）だけを使う（real_ip_recursive off）。
#
# 値が違えば、何も作らない（ヘッダーを信じない側に倒す）。どの場合も終了コード 0 で終わる（nginx の起動を止めない）。
# nginx.id.conf が /etc/nginx/real-ip.d/*.conf を http の中で読む（作品鯖の nginx.conf は読まない）。

out=/etc/nginx/real-ip.d
log() {
    echo "real-ip: $*" >&2
}
if ! mkdir -p "$out" 2>/dev/null; then
    log "cannot create $out; real client address is off"
    exit 0
fi
rm -f "$out"/*.conf 2>/dev/null

from="${NGINX_REAL_IP_FROM:-}"
header="${NGINX_REAL_IP_HEADER:-X-Forwarded-For}"
[ -z "$from" ] && exit 0

nl='
'
case "$from$header" in
    *"$nl"*) log "value contains a newline; real client address is off"; exit 0 ;;
esac
if ! printf '%s\n' "$header" | grep -Eqx -e '[A-Za-z0-9-]{1,64}'; then
    log "NGINX_REAL_IP_HEADER is invalid; real client address is off"
    exit 0
fi

octet='(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9][0-9]|[0-9])'
conf=""
n=0
for ip in $(printf '%s' "$from" | tr ',' ' '); do
    n=$((n + 1))
    if [ "$n" -gt 4 ]; then
        log "NGINX_REAL_IP_FROM has more than 4 addresses; real client address is off"
        exit 0
    fi
    if printf '%s\n' "$ip" | grep -Eqx -e "$octet\\.$octet\\.$octet\\.$octet" && [ "$ip" != "0.0.0.0" ]; then
        :
    elif printf '%s\n' "$ip" | grep -Eqx -e '[0-9a-fA-F]{0,4}(:[0-9a-fA-F]{0,4}){2,7}' && \
         printf '%s\n' "$ip" | grep -Eq -e '[1-9a-fA-F]'; then
        :
    else
        log "NGINX_REAL_IP_FROM has an invalid address (one IP each, no CIDR); real client address is off"
        exit 0
    fi
    conf="${conf}set_real_ip_from $ip;$nl"
done
[ -z "$conf" ] && exit 0

printf '# 45-real-ip.sh が NGINX_REAL_IP_FROM・NGINX_REAL_IP_HEADER から作る（手で変えない）\n%sreal_ip_header %s;\nreal_ip_recursive off;\n' \
    "$conf" "$header" > "$out/real-ip.conf"
log "trusting $header from: $(printf '%s' "$from" | tr ',' ' ')"
exit 0
