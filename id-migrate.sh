#!/bin/sh
# 今あるアカウントを ID 鯖へまとめて移す（Mac / Linux。Docs/AuroraLoginIdServer.md 4.3、手順は Docs/Auth.md の「ID 鯖へまとめて移す」）。
# 動いている auth-service のコンテナの中で、auth-service の id-migrate を動かす（DB・鍵・profile-service への道は本体と同じ）。
#
#   ./id-migrate.sh dry-run                          本番：運ぶ人数と、表示名が変わる人の一覧を出す（何も書かない）
#   ./id-migrate.sh export FILE                      本番：一般ユーザーを書き出す（暗号化した 1 ファイル。メンテナンス中に）
#   ./id-migrate.sh import FILE                      ID 鯖：空の DB を確かめ、1 つのトランザクションで入れる
#   ./id-migrate.sh rewrite FILE --id-node NODE_ID   本番：ID 鯖にひもづいたアカウントに書き換え、ログインを全部切る
#   ./id-migrate.sh unimport FILE                    ID 鯖：取り込みを取り消す（本番を restore.sh --accounts-only で戻したとき）
#   --pass PASSFILE                                  合言葉のファイル（1 行目。12 文字以上。backup.sh とは別のもの）
#                                                    無ければ環境変数 ID_MIGRATE_PASSPHRASE_FILE
#
# 運ぶファイルには、パスワードのハッシュと 2 段階認証の秘密が入る。ID 鯖に入れたら、本番・ID 鯖・途中の置き場から
# shred -u で消す。合言葉・ファイルの中身は表示しない。
# 終わりの番号：0 できた／1 失敗（トランザクションは戻る）／3 何も変える前に止めた
set -eu
cd "$(dirname "$0")"
umask 077

usage() {
  sed -n '2,16p' "$0" | sed 's/^# \{0,1\}//'
}

die() {
  echo "id-migrate: エラー: $*" >&2
  exit 1
}

[ $# -ge 1 ] || { usage >&2; exit 2; }
cmd=$1
shift
file=""
node=""
pass=${ID_MIGRATE_PASSPHRASE_FILE:-}
while [ $# -gt 0 ]; do
  case "$1" in
    --pass) [ $# -ge 2 ] || die "--pass の後に合言葉のファイルを書いてください。"; pass=$2; shift ;;
    --id-node) [ $# -ge 2 ] || die "--id-node の後に ID 鯖のノード ID を書いてください。"; node=$2; shift ;;
    -h | --help) usage; exit 0 ;;
    -*) echo "id-migrate: 知らない引数です: $1" >&2; usage >&2; exit 2 ;;
    *) [ -z "$file" ] || die "ファイルは 1 つだけ書いてください。"; file=$1 ;;
  esac
  shift
done

command -v docker >/dev/null 2>&1 || die "docker が見つかりません。"
[ -f .env ] || die ".env がありません（鯖のリポジトリで流してください）。"
docker compose ps --status running --services 2>/dev/null | grep -qx auth-service ||
  die "auth-service が動いていません（docker compose up -d auth-service で起こしてから）。"

# 合言葉の 1 行目（改行と CR を落とし、改行を 1 つ付ける）。中身は表示しない
need_pass() {
  [ -n "$pass" ] || die "合言葉のファイルがありません（--pass か、環境変数 ID_MIGRATE_PASSPHRASE_FILE）。"
  [ -f "$pass" ] || die "合言葉のファイル $pass がありません。"
}
pass_line() {
  head -n 1 "$pass" | tr -d '\r\n'
  printf '\n'
}

run() {
  docker compose exec -T auth-service ./main id-migrate "$@"
}

case "$cmd" in
  dry-run)
    run export --dry-run
    ;;
  export)
    [ -n "$file" ] || die "書き出すファイルの名前を書いてください。"
    [ ! -e "$file" ] || die "$file はもうあります（上書きしません）。"
    need_pass
    tmp="$file.part"
    rc=0
    pass_line | run export >"$tmp" || rc=$?
    if [ "$rc" -ne 0 ]; then
      rm -f "$tmp"
      exit "$rc"
    fi
    chmod 600 "$tmp"
    mv "$tmp" "$file"
    echo "id-migrate: $file に書き出しました（600）。ID 鯖へ運び、入れたら両方の機械で shred -u $file で消してください。"
    ;;
  import)
    [ -n "$file" ] || die "運ぶファイルを書いてください。"
    [ -f "$file" ] || die "$file がありません。"
    need_pass
    { pass_line; cat "$file"; } | run import
    echo "id-migrate: 入れました。運んだファイルは shred -u $file で消してください（本番と途中の置き場のものも）。"
    ;;
  unimport)
    [ -n "$file" ] || die "取り込んだファイルを書いてください。"
    [ -f "$file" ] || die "$file がありません。"
    need_pass
    { pass_line; cat "$file"; } | run unimport
    ;;
  rewrite)
    [ -n "$file" ] || die "運ぶファイル（書き出したもの）を書いてください。"
    [ -f "$file" ] || die "$file がありません。"
    [ -n "$node" ] || die "--id-node で ID 鯖のノード ID を渡してください（import の最後に出ます）。"
    need_pass
    { pass_line; cat "$file"; } | run rewrite --id-node "$node"
    ;;
  -h | --help)
    usage
    ;;
  *)
    usage >&2
    exit 2
    ;;
esac
