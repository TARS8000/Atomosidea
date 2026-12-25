#!/bin/sh
# ID 鯖の nginx（frontend/nginx.id.conf）の試験：作品の API が空・404・403 になり、作品鯖の作品の一覧を外へ出さないことを確かめる。
# 使い方（リポジトリの直下で）：sudo sh frontend/test/nginx-id-test.sh
# nginx はネットワークに出ない（--network none）。確かめは curl のイメージを同じネットワークの中で動かす。upstream の名前は 127.0.0.1 に向ける（相手はいないので、通ると 502 になる）。
set -eu
cd "$(dirname "$0")/../.."
tag=atm-nginx-id-test:local
name=atm-nginx-id-test-$$
docker build -q --network host --target nginx -t "$tag" frontend >/dev/null
cleanup() { docker rm -f "$name" >/dev/null 2>&1 || true; docker rmi "$tag" >/dev/null 2>&1 || true; }
trap cleanup EXIT
docker run -d --name "$name" --network none \
  --add-host auth-service:127.0.0.1 --add-host frontend-web:127.0.0.1 --add-host aurora-core:127.0.0.1 --add-host aurora-edge:127.0.0.1 \
  -v "$PWD/frontend/nginx.id.conf:/etc/nginx/nginx.conf:ro" "$tag" >/dev/null
sleep 1
docker exec "$name" nginx -t -q

fail=0
curl=curlimages/curl:latest
# expect <期待するコード> <メソッド> <パス>
expect() {
  got=$(docker run --rm --network "container:$name" "$curl" -s -o /dev/null -w '%{http_code}' -X "$2" "http://127.0.0.1$3" || true)
  if [ "$got" = "$1" ]; then echo "ok   $1 $2 $3"; else echo "FAIL $2 $3: $got（期待 $1）"; fail=1; fi
}

# 作品鯖の core が読む一覧は空（200）
for p in /api/videos /api/games /api/static-sites /api/music /api/teams /api/teams/x/content '/api/videos?x=1'; do
  expect 200 GET "$p"
done
# 作品の詳細・ほかの作品の API は 404、書き込みは 403
for p in /api/videos/1 /api/profile/me /api/mypage/x; do expect 404 GET "$p"; done
expect 403 POST /api/videos
# Aurora-Link：ほかの鯖の作品（peers/）と、全部の鯖の作品をまとめる一覧は通さない
for p in /api/aurora/peers/x/videos /api/aurora/videos /api/aurora/games /api/aurora/static-sites \
         /api/aurora/music /api/aurora/teams /api/aurora/videos/ '/api/aurora/videos?q=a' '/api/aurora/teams?limit=5'; do
  expect 404 GET "$p"
done
# ID 鯖で要る口は core へ通る（相手がいないので 502）
for p in /api/aurora/status /api/aurora/peers /api/aurora/admin/peers; do expect 502 GET "$p"; done
# Aurora-Link の WebSocket の道（Docs/AuroraLink.md 4.3.1）は aurora-edge へ通る（相手がいないので 502）。ほかの /aurora-link/ は画面へ
expect 502 GET /aurora-link/v1/tunnel

[ "$fail" = 0 ] && echo "すべて通りました" || { echo "失敗があります"; exit 1; }
