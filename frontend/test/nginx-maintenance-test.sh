#!/bin/sh
# メンテナンス中の 503（frontend/docker-entrypoint.d/50-maintenance.sh）の試験：合言葉が 32・48・64・128 文字のどれでも
# nginx が起動し（nginx -t も通り）、合言葉のクッキーを持つ人だけが通り、ほかは 503 になることを確かめる。
# 以前は合言葉を map のキーに書いていて、48 文字以上（文書の例の openssl rand -hex 24 も）で nginx が起動しなかった。
# 使い方（リポジトリの直下で）：sudo sh frontend/test/nginx-maintenance-test.sh
# nginx はネットワークに出ない（--network none）。確かめは curl のイメージを同じネットワークの中で動かす。upstream の名前は 127.0.0.1 に向ける（相手はいないので、通ると 502 になる）。
set -eu
cd "$(dirname "$0")/../.."
tag=atm-nginx-maint-test:local
name=atm-nginx-maint-test-$$
docker build -q --network host --target nginx -t "$tag" frontend >/dev/null
cleanup() { docker rm -f "$name" >/dev/null 2>&1 || true; docker rmi "$tag" >/dev/null 2>&1 || true; }
trap cleanup EXIT

hosts=""
for h in auth-service video-upload-api video-worker game-upload-api mypage-service profile-service \
         static-site-upload-api music-api team-service frontend-web minio aurora-core; do
  hosts="$hosts --add-host $h:127.0.0.1"
done

fail=0
curl=curlimages/curl:latest
# expect <期待するコード> <説明> <curl の引数...>
expect() {
  want=$1 what=$2
  shift 2
  got=$(docker run --rm --network "container:$name" "$curl" -s -o /dev/null -w '%{http_code}' "$@" || true)
  if [ "$got" = "$want" ]; then echo "ok   $want $what"; else echo "FAIL $what: $got（期待 $want）"; fail=1; fi
}

# 英数字と - _ の合言葉を n 文字作る（毎回ちがう値。表に出す値ではない）
mktoken() {
  head -c 256 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' | head -c "$1"
}

start() {
  docker rm -f "$name" >/dev/null 2>&1 || true
  # shellcheck disable=SC2086
  docker run -d --name "$name" --network none $hosts \
    -e MAINTENANCE_MODE=true -e MAINTENANCE_BYPASS_TOKEN="$1" "$tag" >/dev/null
  sleep 1
  if [ "$(docker inspect -f '{{.State.Running}}' "$name")" != true ]; then
    echo "FAIL ${#1} 文字：nginx が起動しない"; docker logs "$name" 2>&1 | tail -5; fail=1; return 1
  fi
  if docker exec "$name" nginx -t -q; then echo "ok   ${#1} 文字：起動・nginx -t"; else echo "FAIL ${#1} 文字：nginx -t"; fail=1; return 1; fi
}

for n in 32 48 64 128; do
  tok=$(mktoken "$n")
  [ "${#tok}" = "$n" ] || { echo "FAIL 合言葉を作れない（$n）"; exit 1; }
  start "$tok" || continue
  expect 503 "$n 文字：クッキー無しは 503" http://127.0.0.1/
  expect 503 "$n 文字：クッキー無しは API も 503" http://127.0.0.1/api/auth/me
  expect 503 "$n 文字：違う合言葉は 503" -b "atm_maintenance=$(mktoken "$n")" http://127.0.0.1/
  expect 503 "$n 文字：合言葉の頭だけは 503" -b "atm_maintenance=$(printf '%s' "$tok" | cut -c1-31)" http://127.0.0.1/
  expect 503 "$n 文字：後ろに足したものは 503" -b "atm_maintenance=${tok}x" http://127.0.0.1/
  expect 302 "$n 文字：/__maintenance/<合言葉> でクッキーが付く" "http://127.0.0.1/__maintenance/$tok"
  got=$(docker run --rm --network "container:$name" "$curl" -s -D - -o /dev/null "http://127.0.0.1/__maintenance/$tok" | tr -d '\r' | grep -i '^set-cookie:' || true)
  case "$got" in
    *"atm_maintenance=$tok;"*HttpOnly*SameSite=Strict*) echo "ok   $n 文字：Set-Cookie の形" ;;
    *) echo "FAIL $n 文字：Set-Cookie が違う"; fail=1 ;;
  esac
  # クッキーを持つ人は奥まで通る（相手がいないので 502）
  expect 502 "$n 文字：クッキーがあれば画面へ通る" -b "atm_maintenance=$tok" http://127.0.0.1/
  expect 502 "$n 文字：クッキーがあれば API へ通る" -b "atm_maintenance=$tok" http://127.0.0.1/api/auth/me
  expect 502 "$n 文字：クッキーがあれば Aurora の管理の口へ通る" -b "atm_maintenance=$tok" http://127.0.0.1/api/aurora/admin/status
  expect 503 "$n 文字：クッキー無しで Aurora の管理の口は 503" http://127.0.0.1/api/aurora/admin/status
done

# 形の違う合言葉（31 文字・129 文字・記号・改行入り）は、だれも通さないが nginx は起動する
for bad in "$(mktoken 31)" "$(mktoken 129)" "$(mktoken 40)\"x"; do
  start "$bad" || continue
  expect 503 "形の違う合言葉（${#bad} 文字）：その値のクッキーでも 503" -b "atm_maintenance=$bad" http://127.0.0.1/
done
# 改行入り（正しい 32 文字＋改行＋設定を書き換えようとする行）：起動し、頭の 32 文字のクッキーでも通さない
good=$(mktoken 32)
nl='
'
start "${good}${nl}x\") { set \$atm_maintenance_block 0; } if (\$x = \"" &&
  expect 503 "改行入りの合言葉：頭の 32 文字のクッキーでも 503" -b "atm_maintenance=$good" http://127.0.0.1/ &&
  expect 503 "改行入りの合言葉：/__maintenance/<頭の 32 文字> も 503" "http://127.0.0.1/__maintenance/$good"

[ "$fail" = 0 ] && echo "すべて通りました" || { echo "失敗があります"; exit 1; }
