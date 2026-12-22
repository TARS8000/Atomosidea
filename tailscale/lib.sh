# shellcheck shell=bash
# 変数は読み込む側（setup.sh・run.sh）で使う
# shellcheck disable=SC2034
# tailscale/setup.sh・tailscale/run.sh が読み込む共通の処理（単独では動かさない）。Docs/Tailscale.md
#
# 約束：
#   - 標準出力には機械が読む結果だけを出す（既定 KEY=VALUE、--json なら JSON 1 つ）。人向けの文は標準エラー。
#   - 秘密値（API トークン・OAuth のシークレット・auth key）は変数とファイル（権限 600）にだけ置き、
#     引数（ps に見える）・ログ・画面・リポジトリに出さない。curl へは設定を標準入力で渡す。
#   - 何も聞かない（対話しない）。消すものは --yes が無ければ断る。

# ---- 終了コード（GUI が見る） ----
EXIT_OK=0
EXIT_ERROR=1        # 予期しない失敗（docker compose の失敗など）
EXIT_USAGE=2        # 引数の誤り
EXIT_PREREQ=3       # 前提が足りない（docker・curl・jq が無い、.env が無い、setup がまだ）
EXIT_CREDENTIAL=4   # 秘密値が無い・読めない・権限が緩い・Tailscale に断られた（401/403）
EXIT_NEEDS_HUMAN=5  # API ではできず、人の操作が 1 回要る（HTTPS 証明書の同意・ログインの URL）。NEXT_ACTION を見る
EXIT_TIMEOUT=6      # 待っても状態が揃わなかった

TS_API="https://api.tailscale.com/api/v2"
TS_ADMIN_DNS_URL="https://login.tailscale.com/admin/dns"

# リポジトリの根（このファイルの 1 つ上）
REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
TS_DIR="$REPO_ROOT/tailscale"
STATE_DIR="$TS_DIR/state"           # .gitignore 済み。秘密を置くので 700
SERVE_DIR="$STATE_DIR/serve"        # サイドカーに読み取り専用で渡す（serve.json。秘密ではない）
AUTHKEY_FILE="$STATE_DIR/authkey"   # 参加の 1 回だけ使う auth key（参加したら空にする）
CONFIG_FILE="$STATE_DIR/config.env" # 選んだ設定（秘密ではない）
ENV_FILE="$REPO_ROOT/.env"

DOCKER=${DOCKER:-docker}

# ---- 既定値 ----
DEFAULT_HOSTNAME="atomosidea-web"
DEFAULT_TAG="tag:atomosidea"
DEFAULT_MODE="funnel"
# サイドカーが送る先（ふつうは frontend の nginx）。サイドカーを network_mode: host で動かすホストなどでは
# ATOMOSIDEA_TS_PROXY_TARGET=http://127.0.0.1:<ポート> のように変える（http:// と host:port だけ）
PROXY_TARGET=${ATOMOSIDEA_TS_PROXY_TARGET:-http://frontend:80}

OUTPUT_FORMAT=kv   # kv | json
DRY_RUN=0
QUIET=0
TIMEOUT=180
EXTRA_COMPOSE_FILES=()

_OUT_KEYS=()
_OUT_VALS=()

log() { [ "$QUIET" -eq 1 ] || printf '%s: %s\n' "$PROG" "$*" >&2; }
warn() { printf '%s: 注意: %s\n' "$PROG" "$*" >&2; }

# out KEY VALUE：結果に 1 つ足す（同じ KEY は後のもので上書き）。秘密値を入れない
out() {
  local i
  for i in "${!_OUT_KEYS[@]}"; do
    if [ "${_OUT_KEYS[$i]}" = "$1" ]; then
      _OUT_VALS[i]=$2
      return
    fi
  done
  _OUT_KEYS+=("$1")
  _OUT_VALS+=("$2")
}

# 結果を標準出力へ。KEY=VALUE は値を 1 行にする（改行は空白に）
emit() {
  local i
  if [ "$OUTPUT_FORMAT" = json ]; then
    if command -v jq >/dev/null 2>&1; then
      local args=() expr="{"
      for i in "${!_OUT_KEYS[@]}"; do
        args+=(--arg "k$i" "${_OUT_VALS[$i]}")
        [ "$i" -eq 0 ] || expr+=","
        expr+="\"${_OUT_KEYS[$i]}\":\$k$i"
      done
      expr+="}"
      jq -cn "${args[@]}" "$expr"
    else
      # jq が無いとき（前提の確認で止まった場合など）。\ と " を逃がし、改行・タブなどの制御文字は空白にする
      printf '{'
      for i in "${!_OUT_KEYS[@]}"; do
        [ "$i" -eq 0 ] || printf ','
        printf '"%s":"%s"' "${_OUT_KEYS[$i]}" "$(printf '%s' "${_OUT_VALS[$i]}" | tr '\000-\037\177' ' ' | sed 's/\\/\\\\/g; s/"/\\"/g')"
      done
      printf '}\n'
    fi
  else
    for i in "${!_OUT_KEYS[@]}"; do
      printf '%s=%s\n' "${_OUT_KEYS[$i]}" "$(printf '%s' "${_OUT_VALS[$i]}" | tr '\n' ' ')"
    done
  fi
}

# finish CODE [ERROR]：結果を出して終わる（どの経路でも標準出力に結果を 1 回だけ出す）
_FINISHED=0
finish() {
  local code=$1
  if [ "$_FINISHED" -eq 1 ]; then exit "$code"; fi
  _FINISHED=1
  trap - ERR
  shift || true
  if [ $# -gt 0 ] && [ -n "$1" ]; then
    out ERROR "$1"
    printf '%s: エラー: %s\n' "$PROG" "$1" >&2
  fi
  out EXIT_CODE "$code"
  emit
  exit "$code"
}

die() { finish "$EXIT_ERROR" "$*"; }

# set -e で途中の想定外の失敗（mktemp・mv・jq が JSON でないものを読んだ など）でも、結果の約束を守る。
# 読み込む側で set -E のあとに install_err_trap を呼ぶ。コマンド置換の中で起きたら、親の代入が失敗して親でも出るので、
# 中では標準出力に出さずに終わる（BASH_SUBSHELL で見分ける）
_MAIN_SUBSHELL=0
on_unexpected_error() {
  local rc=$1 line=$2
  if [ "$BASH_SUBSHELL" -ne "$_MAIN_SUBSHELL" ]; then
    exit "$rc"
  fi
  finish "$EXIT_ERROR" "想定外の失敗です（$PROG 行 $line、終了コード $rc）"
}
install_err_trap() {
  _MAIN_SUBSHELL=$BASH_SUBSHELL
  trap 'on_unexpected_error $? $LINENO' ERR
}

# ---- 前提 ----
need_cmd() {
  command -v "$1" >/dev/null 2>&1 || finish "$EXIT_PREREQ" "$1 が見つかりません（$2）"
}

check_docker() {
  [ "$DRY_RUN" -eq 1 ] && return 0
  # shellcheck disable=SC2086 # DOCKER は "sudo docker" のように 2 語のことがある
  $DOCKER compose version >/dev/null 2>&1 || finish "$EXIT_PREREQ" "docker compose（Compose v2）が使えません。DOCKER=\"sudo docker\" で権限を渡すこともできます"
  # shellcheck disable=SC2086
  $DOCKER info >/dev/null 2>&1 || finish "$EXIT_PREREQ" "Docker につながりません（起動しているか・権限があるか。DOCKER=\"sudo docker\" も使えます）"
}

check_env_file() {
  [ -f "$ENV_FILE" ] || finish "$EXIT_PREREQ" ".env がありません。先に ./setup.sh --no-start で作ってください"
}

# ---- 設定（state/config.env。秘密ではない） ----
ensure_state_dir() {
  [ "$DRY_RUN" -eq 1 ] && return 0
  (umask 077 && mkdir -p "$STATE_DIR" "$SERVE_DIR")
  chmod 700 "$STATE_DIR"
  chmod 755 "$SERVE_DIR"
  # compose の secrets は file が無いと起動できないので、空でも置いておく
  if [ ! -f "$AUTHKEY_FILE" ]; then
    (umask 077 && : >"$AUTHKEY_FILE")
  fi
  # サイドカーはケーパビリティなしの root なので、ホストの利用者の 600 のファイルは読めない。
  # ファイルは 644 にし、ほかの利用者からは state/（700）で守る
  chmod 644 "$AUTHKEY_FILE"
}

# config_get KEY：state/config.env の値（無ければ空）
config_get() {
  [ -f "$CONFIG_FILE" ] || return 0
  sed -n "s/^$1=//p" "$CONFIG_FILE" | tail -n 1
}

config_set() {
  [ "$DRY_RUN" -eq 1 ] && return 0
  ensure_state_dir
  local tmp
  tmp=$(mktemp "$STATE_DIR/.config.XXXXXX")
  if [ -f "$CONFIG_FILE" ]; then
    grep -v "^$1=" "$CONFIG_FILE" >"$tmp" || true
  fi
  printf '%s=%s\n' "$1" "$2" >>"$tmp"
  chmod 600 "$tmp"
  mv "$tmp" "$CONFIG_FILE"
}

# ---- .env（秘密値が入っている。値は読まず、決めたキーだけ書き換える） ----
# env_get KEY：.env の KEY の値（APP_URL など秘密でないキーにだけ使う）
env_get() {
  [ -f "$ENV_FILE" ] || return 0
  # APP_URL="…" のように引用符で囲んであっても同じ値として読む
  sed -n "s/^$1=//p" "$ENV_FILE" | tail -n 1 | sed -e 's/^"\(.*\)"$/\1/' -e "s/^'\\(.*\\)'\$/\\1/"
}

# env_has KEY：.env に KEY= の行があるか
env_has() {
  [ -f "$ENV_FILE" ] && grep -q "^$1=" "$ENV_FILE"
}

# env_set KEY VALUE：.env の KEY を書き換える（無ければ足す）。VALUE が空で UNSET=1 なら KEY の行を消す。
# 持ち主・権限を残すため中身だけ書き換える。その前に state/env.bak（600）へ丸ごと控え、
# 書き換えの途中で失敗したら控えから戻す（.env には秘密値が全部入っているので、切れたまま残さない）。
# 書き換えが済んだら控えは消す（秘密値の古い複製を残さない。失敗したときだけ残る）
env_set() {
  local key=$1 value=$2 unset=${3:-0} tmp
  if [ "$DRY_RUN" -eq 1 ]; then
    if [ "$unset" = 1 ]; then log "(dry-run) .env の $key の行を消す"; else log "(dry-run) .env の $key を $value にする"; fi
    return 0
  fi
  ensure_state_dir
  (umask 077 && cp "$ENV_FILE" "$STATE_DIR/env.bak")
  chmod 600 "$STATE_DIR/env.bak"
  tmp=$(mktemp "$STATE_DIR/.env.XXXXXX")
  chmod 600 "$tmp"
  awk -v k="$key" -v v="$value" -v u="$unset" '
    BEGIN { done = 0 }
    index($0, k "=") == 1 { if (!done && u != 1) { print k "=" v }; done = 1; next }
    { print }
    END { if (!done && u != 1) print k "=" v }
  ' "$ENV_FILE" >"$tmp"
  if ! cat "$tmp" >"$ENV_FILE"; then
    cat "$STATE_DIR/env.bak" >"$ENV_FILE" || true
    rm -f "$tmp"
    finish "$EXIT_ERROR" ".env を書き換えられませんでした（元に戻しました。控え：$STATE_DIR/env.bak。確かめたら消してください）"
  fi
  rm -f "$tmp" "$STATE_DIR/env.bak"
}

# APP_URL を Tailscale の URL にする前に、元の値（か、キーが無かったこと）を 1 回だけ覚える。
# 元の値が空（APP_URL=）でも覚えたことが分かるよう PREV_APP_URL_SET=1 を付ける
remember_prev_app_url() {
  [ "$(config_get PREV_APP_URL_SET)" = 1 ] && return 0
  [ -n "$(config_get PREV_APP_URL)" ] && return 0
  [ "$(config_get PREV_APP_URL_ABSENT)" = 1 ] && return 0
  if env_has APP_URL; then
    config_set PREV_APP_URL "$(env_get APP_URL)"
    config_set PREV_APP_URL_SET 1
  else
    config_set PREV_APP_URL_ABSENT 1
  fi
}

# set_app_url URL：.env の APP_URL を URL にし、何を書いたかを覚える（cleanup は、今の値がこれのときだけ戻す）
set_app_url() {
  remember_prev_app_url
  env_set APP_URL "$1"
  config_set TS_APP_URL "$1"
}

# ---- 名前の確かめ ----
# Tailscale のホスト名（MagicDNS の先頭のラベル）。nginx の server_name との食い違いも避ける：
#   - ちょうど 10 文字の英小文字・数字だけ → 利用者のゲーム・静的サイトの server（<10 文字>.<なにか>）に取られる
#   - g- / s- で始まる → Aurora-Link のアプリのホストの形に近いので避ける
validate_hostname() {
  local h=$1
  case "$h" in
    '' | -* | *- | *[!a-z0-9-]*) return 1 ;;
    g-* | s-*) return 1 ;;
  esac
  [ "${#h}" -le 63 ] || return 1
  if printf '%s' "$h" | grep -Eq '^[a-z0-9]{10}$'; then
    return 1
  fi
  return 0
}

validate_proxy_target() {
  printf '%s' "$PROXY_TARGET" | grep -Eq '^http://[A-Za-z0-9.-]+:[0-9]{1,5}$'
}

validate_tag() {
  printf '%s' "$1" | grep -Eq '^tag:[a-z0-9]([a-z0-9-]{0,48}[a-z0-9])?$'
}

# ---- 秘密値の読み込み ----
# file_mode PATH：8 進の権限（GNU / BSD の stat）
file_mode() {
  stat -c '%a' "$1" 2>/dev/null || stat -f '%Lp' "$1" 2>/dev/null
}

# read_secret_file PATH VAR：中身（前後の空白は落とす）を変数 VAR に入れる。- は標準入力。
# グループ・ほかの人が読めるファイルは断る（ssh の鍵と同じ考え）。
# $(...) の中で呼ぶと finish がサブシェルで終わって結果が出ないので、必ずこの形で呼ぶ
read_secret_file() {
  local path=$1 var=$2 mode value
  if [ "$path" = "-" ]; then
    value=$(tr -d ' \t\r\n')
  else
    [ -f "$path" ] || finish "$EXIT_CREDENTIAL" "秘密値のファイルがありません: $path"
    mode=$(file_mode "$path")
    case "$mode" in
      600 | 400 | 700 | 500) ;;
      *) finish "$EXIT_CREDENTIAL" "秘密値のファイルの権限が緩すぎます（$mode）: $path（chmod 600 にしてください）" ;;
    esac
    [ -r "$path" ] || finish "$EXIT_CREDENTIAL" "秘密値のファイルを読めません: $path"
    value=$(tr -d ' \t\r\n' <"$path")
  fi
  [ -n "$value" ] || finish "$EXIT_CREDENTIAL" "秘密値のファイルが空です: $path"
  printf -v "$var" '%s' "$value"
}

# ---- docker compose ----
compose_files() {
  local files=(-f "$REPO_ROOT/docker-compose.yml" -f "$TS_DIR/compose.tailscale.yml")
  if [ "$(config_get AURORA_TCP)" = 1 ]; then
    files+=(-f "$TS_DIR/compose.tailscale-aurora.yml")
  fi
  local f
  for f in "${EXTRA_COMPOSE_FILES[@]+"${EXTRA_COMPOSE_FILES[@]}"}"; do
    files+=(-f "$f")
  done
  printf '%s\n' "${files[@]}"
}

# compose ARGS...：本体の docker-compose.yml にサイドカーの override を重ねて動かす
compose() {
  local files=() line
  while IFS= read -r line; do files+=("$line"); done < <(compose_files)
  if [ "$DRY_RUN" -eq 1 ]; then
    log "(dry-run) $DOCKER compose --project-directory $REPO_ROOT ${files[*]} $*"
    return 0
  fi
  # サイドカーの設定（秘密ではない）。参加の 1 回だけ ATOMOSIDEA_TS_AUTHKEY_REF を付ける（setup.sh）
  local tags hostname
  tags=$(config_get TAGS)
  hostname=$(config_get HOSTNAME)
  local envs=(
    "ATOMOSIDEA_TS_HOSTNAME=${hostname:-$DEFAULT_HOSTNAME}"
    "ATOMOSIDEA_TS_EXTRA_ARGS=${tags:+--advertise-tags=$tags}"
    "ATOMOSIDEA_TS_AUTHKEY_REF=${ATOMOSIDEA_TS_AUTHKEY_REF:-}"
  )
  # DOCKER="sudo docker" のとき、sudo は環境変数を落とすので env で渡す（値は秘密ではない。鍵はファイルの場所だけ）
  local dk=()
  read -r -a dk <<<"$DOCKER"
  if [ "${dk[0]}" = sudo ]; then
    sudo env "${envs[@]}" "${dk[@]:1}" compose --project-directory "$REPO_ROOT" "${files[@]}" "$@"
  else
    env "${envs[@]}" "${dk[@]}" compose --project-directory "$REPO_ROOT" "${files[@]}" "$@"
  fi
}

# ts_cli ARGS...：サイドカーの中の tailscale CLI
ts_cli() {
  compose exec -T tailscale tailscale "$@"
}

sidecar_running() {
  [ "$DRY_RUN" -eq 1 ] && return 1
  local id
  id=$(compose ps -q --status running tailscale 2>/dev/null || true)
  [ -n "$id" ]
}

# ts_status_json：tailscale status --json（動いていなければ空）
ts_status_json() {
  sidecar_running || return 0
  ts_cli status --json 2>/dev/null || true
}

# ---- serve.json（公開のしかた。秘密ではない） ----
# write_serve_config MODE [AURORA_TCP]
#   funnel：443 をインターネットへ（Tailscale Funnel）
#   serve ：443 を tailnet の中だけへ
#   off   ：何も出さない（サイドカーは tailnet に残る）
# AURORA_TCP=1 なら、tailnet の中だけに TCP 7443 → aurora-edge:7443 を足す（Funnel には出さない。出せない）
write_serve_config() {
  local mode=$1 aurora=${2:-0} funnel=false tcp
  [ "$mode" = funnel ] && funnel=true
  if [ "$DRY_RUN" -eq 1 ]; then
    log "(dry-run) $SERVE_DIR/serve.json を mode=$mode aurora_tcp=$aurora で書く"
    return 0
  fi
  ensure_state_dir
  if [ "$mode" = off ]; then
    tcp=''
    if [ "$aurora" = 1 ]; then
      tcp='"7443":{"TCPForward":"aurora-edge:7443"}'
    fi
    printf '{"TCP":{%s}}\n' "$tcp" >"$SERVE_DIR/serve.json.tmp"
  else
    tcp='"443":{"HTTPS":true}'
    if [ "$aurora" = 1 ]; then
      tcp="$tcp,\"7443\":{\"TCPForward\":\"aurora-edge:7443\"}"
    fi
    # ${TS_CERT_DOMAIN} はサイドカー（containerboot）が自分の名前に置き換える
    # shellcheck disable=SC2016
    printf '{"TCP":{%s},"Web":{"${TS_CERT_DOMAIN}:443":{"Handlers":{"/":{"Proxy":"%s"}}}},"AllowFunnel":{"${TS_CERT_DOMAIN}:443":%s}}\n' \
      "$tcp" "$PROXY_TARGET" "$funnel" >"$SERVE_DIR/serve.json.tmp"
  fi
  chmod 644 "$SERVE_DIR/serve.json.tmp"
  mv "$SERVE_DIR/serve.json.tmp" "$SERVE_DIR/serve.json"
}

# serve_file_level：今の serve.json が出している範囲（off / tailnet / funnel）。読めなければ広いほうに見る
serve_file_level() {
  local f="$SERVE_DIR/serve.json"
  if [ ! -f "$f" ]; then printf 'off'; return 0; fi
  jq -r 'if ((.AllowFunnel // {}) | to_entries | any(.value == true)) then "funnel"
         elif ((.Web // {}) | length > 0) then "tailnet" else "off" end' "$f" 2>/dev/null || printf 'funnel'
}

# serve_file_aurora：今の serve.json が TCP 7443 を出しているか（1 / 0）。読めなければ 1 に見る
serve_file_aurora() {
  local f="$SERVE_DIR/serve.json"
  if [ ! -f "$f" ]; then printf '0'; return 0; fi
  jq -r 'if ((.TCP // {}) | has("7443")) then "1" else "0" end' "$f" 2>/dev/null || printf '1'
}

# out_public：今の serve.json から PUBLIC（off / tailnet / funnel）を結果に入れる（途中で止まったときも出るように）
out_public() {
  out PUBLIC "$(serve_file_level)"
}

# narrow_exposure MODE AURORA：新しい mode・aurora が今より狭いところは、確かめを待たずにすぐ狭める。
# 広げるのは確かめが通ってから（呼ぶ側が最後に write_serve_config する）。PUBLIC も出す
narrow_exposure() {
  local mode=$1 aurora=$2 cur cur_aurora cur_rank new_rank rank tmode taurora
  cur=$(serve_file_level)
  cur_aurora=$(serve_file_aurora)
  case "$cur" in off) cur_rank=0 ;; tailnet) cur_rank=1 ;; *) cur_rank=2 ;; esac
  case "$mode" in off) new_rank=0 ;; serve) new_rank=1 ;; *) new_rank=2 ;; esac
  rank=$cur_rank
  [ "$new_rank" -lt "$rank" ] && rank=$new_rank
  taurora=$cur_aurora
  [ "$aurora" = 1 ] || taurora=0
  if [ "$rank" -ne "$cur_rank" ] || [ "$taurora" != "$cur_aurora" ]; then
    case "$rank" in 0) tmode=off ;; 1) tmode=serve ;; *) tmode=funnel ;; esac
    write_serve_config "$tmode" "$taurora"
    log "公開の範囲を先に狭めました（$cur → $tmode、TCP 7443: $cur_aurora → $taurora）"
  fi
  out_public
}

# remember_node：参加したノードの ID と名前を覚える（機器を消すときは、この ID のものだけを消す）
remember_node() {
  local id dns
  id=$(printf '%s' "$TS_STATE_JSON" | jq -r '.Self.ID // empty' 2>/dev/null || true)
  dns=$(ts_dns_name 2>/dev/null || true)
  [ -n "$id" ] && config_set NODE_ID "$id"
  [ -n "$dns" ] && config_set DNS_NAME "$dns"
  [ -n "$id" ] && out NODE_ID "$id"
  return 0
}

# check_name_taken HOSTNAME：tailnet に同じ名前の機器がすでにあると、Tailscale は -1 などを付けた別の名前にする
# （ほかの機器を消したり乗っ取ったりはしない）。そうなったら知らせる
check_name_taken() {
  local want=$1 dns label
  dns=$(ts_dns_name)
  label=${dns%%.*}
  if [ -n "$label" ] && [ "$label" != "$want" ]; then
    out NAME_TAKEN 1
    out REQUESTED_HOSTNAME "$want"
    warn "tailnet に $want という名前の機器がすでにあるので、この鯖は $label になりました（ほかの機器には触れていません）。名前を変えるなら --hostname と --rejoin"
  fi
}

# wait_running：サイドカーが tailnet に入る（BackendState=Running）まで待つ。
# 戻り値 0：Running、10：ログインが要る（TS_AUTH_URL に URL）、1：時間切れ
TS_STATE_JSON=""
TS_AUTH_URL=""
wait_running() {
  local deadline state
  deadline=$(($(date +%s) + TIMEOUT))
  while :; do
    TS_STATE_JSON=$(ts_status_json)
    state=$(printf '%s' "$TS_STATE_JSON" | jq -r '.BackendState // empty' 2>/dev/null || true)
    case "$state" in
      Running) return 0 ;;
      NeedsLogin)
        TS_AUTH_URL=$(printf '%s' "$TS_STATE_JSON" | jq -r '.AuthURL // empty' 2>/dev/null || true)
        [ -n "$TS_AUTH_URL" ] && return 10
        ;;
    esac
    [ "$(date +%s)" -lt "$deadline" ] || return 1
    sleep 3
  done
}

# 状態の JSON から値を取り出す（wait_running のあと）
ts_dns_name() { printf '%s' "$TS_STATE_JSON" | jq -r '.Self.DNSName // empty | rtrimstr(".")'; }
ts_ipv4() { printf '%s' "$TS_STATE_JSON" | jq -r '[.Self.TailscaleIPs[]? | select(test("^[0-9.]+$"))][0] // empty'; }
ts_https_ok() { printf '%s' "$TS_STATE_JSON" | jq -e '(.CertDomains // []) | length > 0' >/dev/null 2>&1; }
# funnel の nodeAttr が付いているか：yes / no / unknown（古い版で CapMap が無い）
ts_funnel_attr() {
  printf '%s' "$TS_STATE_JSON" | jq -r '
    if (.Self.CapMap // null) == null then "unknown"
    elif (.Self.CapMap | keys | any(. == "funnel" or . == "https://tailscale.com/cap/funnel")) then "yes"
    else "no" end' 2>/dev/null || printf 'unknown'
}

# usage：スクリプトの先頭のコメント（2 行目から、コメントでない行の手前まで）を出す
print_usage() {
  awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$1"
}

# project_name：compose のプロジェクト名（ボリューム・ネットワークの名前の頭）
project_name() {
  compose config --format json 2>/dev/null | jq -r '.name // empty' 2>/dev/null || true
}

# 共通の引数（両方のスクリプトで同じ）。読んだら 0、知らなければ 1
SHIFT_N=0
parse_common_arg() {
  SHIFT_N=1
  case "$1" in
    --json) OUTPUT_FORMAT=json ;;
    --dry-run) DRY_RUN=1 ;;
    -q | --quiet) QUIET=1 ;;
    --timeout)
      [ $# -ge 2 ] || finish "$EXIT_USAGE" "--timeout には秒数が要ります"
      case "$2" in '' | *[!0-9]*) finish "$EXIT_USAGE" "--timeout は秒数（整数）です" ;; esac
      TIMEOUT=$2
      SHIFT_N=2
      ;;
    --compose-file)
      [ $# -ge 2 ] || finish "$EXIT_USAGE" "--compose-file にはファイルが要ります"
      [ -f "$2" ] || finish "$EXIT_USAGE" "--compose-file のファイルがありません: $2"
      EXTRA_COMPOSE_FILES+=("$(cd "$(dirname "$2")" && pwd)/$(basename "$2")")
      SHIFT_N=2
      ;;
    *) return 1 ;;
  esac
  return 0
}
