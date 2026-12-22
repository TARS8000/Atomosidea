#!/usr/bin/env bash
# Atomosidea を起動し、Tailscale で公開する（Mac / Linux）。先に tailscale/setup.sh を 1 回流しておく。Docs/Tailscale.md
#
#   tailscale/run.sh [オプション]
#
#   --mode funnel|serve   公開のしかた（既定は前回 setup・run で選んだもの。選ぶと覚える）。funnel＝インターネット、serve＝tailnet の中だけ
#   --build               docker compose up に --build を付ける（コードを変えたあと）
#   --no-app              Atomosidea 本体は起動せず、サイドカーと公開だけ整える
#   --no-env              .env の APP_URL を書き換えない（名前が変わっていても）
#   --aurora-tcp / --no-aurora-tcp   Aurora-Link の TCP 7443 を tailnet の中に出すか（既定は setup で選んだもの）
# 共通：--json、--dry-run、--timeout 秒（既定 180）、-q、--compose-file PATH（さらに重ねる。試しの環境など）
#
# すること：serve.json を書く → サイドカーを起動して tailnet に入るのを待つ → 名前から APP_URL を合わせる →
#           docker compose up -d（.env の COMPOSE_PROFILES もそのまま効く。aurora なら Aurora-Link も）→
#           サイドカーから frontend に届くのを確かめる → ここで初めて公開する（serve.json）→ URL を出す
#           途中（HTTPS・nodeAttr・frontend の確かめ）で止まったら、公開の範囲は前のまま（初めてなら閉じたまま）。
#           ただし狭める変更（funnel → serve、7443 をやめる）は、確かめを待たずに最初に効かせる。結果の PUBLIC が今の範囲
# 本体を素の docker compose up -d で起動し直しても、frontend は tailscale-net に入ったまま（docker-compose.yml で入れている）
# 終了コードは setup.sh と同じ（0 成功、3 setup がまだ、5 人の操作が要る、6 時間切れ…）
set -euo pipefail
PROG="tailscale/run"
# shellcheck source=tailscale/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

usage() { print_usage "$0"; }
set -E
install_err_trap

mode="" build=0 app=1 write_env=1 aurora=""
while [ $# -gt 0 ]; do
  if parse_common_arg "$@"; then shift "$SHIFT_N"; continue; fi
  case "$1" in
    --mode) mode=${2:-}; shift 2 || finish "$EXIT_USAGE" "--mode には funnel か serve" ;;
    --build) build=1; shift ;;
    --no-app) app=0; shift ;;
    --no-env) write_env=0; shift ;;
    --aurora-tcp) aurora=1; shift ;;
    --no-aurora-tcp) aurora=0; shift ;;
    -h | --help) usage; exit 0 ;;
    *) finish "$EXIT_USAGE" "知らない引数です: $1" ;;
  esac
done

need_cmd jq "JSON を読むのに使います（例 sudo apt install jq）"
check_docker
check_env_file
validate_proxy_target || finish "$EXIT_USAGE" "ATOMOSIDEA_TS_PROXY_TARGET の形が違います（http://host:port）"

if [ "$(config_get JOINED)" != 1 ] && [ "$DRY_RUN" -eq 0 ]; then
  out NEXT_ACTION "run_setup"
  finish "$EXIT_PREREQ" "まだ tailnet に入っていません。先に tailscale/setup.sh を流してください"
fi

mode=${mode:-$(config_get MODE)}
mode=${mode:-$DEFAULT_MODE}
case "$mode" in funnel | serve) ;; *) finish "$EXIT_USAGE" "--mode は funnel か serve です" ;; esac
# 選んだ mode を覚える（次の run.sh --build で、黙ってインターネットに戻らないように）
config_set MODE "$mode"
if [ -n "$aurora" ]; then config_set AURORA_TCP "$aurora"; fi
aurora=$(config_get AURORA_TCP)
aurora=${aurora:-0}
out MODE "$mode"
out AURORA_TCP "$aurora"

# 1) サイドカー。広げるのは確かめが全部通ってから（初めてなら閉じたまま）。狭めるのは今すぐ
ensure_state_dir
[ -f "$SERVE_DIR/serve.json" ] || write_serve_config off 0
narrow_exposure "$mode" "$aurora"
export ATOMOSIDEA_TS_AUTHKEY_REF=""
compose up -d --no-deps tailscale >&2 || die "サイドカーを起動できませんでした"

if [ "$DRY_RUN" -eq 1 ]; then
  log "(dry-run) tailnet に入るのを待ち、APP_URL を合わせて docker compose up -d（--build: $build）"
  [ "$app" -eq 1 ] && compose up -d >&2
  out RESULT "dry_run"
  finish "$EXIT_OK"
fi

rc=0
wait_running || rc=$?
if [ "$rc" -eq 10 ]; then
  out AUTH_URL "$TS_AUTH_URL"
  out NEXT_ACTION "run_setup"
  finish "$EXIT_NEEDS_HUMAN" "サイドカーが tailnet から外れています（ノードの鍵が消えた・失効した）。tailscale/setup.sh を流し直してください"
elif [ "$rc" -ne 0 ]; then
  finish "$EXIT_TIMEOUT" "サイドカーが tailnet に入りませんでした（docker logs atmosidea-tailscale を見てください。コンテナから外へ出られないホスト（Docker の iptables を切っている等）なら Docs/Tailscale.md「コンテナから外へ出られないホスト」）"
fi

remember_node
check_name_taken "$(config_get HOSTNAME)"
dns=$(ts_dns_name)
ip=$(ts_ipv4)
out DNS_NAME "$dns"
out TAILSCALE_IP "$ip"
out URL "https://$dns/"
if ! ts_https_ok; then
  out NEXT_ACTION "enable_https_in_admin_console"
  out NEXT_ACTION_URL "$TS_ADMIN_DNS_URL"
  finish "$EXIT_NEEDS_HUMAN" "この tailnet では HTTPS 証明書が無効です（tailscale/setup.sh の案内を見てください）"
fi
if [ "$mode" = funnel ] && [ "$(ts_funnel_attr)" = no ]; then
  out NEXT_ACTION "run_setup_with_api_credentials"
  finish "$EXIT_NEEDS_HUMAN" "このノードに Funnel の nodeAttr がありません。API の秘密値を付けて tailscale/setup.sh --mode funnel を流してください"
fi

# 2) APP_URL を名前に合わせる（名前が変わったとき・初めてのとき）
app_url="https://$dns"
cur=$(env_get APP_URL)
out APP_URL "$app_url"
if [ "$cur" != "$app_url" ]; then
  if [ "$write_env" -eq 1 ]; then
    set_app_url "$app_url"
    out ENV_UPDATED "APP_URL"
    log ".env の APP_URL を $app_url にしました"
  else
    warn ".env の APP_URL（$cur）が公開の名前と違います"
  fi
fi

# 3) 本体を起動（APP_URL が変わったコンテナは compose が作り直す）
if [ "$app" -eq 1 ]; then
  up_args=(up -d)
  [ "$build" -eq 1 ] && up_args+=(--build)
  log "Atomosidea を起動します（docker compose ${up_args[*]}）"
  compose "${up_args[@]}" >&2 || finish "$EXIT_ERROR" "Atomosidea を起動できませんでした（秘密値の確認なら docker logs atmosidea-secret-check）"
fi

# 4) サイドカーから frontend に届くか（届くまで待つ）
deadline=$(($(date +%s) + TIMEOUT))
until compose exec -T tailscale wget -q -O /dev/null -T 5 "$PROXY_TARGET/" >/dev/null 2>&1; do
  if [ "$(date +%s)" -ge "$deadline" ]; then
    out FRONTEND_REACHABLE "no"
    finish "$EXIT_TIMEOUT" "サイドカーから frontend（nginx）に届きません（docker compose ps で frontend を見てください）"
  fi
  sleep 3
done
out FRONTEND_REACHABLE "yes"
# 5) ここで公開する
write_serve_config "$mode" "$aurora"
config_set EXPOSED 1
if [ "$mode" = funnel ]; then out PUBLIC "funnel"; else out PUBLIC "tailnet"; fi
[ "$aurora" = 1 ] && [ -n "$ip" ] && out AURORA_PUBLIC_ENDPOINT_SUGGESTION "tcp://$ip:7443"
out RESULT "ok"
if [ "$mode" = funnel ]; then
  log "公開しました: https://$dns/ （インターネットから。DNS の反映に数分かかることがあります）"
else
  log "公開しました: https://$dns/ （tailnet の中だけ）"
fi
finish "$EXIT_OK"
