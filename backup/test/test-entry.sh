#!/bin/sh
# backup.sh・restore.sh（入口）の試験。Docker だけ要る（Linux で docker が sudo なら sudo sh backup/test/test-entry.sh）。
#
# このリポジトリを一時ディレクトリに 2 つ写し（取る側 src・戻す側 dst）、それぞれ別の compose のプロジェクトにする。
# ネットワークとコンテナの名前は、各ディレクトリの override で全部替える（同じ機械のほかの環境に触れないように）。
# override は .env の COMPOSE_FILE で読ませ、環境変数では渡さない。次を確かめる：
#   - lib.sh が COMPOSE_FILE（環境変数・.env）と docker-compose.override.yml を docker compose と同じ順で読む
#   - backup.sh が .env の COMPOSE_FILE を使い、この環境の DB にだけつなぐ（つないだ IP がそのコンテナのもの）
#   - 間違った compose のファイルで、同じ名前（auth-db）の別の DB に届くときは止まる
#   - 戻した .env のプロジェクト名が、動いている元の環境のものなら、restore.sh は何も変えずに止まり、.env を消す
#   - 別のプロジェクト名なら、空の機械に戻せる（行数・記録）。restore.sh --check が記録を書く
# 終わったら、作ったコンテナ・ネットワーク・ボリューム・一時ディレクトリを全部消す。
#
# BKE_SUBNET=10.242 のように渡すと、ネットワークを 10.242.N.0/24 と 10.243.N.0/24 に置く（渡さなければ Docker が選ぶ）。
set -eu
repo=$(cd "$(dirname "$0")/../.." && pwd)
P=bke$$
T=$(mktemp -d)
chmod 700 "$T"
fails=0
ok() { echo "ok   - $*"; }
ng() {
  echo "FAIL - $*"
  fails=$((fails + 1))
}

down() { # ディレクトリ プロジェクト
  [ -f "$1/.env" ] || return 0
  (cd "$1" && COMPOSE_PROJECT_NAME=$2 docker compose --profile backup down -v --remove-orphans >/dev/null 2>&1) || true
}
cleanup() {
  down "$T/src" "$P-src"
  down "$T/dst" "$P-dst"
  docker rm -fv "$P-decoy" "$P-mon" "$P-other-db" >/dev/null 2>&1 || true
  docker network rm "$P-decoy-net" >/dev/null 2>&1 || true
  docker volume rm "$P-src_aurora_edge_data" "$P-dst_aurora_edge_data" >/dev/null 2>&1 || true
  rm -rf "$T"
}
trap cleanup EXIT

# ---- lib.sh：compose のファイルの並び（docker は要らない）
mkdir -p "$T/lib" && cd "$T/lib"
: >docker-compose.yml
. "$repo/backup/lib.sh"
# shellcheck disable=SC2163 # 「名前=値」を export する
files() { (unset COMPOSE_FILE COMPOSE_PATH_SEPARATOR; [ $# -eq 0 ] || export "$@"; use_backup_compose; echo "$COMPOSE_FILE"); }
[ "$(files)" = "docker-compose.yml:backup/compose.yml" ] && ok "既定は docker-compose.yml" || ng "既定は docker-compose.yml（$(files)）"
: >docker-compose.override.yml
[ "$(files)" = "docker-compose.yml:docker-compose.override.yml:backup/compose.yml" ] &&
  ok "docker-compose.override.yml を足す" || ng "docker-compose.override.yml を足す（$(files)）"
printf 'COMPOSE_FILE=a.yml;b.yml\nCOMPOSE_PATH_SEPARATOR=;\n' >.env
[ "$(files)" = "a.yml;b.yml;backup/compose.yml" ] && ok ".env の COMPOSE_FILE と区切り" || ng ".env の COMPOSE_FILE と区切り（$(files)）"
[ "$(files COMPOSE_FILE=c.yml COMPOSE_PATH_SEPARATOR=:)" = "c.yml:backup/compose.yml" ] &&
  ok "環境変数の COMPOSE_FILE が先" || ng "環境変数の COMPOSE_FILE が先"
# docker compose と同じく、export・= の前後の空白・引用符・後ろのコメントを読む
for line in 'export COMPOSE_FILE=a.yml:b.yml' 'COMPOSE_FILE = a.yml:b.yml' '  export   COMPOSE_FILE =  "a.yml:b.yml"' "COMPOSE_FILE='a.yml:b.yml' # comment" 'COMPOSE_FILE=a.yml:b.yml   # comment'; do
  printf '%s\n' "$line" >.env
  [ "$(files)" = "a.yml:b.yml:backup/compose.yml" ] && ok ".env の「$line」" || ng ".env の「$line」（$(files)）"
done
rm -f .env
# override は、base の名前に関係なく compose.override.yml → … → docker-compose.override.yaml の順で 1 つ
: >compose.override.yaml
[ "$(files)" = "docker-compose.yml:compose.override.yaml:backup/compose.yml" ] &&
  ok "override を選ぶ順" || ng "override を選ぶ順（$(files)）"
: >compose.yaml
[ "$(files)" = "compose.yaml:compose.override.yaml:backup/compose.yml" ] && ok "base を選ぶ順" || ng "base を選ぶ順（$(files)）"
# Linux では、ここかどうかは文字列そのままで比べる（大文字小文字・区切りをそろえない）
is_here "$(pwd)" && ok "is_here：pwd と同じ" || ng "is_here：pwd と同じ"
! is_here "$(pwd | tr 'a-z' 'A-Z')" && ! is_here "$(pwd)x" && ! is_here 'C:\x' && ok "is_here：Linux では違う文字列は別" ||
  ng "is_here：Linux では違う文字列は別"
# Windows の Git Bash のふり（uname・pwd・docker を差し替える）：pwd は /c/... の形、ラベルは C:\... の形
(
  uname() { echo MINGW64_NT-10.0-19045; }
  pwd() { if [ "${1:-}" = -W ]; then echo "C:/Users/Me/Site"; else echo "/c/Users/Me/Site"; fi; }
  docker() {
    case "$*" in
      "ps -q "*auth-db*) echo c1 ;;
      *project.working_dir*" c1") printf '%s\n' 'c:\users\me\site\' ;;
      *project.config_files*" c1") printf '%s\n' 'C:\Users\Me\Site\docker-compose.yml,C:\Users\Me\Site\x.override.yml' ;;
      "compose config") echo "name: site" ;;
      "ps -a "*service=auth-db*) printf '%s\n' 'C:\Users\Me\Site' 'C:\Users\Me\Other' ;;
      "ps -a "*) : ;;
    esac
  }
  [ "$(default_path_separator)" = ";" ] && ok "Windows：区切りの既定は ;" || ng "Windows：区切りの既定は ;"
  is_here 'C:\Users\me\site\' && ok "Windows：C:\\... と /c/... を同じ場所と見る" || ng "Windows：C:\\... と /c/... を同じ場所と見る"
  ! is_here 'C:\Users\Me\Other' && ok "Windows：別の場所は別" || ng "Windows：別の場所は別"
  [ "$(project_elsewhere site)" = 'C:\Users\Me\Other' ] && ok "Windows：project_elsewhere は別の場所だけ出す" ||
    ng "Windows：project_elsewhere は別の場所だけ出す（$(project_elsewhere site)）"
  [ "$(files)" = 'C:\Users\Me\Site\docker-compose.yml;C:\Users\Me\Site\x.override.yml;backup/compose.yml' ] &&
    ok "Windows：動いている auth-db のラベルを ; でつなぐ" || ng "Windows：動いている auth-db のラベルを ; でつなぐ（$(files)）"
  exit "$fails"
) || fails=$?
cd "$repo"
# 読み方が違うと、下で本体の名前のネットワーク（同じ機械のほかの環境）につないでしまうので、ここで止める
[ "$fails" -eq 0 ] || { echo "lib.sh の試験が通らないので、ここでやめます。"; exit 1; }

# ---- 取る側（src）と戻す側（dst）を作る
copy_repo() {
  mkdir -p "$1"
  git -C "$repo" ls-files -co --exclude-standard -z | (cd "$repo" && xargs -0 tar -cf - --no-recursion 2>/dev/null) | tar -xf - -C "$1"
  rm -f "$1/.env"
}
# 名前の決まったネットワーク・ボリューム・コンテナを、プロジェクトごとの名前にする
write_override() { # ディレクトリ プロジェクト サブネットの番号の頭
  {
    echo "services:"
    for s in secret-check auth-db app-db profile-db team-db db-role-init; do
      printf '  %s:\n    container_name: %s-%s\n    restart: "no"\n' "$s" "$2" "$s"
    done
    echo "networks:"
    i=1
    for n in $(sed -n '/^networks:/,/^[a-z]/s/^  \([a-z-]*\):$/\1/p' "$repo/docker-compose.yml"); do
      printf '  %s:\n    name: %s-%s\n' "$n" "$2" "$n"
      [ -z "$3" ] || printf '    ipam:\n      config:\n        - subnet: %s.%s.0/24\n' "$3" "$i"
      i=$((i + 1))
    done
    printf 'volumes:\n  sfsp_temp_scan:\n    name: %s_sfsp_temp_scan\n' "$2"
  } >"$1/bke.override.yml"
}
sub_src="" sub_dst=""
if [ -n "${BKE_SUBNET:-}" ]; then
  sub_src=$BKE_SUBNET
  sub_dst="${BKE_SUBNET%.*}.$((${BKE_SUBNET#*.} + 1))"
fi
copy_repo "$T/src"
copy_repo "$T/dst"
write_override "$T/src" "$P-src" "$sub_src"
write_override "$T/dst" "$P-dst" "$sub_dst"
# sudo で動かしたときも、setup.sh・backup.sh はファイルを呼んだ人のものにする
chown -R "${SUDO_UID:-$(id -u)}:${SUDO_GID:-$(id -g)}" "$T"
(cd "$T/src" && ./setup.sh --no-start --yes >"$T/setup.log" 2>&1) || { echo "setup.sh failed"; tail -n 5 "$T/setup.log"; exit 1; }
# override は .env で読ませる（入口が環境変数で COMPOSE_FILE を渡すと、これが落ちる）。export と空白も付ける
printf 'COMPOSE_PROJECT_NAME=%s\nexport COMPOSE_FILE = docker-compose.yml:bke.override.yml\n' "$P-src" >>"$T/src/.env"
# docker compose 自身がこの行を読むこと（読めないと、下で本体の名前のネットワークにつないでしまう）
[ "$(cd "$T/src" && docker compose config 2>/dev/null | sed -n 's/^name: //p' | head -n 1)" = "$P-src" ] &&
  (cd "$T/src" && docker compose config 2>/dev/null | grep -q "name: $P-src-backend-db-network") ||
  { echo "docker compose が .env の COMPOSE_FILE を読みません。ここでやめます。"; exit 1; }
mkdir -p "$T/out" "$T/keys"
chmod 700 "$T/out"
head -c 24 /dev/urandom | base64 >"$T/keys/pass"
chmod 600 "$T/keys/pass"

unset COMPOSE_FILE COMPOSE_PROJECT_NAME COMPOSE_PROFILES COMPOSE_PATH_SEPARATOR || true
(cd "$T/src" && docker compose up -d --wait auth-db >/dev/null 2>&1) || { echo "src auth-db did not start"; exit 1; }
src_db="$P-src-auth-db"
docker exec "$src_db" sh -c 'psql -q -U "$POSTGRES_USER" -d auth_db -c "INSERT INTO users (id, email) VALUES (gen_random_uuid(), '\''a@example.test'\''), (gen_random_uuid(), '\''b@example.test'\'')"' >/dev/null
src_users() { docker exec "$src_db" sh -c 'psql -q -At -U "$POSTGRES_USER" -d auth_db -c "SELECT count(*) FROM users"'; }
before=$(src_users)

# ---- backup.sh：.env の COMPOSE_FILE を使い、この環境の DB にだけつなぐ
if out=$(cd "$T/src" && ./backup.sh --dir "$T/out" --pass "$T/keys/pass" 2>&1); then ok "backup.sh で取れる"; else ng "backup.sh で取れる：$(echo "$out" | tail -n 3)"; fi
ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$src_db")
echo "$out" | grep -q "つなぐ DB：auth-db = $ip（" && ok "つないだ DB はこの環境のコンテナ（$ip）" || ng "つないだ DB はこの環境のコンテナ：$out"
echo "$out" | grep -q "プロジェクト $P-src、ファイル $T/src/docker-compose.yml:$T/src/bke.override.yml:backup/compose.yml（動いている auth-db から）" &&
  ok "compose のファイルを、動いている auth-db のラベルから読む" || ng "compose のファイルを、動いている auth-db のラベルから読む：$out"
echo "$out" | grep -q "取りました（Aurora-Link の鍵は入っていません" && ! echo "$out" | grep -q "できました" &&
  ok "鍵の無いバックアップは「できました」と言わない" || ng "鍵の無いバックアップは「できました」と言わない：$out"
f=$(ls "$T/out" | grep -E '^atomosidea-db[0-9a-f]{6}-[0-9]{8}-[0-9]{6}-keys\.tar\.enc$' | head -n 1)
[ -n "$f" ] && ok "置いたファイル（$f）" || ng "置いたファイル（$(ls "$T/out")）"

# 間違った compose のファイルを環境変数で渡しても（backend-db-network が、同じ名前の別の DB（おとり）のいる
# ネットワークになる）、動いている auth-db が使ったファイルでつなぐ（別の DB に届くときに止まることは test-tool.sh）
docker network create --internal "$P-decoy-net" >/dev/null
docker run -d --name "$P-decoy" --network "$P-decoy-net" --network-alias auth-db postgres:16 sleep 600 >/dev/null
printf 'networks:\n  backend-db-network:\n    name: %s\n    external: true\n' "$P-decoy-net" >"$T/src/bad.override.yml"
if out=$(cd "$T/src" && COMPOSE_FILE=docker-compose.yml:bad.override.yml ./backup.sh --dir "$T/out" --pass "$T/keys/pass" 2>&1) &&
  echo "$out" | grep -q "つなぐ DB：auth-db = $ip（"; then
  ok "環境変数の COMPOSE_FILE が違っても、動いている auth-db が使ったファイルでつなぐ"
else
  ng "環境変数の COMPOSE_FILE が違っても、動いている auth-db が使ったファイルでつなぐ：$(echo "$out" | tail -n 3)"
fi
docker rm -fv "$P-decoy" >/dev/null

# 監視サービス（mon-*。同じ .env の名前で、別のディレクトリから起こす）がいても止まらない
docker run -d --name "$P-mon" --network none --label "com.docker.compose.project=$P-src" \
  --label com.docker.compose.service=mon-nginx --label "com.docker.compose.project.working_dir=$T/src/monitoring-service" \
  postgres:16 sleep 600 >/dev/null
if out=$(cd "$T/src" && ./backup.sh --dir "$T/out" --pass "$T/keys/pass" 2>&1); then
  ok "同じプロジェクト名の監視のコンテナがいても止まらない"
else
  ng "同じプロジェクト名の監視のコンテナがいても止まらない：$(echo "$out" | tail -n 2)"
fi
docker rm -fv "$P-mon" >/dev/null
# 別のディレクトリに、同じプロジェクト名の DB のコンテナがあるときは止まる
docker run -d --name "$P-other-db" --network none --label "com.docker.compose.project=$P-src" \
  --label com.docker.compose.service=auth-db --label "com.docker.compose.project.working_dir=/elsewhere/atomosidea" \
  postgres:16 sleep 600 >/dev/null
n=$(ls "$T/out" | grep -c 'tar\.enc$')
if out=$(cd "$T/src" && ./backup.sh --dir "$T/out" --pass "$T/keys/pass" 2>&1); then
  ng "別のディレクトリの同じプロジェクト名の DB があれば止まる（通ってしまった）"
else
  echo "$out" | grep -q "別の場所" && ok "別のディレクトリの同じプロジェクト名の DB があれば止まる" || ng "別のディレクトリの同じプロジェクト名の DB があれば止まる：$(echo "$out" | tail -n 2)"
fi
[ "$(ls "$T/out" | grep -c 'tar\.enc$')" = "$n" ] && ok "止まったときは何も置かない" || ng "止まったときは何も置かない"
docker rm -fv "$P-other-db" >/dev/null

# 同じ日のものは一番新しいものだけ残る（prune）ので、戻す試しには一番新しいものを使う
f=$(ls "$T/out" | grep -E '^atomosidea-db[0-9a-f]{6}-[0-9]{8}-[0-9]{6}-keys\.tar\.enc$' | sort | tail -n 1)

# ---- restore.sh：戻した .env のプロジェクト名が、動いている元の環境（src）のもの
if out=$(cd "$T/dst" && ./restore.sh --pass "$T/keys/pass" "$T/out/$f" 2>&1); then
  ng "元の環境のプロジェクト名なら止まる（通ってしまった）"
else
  echo "$out" | grep -q "別の場所" && ok "元の環境のプロジェクト名なら止まる" || ng "元の環境のプロジェクト名なら止まる：$(echo "$out" | tail -n 2)"
fi
[ ! -f "$T/dst/.env" ] && ok "止めたら置いた .env を消す" || ng "止めたら置いた .env を消す"
[ "$(src_users)" = "$before" ] && ok "元の環境の DB は変わらない" || ng "元の環境の DB は変わらない"
[ "$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project.working_dir"}}' "$src_db")" = "$T/src" ] &&
  ok "元の環境のコンテナはそのまま" || ng "元の環境のコンテナはそのまま"

# ---- 別のプロジェクト名なら、空の機械に戻せる
if out=$(cd "$T/dst" && COMPOSE_PROJECT_NAME=$P-dst ./restore.sh --pass "$T/keys/pass" "$T/out/$f" 2>&1); then
  ok "別のプロジェクト名で戻せる"
else
  ng "別のプロジェクト名で戻せる：$(echo "$out" | tail -n 5)"
fi
dst_db="$P-dst-auth-db"
dip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$dst_db" 2>/dev/null || true)
echo "$out" | grep -q "つなぐ DB：auth-db = $dip（" && [ -n "$dip" ] && ok "戻すときも、この環境の DB にだけつなぐ" || ng "戻すときも、この環境の DB にだけつなぐ"
got=$(docker exec "$dst_db" sh -c 'psql -q -At -U "$POSTGRES_USER" -d auth_db -c "SELECT count(*) FROM users"' 2>/dev/null || echo x)
[ "$got" = "$before" ] && ok "行数が戻る" || ng "行数が戻る（$got）"
if out=$(cd "$T/dst" && COMPOSE_PROJECT_NAME=$P-dst ./restore.sh --check --pass "$T/keys/pass" "$T/out/$f" 2>&1) &&
  echo "$out" | grep -q "確かめたことを記録しました"; then
  ok "restore.sh --check が記録を書く"
else
  ng "restore.sh --check が記録を書く：$(echo "$out" | tail -n 2)"
fi
[ "$(src_users)" = "$before" ] && ok "元の環境の DB は最後まで変わらない" || ng "元の環境の DB は最後まで変わらない"

echo
if [ "$fails" -eq 0 ]; then
  echo "すべて通りました。"
else
  echo "$fails 件の失敗があります。"
  exit 1
fi
