# Atomosidea

動画・Unity WebGL ゲーム・静的サイト・音楽をアップロードして公開できる、マイクロサービス構成のコンテンツプラットフォームです。
アップロードされたファイルはすべてマルウェアスキャン（SFSP）を通過してから公開されます。

> イメージとしては **YouTube（動画）＋ itch.io（ゲーム）＋ GitHub Pages（静的サイト）＋ SoundCloud（音楽）** を 1 つにまとめたものです。

| 目的 | 読むもの |
|---|---|
| とりあえず動かしたい | [クイックスタート](#クイックスタート) |
| 全体の仕組みを知りたい | [アーキテクチャ](#アーキテクチャ) |
| API を調べたい | [API 一覧](#api-一覧) |
| AI にコードを変更させたい | [`EditAI.md`](EditAI.md)（AI 向けの詳細仕様） |
| セキュリティ設計を知りたい | [`SECURITY_EXPLANATION.md`](SECURITY_EXPLANATION.md) |

---

## 目次

1. [主な機能](#主な機能)
2. [クイックスタート](#クイックスタート)
3. [アーキテクチャ](#アーキテクチャ)
4. [サービス一覧](#サービス一覧)
5. [アップロードから公開までの流れ](#アップロードから公開までの流れ)
6. [データとストレージ](#データとストレージ)
7. [API 一覧](#api-一覧)
8. [ディレクトリ構成](#ディレクトリ構成)
9. [管理用スクリプト](#管理用スクリプト)
10. [セキュリティ](#セキュリティ)
11. [トラブルシューティング](#トラブルシューティング)
12. [開発規約](#開発規約)
13. [関連ドキュメント](#関連ドキュメント)

---

## 主な機能

| 機能 | 内容 |
|---|---|
| **動画** | アップロードした動画を 360p / 480p / 720p / 1080p（元の動画の画質まで）の HLS に変換して配信（hls.js で再生） |
| **ゲーム** | Unity WebGL ビルドの zip を展開し、ゲームごとのサブドメイン（`<id>.localhost`）で配信。表示倍率・位置の調整も可能 |
| **静的サイト** | HTML/CSS/JS の zip を展開し、サイトごとのサブドメインで配信 |
| **音楽** | アップロードした音声（MP3・AAC・FLAC・Ogg・WAV・AIFF・M4A・WebM）を AAC の HLS（64k / 128k / 256k）に変換して配信（hls.js で再生）。ジャケット画像も付けられる。詳細は [`Docs/Music.md`](Docs/Music.md) |
| **プロフィール** | 表示名・自己紹介・アイコン・背景画像（画像もスキャンしてから反映） |
| **マイページ** | 自分が投稿した動画・ゲーム・静的サイト・音楽の一覧と編集・削除 |
| **チーム** | Discord の招待リンクのような、URL（トークン）ベースのグループ。チーム限定公開のコンテンツや投稿を共有 |
| **認証** | Google OAuth2、ユーザー名＋パスワード（一般ユーザーは `LOCAL_REGISTRATION_ENABLED=true` のときだけ。メールアドレスは使いません）、管理者コードによる管理者アカウント。二段階認証（認証アプリ）とログイン中の端末の管理。詳細は [`Docs/Auth.md`](Docs/Auth.md) |
| **マルウェアスキャン** | すべてのアップロードを ClamAV と YARA で検査（隔離されたサンドボックスで実行） |
| **監視ダッシュボード（開発者用）** | コンテナの状態・リソース・ログ・MinIO の中身をブラウザで確認（HTTP Basic 認証あり） |
| **Aurora-Link（任意）** | ほかの Atomosidea の鯖と専用の暗号化トンネル（WireGuard）でつなぎ、相手の公開動画を見られる。詳細は [`Docs/AuroraLink.md`](Docs/AuroraLink.md) |

---

## クイックスタート

### 必要なもの

- Docker Desktop（Docker Compose v2 を含む）

### 1. 環境変数を用意する

`.env.example` の秘密値（パスワード・鍵・MinIO のキー名）は空です。セットアップのスクリプトが、空の秘密値を全部ランダムな値にした `.env` を作り、そのままビルドして起動します。要るのは Docker だけです（処理は Docker のコンテナの中で動きます）。

| OS | コマンド |
|---|---|
| Mac / Linux | `./setup.sh` |
| Windows | `setup.bat`（ダブルクリックでも可） |

- 聞かれるのは、Google ログインのクライアント ID / シークレット（使わないなら空 Enter）と、一般ユーザーのユーザー名登録を受け付けるか（`LOCAL_REGISTRATION_ENABLED`）だけです。
- **何度実行しても大丈夫です。** `.env` があれば、入っている値は変えず、空の秘密値と `.env.example` に増えた項目だけを足します（変えたときは元の `.env` を `.env.bak-日時` に残します）。新しい版に上げたあとにもう一度実行すると、増えた秘密値が入ります。
- `--no-start` で `.env` を作るだけ、`--yes` で何も聞かずに進めます（Google の値は環境変数 `GOOGLE_CLIENT_ID` / `GOOGLE_CLIENT_SECRET` で渡せます）。
- Linux で `docker` に `sudo` が要るなら `sudo ./setup.sh`（`.env` は元のユーザーのファイルとして作ります）。
- 中身は `setup/setup-env.sh`（`setup/compose.yml` のコンテナで動く）。本体の `docker-compose.yml` は `.env` が無いと読み込めないので、別のファイルにしています。

秘密値が空・短すぎ・以前の見本の値（`your-…`、`change-me…`、`minioadmin…` など。公開されている）のままだと、`secret-check` が失敗して何も起動しません。どの変数かは `docker logs atmosidea-secret-check` に出ます（値は出ません）。

主な変数：

| 変数 | 内容 |
|---|---|
| `POSTGRES_PASSWORD`、`*_DB_PASSWORD` | 各 DB のパスワード（`*_DB_PASSWORD` はサービス専用ロールの分。`db-role-init` が起動のたびに DB へ反映） |
| `JWT_SECRET` | JWT の署名鍵（十分に長いランダム文字列） |
| `ADMIN_REGISTRATION_CODE` | 管理者アカウント登録に必要なコード |
| `REDIS_PASSWORD` | Redis のパスワード（必須。未設定だと compose がエラーにします） |
| `SFSP_API_KEY` | sfsp-api の認証キー（ヘッダー `X-SFSP-API-Key`。必須） |
| `INTERNAL_API_KEY` | サービス間の内部 API の認証キー（ヘッダー `X-Internal-Key`。必須） |
| `MINIO_ROOT_*`、`*_MINIO_*`、`SFSP_*_ACCESS_KEY` / `SFSP_*_SECRET_KEY` | MinIO の root とサービスごとのアクセスキー（`minio-init` が自動でユーザーを作成） |
| `MAX_VIDEO_UPLOAD_BYTES`、`MAX_GAME_UPLOAD_BYTES`、`MAX_SITE_UPLOAD_BYTES`、`MAX_MUSIC_UPLOAD_BYTES`、`MAX_IMAGE_UPLOAD_BYTES` | アップロードサイズの上限（バイト）。超えると 413 |
| `MONITOR_USERNAME` / `MONITOR_PASSWORD` | 監視ダッシュボードのログイン（HTTP Basic）。未設定だとダッシュボードは全リクエストを拒否します |
| `MFA_ENCRYPTION_KEY` | 二段階認証の鍵の暗号化と予備コードの HMAC に使う鍵（32 文字以上のランダムな値）。空なら二段階認証は使えません。**一度入れたら替えない**（替えると今の二段階認証の設定と予備コードが全部使えなくなる。[`Docs/Auth.md`](Docs/Auth.md)） |
| `LOCAL_REGISTRATION_ENABLED` | `true` で一般ユーザーのユーザー名＋パスワードの登録を受け付けます（既定 `false`。メールアドレスは聞きません） |
| （任意）`REGISTER_LIMIT_PER_HOUR` / `REGISTER_GLOBAL_LIMIT_PER_HOUR` | 1 時間あたりの登録数の上限。接続元 IP ごと（既定 10。Tailscale のあいだは全員が同じ IP なので、これもサイト全体の上限）とサイト全体（既定 50） |
| （任意）`ACCESS_TOKEN_TTL_MINUTES`、`REFRESH_TOKEN_TTL_DAYS`、`SESSION_MAX_DAYS` | ログイン状態の長さ。アクセストークン 15 分・更新用 Cookie は最後に使ってから 30 日・ログインから最長 90 日（既定） |
| （任意）`LOGIN_MAX_FAILURES` / `LOGIN_LOCKOUT_MINUTES` | 同じアカウントへのログイン（二段階認証のコードを含む）の失敗がこの回数続いたら、この分だけロック（既定 10 回・15 分） |
| `GOOGLE_CLIENT_ID` / `GOOGLE_CLIENT_SECRET` | Google ログインを使う場合のみ。未設定なら Google ログインの API は無効になります |
| （任意）`SFSP_MAX_UPLOAD_BYTES`、`SFSP_CLAMAV_*`、`SFSP_MAX_EXTRACTED_BYTES` / `SFSP_MAX_ZIP_*` | SFSP のスキャン・zip 展開の上限。`.env.example` にコメントアウトで既定値を載せています（書かなければ既定値） |

`.env` の内容がそのままコンテナに渡るわけではありません。`docker-compose.yml` が各サービスの `environment:` に、そのサービスが使う変数だけを `${変数名}` で展開して渡します（`env_file` は使っていません）。また `.env` はイメージには入りません（`.dockerignore` で除外）。Redis の接続先（`redis:6379`）や sfsp-api の URL など、環境で変わらない値は compose に直接書いてあります。

#### 秘密値を替える

データを残したまま秘密値を替える手順です（`.env` を作り直すだけだと、DB に入れなくなります）。先に `./backup.sh`（下の「バックアップと戻し方」）で `.env` と DB をバックアップし、`.env` の値を書き換えてから、次を順に実行します。

```bash
# 1. DB のコンテナを新しい .env で作り直し、スーパーユーザーのパスワードを合わせる
#    （POSTGRES_PASSWORD は最初の起動でしか効かない。*_DB_PASSWORD は db-role-init が自動で合わせる）
docker compose up -d auth-db app-db profile-db team-db sfsp-db
sh backend/db-init/sync-superuser-password.sh
# 2. 残りを起動し直す（JWT_SECRET を替えると、全員がログインし直しになる。MFA_ENCRYPTION_KEY は替えない。Docs/Auth.md を参照）
#    自前のログインを入れるリリース（2026-12）では、古い 7 日のトークンを止めるため JWT_SECRET を替えるとよい
docker compose up -d
docker exec atmosidea-frontend nginx -s reload   # 作り直したコンテナの IP を読み直す
# 3. MinIO のサービス用のキー名を替えたときは、古いユーザーが残るので消す（minio-init は足すだけ）
docker exec atmosidea-minio sh -c 'MC_HOST_l="http://$MINIO_ROOT_USER:$MINIO_ROOT_PASSWORD@localhost:9000" mc admin user ls l'
docker exec atmosidea-minio sh -c 'MC_HOST_l="http://$MINIO_ROOT_USER:$MINIO_ROOT_PASSWORD@localhost:9000" mc admin user rm l <古いキー名>'
```

#### 既存の環境に新しい秘密値を足す（音楽機能の追加など）

新しいリリースで秘密値の変数が増えたときは、`.env` を作り直さずに（作り直すと DB に入れなくなります）、足りない変数だけを足してから起動します。足さないと `secret-check` が失敗して何も起動しません（`setup.bat` も既存の `.env` には足しません）。

音楽機能（[`Docs/Music.md`](Docs/Music.md)）で増えたのは次の 4 つです。

| 変数 | 内容 |
|---|---|
| `MUSIC_MINIO_ACCESS_KEY_ID` / `MUSIC_MINIO_SECRET_ACCESS_KEY` | `music` バケットを使う MinIO のユーザー（music-api と、アカウント削除のときの auth-service） |
| `SFSP_MUSIC_WORKER_ACCESS_KEY` / `SFSP_MUSIC_WORKER_SECRET_KEY` | `clean-files` を読むだけの MinIO のユーザー（music-api） |

```bash
# まだ値が入っていない変数だけ、ランダムな値で足す（Windows は Git Bash か WSL で）
for v in MUSIC_MINIO_ACCESS_KEY_ID MUSIC_MINIO_SECRET_ACCESS_KEY SFSP_MUSIC_WORKER_ACCESS_KEY SFSP_MUSIC_WORKER_SECRET_KEY; do
  grep -q "^$v=." .env && continue
  sed -i "/^$v=$/d" .env
  printf '%s=%s\n' "$v" "$(openssl rand -hex 32)" >> .env
done
# minio-init が music バケット・ユーザー・ポリシーを作り、music-api が起動時に public.music を作る（DB を作り直す必要は無い）
docker compose up -d --build
```

`update.bat` を使う場合も、先に上の 4 つを `.env` に足してから実行してください。

### 2. 起動する

Windows ではスクリプトを使えます。

| やりたいこと | コマンド |
|---|---|
| 初回セットアップ（`.env` の作成 → ビルド → 起動。何度実行してもよい） | `setup.bat`（Mac / Linux は `./setup.sh`） |
| 起動 | `start.bat` |
| 停止 | `stop.bat` |
| コード変更を反映（`git pull` → キャッシュなしで再ビルド → 起動。秘密値の変数が増えたリリースでは、先に [既存の環境に新しい秘密値を足す](#既存の環境に新しい秘密値を足す音楽機能の追加など)） | `update.bat` |

スクリプトを使わない場合:

```bash
docker compose up -d --build
```

### 3. アクセスする

- アプリ: <http://localhost:3001>
- ログ: `docker compose logs -f <サービス名>`

### 4. 最初の管理者でログインする

初期データの管理者アカウントはありません。次の手順で管理者アカウントを作ってください（以前のバージョンで作った DB に `admin@internal.local` が残っている場合は、`EditAI.md` 5.1 の SQL で削除してください）。

1. 「新規登録」→「管理者として登録」を開く
2. ユーザー名（ログイン用。半角の英字・数字・`_` で 3〜20 文字。あとで変えられない）・パスワード（8 文字以上）・`ADMIN_REGISTRATION_CODE` を入力して登録
   - `admin` などの予約された名前は、管理者コードを付けた登録でだけ使えます
3. 登録するとそのままログインした状態になる

一般ユーザーにユーザー名で登録してもらうなら、`.env` に `LOCAL_REGISTRATION_ENABLED=true` を書いて `docker compose up -d` します。メールアドレスは聞きません。

**パスワードを忘れた人を戻す方法は、管理者の仮パスワードだけです。** メールアドレスを持っていないので、メールでの再設定も、本人が自分で戻す手段もありません。管理者が本人を確かめてから、`/settings/security` で仮パスワードを出します（[`Docs/Auth.md`](Docs/Auth.md) の「パスワードを忘れた」と言われたとき）。2026-12 より前にメールアドレスで登録した人は、ユーザー名の欄にそのメールアドレスを入れてログインします。

### 5. （任意）監視ダッシュボードを起動する

```bash
cd monitoring-service
docker compose --env-file ../.env -f docker-compose.monitoring.yml up -d --build
```

<http://localhost:8090> で開き、`.env` の `MONITOR_USERNAME` / `MONITOR_PASSWORD` でログインします（HTTP Basic 認証。`--env-file ../.env` を付けないと資格情報が渡らず 503 になります。Windows では `monitoring-service\scripts\start.bat` が自動で付けます）。Docker ソケットを読み、MinIO の操作（アップロード・削除）ができる強い権限を持つため、Basic 認証に加えて**ホストのループバック（127.0.0.1）にのみ公開**しています。

### 6. （任意）Aurora-Link でほかの鯖とつなぐ

Aurora-Link は、Atomosidea をセルフホストしている鯖同士を専用の暗号化トンネルでつなぎ、相手の鯖の公開動画を `/aurora` で見られるようにする機能です。既定では動きません。

1. `.env` の `# COMPOSE_PROFILES=aurora` の `#` を外し、`AURORA_LINK_KEY`（`setup.sh` / `setup.bat` がランダムに入れる）と、`AURORA_NODE_NAME`・`AURORA_PUBLIC_ENDPOINTS`（相手がつなぎに来る先。ループバック・リンクローカルのアドレスは相手の edge が送らないので書かない）を書く
2. `docker compose up -d --build`（`aurora-edge`・`aurora-core` が増える）。ルーター・クラウドのファイアウォールで UDP 51820（だめなら TCP 7443）を開ける
3. 管理者でログインし、ヘッダーのメニューの「Aurora-Link の設定」（`/admin/aurora`）で招待コードを作って相手と交換する（表示されたノード ID を相手と確かめる）
4. （任意）招待なしでつなぐときは、同じ画面で「自動公開モード」を ON にし（既定 OFF。この鯖の名前・ノード ID・接続先と公開動画がほかの公開の鯖に見える）、相手の `tcp://host:port` を「アドレスで繋ぐ」に入れるか、`.env` の `AURORA_PUBLIC_SEEDS` に書く。つながった公開の鯖どうしは紹介し合って広がる（[`Docs/AuroraLink.md`](Docs/AuroraLink.md) 4.14）

共通ログイン（`AURORA_LOGIN_ENABLED=true`）で、この鯖の人がほかの鯖へ入るのを許可するには、先にバックアップ（下の「7. バックアップを取る」）が要ります。

外に開くのは `aurora-edge` だけで、Atomosidea のほかのサービスには届きません。どちらのコンテナも FROM scratch・uid 65532・読み取り専用・capability なし・`ipc: none`・専用の seccomp（[`backend/aurora-link/seccomp/README.md`](backend/aurora-link/seccomp/README.md)）で動き、`docker exec atmosidea-aurora-edge /aurora-edge selfcheck`（core は `atmosidea-aurora-core /aurora-core selfcheck`）で守りが効いているかを中から確かめられます。仕組み・緊急時の孤立化と解除・環境変数・既知の制限は [`Docs/AuroraLink.md`](Docs/AuroraLink.md) を見てください。

### （任意）Tailscale で外へ出す

ポートを開けずに `https://<名前>.<tailnet>.ts.net/` で公開できます（既定は Funnel でインターネットへ、`--mode serve` で tailnet の中だけ）。compose に tailscale のサイドカーを足す方式で、ホストの tailscale には触れません。管理画面で要るのは、最初に API アクセストークンを 1 つ作ることだけです（tailnet で初めてなら HTTPS 証明書の同意を 1 回）。

```sh
tailscale/setup.sh --api-token-file ~/ts-api-token   # 準備（何度流してもよい）。.env の APP_URL を https の名前にする
tailscale/run.sh                                      # 起動と公開
```

Tailscale のあいだは全員が同じ接続元 IP に見えるので、ログインなどの IP ごとの上限はサイト全体で共有されます（1 人が上限まで失敗すると、ほかの人もしばらくログインできない）。**Funnel（インターネットに公開）を本番で使う前に、接続元 IP の扱いを直す別の PR が要ります**（[`Docs/Tailscale.md`](Docs/Tailscale.md) 5 章）。

tailnet の持ち主が `tailscale/setup.sh mint-key` で作った鍵を渡せば、ほかの人の鯖も Tailscale のアカウントなしで同じ tailnet に参加・公開できます（同 7 章。鯖どうしは届かないようにポリシーを変えます）。

状態・公開をやめる・片付け、ゲーム・静的サイト（サブドメイン）が届かないことなどは [`Docs/Tailscale.md`](Docs/Tailscale.md) を見てください。

### 7. バックアップを取る（毎日）

この鯖の鍵（Aurora-Link の `identity.json`）・`.env`・アカウントの DB（auth_db）を、毎日別のディスクか別の機械に取ります。
無くすと、二段階認証が使えなくなり、Aurora-Link の相手からは別の鯖に見え、共通ログインではほかの鯖にいるこの鯖の利用者が全員入れなくなります。
くわしくは下の「[バックアップと戻し方](#バックアップと戻し方)」。

```bash
# 合言葉のファイルを作る（.env とは別の場所。紙にも書いて別に持つ。無くすとバックアップを開けない）
openssl rand -base64 24 > ~/atomosidea-backup-pass && chmod 600 ~/atomosidea-backup-pass
# .env に置き場所と合言葉のファイルを書く（パスなので秘密ではない）
echo 'BACKUP_DIR=/mnt/usb/atomosidea-backup' >> .env
echo "BACKUP_PASSPHRASE_FILE=$HOME/atomosidea-backup-pass" >> .env
./backup.sh                          # 取る（Windows は backup.bat）
./restore.sh --check /mnt/usb/atomosidea-backup/atomosidea-<鯖の印>-<日時>-keys.tar.enc   # 開けるか確かめる
```

---

## アーキテクチャ

すべてのサービスは Docker Compose で動き、入口は `frontend` コンテナの Nginx 1 つだけです（メインの compose でホストに公開されるのはポート 3001 のみ。監視ダッシュボードは別 compose で `127.0.0.1:8090`）。

```mermaid
graph LR
    Browser[ブラウザ] -->|:3001| Nginx

    subgraph Gateway
        Nginx[frontend<br/>Nginx + React]
    end

    subgraph API
        Auth[auth-service]
        Profile[profile-service]
        MyPage[mypage-service]
        Team[team-service]
        VUp[video-upload-api]
        VW[video-worker]
        GUp[game-upload-api]
        SUp[static-site-upload-api]
        Music[music-api]
    end

    subgraph Workers
        GW[game-worker]
        SW[static-site-worker]
    end

    subgraph SFSP[SFSP: マルウェアスキャン]
        SApi[sfsp-api]
        SWk[sfsp-worker]
        DGuard[sfsp-docker-guard]
        DProxy[sfsp-docker-proxy]
        Sandbox[ClamAV / YARA<br/>サンドボックス]
    end

    subgraph Data
        PG[("PostgreSQL ×5<br/>auth / app / profile / team / sfsp")]
        Redis[(Redis)]
        MinIO[(MinIO)]
    end

    Nginx --> API
    Nginx -->|ゲーム・サイト・画像・HLS（動画・音楽）| MinIO
    VUp & GUp & SUp & Music & Profile -->|ファイル送信| SApi
    SApi -->|ジョブ| Redis
    Redis --> SWk
    SWk -->|Docker API| DGuard --> DProxy --> Sandbox
    SWk -->|完了イベント| Redis
    Redis --> VUp & GW & SW & Profile & VW & Music
    API & Workers --> PG
    API & Workers --> MinIO
```

### 設計のポイント

- **機能ごとに独立したサービス**: 重い処理（動画・音楽の変換など）だけを個別にスケールでき、1 つのサービスが落ちても他は動き続けます。
- **非同期処理**: アップロード API はファイルを SFSP に渡して即座に応答し、スキャン・変換・展開は Redis のキュー経由でワーカーが処理します。
- **公開前に必ずスキャン**: どのアップロードも SFSP で `clean` と判定されたものだけが公開されます。
- **ユーザーのコンテンツは別オリジンで配信**: ゲームと静的サイトは `<id>.localhost` のサブドメインで配信し、アプリ本体（JWT を保存している `localhost`）とオリジンを分けています。

### ネットワーク

| ネットワーク | 主な参加者 | 役割 |
|---|---|---|
| `atmosidea-network` | frontend、各 API / ワーカー、Redis、MinIO、minio-init | アプリ全体の通信。**外向き通信ができる唯一のネットワーク**（Google OAuth など。Aurora-Link の `aurora-edge-net` は別） |
| `backend-db-network`（`internal: true`） | auth-db、app-db、profile-db、team-db、db-role-init と、それを使うサービス（sfsp-worker は app-db の読み取り用） | アプリ用 DB 接続 |
| `sfsp-isolated-net`（`internal: true`） | sfsp-api、sfsp-worker、Redis、MinIO、minio-init、各アップロード API / ワーカー、profile-service | SFSP 関連の通信 |
| `sfsp-db-network`（`internal: true`） | sfsp-db、sfsp-api、sfsp-worker のみ | sfsp-db 専用 |
| `sfsp-docker-guard-net`（`internal: true`） | sfsp-docker-guard、sfsp-worker のみ | sfsp-worker から Docker API の検査プロキシ（sfsp-docker-guard）への接続専用 |
| `sfsp-docker-net`（`internal: true`） | sfsp-docker-proxy、sfsp-docker-guard のみ | スキャナー起動用の Docker API プロキシ専用（sfsp-worker は直接つながない） |
| `aurora-edge-net` | aurora-edge のみ（Aurora-Link を使うときだけ） | ほかの鯖とのトンネル。ほかの Atomosidea のサービスはつながない |
| `aurora-internal`（`internal: true`） | aurora-edge、aurora-core のみ（同上） | edge と core の間だけの通信 |
| `aurora-site`（`internal: true`） | frontend、aurora-core のみ（同上） | core が nginx の公開 API を読み、nginx が `/api/aurora/` を core に送る。core はこれと `aurora-internal` だけなので外へは出られない |
| `frontend-web-net`（`internal: true`） | frontend、frontend-web のみ | nginx が画面の依頼を Next.js へ送り、Next.js が OGP のために nginx の公開 API を匿名で読む。frontend-web はこれだけなので外へもほかのサービスへも届かない |

`internal: true` のネットワークは外部に出られません。ネットワーク定義を変えた後は `docker compose down` → `up -d` で作り直してください（そのままだと「network needs to be recreated」で失敗します）。
### 技術スタック

| 分類 | 技術 |
|---|---|
| フロントエンド | Next.js 16（App Router。サーバーは `<head>`・OGP だけ）、React 19、TypeScript、MUI、Axios、React Router（画面の中のルーティング）、hls.js、jwt-decode、react-image-crop（[Docs/Frontend.md](Docs/Frontend.md)） |
| バックエンド | Go 1.27、Gin（監視サービスは gorilla/mux）、pgx/v5、minio-go/v7、go-redis/v8、golang-jwt/v5 |
| データ | PostgreSQL 16、Redis 7、MinIO（S3 互換） |
| セキュリティ | ClamAV、YARA（Docker サンドボックスで実行） |
| 動画処理 | FFmpeg |
| 実行環境 | Docker、Docker Compose |

---

## サービス一覧

| サービス | ポート（内部） | 役割 | 実装 |
|---|---|---|---|
| `frontend` | 80（ホスト 3001） | 入口の Nginx（画面は frontend-web へ中継、API ゲートウェイ） | `frontend/`（`Dockerfile` の target `nginx`） |
| `frontend-web` | 3000（公開しない） | 画面（Next.js のサーバー。本文はブラウザで描き、サーバーは `<head>`・OGP だけ作る） | `frontend/`（`Dockerfile` の target `web`） |
| `auth-service` | 8080 | 登録・ログイン、Google OAuth（ワンタイムコードの交換）、JWT とセッション（更新用 Cookie）、二段階認証、パスワード変更、ログアウト、アカウント削除 | `backend/auth/auth-worker/` |
| `profile-service` | 8084 | プロフィール管理、アイコン・背景画像のスキャン依頼と反映 | `backend/profile-service/profile-worker/` |
| `mypage-service` | 8083 | 自分の投稿一覧 | `backend/profile-service/mypage-worker/` |
| `team-service` | 8080 | チーム・メンバー・加入申請・チーム内投稿 | `backend/team-service/team-worker/` |
| `video-upload-api` | 8080 | 動画アップロード受付、**スキャン後の HLS 変換**、動画削除 | `backend/video-service/video-upload-api/` |
| `video-worker` | 8081 | 動画の一覧・詳細・編集 API、サムネイル差し替えの反映 | `backend/video-service/video-worker/` |
| `game-upload-api` | 8082 | ゲームのアップロード・一覧・詳細・編集・削除 | `backend/game-service/game-upload-api/` |
| `game-worker` | — | スキャン済みゲーム zip の展開・解像度抽出・配置 | `backend/game-service/game-worker/` |
| `static-site-upload-api` | 8085 | 静的サイトのアップロード・一覧・詳細・編集・削除 | `backend/static-site-service/static-site-upload-api/` |
| `static-site-worker` | — | スキャン済みサイト zip の展開・配置 | `backend/static-site-service/static-site-worker/` |
| `music-api` | 8086 | 音楽のアップロード・一覧・詳細・編集・削除、**スキャン後の HLS（音声だけ）変換**とジャケット画像の反映（worker は無く 1 つで全部行う。[`Docs/Music.md`](Docs/Music.md)） | `backend/music-service/music-api/` |
| `sfsp-api` | 8080 | スキャン対象ファイルの受付とジョブ登録（`X-SFSP-API-Key` 必須） | `backend/security/sfsp/` |
| `sfsp-worker` | — | ClamAV / YARA をサンドボックスで実行し、結果を各サービスへ通知（Docker 操作は `sfsp-docker-guard` → `sfsp-docker-proxy` 経由） | `backend/security/sfsp/` |
| `sfsp-docker-guard` | 2375 | sfsp-worker 専用の Docker API の検査プロキシ。サンドボックスの作成・操作に必要なリクエストだけを、コンテナ作成の本文まで検査して通す | `backend/security/sfsp-docker-guard/` |
| `sfsp-docker-proxy` | 2375 | Docker API プロキシ（URL とメソッドでコンテナ・イメージの API だけ許可）。届くのは `sfsp-docker-guard` だけ | `tecnativa/docker-socket-proxy`（compose で定義） |
| `sfsp-clamav-client` / `sfsp-yara-client` | — | スキャナーのイメージをビルドするだけのサービス（ネットワーク無し。YARA ルールは `sfsp-yara-client` のイメージに焼き込まれる） | `backend/security/sfsp/docker/` |
| `auth-db` / `app-db` / `profile-db` / `team-db` / `sfsp-db` | 5432 | PostgreSQL | 各 `init.sql` |
| `secret-check` | — | 起動のたびに 1 回だけ動き、`.env` の秘密値が空・短すぎ・見本のままなら失敗する（DB・redis・minio が成功を待つので、何も起動しない） | `backend/secret-check/check-secrets.sh` |
| `db-role-init` | — | 起動のたびに 1 回だけ動き、`.env` の値で DB ロールのパスワードを設定 | `backend/db-init/sync-role-passwords.sh` |
| `redis` | 6379 | ジョブキュー、JWT ブロックリスト、OAuth ワンタイムコード、ログイン・登録の回数（パスワード必須） | — |
| `minio` / `minio-init` | 9000 | オブジェクトストレージ／バケット・ユーザー・ポリシーの初期化 | `backend/minio-init/` |
| `aurora-edge`（任意） | 51820/udp・7443/tcp（ホストに公開）、8080（内部） | Aurora-Link のトンネル・相手の検査と隔離・自分の孤立化。外に開く唯一のコンテナで、`aurora-core` にしか届かない（`COMPOSE_PROFILES=aurora` のときだけ） | `backend/aurora-link/` |
| `aurora-core`（任意） | 8080・8081 | Aurora-Link の利用者・管理者向け API（nginx の `/api/aurora/`）と、相手に見せる公開動画の用意。DB などの鍵は持たない | `backend/aurora-link/` |

監視ダッシュボード（`mon-nginx` / `mon-backend` / `mon-frontend`）は別の compose ファイル（`monitoring-service/docker-compose.monitoring.yml`）で起動します（`mon-nginx` はホストの `127.0.0.1:8090` に公開）。

---

## アップロードから公開までの流れ

ゲーム・静的サイト・動画・音楽・プロフィール画像は、どれも同じ流れで処理されます。

```mermaid
sequenceDiagram
    participant U as ユーザー
    participant API as アップロード API
    participant SA as sfsp-api
    participant R as Redis
    participant SW as sfsp-worker
    participant W as ワーカー
    participant DB as app-db
    participant S as MinIO

    U->>API: ファイル + メタデータ
    API->>DB: status = scanning で先に登録（job_id は NULL）
    API->>SA: POST /api/v1/files（target_service 付き）
    SA->>S: raw-files に保存
    SA->>R: sfsp:scan_queue にジョブ ID
    SA-->>API: file_id / job_id
    API->>DB: sfsp_job_id を更新
    API-->>U: 受付完了（画面はポーリングで状態確認）

    R->>SW: BRPOPLPUSH でジョブ取得（sfsp:scan_queue:processing へ退避）
    SW->>SW: zip 展開 → 全体を ClamAV + YARA で検査
    alt clean
        SW->>S: clean-files へ移動
    else malicious / suspicious
        SW->>S: quarantine へ移動
    end
    SW->>R: sfsp:completed:<サービス> に結果イベント
    SW->>R: Ack（processing から削除）

    R->>W: BRPOPLPUSH でイベント取得（:processing へ退避）
    alt clean
        W->>S: clean-files から取得 → 変換・展開して公開バケットへ
        W->>DB: status = public
    else それ以外
        W->>DB: status = quarantined / failed / invalid など
    end
    W->>R: 終端状態を DB に記録してから Ack
```

- アップロード API は、SFSP に送る**前に** DB の行を `scanning` で作り、送信に失敗したら行を削除します。
- Redis からの取り出しは `BRPOPLPUSH` + `Ack` です。処理途中で落ちても、起動時に `<キュー>:processing` に残ったメッセージを元のキューに戻して再処理します。
- 図の DB は、動画・ゲーム・静的サイト・音楽では `app-db`、プロフィール画像では `profile-db` です。

| コンテンツ | 結果イベントのキュー | 処理するサービス | 処理内容 |
|---|---|---|---|
| 動画 | `sfsp:completed:stream` | `video-upload-api` | FFmpeg で HLS（4 解像度）とサムネイルを作成し `videos` バケットへ |
| ゲーム | `sfsp:completed:game` | `game-worker` | zip を展開し、`index.html` から解像度を抽出、CSS を注入して `games` バケットへ |
| 静的サイト | `sfsp:completed:static-site` | `static-site-worker` | zip を展開して `static-sites` バケットへ |
| 音楽 | `sfsp:completed:music` | `music-api` | FFmpeg で AAC の HLS（64k / 128k / 256k。元の音質まで）を作成し `music` バケットへ。埋め込みのジャケット画像があれば使う |
| プロフィール画像 | `sfsp:completed:profile` | `profile-service` | `user-profiles` バケットへ保存し、古い画像を削除 |
| サムネイル | `sfsp:completed:video-thumbnail` / `game-thumbnail` / `site-thumbnail` | `video-worker` / `game-worker` / `static-site-worker` | 画像（jpeg / png / gif / webp）だけを保存 |
| 音楽のジャケット画像 | `sfsp:completed:music-cover` | `music-api` | 画像を JPEG（最大 512x512）に作り直して `music` バケットへ |

---

## データとストレージ

### データベース（PostgreSQL ×5）

| DB | 主なテーブル | 初期化スクリプト |
|---|---|---|
| `auth-db` | `users`（ログイン情報・プロバイダー・管理者フラグ。ローカルのアカウントの `email` の列にはユーザー名が入る）。`auth_sessions`・`auth_mfa`・`auth_recovery_codes`・`auth_password_state` は auth-service が起動時に作る（[`Docs/Auth.md`](Docs/Auth.md)） | `backend/auth/auth-datebase/auth-db/init.sql` |
| `profile-db` | `users`（ユーザー名・自己紹介・画像 URL） | `backend/profile-service/profile-db/init.sql` |
| `app-db` | `videos`、`games`、`static_sites`、`music`（既存の DB には music-api が起動時に作る） | `backend/datebase/app-db/init.sql` |
| `team-db` | `teams`、`team_members`、`team_join_requests`、`team_posts` | `backend/team-service/team-db/init.sql` |
| `sfsp-db` | `files`、`scan_jobs`、`scan_results` | `backend/security/sfsp-db/*.sql` |

> `datebase` はタイプミスではなく実際のディレクトリ名です。`init.sql` が実行されるのはボリュームが空の初回起動時だけです。以前のバージョンで作ったボリュームには、今は使っていない `mypage_service_user` ロール（auth-db）・`team_content` テーブル（team-db）・デモユーザー `user_atomos`（profile-db）が残っていることがあります（害はありません。消す SQL は [`EditAI.md` 5 章](EditAI.md#5-データベース)）。

各テーブルのカラム定義は [`EditAI.md` のデータベース節](EditAI.md#5-データベース) を参照してください。

### オブジェクトストレージ（MinIO ×1）

MinIO は 1 台で、バケットとサービスごとのユーザーで権限を分けています。データはホストの `backend/storage_data/` に保存されます。

| バケット | 中身 | 公開 |
|---|---|---|
| `videos` | HLS（`<id>/...`）、サムネイル（`thumbnails/<id>`） | 匿名ダウンロード可 |
| `games` | ゲーム本体（`<id>/...`）、サムネイル（`thumbnails/<id>`） | 匿名ダウンロード可 |
| `static-sites` | サイト本体（`<id>/...`）、サムネイル（`thumbnails/...`） | 匿名ダウンロード可 |
| `music` | 音声の HLS（`<id>/stream/...`）、ジャケット画像（`<id>/cover/...`） | 匿名ダウンロード可 |
| `user-profiles` | アイコン（`icons/`）、背景（`backgrounds/`） | 匿名ダウンロード可 |
| `raw-files` | スキャン前のファイル | 非公開 |
| `clean-files` | スキャンで問題なしと判定されたファイル | 非公開 |
| `quarantine` | マルウェアの疑いがあるファイル | 非公開 |

### Redis

| キー | 用途 |
|---|---|
| `sfsp:scan_queue` | スキャン待ちのジョブ ID |
| `sfsp:completed:*` | スキャン結果イベント（上の表を参照） |
| `<キュー名>:processing` | 取り出し済み・処理中のメッセージ（`Ack` で削除、起動時に元のキューへ戻す） |
| `sfsp:scan_queue:dead` | 5 回失敗したスキャンジョブ（手動確認用） |
| `blocklist:<jti>` | 使えなくした JWT（ログアウト・セッションの削除・アカウント削除。有効期限まで保持。JWT を検証する全サービスが確認） |
| `oauth_code:<code>` | Google ログイン後のワンタイムコード（60 秒・1 回限り） |
| `login_fail:*`、`register_rate:*` | ログインの失敗の数（アカウントごと）、登録の数（IP ごと・1 時間） |
| `mfa_setup:*`、`mfa_challenge:*` | 有効にする前の二段階認証の鍵（10 分）、ログインの 2 段目の引換券（5 分） |

Redis は `REDIS_PASSWORD` によるパスワード必須の設定で、ホストには公開していません。

---

## API 一覧

すべて `http://localhost:3001` 経由でアクセスします。「認証」が JWT のものは `Authorization: Bearer <token>` が必要です。

### 認証 — `/api/auth`（auth-service）

| メソッド | パス | 認証 | 説明 |
|---|---|---|---|
| GET | `/config` | — | 画面の出し分け用。`{"local_registration", "google_login", "mfa_available"}` |
| POST | `/register` | —（管理者は管理者コード） | `{"username", "password", "display_name"?, "adminCode"?}`。`username` はログイン用（半角の英字・数字・`_`、3〜20 文字、大文字・小文字を区別しない）、`display_name` は画面に出す名前（省略するとユーザー名）。`adminCode` 付きは管理者アカウント（`admin` などの予約名もこのときだけ使える）。付けない登録は `LOCAL_REGISTRATION_ENABLED=true` のときだけ（それ以外は 403）。成功するとそのままログイン（201 `{"token", ...}` + Cookie）。同じユーザー名は 409、IP ごと・サイト全体の上限を超えると 429、Redis に届かなければ 503 |
| POST | `/login` | — | ローカルログイン。`{"username", "password"}`（古いアカウントは `username` にメールアドレス。`"email"` のキーでも受け付ける）→ `{"token", "must_change_password"}` + Cookie。二段階認証があれば `{"mfa_required": true, "mfa_token"}` |
| POST | `/login/mfa` | — | ログインの 2 段目。`{"mfa_token", "code"}`（6 桁か予備コード）→ `{"token", ...}` + Cookie。間違いの 401 には `retryable`（もう一度入れられるか）が付く |
| POST | `/refresh` | Cookie | 更新用 Cookie（`atm_refresh`）で新しいアクセストークンを出す（Cookie も作り直す）。401 はログインし直し、409 は同じセッションの更新が同時に来たので少し待って送り直す |
| GET | `/google/login` | — | Google ログイン開始（Google の認証情報が設定されている場合のみ有効） |
| GET | `/google/callback` | — | Google からのコールバック。成功すると `/login/success?code=...` にリダイレクト（コードは 60 秒・1 回限り。JWT は URL に載せない） |
| POST | `/oauth/exchange` | — | ワンタイムコードを JWT に交換。`{"code"}` → `{"token"}` + Cookie（無効・期限切れは 401） |
| POST | `/logout` | Cookie（あれば JWT も） | セッションとトークンを無効化（トークンが切れていてもできる） |
| GET | `/me` | JWT | 自分のアカウント情報 `{"id", "email", "login_id", "username", "provider", "isAdmin", "status"}`（`provider` は `local` / `google`。`login_id` はローカルのアカウントのログイン ID。`email` は Google と古いアカウントだけで、新しいローカルのアカウントは `""`。`username` は表示名） |
| DELETE | `/me` | JWT | アカウントと投稿コンテンツを削除 |
| POST | `/password` | JWT | パスワード変更。`{"current_password", "new_password"}`。ほかの端末のログインは全部切れる。今のパスワードが違えば 400 |
| GET / POST | `/mfa`、`/mfa/setup`、`/mfa/enable`、`/mfa/disable`、`/mfa/recovery-codes` | JWT | 二段階認証の状態・設定・解除・予備コードの作り直し（有効にするとほかの端末のログインは切れる） |
| GET / DELETE / POST | `/sessions`、`/sessions/:id`、`/sessions/revoke-others` | JWT | ログイン中の端末の一覧・1 つをログアウト・この端末以外をログアウト |
| POST | `/admin/temp-password` | JWT（管理者） | 仮パスワードを出す（パスワードを忘れた人を戻すただ 1 つの方法）。`{"username", "reset_mfa", "admin_password", "admin_code"?}`（`username` は相手のユーザー名。古いアカウントはメールアドレス。`"email"` のキーでも受け付ける）→ `{"temp_password", "mfa_reset"}`。管理者本人の確認し直しが要る（Google の管理者は 10 分以内にログインし直す）。管理者のアカウントには出せない（403） |

リクエストの本文は 64KiB までです。リクエストとレスポンスの詳細は [`Docs/Auth.md`](Docs/Auth.md) にあります。

### プロフィール — `/api/profile`（profile-service）

| メソッド | パス | 認証 | 説明 |
|---|---|---|---|
| GET | `/me` | JWT | 自分のプロフィール（無ければ自動作成） |
| GET | `/status` | JWT | 自分のアカウント状態 |
| GET | `/:userId` | — | 指定ユーザーの公開プロフィール |
| PUT | （ベースパス） | JWT | 表示名・自己紹介の更新。`{"username", "bio"}`（この `username` は表示名。ログイン用のユーザー名は変えられない） |
| PUT | `/icon` | JWT | アイコン更新（multipart `icon`、スキャン後に反映） |
| PUT | `/background` | JWT | 背景画像更新（multipart `background`、スキャン後に反映） |

内部専用の API は `/api/profile` の外にあり、Nginx からは届きません（Nginx は `/api/profile/internal/` も 404 にします。`X-Internal-Key` が `INTERNAL_API_KEY` と一致しない場合は 403）。

| メソッド | パス | 説明 |
|---|---|---|
| POST | `/internal/create` | auth-service からの初期プロフィール作成。`{"user_id", "username"}` |
| DELETE | `/internal/users/:userId` | アカウント削除時のプロフィール・画像の削除 |

### 動画 — `/api/videos`

| メソッド | パス | 担当 | 認証 | 説明 |
|---|---|---|---|---|
| POST | `/upload` | video-upload-api | JWT | 動画アップロード（multipart `video`、`title`、`description`） |
| DELETE | `/delete/:id` | video-upload-api | JWT（投稿者 / 管理者） | 動画削除（Nginx が `/api/videos/:id` に書き換えて転送） |
| DELETE | `/:id/thumbnail` | video-upload-api | JWT（投稿者 / 管理者） | サムネイル削除 |
| GET | （ベースパス） | video-worker | — | 一覧（`?q=` で検索、`?team=` でチーム限定。公開済みのみ） |
| GET | `/:id` | video-worker | — | 詳細（投稿者・管理者以外は公開済みのみ。チーム限定は閲覧権限が必要） |
| PUT | `/:id` | video-worker | JWT（投稿者 / 管理者） | タイトル・説明・サムネイルの更新 |
| GET | `/:id/stream/<path>` | Nginx → MinIO | — | HLS（`playlist.m3u8` とセグメント） |

### ゲーム — `/api/games`（game-upload-api）

| メソッド | パス | 認証 | 説明 |
|---|---|---|---|
| POST | `/upload` | JWT | ゲームアップロード（multipart `game`、`thumbnail`、`title`、`description`） |
| GET | （ベースパス） | — | 一覧（`?q=` で検索、`?team=` でチーム限定） |
| GET | `/:id` | — | 詳細（投稿者・管理者以外は公開済みのみ。チーム限定は閲覧権限が必要。投稿者・管理者には処理の詳細 `processing_details` も返す） |
| PUT | `/:id` | JWT | タイトル・説明・サムネイルの更新 |
| PUT | `/adjust/:id` | JWT | 表示調整。`{"scale", "offset_x", "offset_y"}` |
| DELETE | `/:id` | JWT | ゲーム削除 |
| DELETE | `/:id/thumbnail` | JWT | サムネイル削除 |

### 静的サイト — `/api/static-sites`（static-site-upload-api）

| メソッド | パス | 認証 | 説明 |
|---|---|---|---|
| POST | `/upload` | JWT | サイトアップロード（multipart `file`、`thumbnail`、`title`、`description`） |
| GET | （ベースパス） | — | 一覧（`?q=` で検索、`?team=` でチーム限定） |
| GET | `/:id` | — | 詳細（投稿者・管理者以外は公開済みのみ。チーム限定は閲覧権限が必要） |
| PUT | `/:id` | JWT | タイトル・説明の更新 |
| DELETE | `/:id` | JWT | サイト削除 |
| DELETE | `/:id/thumbnail` | JWT | サムネイル削除 |

### 音楽 — `/api/music`（music-api）

項目・応答の形は [`Docs/Music.md`](Docs/Music.md) の 8 章にあります。

| メソッド | パス | 認証 | 説明 |
|---|---|---|---|
| POST | `/upload` | JWT | 音楽アップロード（multipart `audio`、`title`、`artist`、`description`、任意で `team_id`・ジャケット画像 `thumbnail`）→ 202 `{"musicId", ...}` |
| POST / PUT | `/upload/chunks`、`/upload/chunks/:id/:index` | JWT | 分割アップロード（画面は 50 MiB ずつ送り、`upload` に `upload_id` を渡す） |
| GET | （ベースパス） | — | 一覧（`?q=` でタイトル・アーティストを検索、`?team=` でチーム限定。公開済みのみ） |
| GET | `/:id` | — | 詳細（投稿者・管理者以外は公開済みのみ。チーム限定は閲覧権限が必要） |
| PUT | `/:id` | JWT（投稿者 / 管理者） | 曲名・アーティスト・説明・ジャケット画像（`cover`）の更新 |
| DELETE | `/:id` | JWT（投稿者 / 管理者） | 曲の削除（変換中なら止める） |
| DELETE | `/:id/cover` | JWT（投稿者 / 管理者） | ジャケット画像の削除 |
| GET | `/:id/stream/<path>`、`/:id/cover/<name>.jpg` | — | HLS（`playlist.m3u8` とセグメント）とジャケット画像（Nginx → MinIO） |

### マイページ — `/api/my`（mypage-service）

| メソッド | パス | 認証 | 説明 |
|---|---|---|---|
| GET | `/videos` | JWT | 自分の動画 |
| GET | `/games` | JWT | 自分のゲーム |
| GET | `/static-sites` | JWT | 自分の静的サイト |
| GET | `/music` | JWT | 自分の音楽 |

### チーム — `/api/teams`（team-service）

チームは 24 文字のトークン（URL）で識別します。ロールは `owner` > `admin` > `member` の 3 段階です。

| メソッド | パス | 認証 | 説明 |
|---|---|---|---|
| GET | （ベースパス） | — | 公開チーム一覧 |
| GET | `/mine` | JWT | 自分が参加しているチーム |
| POST | （ベースパス） | JWT | チーム作成。`{"name", "description", "is_public", "auto_approve", "allow_member_invite"}` |
| GET | `/:token` | — | チーム詳細 |
| PATCH | `/:token` | owner | チーム情報の更新 |
| DELETE | `/:token` | owner | チーム削除 |
| GET | `/:token/permission` | — | 呼び出し元の閲覧・投稿権限（各アップロード API が使用） |
| GET | `/:token/members` | member 以上 | メンバー一覧 |
| POST | `/:token/members` | admin 以上 | メンバー追加 |
| DELETE | `/:token/members/:userId` | admin 以上 | メンバー削除 |
| POST | `/:token/join` | JWT | 加入申請（公開チームのみ。`auto_approve` なら即参加） |
| GET | `/:token/join-requests` | admin 以上 | 加入申請一覧 |
| PATCH | `/:token/join-requests/:requestId?action=approve\|reject` | admin 以上 | 加入申請の承認・却下（保留中の申請のみ） |
| DELETE | `/:token/join-requests` | JWT | 自分の加入申請を取り消し |
| POST | `/:token/content` | member 以上 | チーム内投稿の作成。`{"title", "body"}` |
| GET | `/:token/content` | 公開チームは不要 | 投稿一覧 |
| GET | `/:token/content/:contentID` | 同上 | 投稿 1 件 |

### SFSP — `/api/v1`（sfsp-api、内部専用）

Nginx からは公開されておらず、各サービスからのみ呼び出されます。`/api/v1/*` にはヘッダー `X-SFSP-API-Key`（`SFSP_API_KEY` と一致）が必須で、違うと 401 です。

| メソッド | パス | 説明 |
|---|---|---|
| POST | `/api/v1/files` | スキャン依頼（multipart `file`、`target_service`）→ `{"file_id", "job_id", "status"}` |
| GET | `/api/v1/jobs/:id` | ジョブの状態 |
| GET | `/api/v1/results/:id` | スキャン結果 |
| GET | `/health` | ヘルスチェック |

### 監視ダッシュボード — `http://localhost:8090`（mon-backend）

| メソッド | パス | 説明 |
|---|---|---|
| GET | `/api/containers` | コンテナ一覧 |
| GET | `/api/containers/stats` | CPU・メモリ使用率 |
| GET | `/api/connections/count` | 直近 5 分のアクセス元 IP 数（アクティブユーザーの推定） |
| GET | `/api/topology` | サービス構成図のデータ |
| GET | `/api/volumes` | Docker ボリューム一覧 |
| GET / POST / DELETE | `/api/minio/{list,upload,delete}/{containerName}` | MinIO のバケット・オブジェクト操作 |
| GET (WebSocket) | `/ws/logs?container=<名前>` | コンテナログのリアルタイム表示 |

ダッシュボードは参照用で、コンテナの再起動などの操作はできません（MinIO のオブジェクトの操作だけ可能）。全ルートで HTTP Basic 認証（`MONITOR_USERNAME` / `MONITOR_PASSWORD`）が必要です（未設定だと 503）。加えて、許可されたホスト（`localhost` / `127.0.0.1`）以外からのリクエストや、Origin が異なるリクエストは 403 で拒否されます。

---

## ディレクトリ構成

```
.
├── backend/
│   ├── auth/
│   │   ├── auth-worker/              # auth-service
│   │   └── auth-datebase/auth-db/    # auth-db の init.sql（compose が使用）
│   ├── profile-service/
│   │   ├── profile-worker/           # profile-service
│   │   ├── mypage-worker/            # mypage-service
│   │   └── profile-db/               # profile-db の init.sql
│   ├── team-service/
│   │   ├── team-worker/              # team-service
│   │   └── team-db/                  # team-db の init.sql
│   ├── video-service/
│   │   ├── video-upload-api/         # 動画アップロード + HLS 変換
│   │   ├── video-worker/             # 動画の参照・編集 API
│   │   └── upload_workdir/           # 動画変換の一時作業領域
│   ├── game-service/
│   │   ├── game-upload-api/
│   │   └── game-worker/
│   ├── static-site-service/
│   │   ├── static-site-upload-api/
│   │   └── static-site-worker/
│   ├── music-service/
│   │   ├── music-api/                # 音楽（受け付け + HLS 変換 + 参照・編集・削除）
│   │   └── upload_workdir/           # 音楽変換の一時作業領域
│   ├── security/
│   │   ├── sfsp/                     # SFSP（cmd/、internal/、docker/、yara-rules/、docs/）
│   │   └── sfsp-db/                  # sfsp-db のスキーマ
│   ├── datebase/app-db/              # app-db の init.sql
│   ├── secret-check/                 # secret-check が使う .env の秘密値の確認スクリプト
│   ├── db-init/                      # db-role-init が使う DB ロールのパスワード同期スクリプト
│   ├── minio-init/                   # MinIO のポリシー JSON
│   ├── shared/                       # Go の共通パッケージ（キュー名・イベント型など）
│   └── storage_data/                 # MinIO のデータ（実行時に作成）
├── frontend/
│   ├── src/                          # React（pages/、components/、context/、api/）
│   └── nginx.conf                    # API ゲートウェイの設定（イメージにもコピーされ、compose がマウントして上書き）
├── monitoring-service/               # 監視ダッシュボード（別 compose）
├── Docs/                             # MinIO・Nginx・API・音楽などの補足資料
├── docker-compose.yml                # 全サービスの定義（構成の正）
├── .env.example                      # 環境変数のテンプレート（.env はイメージに入らない）
├── EditAI.md                         # AI 向け詳細仕様
├── AI_PROJECT_GUIDE.md               # AI 向けの入門ガイド
├── SECURITY_EXPLANATION.md           # セキュリティ設計
├── setup.sh / setup/                 # セットアップ（Mac / Linux の入口と、コンテナで動く本体）
├── backup.sh / restore.sh / backup/  # バックアップと戻す（入口と、コンテナで動く本体 backup/tool.sh。Windows は .bat）
└── *.bat                             # 管理用スクリプト（Windows）
```

---

## 管理用スクリプト

| スクリプト | 内容 |
|---|---|
| `setup.sh` / `setup.bat` | 初回セットアップ。`.env` を作り（あれば空の秘密値と足りない項目だけ埋め）、ビルドして起動。`--no-start`・`--yes` あり。Mac / Linux は `setup.sh`、Windows は `setup.bat` |
| `start.bat` | 起動（`docker compose up -d`） |
| `stop.bat` | 停止（`docker compose down`） |
| `update.bat` | `git pull` の後、全コンテナを停止し、キャッシュなしで再ビルドして起動 |
| `clean.bat` | **コンテナ・ネットワーク・全ボリューム・ローカルイメージを削除（DB のデータは消えます）**。MinIO のデータ（`backend/storage_data/`）はホスト上のディレクトリなので消えません |
| `cleanup_games.bat` | ゲームの DB レコードを消し、`games` バケットを空にする |
| `cleanup_static_sites.bat` | 静的サイトの DB レコードを消し、`static-sites` バケットを空にする |
| `cleanup_videos.bat` | `videos` バケットと動画の作業ディレクトリを空にする（DB レコードは残る） |
| `cleanup_music.bat` | `music` バケットと音楽の作業ディレクトリを空にする（DB レコードは残る） |
| `cleanup_profiles.bat` | `user-profiles` バケットを空にする |
| `cleanup_storage.bat` | 動画・音楽・ゲーム・プロフィール・静的サイトのバケットと作業ディレクトリを空にする（DB と SFSP 系は触らない） |
| `cleanup_sfsp_minio_data.bat` | SFSP 用の `raw-files` / `clean-files` / `quarantine` バケットを空にする |
| `cleanup_auth_db.bat` | auth-db のボリューム（アカウント情報）を削除 |
| `create_go_work.bat` | Go ワークスペース（`go.work`）の作成（Docker の Go イメージで、14 モジュールを登録） |
| `backup.sh` / `backup.bat` | 鍵・`.env`・auth_db を暗号化して置き場所に取る（`--all` で作品も）。毎日・毎週・毎月の数だけ残す。下の「バックアップと戻し方」 |
| `restore.sh` / `restore.bat` | バックアップから戻す（`--check` は戻さずに確かめるだけ） |

削除系のスクリプトは元に戻せません。`cleanup_*.bat` は稼働中のコンテナ（`atmosidea-minio`、DB を触るものは `atmosidea-app-db`）に対して実行するので、**実行前にスタックを起動しておいてください**（停止中なら中止します）。MinIO の認証情報は実行時にコンテナ内の環境変数から読むので、スクリプトには書かれていません。

> **プロジェクト名に注意**: `docker compose` はフォルダ名からプロジェクト名を決めます。フォルダ名が違うと別プロジェクトとして新しい空のボリュームが作られ、既存の DB が見えなくなります。複数のフォルダで使う場合は、`.env` に `COMPOSE_PROJECT_NAME=<固定の名前>` を書いて固定してください。


### バックアップと戻し方

設計と理由は [`Docs/AuroraLoginMove.md`](Docs/AuroraLoginMove.md) 3 章。ホストに要るのは Docker だけです（暗号化は `postgres:16` のコンテナの中の `openssl` で行います）。

**取るもの**

| 範囲 | 中身 |
|---|---|
| 既定 | Aurora-Link の鍵と設定（`aurora_edge_data` の `identity.json`・`state.json`・`release-code.txt`）、`.env` 丸ごと、auth_db（`pg_dump`） |
| `--all` | 上に加えて、app_db・profile_db・team_db と `backend/storage_data/`（MinIO の作品） |

1 つの `atomosidea-<鯖の印>-<日時>-<keys|all>.tar.enc`（AES-256、合言葉から PBKDF2 で鍵を作る、600）にまとめ、中に目録（`manifest.json`：時刻・コミット・ノード ID・ログインの鍵の指紋・行数・各ファイルの SHA-256。秘密値は入れない）を入れます。
鯖の印はノード ID の先頭 8 文字です（Aurora-Link の鍵が無い鯖は `db` と DB の識別子から作る 6 文字）。
取るたびに auth_db の `site_backups` に記録し、管理画面の知らせに使います。Redis は入れません。
取るときも戻すときも、平文はコンテナの中のメモリ（tmpfs）にだけ置きます。`--all` を取るときだけは大きいので、`run --rm` で消えるボリューム（ディスク）に置きます。

**古いものを消す**：残す数（`BACKUP_KEEP`）を超えたものは、取ったあとに消します。消すのは**この鯖の印**で、同じ範囲（`keys` か `all`）の名前のものだけです。置き場所を 2 つの鯖で分け合っても、相手のものは消しません。
前の形の名前（印の無い `atomosidea-<日時>-<範囲>.tar.enc`）と、日付の読めない名前は消しません。新しい形のバックアップが取れて `./restore.sh --check` で確かめられたら、要らなくなった前の形のものは手で消してください（戻すことと確かめることは、前の形のままでもできます）。
**鯖の印が変わったときも同じです**（Aurora-Link をあとで使い始めた（`db…` → ノード ID）、新しい機械に戻した（Aurora-Link の鍵の無い鯖は DB の識別子が変わる）など）。前の印のものは自動では消えないので、新しい印のものが取れて確かめられたら、手で消してください。
Aurora-Link を使う設定（`COMPOSE_PROFILES` に `aurora`）なのに鯖の鍵が見つからないときは、バックアップを置かずに止まります（鍵の入らないバックアップを「できました」にしないため）。

**設定**（引数・環境変数・`.env` のどれでも。どれも秘密ではありません）

| 変数 | 引数 | 内容 |
|---|---|---|
| `BACKUP_DIR` | `--dir` | 置き場所。**この鯖と別のディスクか別の機械**（外付けのディスク・NAS のマウントなど）。同じディスクなら注意を出します |
| `BACKUP_PASSPHRASE_FILE` | `--pass` | 合言葉のファイル（1 行目、12 文字以上、`chmod 600`）。`.env` には書かない（一緒に盗まれないように）。置き場所の中にも置かない |
| `BACKUP_KEEP` | `--keep` | 残す数「日,週,月」（既定 `7,4,3`：毎日 7 個・毎週 4 個・毎月 3 個。範囲ごと） |

**毎日動かす**（入れるかどうかはオーナーが決めます。スクリプトは自分では入れません）

```bash
# cron（Linux・Mac）。docker に sudo が要るなら root の crontab に書く
15 3 * * * cd /path/to/Atomosidea && ./backup.sh >> /var/log/atomosidea-backup.log 2>&1
```

```
rem Windows（タスク スケジューラ。毎日 3:15）
schtasks /Create /SC DAILY /ST 03:15 /TN "Atomosidea backup" /TR "C:\path\to\Atomosidea\backup.bat"
```

`update` の前と、共通ログインを初めてオンにする前にも取ってください。3 か月に 1 回は `./restore.sh --check <ファイル>` で開けるか確かめます（管理画面の「戻せるか確かめた日」に記録されます）。

**新しい機械に戻す**

1. **古い機械を止める**（同じ鍵の鯖を 2 台同時に動かすと、相手はどちらが本物か分からなくなります）。
2. 新しい機械に Docker を入れ、リポジトリを、バックアップを取ったときと同じコミットで取る（`./restore.sh --check` の `commit=`）。**`setup.sh` は流さない**（鍵が全部作り直されます）。
3. `./restore.sh --pass <合言葉のファイル> <ファイル>`：開いて確かめ → `.env` を置く → DB だけ起こして戻す → Aurora-Link の鍵を戻す → DB のロールのパスワードを `.env` に合わせる → ノード ID・ログインの鍵の指紋・行数が目録と同じかを確かめる。
   `.env`・アカウント・別の鍵がもうある機械では止まります（上書きするなら `--force`。前の `.env` は `.env.before-restore-*` に残ります）。`--all` なら、作品の DB（app_db・profile_db・team_db）と `backend/storage_data` が空でなくても止まります。
   **別の鯖の鍵**を上書きするときは、`--force` でも、上書きされるノード ID の先頭 8 文字を打つか、`--confirm-node <8 文字>` で渡します（Windows は `--confirm-node`）。
   DB にも鍵にも触る前に止めたときは、置いた `.env` を前のものに戻します（無かったなら消します）。
4. 公開の接続先が変わったなら `.env` の `AURORA_PUBLIC_ENDPOINTS` を直し、`docker compose up -d --build`（`--start` を付ければ 3 のあとにここまで行います）。
5. 管理画面（`/admin/aurora`）で、ノード ID とログインの鍵の指紋がバックアップと同じか、相手が数分でつながるかを見ます。

**動いている鯖のアカウントの DB だけ戻す**（ID 鯖へまとめて移す日の戻し方。Mac / Linux だけ）

`./restore.sh --accounts-only <--all のファイル> --confirm-node <この鯖のノード ID の先頭 8 文字>`：auth-service・profile-service を止め、auth_db と profile_db だけをバックアップのものに戻します（作品の DB・保存場所・`.env`・鍵は戻しません）。
`.env` が `MAINTENANCE_MODE=true` のときだけ動き、この鯖の今の鍵（ノード ID とログインの鍵）と同じバックアップだけを受け付けます。使う場面と次の手順は Docs/Auth.md の「ID 鯖へまとめて移す」。

**同じ機械にほかの環境があるとき**（`COMPOSE_FILE`・`COMPOSE_PROJECT_NAME`・`docker-compose.override.yml` でネットワークや名前を替えている）

- `backup.sh`・`restore.sh` は、この環境の auth-db が動いていれば、そのコンテナが覚えている compose のファイルの並び（docker compose が実際に使ったもの）を使います。動いていなければ docker compose と同じ順で決めます：環境変数の `COMPOSE_FILE` → `.env` の `COMPOSE_FILE`（`export` や `=` の前後の空白も読む）→ `compose.yaml`・`docker-compose.yml` などと、あれば `compose.override.yml`・`docker-compose.override.yml` など。その後ろに `backup/compose.yml` を重ねます。どちらで決めたかを表示します。
- つなぐ DB は、この環境（compose のプロジェクト）の DB のコンテナだけです。`auth-db` の名前が別の環境の DB に届くとき（override が読まれず、本体の `backend-db-network` につながったときなど）は、つなぐ前に止まります。つないだ DB の IP を表示します。
- `restore.sh` は、戻した `.env` の `COMPOSE_PROJECT_NAME`（か、環境変数）のプロジェクトの DB のコンテナが、この機械の**別のディレクトリ**にあれば止まります（見るのは DB のコンテナだけ。監視サービスの `mon-*` は同じ `.env` で別のディレクトリから起こすので数えません）（元の鯖の DB を上書きしないように）。同じ機械で試すときは `COMPOSE_PROJECT_NAME=別の名前 ./restore.sh ...` で流し、ネットワークの名前も override で替えてください。
- `restore.sh --check` が「戻せるか確かめた日」を記録するのは、バックアップのノード ID とログインの鍵の指紋が、この鯖の今のものと同じときだけです。

スクリプトの試験は `sudo sh backup/test/test-tool.sh`（中身）と `sudo sh backup/test/test-entry.sh`（入口。リポジトリを一時ディレクトリに写し、名前を替えた別のプロジェクトで取って戻す）。
---

## セキュリティ

詳細は [`SECURITY_EXPLANATION.md`](SECURITY_EXPLANATION.md) を参照してください。要点は次のとおりです。

| 対策 | 内容 |
|---|---|
| アップロードのスキャン | zip は展開した中身すべてを ClamAV（再帰）と YARA で検査。判定は終了コードで行い、スキャナーのエラーは「公開しない」側に倒す |
| サンドボックス | スキャナーはネットワーク遮断・全 capability 削除・`no-new-privileges`・メモリ / CPU / プロセス数の上限・30 分のタイムアウト付きのコンテナで実行 |
| オリジン分離 | ゲームと静的サイトは `<id>.localhost` で配信。メインオリジンでユーザーの HTML を配信しない |
| ユーザーのファイルの配信 | サムネイル・プロフィール画像・HLS（動画・音楽）・ジャケット画像には `Content-Security-Policy: sandbox` と `X-Content-Type-Options: nosniff` を付与。サムネイル等は画像形式のみ保存。音楽は音声・ジャケット画像とも FFmpeg で作り直したものだけを配信 |
| 認証・認可 | JWT（HS256 固定、`jti` 必須、15 分）。編集・削除は投稿者本人か管理者のみ。ログアウトしたトークンは Redis のブロックリストで無効化し、JWT を検証する全サービスが確認（Redis エラー時は拒否） |
| ログイン状態 | 更新用トークンは HttpOnly・`SameSite=Strict` の Cookie（`Path=/api/auth`）。使うたびに作り直し、1 つ前のものが 60 秒より後に使われたら盗用とみなしてセッションを消す。ログイン中の端末を一覧・ログアウトできる |
| ログイン | パスワードは bcrypt。同じアカウントへの失敗が続くとロック。登録は IP ごと・サイト全体で回数を制限（Redis に届かなければ登録・ログインとも断る）。認証アプリの二段階認証（鍵は `MFA_ENCRYPTION_KEY` で暗号化）。ログインはユーザー名（半角の英字・数字・`_` だけにして、見た目の似た文字でのなりすましを防ぐ。`admin` などは予約名）。メールアドレスは集めない（[`Docs/Auth.md`](Docs/Auth.md)） |
| Google ログイン | state を Cookie と定数時間で照合。JWT は URL に載せず、60 秒・1 回限りのコードを `POST /api/auth/oauth/exchange` で交換 |
| ストレージの権限 | MinIO はサービスごとのユーザーで、各自のバケットのみ操作可能 |
| ネットワーク分離 | `atmosidea-network` と Aurora-Link の `aurora-edge-net`（aurora-edge だけ）以外は `internal: true`。sfsp-db は専用ネットワーク。DB・Redis・MinIO はホストに公開しない |
| Redis | `requirepass`（`REDIS_PASSWORD`）で保護 |
| サービス間通信の認証 | sfsp-api は `X-SFSP-API-Key`、内部 API（`/internal/...`）は `X-Internal-Key` が必須。Nginx は `/internal` を 404 にする |
| Docker ソケットの扱い | sfsp-worker は Docker ソケットを直接マウントせず、`sfsp-docker-guard`（リクエスト本文まで検査）→ `sfsp-docker-proxy` 経由でサンドボックスに必要な API だけを使う。監視ダッシュボードの `mon-backend` も読み取り専用の `mon-docker-proxy`（GET/HEAD だけ）経由 |
| 秘密情報の配布 | `.env` はイメージに焼き込まない（`.dockerignore` で除外）。各コンテナには、そのサービスが使う環境変数だけを compose の `environment:` で渡す（`env_file` は使わない） |
| アップロードの上限 | 各 API でサイズ上限（超過は 413）、zip の展開にも件数・サイズ・圧縮率などの上限（zip bomb 対策） |
| 監視ダッシュボード | HTTP Basic 認証（`MONITOR_USERNAME` / `MONITOR_PASSWORD`）。127.0.0.1 のみに公開し、許可外のホスト・Origin のリクエストを拒否 |

既知の課題（未対応の項目）は [`EditAI.md` の既知の問題](EditAI.md#15-既知の問題未対応) にまとめています。

---

## トラブルシューティング

| 症状 | 確認すること |
|---|---|
| サービスが起動しない | `docker compose logs <サービス名>`。多くは `.env` の設定漏れか依存サービスの起動失敗 |
| `.env` に書いた値がコンテナに届かない | 各サービスは `docker-compose.yml` の `environment:` に書かれた変数しか受け取りません。そのサービスの `environment:` に追加してから `docker compose up -d` |
| MinIO の `Access Denied` / `InvalidAccessKeyId` | `.env` の `*_MINIO_*` と `SFSP_*_KEY` が揃っているか。`minio-init` のログ（`docker logs atmosidea-minio-init`）でユーザー作成が成功しているか |
| アップロードが `scanning` のまま | `sfsp-worker` のログ。ジョブが `Finished processing job` まで進んでいるか |
| 正常なファイルが `malicious` / `failed` になる | `sfsp-db` の `scan_results.raw_output` で ClamAV の出力を確認 |
| ウイルス定義が古いと警告される | `docker compose build --pull sfsp-clamav-client` でスキャナーのイメージを作り直す（ビルド時に `freshclam` で更新） |
| ログイン直後にログアウトされる | ブラウザの開発者ツールで `/api/profile/me` と `/api/auth/refresh` の応答を確認（ログアウトされるのは、401 のあと更新もできなかったときだけ）。`atm_refresh` の Cookie が届いているか |
| ゲーム・サイトが表示されない | `http://<id>.localhost:3001/` で直接開けるか。`static-sites` / `games` バケットにファイルがあるか（監視ダッシュボードのストレージブラウザで確認可能） |
| Go のビルドで `exit status 128` | `go.mod` に `replace github.com/atmosidea/shared => ../../shared` があるか |
| Go のビルドで `missing go.sum entry` | Dockerfile は `go mod tidy` を実行しません。依存を変えたらローカルで `go mod tidy` して `go.mod` / `go.sum` をコミットする |
| frontend のビルドで `npm ci` が失敗 | `package.json` と `package-lock.json` が食い違っている。`npm install --legacy-peer-deps` で lock を更新する |
| `upload_workdir` が無い | 問題ありません。起動時に自動で作成されます |
| Redis の `NOAUTH` / sfsp-api や compose が起動しない | `.env` の `REDIS_PASSWORD` / `SFSP_API_KEY` / `INTERNAL_API_KEY` が空でないか。`.env.example` から作り直した場合は値を設定する |
| サービス間の呼び出しが 401 / 403 | `X-SFSP-API-Key`（sfsp-api）や `X-Internal-Key`（内部 API）が `.env` の値と一致しているか |
| `network ... needs to be recreated` | ネットワーク定義が変わっています。監視ダッシュボードを止めてから `docker compose down` → `up -d --build` |
| 監視ダッシュボードが 503 / 401 | `.env` の `MONITOR_USERNAME` / `MONITOR_PASSWORD` を設定し、`--env-file ../.env` を付けて起動しているか |
| `db-role-init` がエラーで止まる | 古い DB ボリュームに `sfsp_worker` などのロールが無い可能性。該当の `init.sql` を手動で流すか、ボリュームを作り直す |

---

## 開発規約

### ブランチ

| ブランチ | 用途 |
|---|---|
| `master` | 安定版 |
| `work` | 開発中。動作を確認できたら `master` にマージ |
| `oldest` | 最も古い、動作が完全に保証された版 |

### コミットメッセージ

[Conventional Commits](https://www.conventionalcommits.org/) を推奨します（`feat:` / `fix:` / `docs:` / `style:` / `refactor:` / `test:` / `chore:`）。

例: `feat(auth): add google oauth2 login functionality`

### コードスタイル

- **Go**: `gofmt` と `goimports` で整形
- **TypeScript / React**: Prettier と ESLint（`frontend/.eslintrc.cjs`。コミット前に `frontend/` で `npm run lint`。監視ダッシュボードは `monitoring-service/frontend/` で同様）


### CI/CD（想定）
=======
- **master:** 安定稼働版のメインブランチ。
- **work:** 開発したベータ版のみを置くブランチ。
- **oldest:** 動作完全保証のもっとも古いバージョンを置くブランチ。


---

## 関連ドキュメント


| ファイル | 内容 |
|---|---|
| [`EditAI.md`](EditAI.md) | AI が変更を行うための詳細仕様（パス・テーブル・キュー・制約・既知の問題） |
| [`AI_PROJECT_GUIDE.md`](AI_PROJECT_GUIDE.md) | AI 向けの入門ガイド（考え方と注意点） |
| [`SECURITY_EXPLANATION.md`](SECURITY_EXPLANATION.md) | セキュリティ設計の説明 |
| [`Docs/api_list.md`](Docs/api_list.md) | API の補足資料 |
| [`Docs/Auth.md`](Docs/Auth.md) | ログイン・セッション・二段階認証・仮パスワードの仕組みと運用 |
| [`Docs/AuroraLink.md`](Docs/AuroraLink.md) | Aurora-Link（鯖同士をつなぐ暗号化トンネル）の設計・使い方・実装の約束 |
| [`Docs/Music.md`](Docs/Music.md) | 音楽（アップロードとストリーミング再生）の流れと実装の契約 |
| [`Docs/Nginx.md`](Docs/Nginx.md) | Nginx 設定の補足資料 |
| [`Docs/MinIO_DB.md`](Docs/MinIO_DB.md) | MinIO と DB の補足資料 |
| [`monitoring-service/README.md`](monitoring-service/README.md) | 監視ダッシュボード |
| `backend/security/sfsp/docs/` | SFSP の ADR・運用手順・脅威モデル・インシデント対応 |
=======
- **Go:** `gofmt` と `goimports` でフォーマットを統一してください。
- **TypeScript/React:** PrettierとESLintを導入済みです。コミット前に`npm run lint`を実行してください。
