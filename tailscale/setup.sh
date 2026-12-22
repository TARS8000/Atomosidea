#!/usr/bin/env bash
# Atomosidea を Tailscale で外へ出す準備（Mac / Linux）。詳しくは Docs/Tailscale.md。
#
#   tailscale/setup.sh [apply] [オプション]   tailnet を整え、サイドカーを tailnet に入れ、APP_URL を https の名前にする
#   tailscale/setup.sh status                 今の状態（KEY=VALUE か --json）
#   tailscale/setup.sh unexpose [--down]      公開をやめる（--down ならサイドカーも止める）
#   tailscale/setup.sh cleanup --yes          サイドカー・ノードの鍵・この仕組みの状態を消し、APP_URL を戻す
#
# apply のオプション：
#   --mode funnel|serve        funnel＝インターネットに公開（既定）、serve＝tailnet の中だけ
#   --hostname NAME            tailnet でのこの鯖の名前（既定 atomosidea-web → https://atomosidea-web.<tailnet>.ts.net）
#   --tag tag:NAME             サイドカーに付けるタグ（既定 tag:atomosidea。--authkey-file・--interactive では既定なし）
#   --api-token-file PATH      Tailscale の API アクセストークン（tskey-api-…）。環境変数 TS_API_TOKEN でもよい
#   --oauth-client-id ID       OAuth クライアントの ID（環境変数 TS_OAUTH_CLIENT_ID でもよい）
#   --oauth-secret-file PATH   OAuth クライアントのシークレット（tskey-client-…）。環境変数 TS_OAUTH_CLIENT_SECRET でもよい
#   --authkey-file PATH        自分で作った auth key（tskey-auth-…）で参加する（tailnet の設定は変えない）。環境変数 TS_AUTHKEY でもよい
#   --interactive              秘密値なしで、ログインの URL を出す（AUTH_URL。開いてログインしたら、もう一度 apply）
#   --no-policy-edit           tailnet のポリシーを書き換えない（足りなければ足すものを出して止まる）
#   --no-env                   .env の APP_URL を書き換えない
#   --aurora-tcp               Aurora-Link の TCP 7443 を tailnet の中の相手に出す（Funnel には出ない）
#   --rejoin                   参加し直す（ノードの鍵を作り直す。名前が変わることがある）
# 共通：--json（結果を JSON で）、--dry-run（何も変えずに、することを出す）、--timeout 秒、-q、
#       --compose-file PATH（docker-compose.yml にさらに重ねる。試しの環境でネットワーク名を変えるときなど）
# PATH に - を書くと標準入力から読む。秘密値のファイルは権限 600（か 400）にしておく。
#
# 終了コード：0 成功、2 引数、3 前提が足りない、4 秘密値・権限、5 人の操作が 1 回要る（NEXT_ACTION）、6 時間切れ、1 そのほか
set -euo pipefail
PROG="tailscale/setup"
# shellcheck source=tailscale/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

usage() { sed -n '2,29p' "$0" | sed 's/^# \{0,1\}//'; }

# ---------------------------------------------------------------------------
# Tailscale API（秘密値は curl の設定として標準入力で渡す。引数・ログには出さない）
# ---------------------------------------------------------------------------
API_TOKEN=""
API_STATUS=""
API_BODY=""
API_ETAG=""
API_TMP=""

api_tmp() {
  if [ -z "$API_TMP" ]; then
    API_TMP=$(mktemp -d)
    trap 'rm -rf "$API_TMP"' EXIT
  fi
}

# api METHOD PATH [BODY_FILE] [HEADER...]：API_STATUS・API_BODY（応答の本文）・API_ETAG を埋める
api() {
  local method=$1 path=$2 body=${3:-} hdrs=() h
  shift 2
  [ $# -gt 0 ] && shift
  for h in "$@"; do hdrs+=(-H "$h"); done
  api_tmp
  local args=(-sS -X "$method" -K - -o "$API_TMP/body" -D "$API_TMP/headers" -w '%{http_code}' "${hdrs[@]+"${hdrs[@]}"}")
  if [ -n "$body" ]; then
    args+=(-H 'Content-Type: application/json' --data-binary "@$body")
  fi
  API_STATUS=$(printf 'header = "Authorization: Bearer %s"\n' "$API_TOKEN" |
    curl "${args[@]}" "$TS_API$path" 2>"$API_TMP/err") || API_STATUS=000
  API_BODY=$(cat "$API_TMP/body" 2>/dev/null || true)
  API_ETAG=$(sed -n 's/^[Ee][Tt][Aa][Gg]: *//p' "$API_TMP/headers" 2>/dev/null | tr -d '\r' | tail -n 1)
}

api_message() {
  printf '%s' "$API_BODY" | jq -r '.message // empty' 2>/dev/null | head -c 300
}

# api_fail WHAT：失敗を種類で分けて終わる
api_fail() {
  local msg
  msg=$(api_message)
  case "$API_STATUS" in
    401 | 403) finish "$EXIT_CREDENTIAL" "$1：Tailscale に断られました（HTTP $API_STATUS。トークンの期限・スコープを確かめてください）${msg:+: $msg}" ;;
    000) finish "$EXIT_ERROR" "$1：api.tailscale.com につながりません" ;;
    *) finish "$EXIT_ERROR" "$1：HTTP $API_STATUS${msg:+: $msg}" ;;
  esac
}

# OAuth クライアントからアクセストークン（1 時間）をもらう
oauth_token() {
  local id=$1 secret=$2
  api_tmp
  local code
  code=$(printf 'data-urlencode = "client_id=%s"\ndata-urlencode = "client_secret=%s"\n' "$id" "$secret" |
    curl -sS -X POST -K - -o "$API_TMP/token" -w '%{http_code}' "$TS_API/oauth/token" 2>/dev/null) || code=000
  case "$code" in
    200) ;;
    000) finish "$EXIT_ERROR" "OAuth：api.tailscale.com につながりません" ;;
    *) finish "$EXIT_CREDENTIAL" "OAuth：アクセストークンをもらえませんでした（HTTP $code。ID・シークレットを確かめてください）" ;;
  esac
  API_TOKEN=$(jq -r '.access_token // empty' "$API_TMP/token")
  rm -f "$API_TMP/token"
  [ -n "$API_TOKEN" ] || finish "$EXIT_CREDENTIAL" "OAuth：応答にアクセストークンがありません"
}

# ---------------------------------------------------------------------------
# tailnet の準備（どれも、確かめて足りないときだけ書く＝何度流してもよい）
# ---------------------------------------------------------------------------

# ポリシー：タグの持ち主（tagOwners）と、Funnel の nodeAttr（funnel モードのとき）
ensure_policy() {
  local tag=$1 need_funnel=$2 edit=$3
  if [ -z "$tag" ]; then
    out POLICY "skipped_no_tag"
    return 0
  fi
  api GET /tailnet/-/acl "" "Accept: application/json"
  [ "$API_STATUS" = 200 ] || api_fail "ポリシーを読む"
  local etag=$API_ETAG current=$API_BODY
  local check
  check=$(printf '%s' "$current" | jq -r --arg tag "$tag" '
    ((.tagOwners // {}) | has($tag)) as $t
    | ([.nodeAttrs[]? | select((.attr // []) | index("funnel")) | (.target // [])[]] | any(. == $tag or . == "*")) as $f
    | "\($t) \($f)"')
  local has_tag=${check% *} has_funnel=${check#* }
  if [ "$has_tag" = true ] && { [ "$need_funnel" = 0 ] || [ "$has_funnel" = true ]; }; then
    out POLICY "ok"
    return 0
  fi
  local snippet
  snippet=$(jq -cn --arg tag "$tag" --argjson f "$need_funnel" \
    '{tagOwners: {($tag): ["autogroup:admin"]}} + (if $f == 1 then {nodeAttrs: [{target: [$tag], attr: ["funnel"]}]} else {} end)')
  if [ "$edit" = 0 ]; then
    out POLICY "missing"
    out POLICY_SNIPPET "$snippet"
    out NEXT_ACTION "add_policy_snippet"
    finish "$EXIT_NEEDS_HUMAN" "tailnet のポリシーに足りないものがあります（POLICY_SNIPPET を足すか、--no-policy-edit を外す）"
  fi
  if [ "$DRY_RUN" -eq 1 ]; then
    log "(dry-run) ポリシーに足す: $snippet"
    out POLICY "would_update"
    return 0
  fi
  # 書き換える前に、今のもの（コメントつきの HuJSON）を控える。API に JSON で書き戻すとコメントは消える
  api GET /tailnet/-/acl "" "Accept: application/hujson"
  if [ "$API_STATUS" = 200 ]; then
    ensure_state_dir
    (umask 077 && mkdir -p "$STATE_DIR/backups")
    local backup
    backup="$STATE_DIR/backups/policy-$(date +%Y%m%dT%H%M%S).hujson"
    (umask 077 && printf '%s\n' "$API_BODY" >"$backup")
    out POLICY_BACKUP "$backup"
    log "今のポリシーを控えました: $backup（コメントは書き戻しで消えます。要るならこれから戻す）"
  fi
  local newfile="$API_TMP/policy.json"
  printf '%s' "$current" | jq --arg tag "$tag" --argjson f "$need_funnel" '
    .tagOwners = ((.tagOwners // {}) | if has($tag) then . else . + {($tag): ["autogroup:admin"]} end)
    | if $f == 1 and ([.nodeAttrs[]? | select((.attr // []) | index("funnel")) | (.target // [])[]] | any(. == $tag or . == "*") | not)
      then .nodeAttrs = ((.nodeAttrs // []) + [{target: [$tag], attr: ["funnel"]}])
      else . end' >"$newfile"
  local hdr=()
  [ -n "$etag" ] && hdr=("If-Match: $etag")
  api POST /tailnet/-/acl "$newfile" "${hdr[@]+"${hdr[@]}"}"
  case "$API_STATUS" in
    200) out POLICY "updated"; log "ポリシーに $tag の持ち主（funnel モードなら Funnel の nodeAttr も）を足しました" ;;
    412) finish "$EXIT_ERROR" "ポリシーを書く：その間にほかで書き換えられました（もう一度流してください）" ;;
    *) api_fail "ポリシーを書く（GitOps で管理しているなら、POLICY_SNIPPET をそちらに足す）" ;;
  esac
}

ensure_magicdns() {
  api GET /tailnet/-/dns/preferences
  [ "$API_STATUS" = 200 ] || api_fail "MagicDNS の設定を読む"
  if [ "$(printf '%s' "$API_BODY" | jq -r '.magicDNS')" = true ]; then
    out MAGICDNS "ok"
    return 0
  fi
  if [ "$DRY_RUN" -eq 1 ]; then out MAGICDNS "would_enable"; return 0; fi
  api_tmp
  printf '{"magicDNS":true}' >"$API_TMP/dns.json"
  api POST /tailnet/-/dns/preferences "$API_TMP/dns.json"
  [ "$API_STATUS" = 200 ] || api_fail "MagicDNS を有効にする"
  out MAGICDNS "enabled"
}

# HTTPS 証明書。PATCH /settings の httpsEnabled（スコープ networking_settings）。
# tailnet で初めて有効にするときは、証明書の公開台帳（CT ログ）に名前が載ることへの同意が要り、API では断られることがある。
# そのときは参加のあとの確かめ（CertDomains）で分かるので、ここでは止めない
ensure_https_setting() {
  # もう参加していて証明書の名前があれば、有効になっている（GET /settings は httpsEnabled を返さないことがある）
  if sidecar_running; then
    TS_STATE_JSON=$(ts_status_json)
    if ts_https_ok; then
      out HTTPS_SETTING "ok"
      return 0
    fi
  fi
  api GET /tailnet/-/settings
  if [ "$API_STATUS" = 200 ] && [ "$(printf '%s' "$API_BODY" | jq -r '.httpsEnabled // empty')" = true ]; then
    out HTTPS_SETTING "ok"
    return 0
  fi
  if [ "$DRY_RUN" -eq 1 ]; then out HTTPS_SETTING "would_enable"; return 0; fi
  api_tmp
  printf '{"httpsEnabled":true}' >"$API_TMP/settings.json"
  api PATCH /tailnet/-/settings "$API_TMP/settings.json"
  if [ "$API_STATUS" = 200 ]; then
    out HTTPS_SETTING "enabled"
  else
    out HTTPS_SETTING "api_refused"
    warn "API で HTTPS 証明書を有効にできませんでした（HTTP $API_STATUS）。参加のあとに確かめます"
  fi
}

# 参加の 1 回だけ使う auth key（使い捨て・承認済み・タグつき・1 時間で失効）を作り、state/authkey に書く
mint_authkey() {
  local tag=$1
  if [ "$DRY_RUN" -eq 1 ]; then log "(dry-run) $tag の使い捨ての auth key を作る"; return 0; fi
  api_tmp
  jq -cn --arg tag "$tag" '{
    capabilities: {devices: {create: {reusable: false, ephemeral: false, preauthorized: true, tags: [$tag]}}},
    expirySeconds: 3600,
    description: "atomosidea-tailscale-setup"}' >"$API_TMP/key.json"
  api POST /tailnet/-/keys "$API_TMP/key.json"
  [ "$API_STATUS" = 200 ] || api_fail "auth key を作る"
  ensure_state_dir
  printf '%s' "$API_BODY" | jq -r '.key // empty' >"$AUTHKEY_FILE"
  API_BODY=""
  [ -s "$AUTHKEY_FILE" ] || finish "$EXIT_ERROR" "auth key を作る：応答に鍵がありません"
}

# ---------------------------------------------------------------------------
# サイドカー
# ---------------------------------------------------------------------------
start_sidecar() {
  # 参加のときだけ鍵のファイルを渡す（中身が空なら渡さない＝ログインの URL を出して待つ）
  if [ "$DRY_RUN" -eq 0 ] && [ -s "$AUTHKEY_FILE" ]; then
    export ATOMOSIDEA_TS_AUTHKEY_REF=file:/run/secrets/ts_authkey
  else
    export ATOMOSIDEA_TS_AUTHKEY_REF=""
  fi
  compose up -d --no-deps tailscale >&2 || die "サイドカーを起動できませんでした"
}

forget_authkey() {
  [ "$DRY_RUN" -eq 1 ] && return 0
  : >"$AUTHKEY_FILE"
  if [ -n "${ATOMOSIDEA_TS_AUTHKEY_REF:-}" ]; then
    # 鍵のファイルを指さない設定で作り直す（ノードの鍵はボリュームにあるので、tailnet ではそのまま）
    export ATOMOSIDEA_TS_AUTHKEY_REF=""
    compose up -d --no-deps tailscale >&2 || warn "サイドカーを作り直せませんでした（次の run.sh で直ります）"
  fi
}

# 状態を out に足す（apply・status 共通）。TS_STATE_JSON を使う
report_node() {
  local dns ip
  dns=$(ts_dns_name)
  ip=$(ts_ipv4)
  out DNS_NAME "$dns"
  out TAILSCALE_IP "$ip"
  [ -n "$dns" ] && out URL "https://$dns/"
  if ts_https_ok; then out HTTPS "ok"; else out HTTPS "missing"; fi
  out FUNNEL_ATTR "$(ts_funnel_attr)"
  if [ "$(config_get AURORA_TCP)" = 1 ] && [ -n "$ip" ]; then
    out AURORA_PUBLIC_ENDPOINT_SUGGESTION "tcp://$ip:7443"
  fi
}

# ---------------------------------------------------------------------------
# apply
# ---------------------------------------------------------------------------
cmd_apply() {
  local mode="" hostname="" tag="" tag_set=0 token_file="" oauth_id="${TS_OAUTH_CLIENT_ID:-}" oauth_file=""
  local authkey_file="" interactive=0 policy_edit=1 write_env=1 aurora="" rejoin=0
  while [ $# -gt 0 ]; do
    if parse_common_arg "$@"; then shift "$SHIFT_N"; continue; fi
    case "$1" in
      --mode) mode=${2:-}; shift 2 || finish "$EXIT_USAGE" "--mode には funnel か serve" ;;
      --hostname) hostname=${2:-}; shift 2 || finish "$EXIT_USAGE" "--hostname には名前" ;;
      --tag) tag=${2:-}; tag_set=1; shift 2 || finish "$EXIT_USAGE" "--tag には tag:名前" ;;
      --no-tag) tag=""; tag_set=1; shift ;;
      --api-token-file) token_file=${2:-}; shift 2 || finish "$EXIT_USAGE" "--api-token-file にはファイル" ;;
      --oauth-client-id) oauth_id=${2:-}; shift 2 || finish "$EXIT_USAGE" "--oauth-client-id には ID" ;;
      --oauth-secret-file) oauth_file=${2:-}; shift 2 || finish "$EXIT_USAGE" "--oauth-secret-file にはファイル" ;;
      --authkey-file) authkey_file=${2:-}; shift 2 || finish "$EXIT_USAGE" "--authkey-file にはファイル" ;;
      --interactive) interactive=1; shift ;;
      --no-policy-edit) policy_edit=0; shift ;;
      --no-env) write_env=0; shift ;;
      --aurora-tcp) aurora=1; shift ;;
      --no-aurora-tcp) aurora=0; shift ;;
      --rejoin) rejoin=1; shift ;;
      -h | --help) usage; exit 0 ;;
      *) finish "$EXIT_USAGE" "知らない引数です: $1" ;;
    esac
  done

  # 前回の選択を引き継ぐ（何度流しても同じになるように）
  mode=${mode:-$(config_get MODE)}
  mode=${mode:-$DEFAULT_MODE}
  case "$mode" in funnel | serve) ;; *) finish "$EXIT_USAGE" "--mode は funnel か serve です" ;; esac
  hostname=${hostname:-$(config_get HOSTNAME)}
  hostname=${hostname:-$DEFAULT_HOSTNAME}
  validate_hostname "$hostname" ||
    finish "$EXIT_USAGE" "--hostname が使えません: $hostname（英小文字・数字・-、ちょうど 10 文字の英数字だけの名前と g- / s- で始まる名前は nginx の振り分けとぶつかるので不可）"
  if [ -z "$aurora" ]; then aurora=$(config_get AURORA_TCP); fi
  aurora=${aurora:-0}

  # 秘密値（どれか 1 つ）
  local api_secret="" oauth_secret="" have_api=0 have_authkey=0
  if [ -n "$token_file" ]; then
    api_secret=$(read_secret_file "$token_file")
  elif [ -n "${TS_API_TOKEN:-}" ]; then
    api_secret=$TS_API_TOKEN
  fi
  if [ -n "$oauth_file" ]; then
    oauth_secret=$(read_secret_file "$oauth_file")
  elif [ -n "${TS_OAUTH_CLIENT_SECRET:-}" ]; then
    oauth_secret=$TS_OAUTH_CLIENT_SECRET
  fi
  [ -n "$api_secret" ] && have_api=1
  if [ -n "$oauth_secret" ]; then
    [ -n "$oauth_id" ] || finish "$EXIT_USAGE" "OAuth のシークレットには --oauth-client-id（か TS_OAUTH_CLIENT_ID）も要ります"
    have_api=1
  fi
  local authkey=""
  if [ -n "$authkey_file" ]; then
    authkey=$(read_secret_file "$authkey_file")
  elif [ -n "${TS_AUTHKEY:-}" ]; then
    authkey=$TS_AUTHKEY
  fi
  [ -n "$authkey" ] && have_authkey=1

  # タグ：API で準備するときは既定 tag:atomosidea。自分の auth key・対話のログインでは既定なし（鍵・人に任せる）
  if [ "$tag_set" -eq 0 ]; then
    tag=$(config_get TAGS)
    if [ -z "$tag" ] && [ "$have_api" -eq 1 ]; then tag=$DEFAULT_TAG; fi
  fi
  if [ -n "$tag" ]; then
    validate_tag "$tag" || finish "$EXIT_USAGE" "--tag の形が違います: $tag（例 tag:atomosidea）"
  fi

  need_cmd jq "JSON を読むのに使います（例 sudo apt install jq）"
  [ "$have_api" -eq 1 ] && need_cmd curl "Tailscale API を呼ぶのに使います"
  check_docker
  check_env_file
  validate_proxy_target || finish "$EXIT_USAGE" "ATOMOSIDEA_TS_PROXY_TARGET の形が違います（http://host:port）"

  out MODE "$mode"
  out HOSTNAME "$hostname"
  out TAGS "$tag"
  out AURORA_TCP "$aurora"

  config_set MODE "$mode"
  config_set HOSTNAME "$hostname"
  config_set TAGS "$tag"
  config_set AURORA_TCP "$aurora"
  ensure_state_dir

  if [ "$aurora" = 1 ] && ! grep -q aurora <<<"$(env_get COMPOSE_PROFILES)"; then
    warn "--aurora-tcp ですが、.env の COMPOSE_PROFILES に aurora がありません（aurora-edge が動いていなければ 7443 は届きません）"
  fi

  # 1) tailnet の準備（API の秘密値があるときだけ）
  if [ "$have_api" -eq 1 ]; then
    if [ "$DRY_RUN" -eq 1 ]; then
      log "(dry-run) API で：ポリシー（$tag の持ち主、mode=$mode）、MagicDNS、HTTPS 証明書を確かめ、足りなければ書く"
    else
      api_tmp
      if [ -n "$api_secret" ]; then API_TOKEN=$api_secret; else oauth_token "$oauth_id" "$oauth_secret"; fi
      api_secret=""
      oauth_secret=""
      local need_funnel=0
      [ "$mode" = funnel ] && need_funnel=1
      ensure_policy "$tag" "$need_funnel" "$policy_edit"
      ensure_magicdns
      ensure_https_setting
    fi
  else
    out POLICY "not_checked"
    out MAGICDNS "not_checked"
    out HTTPS_SETTING "not_checked"
  fi

  # 2) 公開のしかたを書き、サイドカーを起動する
  write_serve_config "$mode" "$aurora"
  if [ "$rejoin" -eq 1 ] && [ "$DRY_RUN" -eq 0 ] && sidecar_running; then
    log "参加し直します（ノードからログアウト）"
    ts_cli logout >&2 || true
  fi
  start_sidecar
  if [ "$DRY_RUN" -eq 1 ]; then
    log "(dry-run) 参加を待ち、DNS 名から APP_URL=https://$hostname.<tailnet>.ts.net を .env に書く"
    out RESULT "dry_run"
    finish "$EXIT_OK"
  fi

  # 3) 参加（済んでいればしない）
  local rc=0
  wait_running || rc=$?
  if [ "$rc" -ne 0 ]; then
    # まだ参加していない：鍵を用意して作り直す
    if [ "$have_authkey" -eq 1 ]; then
      (umask 077 && printf '%s' "$authkey" >"$AUTHKEY_FILE")
      authkey=""
    elif [ "$have_api" -eq 1 ] && [ -n "$tag" ]; then
      mint_authkey "$tag"
    elif [ "$have_api" -eq 1 ]; then
      finish "$EXIT_USAGE" "API で参加するにはタグが要ります（--tag tag:atomosidea）"
    fi
    if [ -s "$AUTHKEY_FILE" ]; then
      log "auth key で tailnet に参加します"
      start_sidecar
      rc=0
      wait_running || rc=$?
      forget_authkey
    fi
    if [ "$rc" -eq 10 ]; then
      out AUTH_URL "$TS_AUTH_URL"
      out NEXT_ACTION "open_auth_url_then_rerun_setup"
      if [ "$interactive" -eq 1 ] || [ "$have_api" -eq 0 ]; then
        finish "$EXIT_NEEDS_HUMAN" "ログインが要ります。AUTH_URL を開いてログインし、もう一度 tailscale/setup.sh を流してください"
      fi
      finish "$EXIT_CREDENTIAL" "auth key で参加できませんでした（鍵の期限・タグの持ち主を確かめてください）"
    elif [ "$rc" -ne 0 ]; then
      finish "$EXIT_TIMEOUT" "サイドカーが tailnet に入りませんでした（docker logs atmosidea-tailscale を見てください。コンテナから外へ出られないホスト（Docker の iptables を切っている等）なら Docs/Tailscale.md「コンテナから外へ出られないホスト」）"
    fi
  fi
  config_set JOINED 1
  report_node

  # 4) 人の操作が要るものが残っていないか
  if ! ts_https_ok; then
    out NEXT_ACTION "enable_https_in_admin_console"
    out NEXT_ACTION_URL "$TS_ADMIN_DNS_URL"
    finish "$EXIT_NEEDS_HUMAN" "この tailnet では HTTPS 証明書が無効です。NEXT_ACTION_URL の「HTTPS Certificates → Enable HTTPS」を一度だけ押し、もう一度流してください（API で有効にできない tailnet があります）"
  fi
  if [ "$mode" = funnel ] && [ "$(ts_funnel_attr)" = no ]; then
    out NEXT_ACTION "add_funnel_node_attr"
    finish "$EXIT_NEEDS_HUMAN" "このノードに Funnel の nodeAttr がありません（API の秘密値を渡して流し直すか、ポリシーに {\"target\":[\"$tag\"],\"attr\":[\"funnel\"]} を足す）"
  fi

  # 5) APP_URL を https の名前にする（Cookie の Secure・CORS・Google のコールバック・共通ログインの home_url の元）
  local dns app_url prev
  dns=$(ts_dns_name)
  app_url="https://$dns"
  prev=$(env_get APP_URL)
  out APP_URL "$app_url"
  if [ "$write_env" -eq 1 ]; then
    if [ "$prev" != "$app_url" ]; then
      [ -n "$(config_get PREV_APP_URL)" ] || config_set PREV_APP_URL "${prev:-http://localhost:3001}"
      env_set APP_URL "$app_url"
      out ENV_UPDATED "APP_URL"
      log ".env の APP_URL を $app_url にしました（前の値は tailscale/state/config.env の PREV_APP_URL）"
    else
      out ENV_UPDATED ""
    fi
  else
    out ENV_UPDATED ""
    [ "$prev" = "$app_url" ] || warn ".env の APP_URL（$prev）が公開の名前と違います。ログイン・Cookie が動かないことがあります"
  fi
  config_set EXPOSED 1
  out NEXT_ACTION "run"
  out RESULT "ok"
  log "準備ができました。起動と公開は tailscale/run.sh"
  finish "$EXIT_OK"
}

# ---------------------------------------------------------------------------
# status
# ---------------------------------------------------------------------------
cmd_status() {
  while [ $# -gt 0 ]; do
    if parse_common_arg "$@"; then shift "$SHIFT_N"; continue; fi
    case "$1" in
      -h | --help) usage; exit 0 ;;
      *) finish "$EXIT_USAGE" "知らない引数です: $1" ;;
    esac
  done
  need_cmd jq "JSON を読むのに使います"
  check_docker
  out MODE "$(config_get MODE)"
  out HOSTNAME "$(config_get HOSTNAME)"
  out TAGS "$(config_get TAGS)"
  out AURORA_TCP "$(config_get AURORA_TCP)"
  out JOINED "$(config_get JOINED)"
  out EXPOSED "$(config_get EXPOSED)"
  out APP_URL "$(env_get APP_URL)"
  if ! sidecar_running; then
    out SIDECAR "stopped"
    finish "$EXIT_OK"
  fi
  out SIDECAR "running"
  TS_STATE_JSON=$(ts_status_json)
  out BACKEND_STATE "$(printf '%s' "$TS_STATE_JSON" | jq -r '.BackendState // empty')"
  report_node
  local dns
  dns=$(ts_dns_name)
  if [ -n "$dns" ] && [ "$(env_get APP_URL)" = "https://$dns" ]; then out APP_URL_MATCH "yes"; else out APP_URL_MATCH "no"; fi
  # serve.json が今どうなっているか（AllowFunnel）
  local serve
  serve=$(ts_cli serve status --json 2>/dev/null || true)
  if printf '%s' "$serve" | jq -e '(.AllowFunnel // {}) | to_entries | any(.value == true)' >/dev/null 2>&1; then
    out PUBLIC "funnel"
  elif printf '%s' "$serve" | jq -e '(.Web // {}) | length > 0' >/dev/null 2>&1; then
    out PUBLIC "tailnet"
  else
    out PUBLIC "off"
  fi
  if compose exec -T tailscale wget -q -O /dev/null -T 5 "$PROXY_TARGET/" >/dev/null 2>&1; then
    out FRONTEND_REACHABLE "yes"
  else
    out FRONTEND_REACHABLE "no"
  fi
  finish "$EXIT_OK"
}

# ---------------------------------------------------------------------------
# unexpose：公開をやめる（ノードは tailnet に残る。もう一度 run.sh で戻る）
# ---------------------------------------------------------------------------
cmd_unexpose() {
  local down=0
  while [ $# -gt 0 ]; do
    if parse_common_arg "$@"; then shift "$SHIFT_N"; continue; fi
    case "$1" in
      --down) down=1; shift ;;
      -h | --help) usage; exit 0 ;;
      *) finish "$EXIT_USAGE" "知らない引数です: $1" ;;
    esac
  done
  check_docker
  # 中身を空にすると、サイドカーがすぐ読み直して 443 を閉じる
  write_serve_config off 0
  config_set EXPOSED 0
  if [ "$down" -eq 1 ]; then
    compose stop tailscale >&2 || die "サイドカーを止められませんでした"
    out SIDECAR "stopped"
  fi
  out PUBLIC "off"
  out RESULT "ok"
  log "公開をやめました（Atomosidea 本体は動いたまま。戻すときは tailscale/run.sh）"
  finish "$EXIT_OK"
}

# ---------------------------------------------------------------------------
# cleanup：この仕組みで作ったものを消す（tailnet のポリシーに足したタグ・nodeAttr は残す）
# ---------------------------------------------------------------------------
cmd_cleanup() {
  local yes=0 keep_env=0 delete_device=0 token_file="" oauth_id="${TS_OAUTH_CLIENT_ID:-}" oauth_file=""
  while [ $# -gt 0 ]; do
    if parse_common_arg "$@"; then shift "$SHIFT_N"; continue; fi
    case "$1" in
      --yes | -y) yes=1; shift ;;
      --keep-env) keep_env=1; shift ;;
      --delete-device) delete_device=1; shift ;;
      --api-token-file) token_file=${2:-}; shift 2 || finish "$EXIT_USAGE" "--api-token-file にはファイル" ;;
      --oauth-client-id) oauth_id=${2:-}; shift 2 || finish "$EXIT_USAGE" "--oauth-client-id には ID" ;;
      --oauth-secret-file) oauth_file=${2:-}; shift 2 || finish "$EXIT_USAGE" "--oauth-secret-file にはファイル" ;;
      -h | --help) usage; exit 0 ;;
      *) finish "$EXIT_USAGE" "知らない引数です: $1" ;;
    esac
  done
  [ "$yes" -eq 1 ] || [ "$DRY_RUN" -eq 1 ] ||
    finish "$EXIT_USAGE" "cleanup はサイドカーとノードの鍵を消します。よければ --yes を付けてください（--dry-run で中身を見られます）"
  need_cmd jq "JSON を読むのに使います"
  check_docker

  # tailnet からこのノードを消す（API の秘密値があれば API で、無ければログアウトだけ）
  local node_id=""
  if sidecar_running; then
    TS_STATE_JSON=$(ts_status_json)
    node_id=$(printf '%s' "$TS_STATE_JSON" | jq -r '.Self.ID // empty')
    # API で消すならログアウトは要らない（タグつきのノードはログアウトに失敗することがある：実機で
    # "register request ... context canceled"）。API で消さないときだけログアウトする
    if [ "$delete_device" -eq 1 ]; then
      :
    elif [ "$DRY_RUN" -eq 1 ]; then
      log "(dry-run) ノードからログアウトする"
    else
      ts_cli logout >&2 2>/dev/null ||
        warn "ログアウトできませんでした（タグつきのノードでは起こる。tailnet から外すには --delete-device と API の秘密値）"
    fi
  fi
  if [ "$delete_device" -eq 1 ]; then
    local secret=""
    if [ -n "$token_file" ]; then secret=$(read_secret_file "$token_file"); else secret=${TS_API_TOKEN:-}; fi
    local osecret=""
    if [ -n "$oauth_file" ]; then osecret=$(read_secret_file "$oauth_file"); else osecret=${TS_OAUTH_CLIENT_SECRET:-}; fi
    if [ -z "$node_id" ]; then
      warn "ノードの ID が分かりません（サイドカーが動いていない）。tailnet の機器は残ります"
    elif [ "$DRY_RUN" -eq 1 ]; then
      log "(dry-run) API で機器 $node_id を消す"
    elif [ -n "$secret" ] || { [ -n "$osecret" ] && [ -n "$oauth_id" ]; }; then
      need_cmd curl "Tailscale API を呼ぶのに使います"
      api_tmp
      if [ -n "$secret" ]; then API_TOKEN=$secret; else oauth_token "$oauth_id" "$osecret"; fi
      api DELETE "/device/$node_id"
      case "$API_STATUS" in
        200 | 404) out DEVICE_DELETED "$node_id" ;;
        *) api_fail "機器を消す" ;;
      esac
    else
      finish "$EXIT_CREDENTIAL" "--delete-device には API の秘密値（--api-token-file など）が要ります"
    fi
  fi

  # サイドカーとノードの鍵（ボリューム）
  compose rm -sf tailscale >&2 || warn "サイドカーを消せませんでした"
  local project=""
  if [ "$DRY_RUN" -eq 0 ]; then
    project=$(compose config --format json 2>/dev/null | jq -r '.name // empty' || true)
  fi
  if [ -n "$project" ]; then
    # shellcheck disable=SC2086
    $DOCKER volume rm "${project}_tailscale_state" >/dev/null 2>&1 && out VOLUME_REMOVED "${project}_tailscale_state"
    # frontend がまだつながっていれば消えない（次に docker compose up したあと、もう一度 cleanup すれば消える）
    # shellcheck disable=SC2086
    $DOCKER network rm "${project}_tailscale-net" >/dev/null 2>&1 && out NETWORK_REMOVED "${project}_tailscale-net"
  else
    log "(dry-run) ボリューム <project>_tailscale_state とネットワーク <project>_tailscale-net を消す"
  fi

  # APP_URL を元に戻す
  local prev
  prev=$(config_get PREV_APP_URL)
  if [ "$keep_env" -eq 0 ] && [ -n "$prev" ]; then
    env_set APP_URL "$prev"
    out APP_URL "$prev"
    out ENV_UPDATED "APP_URL"
  fi

  if [ "$DRY_RUN" -eq 1 ]; then
    log "(dry-run) tailscale/state/ の serve.json・authkey・config.env を消す（policy の控え backups/ は残す）"
  else
    rm -f "$SERVE_DIR/serve.json" "$AUTHKEY_FILE" "$CONFIG_FILE"
  fi
  out RESULT "ok"
  log "片付けました。APP_URL を戻したなら、docker compose up -d で本体に反映してください（tailnet のポリシーに足したタグ・nodeAttr は残しています）"
  finish "$EXIT_OK"
}

sub=apply
case "${1:-}" in
  apply | status | unexpose | cleanup) sub=$1; shift ;;
  -h | --help) usage; exit 0 ;;
esac
"cmd_$sub" "$@"
