#!/bin/sh
# Atomosidea の初回セットアップ（Mac / Linux。Windows は setup.bat）。要るのは Docker（Compose v2 込み）だけ。
#
#   ./setup.sh             .env を作る（足りないところを埋める）→ ビルドして起動
#   ./setup.sh --no-start  .env を作るだけ
#   ./setup.sh --yes       何も聞かない（Google の値は環境変数 GOOGLE_CLIENT_ID / GOOGLE_CLIENT_SECRET で渡せる）
#   ./setup.sh --id        ID 鯖（作品を置かない、ログイン専用の鯖）として起こす（compose.id.yml。Docs/AuroraLoginIdServer.md）
#
# 何度実行しても、.env に入っている値は変えない。処理の中身は setup/setup-env.sh（コンテナの中で動く）。
set -eu
cd "$(dirname "$0")"

usage() {
  sed -n '2,9p' "$0" | sed 's/^# \{0,1\}//'
}

start=1
setup_args=""
id_server=0
for a in "$@"; do
  case "$a" in
    --no-start) start=0 ;;
    -y | --yes) setup_args="$setup_args --yes" ;;
    --id)
      setup_args="$setup_args --id"
      id_server=1
      ;;
    -h | --help)
      usage
      exit 0
      ;;
    *)
      echo "setup: 知らない引数です: $a" >&2
      usage >&2
      exit 2
      ;;
  esac
done

die() {
  echo "setup: エラー: $*" >&2
  exit 1
}

command -v docker >/dev/null 2>&1 || die "docker が見つかりません。Docker（Docker Desktop か Docker Engine）を入れてください。"
docker compose version >/dev/null 2>&1 || die "Docker Compose v2（docker compose）が使えません。Docker を新しくしてください。"
if ! docker info >/dev/null 2>&1; then
  die "Docker につながりません。Docker が起動しているか確かめてください（Linux で権限が無いなら、docker グループに入るか sudo ./setup.sh）。"
fi

# .env を自分のファイルとして作る（sudo で動かしたときも、元のユーザーのものにする）
SETUP_UID=${SUDO_UID:-$(id -u)}
SETUP_GID=${SUDO_GID:-$(id -g)}
export SETUP_UID SETUP_GID

tty_flag=""
[ -t 0 ] || tty_flag="-T"

# shellcheck disable=SC2086 # tty_flag・setup_args は空か、空白で区切った決まった語
if ! docker compose -f setup/compose.yml run --rm --quiet-pull $tty_flag setup $setup_args; then
  die ".env を用意できませんでした（上のメッセージを見てください）。"
fi

if [ "$start" -eq 0 ]; then
  echo "setup: .env の用意ができました。起動は docker compose up -d --build"
  [ "$id_server" -eq 0 ] || echo "（ID 鯖：.env の COMPOSE_FILE=compose.id.yml を docker compose が読みます）"
  exit 0
fi

echo
echo "setup: ビルドして起動します（初回は数十分かかることがあります）..."
if ! docker compose up -d --build; then
  echo >&2
  echo "setup: 起動できませんでした。よくある原因:" >&2
  if [ "$id_server" -eq 1 ]; then
    echo "  - 秘密値の確認で止まった → docker compose logs secret-check（どの変数かが出ます。値は出ません）" >&2
  else
    echo "  - 秘密値の確認で止まった → docker logs atmosidea-secret-check（どの変数かが出ます。値は出ません）" >&2
  fi
  echo "  - ポート 3001 がほかで使われている → 使っているものを止める" >&2
  echo "  - docker-compose.yml のネットワークが変わった → docker compose down のあと、もう一度 ./setup.sh" >&2
  exit 1
fi

echo
echo "================================================="
echo " 起動しました: http://localhost:3001"
echo "================================================="
echo "最初の管理者は「新規登録」→「管理者として登録」で作ります。"
echo "そのとき要る管理者コードは .env の ADMIN_REGISTRATION_CODE です。"
if [ "$id_server" -eq 1 ]; then
  echo
  echo "ID 鯖として起こしました。作品鯖とつなぐ手順は Docs/AuroraLoginIdServer.md の 1.5 と Docs/Auth.md の「ID 鯖」にあります。"
  echo "移し終わるまで、一般の人の登録（LOCAL_REGISTRATION_ENABLED）と知らない Google の人（GOOGLE_CREATE_ACCOUNTS）は止めてあります。"
fi
