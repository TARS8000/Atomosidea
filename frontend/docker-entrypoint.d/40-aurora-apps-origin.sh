#!/bin/sh
# Aurora-Link：ほかの鯖のゲーム・静的サイト（アプリ）の配信先のドメインを nginx に教える（Docs/AuroraLink.md 4.13.9）。
# nginx の公式イメージの入口（/docker-entrypoint.sh）が、nginx を起動する前に毎回動かす。
#
# AURORA_APPS_ORIGIN（例 http://{label}.172-16-2-109.nip.io:3001）・AURORA_MAIN_ORIGIN（この鯖の画面。APP_URL）・
# AURORA_STATIC_SITE_DOMAIN（この鯖の利用者のゲーム・静的サイトのドメイン）を読み、/etc/nginx/aurora.d/ を作り直す：
#   main.conf  ほかの鯖のアプリのページ（/aurora/<ノード ID>/games/<ID> など）の CSP の frame-src を、そのアプリの
#              オリジン 1 つ（"<scheme>://<ラベル>.<suffix>[:port]"）にする（ワイルドカードは書かない）
#   http.conf  配信先のドメインの残り（アプリのラベルの形でない名前・ドメインそのもの）を 404 にする server
# 値が空・形が違う・ドメインが画面や利用者のゲームのドメインと同じかその上下・名前の中の IP を引く公開の DNS（nip.io・
# sslip.io など。AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS=true のときだけ許す）なら、何も作らない（機能は無い）。
# 確かめる決まりは aurora-core（internal/core/appsorigin.go）と同じ。nginx の設定に書くのは、ここで確かめた字だけ。
# どの場合も終了コード 0 で終わる（nginx の起動を止めない。アプリが無いだけで、サイトは今までどおり動く）。

out=/etc/nginx/aurora.d

log() {
    echo "aurora-apps: $*" >&2
}

off_invalid() {
    log "AURORA_APPS_ORIGIN is invalid; peer games/sites are off ($1)"
    exit 0
}

if ! mkdir -p "$out" 2>/dev/null; then
    log "cannot create $out; peer games/sites are off"
    exit 0
fi
rm -f "$out"/*.conf 2>/dev/null

origin="${AURORA_APPS_ORIGIN:-}"
main="${AURORA_MAIN_ORIGIN:-}"
static="${AURORA_STATIC_SITE_DOMAIN:-localhost}"
allow_public_dns="${AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS:-}"

if [ -z "$origin" ]; then
    log "AURORA_APPS_ORIGIN is empty; peer games/sites are off"
    exit 0
fi

# 改行を含む値は断る（grep は行ごとに調べるので、1 行だけ合う値を通さないように）
nl='
'
case "$origin$main$static" in
    *"$nl"*) off_invalid "a value contains a newline" ;;
esac

# 1 行の値が ERE の正規表現に丸ごと合うか
matches() {
    printf '%s\n' "$1" | grep -Eqx -e "$2"
}

# ポートが 1〜65535（先頭の 0 は不可）か
valid_port() {
    case "$1" in
        '' | 0* | *[!0-9]*) return 1 ;;
    esac
    [ "${#1}" -le 5 ] && [ "$1" -ge 1 ] && [ "$1" -le 65535 ]
}

# a と b が同じか、どちらかがもう一方の下（".<もう一方>" で終わる）か
dns_related() {
    case "$1" in
        "$2" | *".$2") return 0 ;;
    esac
    case "$2" in
        *".$1") return 0 ;;
    esac
    return 1
}

# --- AURORA_APPS_ORIGIN：<scheme>://{label}.<suffix>[:<port>] ---
[ "${#origin}" -le 300 ] || off_invalid "too long"
matches "$origin" '^https?://\{label\}\.([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(:[0-9]{1,5})?' ||
    off_invalid "must look like http(s)://{label}.<domain>[:port]"

scheme="${origin%%://*}"
hostport="${origin#*://\{label\}.}"
case "$hostport" in
    *:*)
        suffix="${hostport%:*}"
        port="${hostport##*:}"
        ;;
    *)
        suffix="$hostport"
        port=""
        ;;
esac
[ "${#suffix}" -le 200 ] || off_invalid "domain is longer than 200 characters"
case "${suffix##*.}" in
    *[a-z]*) ;;
    *) off_invalid "the last label of the domain must contain a letter" ;;
esac
if [ -n "$port" ]; then
    valid_port "$port" || off_invalid "bad port"
    # 既定のポートはブラウザーが Host に書かない
    if { [ "$scheme" = http ] && [ "$port" = 80 ]; } || { [ "$scheme" = https ] && [ "$port" = 443 ]; }; then
        port=""
    fi
fi

# --- 名前の中の IP を引く公開の DNS（だれでも好きな IP の名前を作れる）。core（appsorigin.go の publicWildcardDNS）と同じ決まり ---
# 配信先のドメインの下の名前（1-2-3-4.<suffix> など）が攻撃者の IP を指せるので、既定では使わない（Docs/AuroraLink.md 4.13.1・§5）
public_dns=no
for d in nip.io sslip.io xip.io traefik.me backname.io localtls.com 1u.ms rbndr.us; do
    case "$suffix" in
        "$d" | *".$d") public_dns=yes ;;
    esac
done
# どれかのラベルが 1-2-3-4 の形（ダッシュで書いた IPv4。ほかの同じ仕組みの DNS）
if printf '%s\n' "$suffix" | tr '.' '\n' | grep -Eqx -e '[0-9]{1,3}(-[0-9]{1,3}){3}'; then
    public_dns=yes
fi
if [ "$public_dns" = yes ]; then
    if [ "$allow_public_dns" = true ]; then
        log "WARNING: AURORA_APPS_ORIGIN uses a public wildcard-IP DNS name (AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS=true); see Docs/AuroraLink.md section 5"
    else
        off_invalid "the domain is a public wildcard-IP DNS name such as nip.io / sslip.io; use a domain you control (or set AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS=true)"
    fi
fi

# --- AURORA_MAIN_ORIGIN：http(s)://host[:port]（末尾の / は 1 つだけ許す。大文字は小文字にする） ---
[ "${#main}" -le 300 ] || off_invalid "AURORA_MAIN_ORIGIN is too long"
main_l=$(printf '%s' "$main" | tr 'A-Z' 'a-z')
matches "$main_l" '^(https?)://([a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?|\[[0-9a-f:.]{2,45}\])(:[0-9]{1,5})?/?' ||
    off_invalid "AURORA_MAIN_ORIGIN must look like http(s)://host[:port]"
main_hp="${main_l#*://}"
main_hp="${main_hp%/}"
case "$main_hp" in
    \[*)
        main_host="${main_hp%%]*}]"
        main_rest="${main_hp#"$main_host"}"
        ;;
    *)
        main_host="${main_hp%%:*}"
        main_rest="${main_hp#"$main_host"}"
        ;;
esac
if [ -n "$main_rest" ]; then
    valid_port "${main_rest#:}" || off_invalid "AURORA_MAIN_ORIGIN: bad port"
fi
main_host="${main_host#\[}"
main_host="${main_host%]}"

# --- AURORA_STATIC_SITE_DOMAIN：ホスト名（ポートなし） ---
static_l=$(printf '%s' "$static" | tr 'A-Z' 'a-z')
case "$static_l" in
    '' | .* | *. | *..* | *[!a-z0-9.-]*) off_invalid "AURORA_STATIC_SITE_DOMAIN must be a host name without a port" ;;
esac
[ "${#static_l}" -le 253 ] || off_invalid "AURORA_STATIC_SITE_DOMAIN is too long"

# --- ドメインの関係：画面・利用者のゲームのドメインと同じでも、その下でも上でもないこと ---
dns_related "$suffix" "$main_host" &&
    off_invalid "the domain must not be the same as AURORA_MAIN_ORIGIN's host or under / above it"
dns_related "$suffix" "$static_l" &&
    off_invalid "the domain must not be the same as AURORA_STATIC_SITE_DOMAIN or under / above it"

# --- 書き出す（ここまでで、suffix は [a-z0-9.-]、port は数字、scheme は http か https だけ） ---
port_part=""
[ -n "$port" ] && port_part=":$port"
suffix_re=$(printf '%s' "$suffix" | sed 's/\./\\./g')

if ! {
    printf '# 40-aurora-apps-origin.sh が作ったもの（AURORA_APPS_ORIGIN）。手で書き換えない\n'
    printf '# ほかの鯖のアプリのページの frame-src は、そのアプリのオリジン 1 つだけ（ラベルは nginx/aurora-apps.conf の map が URI から作る）\n'
    printf 'if ($aurora_app_page_label) {\n'
    printf '    set $aurora_frame_src "%s://${aurora_app_page_label}.%s%s";\n' "$scheme" "$suffix" "$port_part"
    printf '}\n'
} >"$out/main.conf" || ! {
    printf '# 40-aurora-apps-origin.sh が作ったもの（AURORA_APPS_ORIGIN）。手で書き換えない\n'
    printf '# 配信先のドメインの残り（アプリのラベルの形でない名前・ドメインそのもの・<10 文字>.<ドメイン>）は 404\n'
    printf 'server {\n'
    printf '    listen 80;\n'
    printf '    server_name "~^(?:.+\\.)?%s$";\n' "$suffix_re"
    printf '    return 404;\n'
    printf '}\n'
} >"$out/http.conf"; then
    rm -f "$out"/*.conf 2>/dev/null
    log "cannot write $out; peer games/sites are off"
    exit 0
fi

log "peer games/sites are served on $scheme://{label}.$suffix$port_part"
exit 0
