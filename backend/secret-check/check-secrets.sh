#!/bin/sh
# .env の秘密値が空・短すぎ・公開されている見本のままなら、起動を止める（docker-compose.yml の secret-check が毎回の起動時に実行する）。
#
# このリポジトリは公開なので、.env.example に書いた値は誰でも知っている。JWT_SECRET なら管理者のトークンを作れ、
# ADMIN_REGISTRATION_CODE なら管理者を登録できてしまう（2026-12-08 に本番で見本のままの値が見つかった）。
# DB・redis・minio がこのサービスの成功を待つので、ここで失敗すると、それに依存するサービスも起動しない。
# 値は表示しない（変数名だけ）。
set -eu

ng=0
bad() {
  echo "secret-check: NG $1: $2" >&2
  ng=1
}

# check <変数名> <最低文字数>
check() {
  eval "v=\${$1:-}"
  if [ -z "$v" ]; then
    bad "$1" "空です"
    return
  fi
  # 見本の値（今の .env.example では空。以前の見本は git の履歴に残っている）
  case "$v" in
    your-* | your_* | change-me* | changeme* | minioadmin* | sfsp-*-access-key | sfsp-*-secret-key* | *_strong_password | sfsp_worker_password)
      bad "$1" "公開されている見本の値のままです"
      return
      ;;
  esac
  if [ "${#v}" -lt "$2" ]; then
    bad "$1" "短すぎます（$2 文字以上）"
  fi
}

# 秘密値
# ADMIN_REGISTRATION_DISABLED=true（管理者を作り終えて、管理者の登録を止めた鯖。Docs/AuroraLoginIdServer.md 11 章の L-2-3）なら、
# auth-service は管理者コードの登録を断るので、ADMIN_REGISTRATION_CODE は空でもよい（入れるなら今までどおり確かめる）
admin_code_name=ADMIN_REGISTRATION_CODE
if [ "${ADMIN_REGISTRATION_DISABLED:-false}" = "true" ] && [ -z "${ADMIN_REGISTRATION_CODE:-}" ]; then
  admin_code_name=
fi
secret_names="POSTGRES_PASSWORD AUTH_SERVICE_DB_PASSWORD TEAM_SERVICE_DB_PASSWORD SFSP_WORKER_DB_PASSWORD
  JWT_SECRET $admin_code_name REDIS_PASSWORD SFSP_API_KEY INTERNAL_API_KEY MINIO_ROOT_PASSWORD
  GAME_MINIO_SECRET_ACCESS_KEY PROFILE_MINIO_SECRET_ACCESS_KEY VIDEO_MINIO_SECRET_ACCESS_KEY
  STATIC_SITE_MINIO_SECRET_ACCESS_KEY SFSP_API_SECRET_KEY SFSP_WORKER_RAW_SECRET_KEY SFSP_WORKER_CLEAN_SECRET_KEY
  SFSP_GAME_WORKER_SECRET_KEY SFSP_STATIC_SITE_WORKER_SECRET_KEY SFSP_PROFILE_WORKER_SECRET_KEY
  SFSP_VIDEO_WORKER_SECRET_KEY MUSIC_MINIO_SECRET_ACCESS_KEY SFSP_MUSIC_WORKER_SECRET_KEY"
# ID 鯖（ID_SERVER=true。compose.id.yml。Docs/AuroraLoginIdServer.md 1.3 の 5・11 章の L-1-2）は作品の部品を起こさないので、
# 作品の秘密値（SFSP・MinIO・team_db など）は求めない（ダミーの値を入れさせない）。代わりに、ID 鯖に欠かせない
# Aurora-Link の鍵・共通ログインの鍵・署名の鍵・二段階認証の鍵を必須にする
id_server=0
if [ "${ID_SERVER:-false}" = "true" ]; then
  id_server=1
  secret_names="POSTGRES_PASSWORD AUTH_SERVICE_DB_PASSWORD JWT_SECRET $admin_code_name REDIS_PASSWORD"
  for n in AURORA_LINK_KEY AURORA_AUTH_KEY AURORA_LOGIN_SIGNING_KEY MFA_ENCRYPTION_KEY; do
    eval "v=\${$n:-}"
    [ -n "$v" ] || bad "$n" "ID 鯖では必須です（空です）"
  done
fi
for n in $secret_names; do
  check "$n" 16
done

# MinIO のキー名（CVE-2026-40344・41145 はキー名を知られるだけで悪用される）
minio_key_names="MINIO_ROOT_USER GAME_MINIO_ACCESS_KEY_ID PROFILE_MINIO_ACCESS_KEY_ID VIDEO_MINIO_ACCESS_KEY_ID
  STATIC_SITE_MINIO_ACCESS_KEY_ID SFSP_API_ACCESS_KEY SFSP_WORKER_RAW_ACCESS_KEY SFSP_WORKER_CLEAN_ACCESS_KEY
  SFSP_GAME_WORKER_ACCESS_KEY SFSP_STATIC_SITE_WORKER_ACCESS_KEY SFSP_PROFILE_WORKER_ACCESS_KEY
  SFSP_VIDEO_WORKER_ACCESS_KEY MUSIC_MINIO_ACCESS_KEY_ID SFSP_MUSIC_WORKER_ACCESS_KEY"
[ "$id_server" -eq 0 ] || minio_key_names=""
for n in $minio_key_names; do
  check "$n" 12
done

# 監視ダッシュボードのログイン（使わないなら空でよい。空ならダッシュボードが全部拒否する）
if [ -n "${MONITOR_PASSWORD:-}" ]; then
  check MONITOR_PASSWORD 16
fi

# 二段階認証の鍵の暗号化キー（空なら二段階認証を使わないだけ。入れるなら 32 文字以上）
if [ -n "${MFA_ENCRYPTION_KEY:-}" ]; then
  check MFA_ENCRYPTION_KEY 32
fi

# Aurora-Link の内部 API の鍵（Aurora-Link を使わないなら空でよい。入れるなら 32 文字以上で、ほかの秘密値と違う値。
# aurora-edge・aurora-core はほかの秘密値を持たないことで守っているので、同じ値を使い回すとその守りが崩れる）
if [ -n "${AURORA_LINK_KEY:-}" ]; then
  check AURORA_LINK_KEY 32
  for n in $secret_names $minio_key_names MONITOR_PASSWORD MFA_ENCRYPTION_KEY; do
    eval "o=\${$n:-}"
    if [ -n "$o" ] && [ "$o" = "$AURORA_LINK_KEY" ]; then
      bad AURORA_LINK_KEY "$n と同じ値です（使い回さない）"
    fi
  done
fi

# Aurora-Link の共通ログイン（Docs/AuroraLogin.md）：core との鍵と、証明に署名する鍵（16 進 64 文字）。
# AURORA_LOGIN_ENABLED=true なら AURORA_AUTH_KEY は要る。どちらもほかの秘密値（AURORA_LINK_KEY も）と違う値にする
if [ "${AURORA_LOGIN_ENABLED:-false}" = "true" ] && [ -z "${AURORA_AUTH_KEY:-}" ]; then
  bad AURORA_AUTH_KEY "AURORA_LOGIN_ENABLED=true なのに空です"
fi
for k in AURORA_AUTH_KEY AURORA_LOGIN_SIGNING_KEY; do
  eval "v=\${$k:-}"
  [ -n "$v" ] || continue
  check "$k" 32
  for n in $secret_names $minio_key_names MONITOR_PASSWORD MFA_ENCRYPTION_KEY AURORA_LINK_KEY AURORA_AUTH_KEY AURORA_LOGIN_SIGNING_KEY; do
    [ "$n" = "$k" ] && continue
    eval "o=\${$n:-}"
    if [ -n "$o" ] && [ "$o" = "$v" ]; then
      bad "$k" "$n と同じ値です（使い回さない）"
    fi
  done
done
if [ -n "${AURORA_LOGIN_SIGNING_KEY:-}" ]; then
  case "$AURORA_LOGIN_SIGNING_KEY" in
    *[!0-9a-f]*) bad AURORA_LOGIN_SIGNING_KEY "16 進（0-9a-f）の 64 文字にしてください" ;;
  esac
  [ "${#AURORA_LOGIN_SIGNING_KEY}" -eq 64 ] || bad AURORA_LOGIN_SIGNING_KEY "16 進の 64 文字にしてください"
fi

if [ "$ng" -ne 0 ]; then
  echo "secret-check: .env を直してください。新しく始めるなら setup.sh（Windows は setup.bat）で全部ランダムに作れます。" >&2
  echo "secret-check: すでにデータがあるなら、README の「秘密値を替える」の手順で替えてください（.env を作り直すだけだと DB に入れなくなります）。" >&2
  exit 1
fi
echo "secret-check: OK"
