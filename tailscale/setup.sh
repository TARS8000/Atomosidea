#!/usr/bin/env bash
# Atomosidea を Tailscale で外へ出す準備（Mac / Linux）。詳しくは Docs/Tailscale.md。
#
#   tailscale/setup.sh [apply] [オプション]   tailnet を整え、サイドカーを tailnet に入れ、APP_URL を https の名前にする
#   tailscale/setup.sh status                 今の状態（KEY=VALUE か --json）
#   tailscale/setup.sh unexpose [--down]      公開をやめる（--down ならサイドカーも止める）
#   tailscale/setup.sh cleanup --yes          サイドカー・ノードの鍵・この仕組みの状態を消し、APP_URL を戻す
#   tailscale/setup.sh mint-key --out PATH    ほかの人の鯖に渡す auth key を 1 本作る（配る人が API の秘密値で）
#   tailscale/setup.sh remove-device --node-id ID --yes   tailnet から機器を 1 台消す（配った鯖をやめたとき）
#
# apply のオプション：
#   --mode funnel|serve        funnel＝インターネットに公開（既定）、serve＝tailnet の中だけ
#   --hostname NAME            tailnet でのこの鯖の名前（既定 atomosidea-web → https://atomosidea-web.<tailnet>.ts.net）。
#                              同じ名前の機器がもうあると -1 などが付く（NAME_TAKEN=1。ほかの機器には触れない）
#   --tag tag:NAME             サイドカーに付けるタグ（既定 tag:atomosidea。--authkey-file・--interactive では既定なし）
#   --api-token-file PATH      Tailscale の API アクセストークン（tskey-api-…）。環境変数 TS_API_TOKEN でもよい
#   --oauth-client-id ID       OAuth クライアントの ID（環境変数 TS_OAUTH_CLIENT_ID でもよい）
#   --oauth-secret-file PATH   OAuth クライアントのシークレット（tskey-client-…）。環境変数 TS_OAUTH_CLIENT_SECRET でもよい
#   --authkey-file PATH        自分で作った auth key（tskey-auth-…）で参加する（tailnet の設定は変えない）。環境変数 TS_AUTHKEY でもよい
#   --interactive              秘密値を使わず、ログインの URL を出す（AUTH_URL。開いてログインしたら、もう一度 apply）。
#                              API・auth key の秘密値が渡されていても使わない（環境変数の TS_API_TOKEN なども）
#   --no-tag                   タグを付けない（自分の auth key・対話のログインのとき）
#   --no-policy-edit           tailnet のポリシーを書き換えない（足りなければ POLICY_SNIPPET・POLICY_CHANGE を出して止まる）
#   --no-isolate               鯖どうしを見えなくする変更（既定の全部許すルールを、目印 tag:atomosidea-rule つきのルールに置き換える）をしない
#   --no-env                   .env の APP_URL を書き換えない
#   --aurora-tcp / --no-aurora-tcp   Aurora-Link の TCP 7443 を tailnet の中の相手に出すか（Funnel には出ない）
#   --rejoin                   参加し直す（ノードの鍵を作り直す）。API の秘密値があれば古い機器を tailnet から消してから。
#                              ホスト名・タグを参加のあとで変えたときにも使う
# apply は公開の範囲を広げない：初めては公開しない（run.sh で公開）。もう公開しているなら、確かめが通ったあとで新しい mode にする。
#
# cleanup のオプション：
#   --yes                      消してよい（無ければ断る）
#   --delete-device            tailnet からも機器を消す（API の秘密値が要る：--api-token-file など apply と同じ）。
#                              付けないと、タグつきの機器はオフラインのまま tailnet に残る（DEVICE_LEFT_IN_TAILNET=1）
#   --keep-env                 .env の APP_URL を戻さない
#
# mint-key のオプション（API の秘密値は apply と同じ渡し方）：
#   --out PATH                 鍵を書くファイル（まだ無い名前。600 で作る）。受け取った人への手順は PATH.txt
#   --expiry 24h               鍵の期限（既定 24h。30m・7d など、5 分〜90 日）
#   --tag tag:NAME             鍵のタグ（既定 tag:atomosidea）
#   --mode funnel|serve        受け取った人の公開のしかた（funnel ならポリシーに Funnel の nodeAttr を足す）
#   --hostname NAME            手順の文に入れる名前（鍵が名前を決めるのではない）
#   --no-policy-edit・--no-isolate   apply と同じ。鯖どうしが見えなくなっていると確かめられない（ISOLATION が ok・updated でない）なら、
#                              鍵を作らない（判断できなかったものを ISOLATION_UNKNOWN・ISOLATION_TAG_RULES に出す）
#   --accept-policy-risk       それを確かめたうえで、ISOLATION が unknown・partial でも鍵を作る
#   --skip-https-check         HTTPS 証明書の設定を API で確かめない（管理画面で有効なのを確かめたとき。受け取った人の setup が確かめる）
#
# remove-device のオプション：--node-id ID、--yes、--tag tag:NAME（既定 tag:atomosidea。このタグが無い機器は消さない）、--force（タグが無くても消す）
# 共通：--json（結果を JSON で）、--dry-run（何も変えずに、することを出す）、--timeout 秒、-q、
#       --compose-file PATH（docker-compose.yml にさらに重ねる。試しの環境でネットワーク名を変えるときなど）
# PATH に - を書くと標準入力から読む。秘密値のファイルは権限 600（か 400）にしておく。
#
# 終了コード：0 成功、2 引数、3 前提が足りない、4 秘密値・権限、5 人の操作が 1 回要る（NEXT_ACTION）、6 時間切れ、1 そのほか
set -euo pipefail
PROG="tailscale/setup"
# shellcheck source=tailscale/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

usage() { print_usage "$0"; }
set -E
install_err_trap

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
    # 応答（auth key が入ることがある）を残さない。止められたときも消す
    trap 'rm -rf "$API_TMP"' EXIT
    trap 'rm -rf "$API_TMP"; exit 130' INT TERM HUP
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

# 応答の message（JSON でない応答＝プロキシの HTML などなら空。失敗にしない）
api_message() {
  { printf '%s' "$API_BODY" | jq -r '.message // empty' 2>/dev/null || true; } | head -c 300 || true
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

# ポリシーを読む jq の関数（鯖どうしを見えなくする判定は「分からなければ止める」側に倒す）
#   marker：この仕組みが足したルールの目印のタグ。どの機器にも付けない（tagOwners にだけ置く）。
#           送り元にこれがあるルールだけを、この仕組みのものとして書き換える。人が書いたルールには触れない
#   is_default：Tailscale の既定の「全員から全部へ」のルール（完全に一致するものだけ）。これだけは目印つきのルールに置き換える
#   report：許可のルール（acls の accept と grants）を 1 つずつ見て分ける
#     defaults：既定のルール（置き換える）
#     stale：目印つきのルールで、あとで足したタグが入っていないもの（足す）
#     tag_out：送り元にこのタグがある人のルール（partial）
#     unknown：送り元に、この仕組みが確かに判断できないもの（"*"・IP・CIDR・hosts の名前・autogroup:member 以外の autogroup・
#              ipset・古い書き方の users など）がある人のルール（unknown。何も変えない）
#     送り元として判断できるのは：autogroup:member、group:…、ユーザー（…@…）、tag:…（タグの機器。このタグ以外）
# shellcheck disable=SC2016
POLICY_JQ_DEFS='
def marker: "tag:atomosidea-rule";
def accept_rules: [(.acls // [] | to_entries[] | select((.value.action // "accept") == "accept") | {w: "acls[\(.key)]", r: .value}),
                   (.grants // [] | to_entries[] | {w: "grants[\(.key)]", r: .value})];
def is_default: . == {"action":"accept","src":["*"],"dst":["*:*"]} or . == {"src":["*"],"dst":["*"],"ip":["*"]};
def is_ours: (.src | type) == "array" and ((.src | index(marker)) != null);
def known_src: if type == "string" then (test("^(autogroup:member|group:[A-Za-z0-9._-]+|[^@ ]+@[^@ ]+)$") or startswith("tag:")) else false end;
def others($tag): [(.tagOwners // {}) | keys[] | select(. != $tag and . != marker)];
def our_src($tag): (["autogroup:member", marker] + others($tag)) | unique;
# このタグの機器が自分に付け直せるタグ（tagOwners で、このタグが持ち主のタグ。持ち主の持ち主…もたどる）
def claimable($tag): (.tagOwners // {}) as $to
  | def step: . as $s | ($s + [$to | to_entries[] | select((.value | type) == "array" and any(.value[]; . as $o | any($s[]; . == $o))) | .key]) | unique;
    [$tag] | until((step | length) == length; step) | map(select(. != $tag));
def owner_unknown($tag): (.tagOwners // {}) | to_entries[]
  | if (.value | type) != "array" then "tagOwners[\(.key)]: 持ち主の形が違う"
    elif any(.value[]; . == "autogroup:tagged") then "tagOwners[\(.key)]: autogroup:tagged（タグの機器ならどれでも付けられる）"
    else empty end;
def funnel_ok($tag): [.nodeAttrs[]? | select((.attr // []) | index("funnel")) | (.target // [])[]] | any(. == $tag or . == "*");
def report($tag): others($tag) as $o | accept_rules as $rs | {
  has_keys: (has("acls") or has("grants")),
  defaults: [$rs[] | select(.r | is_default) | .w],
  stale: [$rs[] | select(.r | is_ours) | select(($o - .r.src) | length > 0) | .w],
  tag_out: [$rs[] | select(((.r.src // .r.users // []) | if type == "array" then index($tag) else null end) != null) | .w],
  unknown: [$rs[] | select(.r | is_default | not) | . as $e |
    if ($e.r | has("users")) then "\($e.w): 古い書き方（users）"
    elif ($e.r.src | type) != "array" then "\($e.w): 送り元（src）が無いか形が違う"
    else ($e.r.src[] | select(known_src | not) | "\($e.w): \(tostring)") end]
    + [claimable($tag)[] | "tagOwners[\(.)]: \($tag) の機器が自分に付けられる"]
    + [owner_unknown($tag)],
  our_src: our_src($tag)
};
def isolate($tag): our_src($tag) as $s
  | (if (.acls | type) == "array" then .acls |= map(
      if is_default then {action: "accept", src: $s, dst: ["*:*"]}
      elif is_ours then .src = ((.src + $s) | unique) else . end) else . end)
  | (if (.grants | type) == "array" then .grants |= map(
      if is_default then {src: $s, dst: ["*"], ip: ["*"]}
      elif is_ours then .src = ((.src + $s) | unique) else . end) else . end)
  | .tagOwners = ((.tagOwners // {}) | if has(marker) then . else . + {(marker): ["autogroup:admin"]} end);
'

# ポリシー：タグの持ち主（tagOwners）、Funnel の nodeAttr（funnel モードのとき）、
# 鯖どうしを見えなくする（ISOLATE=1：tag の機器から、ほかの tag の機器・tailnet のほかの機器へ届かない）
ensure_policy() {
  local tag=$1 need_funnel=$2 edit=$3 isolate=${4:-1}
  if [ -z "$tag" ]; then
    out POLICY "skipped_no_tag"
    return 0
  fi
  api GET /tailnet/-/acl "" "Accept: application/json"
  [ "$API_STATUS" = 200 ] || api_fail "ポリシーを読む"
  local etag=$API_ETAG current=$API_BODY
  local rep
  rep=$(printf '%s' "$current" | jq -c --arg tag "$tag" "$POLICY_JQ_DEFS"'
    {has_tag: ((.tagOwners // {}) | has($tag)), has_funnel: funnel_ok($tag)} + report($tag)') ||
    finish "$EXIT_ERROR" "ポリシーを読む：応答が JSON ではありません"
  local has_tag has_funnel has_keys n_def n_stale tag_out unknown our_src
  has_tag=$(jq -r '.has_tag' <<<"$rep")
  has_funnel=$(jq -r '.has_funnel' <<<"$rep")
  has_keys=$(jq -r '.has_keys' <<<"$rep")
  n_def=$(jq -r '.defaults | length' <<<"$rep")
  n_stale=$(jq -r '.stale | length' <<<"$rep")
  tag_out=$(jq -r '.tag_out | join(", ")' <<<"$rep")
  unknown=$(jq -r '.unknown | join("; ")' <<<"$rep")
  our_src=$(jq -c '.our_src' <<<"$rep")
  local need_iso=0
  if [ "$isolate" = 1 ]; then
    if [ "$has_keys" != true ]; then
      out ISOLATION "unknown"
      out ISOLATION_UNKNOWN "acls・grants が無い（Tailscale での意味をこの仕組みは判断しない）"
    elif [ -n "$unknown" ]; then
      # 人のルールに、判断できない送り元がある。何も変えない（人のルールには触れない）
      out ISOLATION "unknown"
      out ISOLATION_UNKNOWN "$unknown"
      warn "ポリシーに、この仕組みが判断できない送り元のルールがあります（$unknown）。鯖どうしを見えなくする変更はしていません（Docs/Tailscale.md 7 章）"
    elif [ -n "$tag_out" ]; then
      out ISOLATION "partial"
      out ISOLATION_TAG_RULES "$tag_out"
      warn "ポリシーに、$tag から出る通信を許す人のルールがあります（$tag_out）。人のルールなので残します"
    elif [ "$n_def" -gt 0 ] || [ "$n_stale" -gt 0 ]; then
      need_iso=1
      out ISOLATION "missing"
      out ISOLATION_RULES "$((n_def + n_stale))"
    else
      out ISOLATION "ok"
    fi
  else
    out ISOLATION "skipped"
  fi
  if [ "$has_tag" = true ] && { [ "$need_funnel" = 0 ] || [ "$has_funnel" = true ]; } && [ "$need_iso" = 0 ]; then
    out POLICY "ok"
    return 0
  fi
  # 足りないものだけ（もうあるほうは出さない）
  local add_tag=1 add_funnel=0 snippet
  [ "$has_tag" = true ] && add_tag=0
  [ "$need_funnel" = 1 ] && [ "$has_funnel" != true ] && add_funnel=1
  snippet=$(jq -cn --arg tag "$tag" --argjson t "$add_tag" --argjson f "$add_funnel" \
    '(if $t == 1 then {tagOwners: {($tag): ["autogroup:admin"]}} else {} end)
     + (if $f == 1 then {nodeAttrs: [{target: [$tag], attr: ["funnel"]}]} else {} end)')
  [ "$snippet" = "{}" ] && snippet=""
  local iso_change="既定の「全員から全部へ」のルール（src \"*\"）を、送り元 $our_src のルールに置き換える（目印 tag:atomosidea-rule を tagOwners に足す）。目印つきのルールには、あとで足したタグを足す"
  # need_policy_human CODE MESSAGE：足すもの・変えるものを出して止まる
  need_policy_human() {
    out POLICY "${POLICY_STATE:-missing}"
    [ -n "$snippet" ] && out POLICY_SNIPPET "$snippet"
    [ "$need_iso" = 1 ] && out POLICY_CHANGE "$iso_change"
    out NEXT_ACTION "add_policy_snippet"
    finish "$1" "$2"
  }
  if [ "$edit" = 0 ]; then
    need_policy_human "$EXIT_NEEDS_HUMAN" "tailnet のポリシーに足りないものがあります（POLICY_SNIPPET を足し、POLICY_CHANGE のとおり変えるか、--no-policy-edit を外す）"
  fi
  if [ "$DRY_RUN" -eq 1 ]; then
    log "(dry-run) ポリシーに足す: ${snippet:-なし}"
    if [ "$need_iso" = 1 ]; then log "(dry-run) ポリシーを変える: $iso_change"; fi
    out POLICY "would_update"
    return 0
  fi
  # 競合しないよう If-Match で書く。ETag が取れなければ書かない（間にほかで書き換えた分を消さない）
  if [ -z "$etag" ]; then
    out POLICY_IF_MATCH "missing"
    POLICY_STATE=not_updated need_policy_human "$EXIT_ERROR" "ポリシーを書く：応答に ETag が無く、ほかの書き換えと競合しないように書けません（POLICY_SNIPPET・POLICY_CHANGE を自分で入れるか、もう一度流してください）"
  fi
  # 書き換える前に、今のもの（コメントつきの HuJSON）を控える。API に JSON で書き戻すとコメントは消える。
  # 控えが取れなければ書かない
  api GET /tailnet/-/acl "" "Accept: application/hujson"
  if [ "$API_STATUS" != 200 ] || [ -z "$API_BODY" ]; then
    out POLICY "not_updated"
    [ -n "$snippet" ] && out POLICY_SNIPPET "$snippet"
    api_fail "ポリシーの控えを取る（控えが無いまま書き換えないので止めました）"
  fi
  ensure_state_dir
  (umask 077 && mkdir -p "$STATE_DIR/backups")
  local backup
  backup="$STATE_DIR/backups/policy-$(date +%Y%m%dT%H%M%S).hujson"
  (umask 077 && printf '%s\n' "$API_BODY" >"$backup")
  [ -s "$backup" ] || finish "$EXIT_ERROR" "ポリシーの控えを書けませんでした（$backup。書き換えずに止めました）"
  out POLICY_BACKUP "$backup"
  log "今のポリシーを控えました: $backup（コメントは書き戻しで消えます。要るならこれから戻す）"
  local newfile="$API_TMP/policy.json"
  printf '%s' "$current" | jq --arg tag "$tag" --argjson f "$need_funnel" --argjson iso "$need_iso" "$POLICY_JQ_DEFS"'
    .tagOwners = ((.tagOwners // {}) | if has($tag) then . else . + {($tag): ["autogroup:admin"]} end)
    | if $f == 1 and (funnel_ok($tag) | not)
      then .nodeAttrs = ((.nodeAttrs // []) + [{target: [$tag], attr: ["funnel"]}])
      else . end
    | if $iso == 1 then isolate($tag) else . end' >"$newfile"
  api POST /tailnet/-/acl "$newfile" "If-Match: $etag"
  case "$API_STATUS" in
    200)
      out POLICY "updated"
      if [ "$need_iso" = 1 ]; then out ISOLATION "updated"; fi
      if [ -n "$snippet" ]; then log "ポリシーに足しました: $snippet"; fi
      if [ "$need_iso" = 1 ]; then log "ポリシーを変えました: $iso_change"; fi
      ;;
    412) finish "$EXIT_ERROR" "ポリシーを書く：その間にほかで書き換えられました（もう一度流してください）" ;;
    401) api_fail "ポリシーを書く" ;;
    000) api_fail "ポリシーを書く" ;;
    *)
      # 403（GitOps でロック・スコープが足りない）など：足すもの・変えるものを出して、人に任せる
      POLICY_STATE=not_updated need_policy_human "$EXIT_NEEDS_HUMAN" "ポリシーを書けませんでした（HTTP $API_STATUS${API_BODY:+: $(api_message)}）。GitOps などで管理しているなら POLICY_SNIPPET・POLICY_CHANGE をそちらに入れ、--no-policy-edit を付けて流し直してください"
      ;;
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
HTTPS_PATCH_STATUS=""
ensure_https_setting() {
  local local_check=${1:-1}
  # もう参加していて証明書の名前があれば、有効になっている（GET /settings は httpsEnabled を返さないことがある）
  if [ "$local_check" = 1 ] && sidecar_running; then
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
  HTTPS_PATCH_STATUS=$API_STATUS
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
  rm -f "$API_TMP/body"
  [ -s "$AUTHKEY_FILE" ] || finish "$EXIT_ERROR" "auth key を作る：応答に鍵がありません"
}

# find_own_device_ids：このサイドカーの機器の nodeId を FOUND_IDS に入れる。
# 参加したときに覚えた NODE_ID だけを使う。無ければ（古い版で参加した）覚えた DNS 名（FQDN）と完全に一致するものだけ。
# ホスト名では探さない（同じ tailnet のほかの Atomosidea の鯖も同じホスト名・タグのことがあり、消してしまう）。
# 2 件以上当たったら、消さずに止める（$(...) の中で呼ぶと、失敗の結果がサブシェルで捨てられるので、変数で返す）
FOUND_IDS=""
find_own_device_ids() {
  local id dns n
  FOUND_IDS=""
  id=$(config_get NODE_ID)
  if [ -n "$id" ]; then
    FOUND_IDS=$id
    return 0
  fi
  dns=$(config_get DNS_NAME)
  [ -n "$dns" ] || return 0
  api GET "/tailnet/-/devices"
  [ "$API_STATUS" = 200 ] || api_fail "機器の一覧を読む"
  FOUND_IDS=$(printf '%s' "$API_BODY" | jq -r --arg d "$dns" '
    .devices[]? | select(((.name // "") | rtrimstr(".")) == $d) | (.nodeId // .id)') ||
    finish "$EXIT_ERROR" "機器の一覧を読む：応答が JSON ではありません"
  n=$(printf '%s\n' "$FOUND_IDS" | grep -c . || true)
  if [ "$n" -gt 1 ]; then
    out DEVICE_CANDIDATES "$(printf '%s' "$FOUND_IDS" | tr '\n' ' ')"
    finish "$EXIT_ERROR" "$dns に当たる機器が $n 台あり、どれがこの鯖か分からないので消しません（setup.sh remove-device --node-id で 1 台ずつ）"
  fi
}

# delete_device ID：API で tailnet から機器を消す（もう無ければそれでよい）
delete_device() {
  api DELETE "/device/$1"
  case "$API_STATUS" in
    200 | 404) ;;
    *) api_fail "機器を消す" ;;
  esac
}

# remove_state_volume：ノードの鍵のボリュームを消す（消すと tailnet では別の 1 台になる）
remove_state_volume() {
  local project
  project=$(project_name)
  [ -n "$project" ] || return 1
  # shellcheck disable=SC2086
  if $DOCKER volume rm "${project}_tailscale_state" >/dev/null 2>&1; then
    out VOLUME_REMOVED "${project}_tailscale_state"
  elif $DOCKER volume inspect "${project}_tailscale_state" >/dev/null 2>&1; then
    out VOLUME_REMOVE_FAILED "${project}_tailscale_state"
    warn "ノードの鍵のボリューム ${project}_tailscale_state を消せませんでした（使っているコンテナが残っていないか見てください）"
  fi
  return 0
}

# load_api_credentials TOKEN_FILE OAUTH_ID OAUTH_FILE：API の秘密値を読む（あれば HAVE_API=1）。
# 環境変数から読んだものは、子のプロセスに渡らないよう unset する
HAVE_API=0
_API_SECRET=""
_OAUTH_ID=""
_OAUTH_SECRET=""
load_api_credentials() {
  local token_file=$1 oauth_file=$3
  _OAUTH_ID=$2
  if [ -n "$token_file" ]; then
    read_secret_file "$token_file" _API_SECRET
  elif [ -n "${TS_API_TOKEN:-}" ]; then
    _API_SECRET=$TS_API_TOKEN
  fi
  if [ -n "$oauth_file" ]; then
    read_secret_file "$oauth_file" _OAUTH_SECRET
  elif [ -n "${TS_OAUTH_CLIENT_SECRET:-}" ]; then
    _OAUTH_SECRET=$TS_OAUTH_CLIENT_SECRET
  fi
  unset TS_API_TOKEN TS_OAUTH_CLIENT_SECRET
  HAVE_API=0
  [ -n "$_API_SECRET" ] && HAVE_API=1
  if [ -n "$_OAUTH_SECRET" ]; then
    [ -n "$_OAUTH_ID" ] || finish "$EXIT_USAGE" "OAuth のシークレットには --oauth-client-id（か TS_OAUTH_CLIENT_ID）も要ります"
    HAVE_API=1
  fi
}

# api_login：読んだ秘密値で API を使えるようにする（OAuth ならトークンをもらう）
api_login() {
  api_tmp
  if [ -n "$_API_SECRET" ]; then API_TOKEN=$_API_SECRET; else oauth_token "$_OAUTH_ID" "$_OAUTH_SECRET"; fi
  _API_SECRET=""
  _OAUTH_SECRET=""
}

forget_api_credentials() {
  _API_SECRET=""
  _OAUTH_SECRET=""
  HAVE_API=0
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
  local authkey_file="" interactive=0 policy_edit=1 isolate=1 write_env=1 aurora="" rejoin=0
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
      --no-isolate) isolate=0; shift ;;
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

  # 秘密値（どれか 1 つ）。--interactive なら何も使わない
  local have_api=0 have_authkey=0 authkey=""
  if [ "$interactive" -eq 1 ]; then
    if [ -n "$token_file$oauth_file$authkey_file${TS_API_TOKEN:-}${TS_OAUTH_CLIENT_SECRET:-}${TS_AUTHKEY:-}" ]; then
      warn "--interactive なので、渡された秘密値（ファイル・環境変数）は使いません"
    fi
    unset TS_API_TOKEN TS_OAUTH_CLIENT_SECRET TS_AUTHKEY
  else
    load_api_credentials "$token_file" "$oauth_id" "$oauth_file"
    have_api=$HAVE_API
    if [ -n "$authkey_file" ]; then
      read_secret_file "$authkey_file" authkey
    elif [ -n "${TS_AUTHKEY:-}" ]; then
      authkey=$TS_AUTHKEY
    fi
    unset TS_AUTHKEY
    [ -n "$authkey" ] && have_authkey=1
  fi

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

  # 前の値（参加し直しが要るかの判断と、公開中かどうか）
  local prev_hostname prev_tags
  prev_hostname=$(config_get HOSTNAME)
  prev_tags=$(config_get TAGS)
  if [ "$(config_get JOINED)" = 1 ] && [ "$rejoin" -eq 0 ] &&
    { { [ -n "$prev_hostname" ] && [ "$prev_hostname" != "$hostname" ]; } || [ "$prev_tags" != "$tag" ]; }; then
    finish "$EXIT_USAGE" "参加したあとにホスト名・タグを変えるには --rejoin が要ります（前：$prev_hostname / ${prev_tags:-タグなし}。タグを今のままにするなら --tag ${prev_tags:-…} か --no-tag）"
  fi

  config_set MODE "$mode"
  config_set HOSTNAME "$hostname"
  config_set TAGS "$tag"
  config_set AURORA_TCP "$aurora"
  ensure_state_dir

  # 公開の範囲：狭める変更（funnel → serve、7443 をやめる）は、確かめを待たずに今すぐ効かせる。
  # 広げるのは最後（確かめが通ってから）。初めて（serve.json が無い）なら閉じたまま
  [ -f "$SERVE_DIR/serve.json" ] || write_serve_config off 0
  local was_level
  was_level=$(serve_file_level)
  narrow_exposure "$mode" "$aurora"

  if [ "$aurora" = 1 ] && ! grep -q aurora <<<"$(env_get COMPOSE_PROFILES)"; then
    warn "--aurora-tcp ですが、.env の COMPOSE_PROFILES に aurora がありません（aurora-edge が動いていなければ 7443 は届きません）"
  fi

  # 1) tailnet の準備（API の秘密値があるときだけ）
  if [ "$have_api" -eq 1 ]; then
    if [ "$DRY_RUN" -eq 1 ]; then
      log "(dry-run) API で：ポリシー（$tag の持ち主、mode=$mode）、MagicDNS、HTTPS 証明書を確かめ、足りなければ書く"
    else
      api_login
      local need_funnel=0
      [ "$mode" = funnel ] && need_funnel=1
      ensure_policy "$tag" "$need_funnel" "$policy_edit" "$isolate"
      ensure_magicdns
      ensure_https_setting
    fi
  else
    out POLICY "not_checked"
    out MAGICDNS "not_checked"
    out HTTPS_SETTING "not_checked"
  fi

  # 2) サイドカーを起動する（公開の範囲はここでは広げない）
  if [ "$rejoin" -eq 1 ]; then
    rejoin_node "$have_api"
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
  remember_node
  report_node
  check_name_taken "$hostname"

  # 4) 人の操作が要るものが残っていないか
  if ! ts_https_ok; then
    out NEXT_ACTION "enable_https_in_admin_console"
    out NEXT_ACTION_URL "$TS_ADMIN_DNS_URL"
    finish "$EXIT_NEEDS_HUMAN" "この tailnet では HTTPS 証明書が無効です。NEXT_ACTION_URL の「HTTPS Certificates → Enable HTTPS」を一度だけ押し、もう一度流してください（API で有効にできない tailnet があります）"
  fi
  if [ "$mode" = funnel ] && [ "$(ts_funnel_attr)" = no ]; then
    out NEXT_ACTION "add_funnel_node_attr"
    local target=${tag:-autogroup:member}
    out POLICY_SNIPPET "{\"nodeAttrs\":[{\"target\":[\"$target\"],\"attr\":[\"funnel\"]}]}"
    finish "$EXIT_NEEDS_HUMAN" "このノードに Funnel の nodeAttr がありません（API の秘密値を渡して流し直すか、ポリシーに POLICY_SNIPPET を足す）"
  fi

  # 5) APP_URL を https の名前にする（Cookie の Secure・CORS・Google のコールバック・共通ログインの home_url の元）
  local dns app_url prev
  dns=$(ts_dns_name)
  app_url="https://$dns"
  prev=$(env_get APP_URL)
  out APP_URL "$app_url"
  if [ "$write_env" -eq 1 ]; then
    if [ "$prev" != "$app_url" ]; then
      set_app_url "$app_url"
      out ENV_UPDATED "APP_URL"
      log ".env の APP_URL を $app_url にしました（前の値は tailscale/state/config.env の PREV_APP_URL）"
    else
      out ENV_UPDATED ""
    fi
  else
    out ENV_UPDATED ""
    [ "$prev" = "$app_url" ] || warn ".env の APP_URL（$prev）が公開の名前と違います。ログイン・Cookie が動かないことがあります"
  fi
  # もう公開していたなら、確かめが通ったので新しい mode にする。まだなら閉じたまま（公開は run.sh）
  if [ "$was_level" != off ]; then
    write_serve_config "$mode" "$aurora"
    config_set EXPOSED 1
  fi
  out_public
  out NEXT_ACTION "run"
  out RESULT "ok"
  log "準備ができました。起動と公開は tailscale/run.sh"
  finish "$EXIT_OK"
}

# rejoin_node HAVE_API：古いノードを tailnet から外し、ノードの鍵（ボリューム）を作り直す。
# タグつきのノードはログアウトに失敗しやすいので、API の秘密値があれば API で消す。無ければログアウトし、失敗したら止める
rejoin_node() {
  local have_api=$1 node_id="" ids id
  if [ "$DRY_RUN" -eq 1 ]; then
    log "(dry-run) 古いノードを tailnet から外し（API があれば DELETE /device）、ボリュームを作り直す"
    return 0
  fi
  if sidecar_running; then
    TS_STATE_JSON=$(ts_status_json)
    node_id=$(printf '%s' "$TS_STATE_JSON" | jq -r '.Self.ID // empty')
  fi
  if [ "$have_api" -eq 1 ]; then
    if [ -n "$node_id" ]; then
      ids=$node_id
    else
      find_own_device_ids
      ids=$FOUND_IDS
    fi
    for id in $ids; do
      delete_device "$id"
      out DEVICE_DELETED "$id"
    done
    if [ -z "$ids" ] && [ "$(config_get JOINED)" = 1 ]; then
      warn "古い機器が分かりませんでした（ID を覚えていない）。tailnet に残っていれば setup.sh remove-device --node-id で消してください"
    fi
  elif sidecar_running; then
    log "参加し直します（ノードからログアウト）"
    ts_cli logout >&2 ||
      finish "$EXIT_ERROR" "ログアウトできませんでした（タグつきのノードでは起こる）。--rejoin には API の秘密値（--api-token-file など）を付けてください"
    warn "API が無いので、古い機器は tailnet に残ることがあります（新しい名前に -1 が付くことがある）"
  fi
  compose rm -sf tailscale >&2 || die "サイドカーを消せませんでした"
  remove_state_volume || die "ノードの鍵のボリュームを消せませんでした"
  config_set JOINED 0
  config_set NODE_ID ""
  config_set DNS_NAME ""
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
    # 素の docker compose up -d で frontend が tailscale-net から外れたときなど（URL は 502 になる）
    out FRONTEND_REACHABLE "no"
    out NEXT_ACTION "run"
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
  if [ "$delete_device" -eq 1 ]; then
    # 何かを消す前に、API の秘密値がそろっているかを確かめる
    load_api_credentials "$token_file" "$oauth_id" "$oauth_file"
    [ "$HAVE_API" -eq 1 ] || finish "$EXIT_CREDENTIAL" "--delete-device には API の秘密値（--api-token-file など）が要ります"
    need_cmd curl "Tailscale API を呼ぶのに使います"
  fi

  # tailnet からこのノードを外す
  local node_id="" running=0 left=0
  if sidecar_running; then
    running=1
    TS_STATE_JSON=$(ts_status_json)
    node_id=$(printf '%s' "$TS_STATE_JSON" | jq -r '.Self.ID // empty')
  fi
  if [ "$delete_device" -eq 1 ]; then
    # API で消すならログアウトは要らない（タグつきのノードはログアウトに失敗することがある：実機で
    # "register request ... context canceled"）。サイドカーが止まっていれば、参加のときに覚えた ID で消す
    if [ "$DRY_RUN" -eq 1 ]; then
      log "(dry-run) API で機器を消す（参加のときに覚えた ID のものだけ）"
    else
      api_login
      local ids id
      if [ -n "$node_id" ]; then
        ids=$node_id
      else
        find_own_device_ids
        ids=$FOUND_IDS
      fi
      if [ -z "$ids" ] && [ "$(config_get JOINED)" = 1 ] && [ -z "$(config_get NODE_ID)$(config_get DNS_NAME)" ]; then
        left=1
      fi
      for id in $ids; do
        delete_device "$id"
        out DEVICE_DELETED "$id"
      done
    fi
  elif [ "$running" -eq 1 ]; then
    if [ "$DRY_RUN" -eq 1 ]; then
      log "(dry-run) ノードからログアウトする"
    elif ! ts_cli logout >&2 2>/dev/null; then
      left=1
    fi
  else
    left=1
  fi
  if [ "$left" -eq 1 ] && [ "$(config_get JOINED)" = 1 ]; then
    out DEVICE_LEFT_IN_TAILNET 1
    local left_id
    left_id=${node_id:-$(config_get NODE_ID)}
    [ -n "$left_id" ] && out NODE_ID "$left_id"
    [ -n "$(config_get DNS_NAME)" ] && out DNS_NAME "$(config_get DNS_NAME)"
    warn "tailnet に機器が残ります（タグつきの機器は期限が無いので、オフラインのまま残り続けます）。API の秘密値を持つ人が setup.sh remove-device --node-id ${left_id:-<NODE_ID>} --yes で消せます（鍵を受け取って参加した鯖なら、NODE_ID を配った人に伝える）"
  fi

  # サイドカーとノードの鍵（ボリューム）
  compose rm -sf tailscale >&2 || warn "サイドカーを消せませんでした"
  if [ "$DRY_RUN" -eq 1 ]; then
    log "(dry-run) ボリューム <project>_tailscale_state とネットワーク <project>_tailscale-net を消す"
  else
    remove_state_volume || warn "ボリュームの名前が分かりませんでした"
    # tailscale-net は本体の docker-compose.yml のもの（frontend が入っている）なので消さない
  fi

  # APP_URL を元に戻す（今の値が、この仕組みが書いた Tailscale の URL のときだけ。あとで手で変えたものは残す）
  local prev cur ts_url
  prev=$(config_get PREV_APP_URL)
  cur=$(env_get APP_URL)
  ts_url=$(config_get TS_APP_URL)
  if [ "$keep_env" -eq 0 ] && [ -n "$ts_url" ] && [ "$cur" = "$ts_url" ]; then
    if [ "$(config_get PREV_APP_URL_ABSENT)" = 1 ]; then
      env_set APP_URL "" 1
      out APP_URL ""
    elif [ -n "$prev" ] || [ "$(config_get PREV_APP_URL_SET)" = 1 ]; then
      env_set APP_URL "$prev"
      out APP_URL "$prev"
    fi
    out ENV_UPDATED "APP_URL"
  elif [ "$keep_env" -eq 0 ] && [ -n "$ts_url" ]; then
    warn ".env の APP_URL はあとで変えられているので戻しません（$cur）"
  fi

  if [ "$DRY_RUN" -eq 1 ]; then
    log "(dry-run) tailscale/state/ の serve.json・authkey・config.env を消す（policy の控え backups/ は残す）"
  else
    rm -f "$SERVE_DIR/serve.json" "$AUTHKEY_FILE" "$CONFIG_FILE"
    if [ -f "$STATE_DIR/env.bak" ]; then
      warn "前に .env の書き換えに失敗したときの控え $STATE_DIR/env.bak が残っています（秘密値の古い複製です。確かめたら消してください）"
    fi
  fi
  out RESULT "ok"
  log "片付けました。APP_URL を戻したなら、docker compose up -d（tailscale の override なし）で本体に反映してください（tailnet のポリシーに足したタグ・nodeAttr・鯖どうしを見えなくする変更は残しています）"
  finish "$EXIT_OK"
}

# ---------------------------------------------------------------------------
# mint-key：ほかの人の鯖に渡す auth key を 1 本作る（配る人＝tailnet の持ち主が、API の秘密値で）
# ---------------------------------------------------------------------------
# parse_duration 1h / 30m / 2d / 3600 → 秒（DURATION_SECONDS に入れる）
DURATION_SECONDS=0
parse_duration() {
  local v=$1 n unit
  case "$v" in
    '' | *[!0-9smhd]*) return 1 ;;
  esac
  n=${v%[smhd]}
  unit=${v#"$n"}
  case "$n" in '' | *[!0-9]*) return 1 ;; esac
  case "$unit" in
    '' | s) DURATION_SECONDS=$n ;;
    m) DURATION_SECONDS=$((n * 60)) ;;
    h) DURATION_SECONDS=$((n * 3600)) ;;
    d) DURATION_SECONDS=$((n * 86400)) ;;
  esac
}

cmd_mint_key() {
  local tag=$DEFAULT_TAG out_file="" expiry="24h" mode=funnel for_host="" policy_edit=1 isolate=1 https_check=1 accept_risk=0
  local token_file="" oauth_id="${TS_OAUTH_CLIENT_ID:-}" oauth_file=""
  while [ $# -gt 0 ]; do
    if parse_common_arg "$@"; then shift "$SHIFT_N"; continue; fi
    case "$1" in
      --out) out_file=${2:-}; shift 2 || finish "$EXIT_USAGE" "--out にはファイル" ;;
      --expiry) expiry=${2:-}; shift 2 || finish "$EXIT_USAGE" "--expiry には期限（例 24h）" ;;
      --tag) tag=${2:-}; shift 2 || finish "$EXIT_USAGE" "--tag には tag:名前" ;;
      --mode) mode=${2:-}; shift 2 || finish "$EXIT_USAGE" "--mode には funnel か serve" ;;
      --hostname) for_host=${2:-}; shift 2 || finish "$EXIT_USAGE" "--hostname には名前" ;;
      --no-policy-edit) policy_edit=0; shift ;;
      --no-isolate) isolate=0; shift ;;
      --skip-https-check) https_check=0; shift ;;
      --accept-policy-risk) accept_risk=1; shift ;;
      --api-token-file) token_file=${2:-}; shift 2 || finish "$EXIT_USAGE" "--api-token-file にはファイル" ;;
      --oauth-client-id) oauth_id=${2:-}; shift 2 || finish "$EXIT_USAGE" "--oauth-client-id には ID" ;;
      --oauth-secret-file) oauth_file=${2:-}; shift 2 || finish "$EXIT_USAGE" "--oauth-secret-file にはファイル" ;;
      -h | --help) usage; exit 0 ;;
      *) finish "$EXIT_USAGE" "知らない引数です: $1" ;;
    esac
  done
  [ -n "$out_file" ] || finish "$EXIT_USAGE" "mint-key には --out PATH（鍵を書くファイル。まだ無い名前）が要ります。鍵は標準出力には出しません"
  [ -e "$out_file" ] && finish "$EXIT_USAGE" "--out のファイルはもうあります（上書きしません）: $out_file"
  [ -d "$(dirname "$out_file")" ] || finish "$EXIT_USAGE" "--out のディレクトリがありません: $(dirname "$out_file")"
  [ -e "$out_file.txt" ] && finish "$EXIT_USAGE" "手順のファイル $out_file.txt がもうあります（上書きしません）"
  validate_tag "$tag" || finish "$EXIT_USAGE" "--tag の形が違います: $tag（例 tag:atomosidea）"
  case "$mode" in funnel | serve) ;; *) finish "$EXIT_USAGE" "--mode は funnel か serve です" ;; esac
  if [ -n "$for_host" ]; then
    validate_hostname "$for_host" || finish "$EXIT_USAGE" "--hostname が使えません: $for_host"
  fi
  parse_duration "$expiry" || finish "$EXIT_USAGE" "--expiry の形が違います: $expiry（例 30m・24h・7d）"
  # Tailscale の auth key は最長 90 日。短すぎると渡す前に切れる
  if [ "$DURATION_SECONDS" -lt 300 ] || [ "$DURATION_SECONDS" -gt 7776000 ]; then
    finish "$EXIT_USAGE" "--expiry は 5 分から 90 日までです: $expiry"
  fi
  need_cmd jq "JSON を読むのに使います"
  need_cmd curl "Tailscale API を呼ぶのに使います"
  load_api_credentials "$token_file" "$oauth_id" "$oauth_file"
  [ "$HAVE_API" -eq 1 ] || finish "$EXIT_CREDENTIAL" "mint-key には API の秘密値（--api-token-file など。スコープ auth_keys・policy_file）が要ります"
  out TAGS "$tag"
  out MODE "$mode"
  out EXPIRY_SECONDS "$DURATION_SECONDS"
  if [ "$DRY_RUN" -eq 1 ]; then
    log "(dry-run) ポリシー（$tag の持ち主・mode=$mode・鯖どうしを見えなくする）・MagicDNS・HTTPS を確かめ、$tag の使い捨ての auth key を $out_file に書く"
    out RESULT "dry_run"
    finish "$EXIT_OK"
  fi
  api_login
  local need_funnel=0
  [ "$mode" = funnel ] && need_funnel=1
  ensure_policy "$tag" "$need_funnel" "$policy_edit" "$isolate"
  # 鯖どうしが見えなくなっていると確かに言えない tailnet には配らない（受け取った人の鯖から、配る人の機器に届くかもしれない）。
  # 進めるのは、オーナーが ISOLATION_UNKNOWN・ISOLATION_TAG_RULES を確かめて --accept-policy-risk を付けたときか、--no-isolate のときだけ
  if [ "$isolate" = 1 ]; then
    local iso
    iso=$(_out_value ISOLATION)
    case "$iso" in
      ok | updated) ;;
      *)
        if [ "$accept_risk" -eq 1 ]; then
          out POLICY_RISK_ACCEPTED 1
          warn "ISOLATION=$iso ですが、--accept-policy-risk なので鍵を作ります（ISOLATION_UNKNOWN・ISOLATION_TAG_RULES を確かめた前提）"
        else
          out NEXT_ACTION "review_policy_then_accept_risk"
          local changed="" iso_tag_rules
          iso_tag_rules=$(_out_value ISOLATION_TAG_RULES)
          [ "$(_out_value POLICY)" = updated ] && changed="ポリシーのタグの持ち主・Funnel の nodeAttr は書き換えました。"
          finish "$EXIT_NEEDS_HUMAN" "鯖どうしが見えなくなっていると確かめられません（ISOLATION=$iso。判断できなかったもの：$(_out_value ISOLATION_UNKNOWN)${iso_tag_rules:+このタグから出る人のルール $iso_tag_rules}）。鍵は作っていません。${changed}ポリシーを直すか、確かめたうえで --accept-policy-risk を付けてください（Docs/Tailscale.md 7 章）"
        fi
        ;;
    esac
  fi
  ensure_magicdns
  if [ "$https_check" = 0 ]; then
    out HTTPS_SETTING "not_checked"
  else
    ensure_https_setting 0
    if [ "$(_out_value HTTPS_SETTING)" = api_refused ]; then
      out NEXT_ACTION_URL "$TS_ADMIN_DNS_URL"
      case "$HTTPS_PATCH_STATUS" in
        401 | 403)
          out NEXT_ACTION "check_api_scope_or_skip_https_check"
          finish "$EXIT_CREDENTIAL" "HTTPS 証明書の設定を API で見られません（HTTP $HTTPS_PATCH_STATUS。OAuth なら networking_settings のスコープが要ります）。管理画面で有効なのを確かめたなら --skip-https-check を付けてください（受け取った人の setup が証明書を確かめます）。鍵はまだ作っていません"
          ;;
        *)
          out NEXT_ACTION "enable_https_in_admin_console"
          finish "$EXIT_NEEDS_HUMAN" "この tailnet では HTTPS 証明書が有効か分かりません（API で有効にできませんでした）。NEXT_ACTION_URL で「Enable HTTPS」を押してからもう一度流すか、有効なのを確かめたなら --skip-https-check を付けてください（鍵はまだ作っていません）"
          ;;
      esac
    fi
  fi
  # 使い捨て・承認済み・タグつき・期限つき。受け取った人のアカウントは要らない
  api_tmp
  jq -cn --arg tag "$tag" --argjson exp "$DURATION_SECONDS" '{
    capabilities: {devices: {create: {reusable: false, ephemeral: false, preauthorized: true, tags: [$tag]}}},
    expirySeconds: $exp,
    description: "atomosidea-handoff"}' >"$API_TMP/key.json"
  api POST /tailnet/-/keys "$API_TMP/key.json"
  [ "$API_STATUS" = 200 ] || api_fail "auth key を作る"
  local key_id expires
  key_id=$(printf '%s' "$API_BODY" | jq -r '.id // empty' 2>/dev/null || true)
  expires=$(printf '%s' "$API_BODY" | jq -r '.expires // empty' 2>/dev/null || true)
  (
    umask 077
    set -o noclobber
    printf '%s' "$API_BODY" | jq -r '.key // empty' >"$out_file"
  ) || finish "$EXIT_ERROR" "鍵のファイルを書けませんでした: $out_file"
  API_BODY=""
  rm -f "$API_TMP/body"
  chmod 600 "$out_file"
  [ -s "$out_file" ] || { rm -f "$out_file"; finish "$EXIT_ERROR" "auth key を作る：応答に鍵がありません"; }
  # 受け取った人への手順（鍵は入れない）
  local host_arg=${for_host:-<名前>} mode_arg=""
  [ "$mode" = serve ] && mode_arg=" --mode serve"
  (umask 022 && set -o noclobber && cat >"$out_file.txt" <<TXT
Atomosidea を Tailscale で公開するための鍵です（使い捨て。${expires:-作ってから $expiry} までに使ってください）。
Tailscale のアカウントは要りません。鍵は 1 回使うと無効になります。

1. 鍵を、ほかの人から読めないファイルに置く（貼り付けて Enter、Ctrl+D）：
     umask 077; cat > ~/atomosidea-ts-authkey
2. Atomosidea のフォルダで（.env が無ければ先に ./setup.sh --no-start）：
     tailscale/setup.sh --authkey-file ~/atomosidea-ts-authkey --hostname $host_arg$mode_arg
   <名前> は URL の先頭になります（英小文字・数字・-）。同じ名前の鯖がもうあれば、-1 などが付いた名前になります（NAME_TAKEN=1）。
3. tailscale/run.sh$mode_arg
4. 結果の URL が公開の URL です。参加したら鍵のファイルは消してください：rm ~/atomosidea-ts-authkey

やめるとき：tailscale/setup.sh cleanup --yes
  DEVICE_LEFT_IN_TAILNET=1 が出たら、NODE_ID を鍵をくれた人に伝えてください（tailnet から消してもらう）。
TXT
  ) || warn "手順のファイルを書けませんでした: $out_file.txt"
  out KEY_FILE "$out_file"
  [ -n "$key_id" ] && out KEY_ID "$key_id"
  [ -n "$expires" ] && out KEY_EXPIRES "$expires"
  [ -f "$out_file.txt" ] && out HANDOFF_FILE "$out_file.txt"
  out RESULT "ok"
  log "鍵を $out_file（600）に書きました。$out_file.txt の手順と一緒に、安全な方法で渡してください（鍵は 1 回だけ使えます）"
  finish "$EXIT_OK"
}

# _out_value KEY：結果に入れた値（無ければ空）
_out_value() {
  local i
  for i in "${!_OUT_KEYS[@]}"; do
    [ "${_OUT_KEYS[$i]}" = "$1" ] && { printf '%s' "${_OUT_VALS[$i]}"; return 0; }
  done
  return 0
}

# ---------------------------------------------------------------------------
# remove-device：tailnet から機器を 1 台消す（ID を指定したものだけ。配った鯖をやめたとき）
# ---------------------------------------------------------------------------
cmd_remove_device() {
  local yes=0 force=0 tag=$DEFAULT_TAG node_id="" token_file="" oauth_id="${TS_OAUTH_CLIENT_ID:-}" oauth_file=""
  while [ $# -gt 0 ]; do
    if parse_common_arg "$@"; then shift "$SHIFT_N"; continue; fi
    case "$1" in
      --node-id) node_id=${2:-}; shift 2 || finish "$EXIT_USAGE" "--node-id には ID" ;;
      --yes | -y) yes=1; shift ;;
      --force) force=1; shift ;;
      --tag) tag=${2:-}; shift 2 || finish "$EXIT_USAGE" "--tag には tag:名前" ;;
      --api-token-file) token_file=${2:-}; shift 2 || finish "$EXIT_USAGE" "--api-token-file にはファイル" ;;
      --oauth-client-id) oauth_id=${2:-}; shift 2 || finish "$EXIT_USAGE" "--oauth-client-id には ID" ;;
      --oauth-secret-file) oauth_file=${2:-}; shift 2 || finish "$EXIT_USAGE" "--oauth-secret-file にはファイル" ;;
      -h | --help) usage; exit 0 ;;
      *) finish "$EXIT_USAGE" "知らない引数です: $1" ;;
    esac
  done
  validate_tag "$tag" || finish "$EXIT_USAGE" "--tag の形が違います: $tag"
  case "$node_id" in '' | *[!A-Za-z0-9]*) finish "$EXIT_USAGE" "--node-id には機器の ID（英数字。cleanup の NODE_ID）" ;; esac
  [ "$yes" -eq 1 ] || [ "$DRY_RUN" -eq 1 ] || finish "$EXIT_USAGE" "tailnet から機器 $node_id を消します。よければ --yes を付けてください"
  need_cmd jq "JSON を読むのに使います"
  need_cmd curl "Tailscale API を呼ぶのに使います"
  load_api_credentials "$token_file" "$oauth_id" "$oauth_file"
  [ "$HAVE_API" -eq 1 ] || finish "$EXIT_CREDENTIAL" "remove-device には API の秘密値（--api-token-file など）が要ります"
  if [ "$DRY_RUN" -eq 1 ]; then
    log "(dry-run) DELETE /device/$node_id"
    out RESULT "dry_run"
    finish "$EXIT_OK"
  fi
  api_login
  # 打ち間違いで自分の PC などを消さないよう、先に見て、配った鯖のタグがあるものだけを消す
  api GET "/device/$node_id"
  case "$API_STATUS" in
    200) ;;
    404)
      out DEVICE_NOT_FOUND "$node_id"
      out RESULT "ok"
      log "機器 $node_id は tailnet にありません（もう消えている）"
      finish "$EXIT_OK"
      ;;
    *) api_fail "機器を見る" ;;
  esac
  local dev_name dev_tags
  dev_name=$(printf '%s' "$API_BODY" | jq -r '.name // .hostname // empty' 2>/dev/null || true)
  dev_tags=$(printf '%s' "$API_BODY" | jq -r '(.tags // []) | join(",")' 2>/dev/null || true)
  out DEVICE_NAME "$dev_name"
  out DEVICE_TAGS "$dev_tags"
  case ",$dev_tags," in
    *",$tag,"*) ;;
    *)
      [ "$force" -eq 1 ] ||
        finish "$EXIT_USAGE" "機器 $node_id（$dev_name）には $tag がありません。配った鯖ではないかもしれないので消しません（本当に消すなら --force）"
      ;;
  esac
  delete_device "$node_id"
  out DEVICE_DELETED "$node_id"
  out RESULT "ok"
  finish "$EXIT_OK"
}

sub=apply
case "${1:-}" in
  apply | status | unexpose | cleanup) sub=$1; shift ;;
  mint-key) sub=mint_key; shift ;;
  remove-device) sub=remove_device; shift ;;
  -h | --help) usage; exit 0 ;;
esac
"cmd_$sub" "$@"
