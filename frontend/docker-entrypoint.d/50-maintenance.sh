#!/bin/sh
# メンテナンス中の 503（Docs/AuroraLoginIdServer.md 4.3・11 章の 3-3。ID 鯖へまとめて移す日に使う）。
# nginx の公式イメージの入口が、40-aurora-apps-origin.sh のあとに毎回動かす。
#
# MAINTENANCE_MODE=true なら、画面・API（メインの server）を全部 503 にする。利用者のゲーム・静的サイトの配信（読み取りだけ）と、
# 中の口（:8081）はそのまま。
# オーナーだけは通す：MAINTENANCE_BYPASS_TOKEN（32 文字以上の英数字と - _）を入れておき、ブラウザで
# <APP_URL>/__maintenance/<合言葉> を 1 回開くと、合言葉のクッキー（HttpOnly・SameSite=Strict・1 日）が付いて通れる。
# 接続元の IP で見分けないのは、Tailscale のサイドカー・cloudflared の後ろでは利用者も同じ IP に見えるため（3-3）。
# 合言葉が無い・形が違うときは、だれも通さない（閉じる側）。どの場合も終了コード 0（nginx の起動を止めない）。

out=/etc/nginx/aurora.d
rm -f "$out/http-maintenance.conf" "$out/main-maintenance.conf" 2>/dev/null

log() {
    echo "maintenance: $*" >&2
}

[ "${MAINTENANCE_MODE:-false}" = true ] || exit 0
mkdir -p "$out" 2>/dev/null || { log "cannot create $out; maintenance mode is NOT on"; exit 0; }

token="${MAINTENANCE_BYPASS_TOKEN:-}"
# 改行を含め 1 文字でも外れたら断る（grep -x は 1 行でも合えば通るので、「正しい 32 文字＋改行＋何か」が設定に入り込んでいた）
valid=1
case $token in
    *[!A-Za-z0-9_-]*) valid=0 ;;
esac
[ "${#token}" -ge 32 ] && [ "${#token}" -le 128 ] || valid=0
if [ "$valid" != 1 ]; then
    log "MAINTENANCE_BYPASS_TOKEN is empty or invalid (32-128 of A-Z a-z 0-9 - _); nobody can pass"
    # 形の違う値（空でも）は、ありえない値に替える（設定に書くのはここで確かめた字だけ）
    token=""
fi
secure=""
case "${AURORA_MAIN_ORIGIN:-}" in
    https://*) secure="; Secure" ;;
esac

{
    printf '# 50-maintenance.sh が作ったもの（MAINTENANCE_MODE）。手で書き換えない\n'
    printf 'set $atm_maintenance_block 1;\n'
    if [ -n "$token" ]; then
        # 合言葉は map のキーにしない（map のハッシュの枠 map_hash_bucket_size を超えると、48 文字以上で nginx が起動しない）。
        # if の文字列の比較なら 32〜128 文字のどれでも起動する（frontend/test/nginx-maintenance-test.sh）
        printf 'if ($cookie_atm_maintenance = "%s") {\n    set $atm_maintenance_block 0;\n}\n' "$token"
        printf 'if ($uri = "/__maintenance/%s") {\n    set $atm_maintenance_block 0;\n}\n' "$token"
        printf 'location = /__maintenance/%s {\n' "$token"
        printf '    access_log off;\n'
        printf '    absolute_redirect off;\n'
        printf '    add_header Set-Cookie "atm_maintenance=%s; Path=/; Max-Age=86400; HttpOnly; SameSite=Strict%s" always;\n' "$token" "$secure"
        printf '    add_header Cache-Control "no-store" always;\n'
        printf '    return 302 /;\n'
        printf '}\n'
    fi
    printf 'if ($atm_maintenance_block) {\n    return 503;\n}\n'
    printf 'error_page 503 @atm_maintenance;\n'
    printf 'location @atm_maintenance {\n'
    printf '    default_type "text/html; charset=utf-8";\n'
    printf '    add_header Retry-After 1800 always;\n'
    printf '    add_header Cache-Control "no-store" always;\n'
    printf '    return 503 "<!doctype html><html lang=\\"ja\\"><meta charset=\\"utf-8\\"><meta name=\\"viewport\\" content=\\"width=device-width\\"><title>メンテナンス中</title><body style=\\"font-family:sans-serif;background:#f5f6f8;margin:0;padding:48px 16px;text-align:center;color:#333\\"><div style=\\"background:#fff;max-width:480px;margin:auto;padding:32px 24px;border-radius:8px\\"><h1 style=\\"font-size:22px\\">メンテナンス中です</h1><p>しばらくお待ちください。終わったらまた使えます。</p></div></body></html>\\n";\n'
    printf '}\n'
} >"$out/main-maintenance.conf" || {
    rm -f "$out/main-maintenance.conf"
    log "cannot write $out; maintenance mode is NOT on"
    exit 0
}

if [ -n "$token" ]; then
    log "maintenance mode is on (503); the owner passes with the bypass cookie"
else
    log "maintenance mode is on (503) for everyone"
fi
exit 0
