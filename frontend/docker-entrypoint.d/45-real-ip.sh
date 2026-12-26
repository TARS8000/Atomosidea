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
# 作ったあとに nginx -t でその部分だけを確かめ、通らなければ（形の確かめをすり抜けた壊れた IPv6 など）消す（PR #58 見直し 2 のあとで 2）。
# ID 鯖の設定（WebSocket の道がある）で空のときは、取りこぼさないよう WARN を出す（同 5）。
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
if [ -z "$from" ]; then
    if grep -qs 'real-ip.d' /etc/nginx/nginx.conf && grep -qs '/aurora-link/v1/tunnel' /etc/nginx/nginx.conf; then
        log "WARN: NGINX_REAL_IP_FROM (ID_REAL_IP_FROM) is empty: behind an https entrance (Tailscale Funnel) every client shares the entrance address, so anyone can use up the per-address limits of login and the Aurora-Link tunnel. Do not expose this ID server like this (Docs/AuroraLoginIdServerDeploy.md 1.4)"
    fi
    exit 0
fi

nl='
'
case "$from$header" in
    *"$nl"*) log "value contains a newline; real client address is off"; exit 0 ;;
esac
if ! printf '%s\n' "$header" | grep -Eqx -e '[A-Za-z0-9-]{1,64}'; then
    log "NGINX_REAL_IP_HEADER is invalid; real client address is off"
    exit 0
fi

# valid_ipv6 は IPv6 のアドレス 1 つの形か（16 進 1〜4 桁の組を ":" でつなぐ。"::" は 1 回だけで、そのときは 7 組まで、
# 無ければ 8 組ちょうど。":::"・端の ":" 1 つ・すべて 0（::）は断る。1:::2 のような壊れた形で nginx が起動しなくならないように）
valid_ipv6() {
    v=$1
    printf '%s\n' "$v" | grep -Eqx -e '[0-9a-fA-F:]{2,39}' || return 1
    case "$v" in
        *:::*) return 1 ;;
        *::*::*) return 1 ;;
    esac
    printf '%s\n' "$v" | grep -Eq -e '^:[^:]|[^:]:$' && return 1
    printf '%s\n' "$v" | grep -Eq -e '[1-9a-fA-F]' || return 1
    groups=$(printf '%s\n' "$v" | tr ':' '\n' | grep -c -e '.')
    printf '%s\n' "$v" | tr ':' '\n' | grep -e '.' | grep -Eqvx -e '[0-9a-fA-F]{1,4}' && return 1
    case "$v" in
        *::*) [ "$groups" -le 7 ] ;;
        *) [ "$groups" -eq 8 ] ;;
    esac
}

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
    elif valid_ipv6 "$ip"; then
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
# 作ったものだけを nginx -t で確かめる（ほかの設定・upstream の名前に左右されないよう、小さな設定に読み込ませる）
tmp=$(mktemp -d 2>/dev/null) || tmp=""
if [ -n "$tmp" ] && command -v nginx >/dev/null 2>&1; then
    printf 'pid %s/nginx.pid;\nerror_log stderr;\nevents {}\nhttp {\n    access_log off;\n    include %s/real-ip.conf;\n}\n' "$tmp" "$out" > "$tmp/test.conf"
    if ! err=$(nginx -e stderr -t -q -c "$tmp/test.conf" 2>&1); then
        rm -f "$out/real-ip.conf" "$tmp/test.conf"
        rmdir "$tmp" 2>/dev/null
        log "nginx -t refused the generated settings (check NGINX_REAL_IP_FROM): $(printf '%s' "$err" | head -n 3 | tr '\n' ' ')"
        log "real client address is off"
        exit 0
    fi
    rm -f "$tmp/test.conf"
    rmdir "$tmp" 2>/dev/null
fi
log "trusting $header from: $(printf '%s' "$from" | tr ',' ' ')"
exit 0
