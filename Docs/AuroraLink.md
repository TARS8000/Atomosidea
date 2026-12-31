# Aurora-Link（Atomosidea の鯖同士をつなぐ仕組み）

Aurora-Link は、Atomosidea をセルフホストしている鯖同士を、**専用の暗号化トンネル**でつなぎ、
相手の鯖で公開されている動画を自分の鯖の画面から見られるようにする機能です。

- 通信路：WireGuard（無料の OSS、`golang.zx2c4.com/wireguard`）をユーザー空間で動かす。外側は UDP か TCP か、https の入口を通る WebSocket（`wss://`。4.3.1）。
  下に Tailscale などの VPN があってもよい（Deskmini の検証では Tailscale の上を通す）。
- トンネルの中：相手の公開鍵をピン留めした mTLS（TLS 1.3、Ed25519）の HTTP/1.1。
- 見せるもの：**ログインしていない人に見えるもの（公開・チームなしの動画）だけ**。ゲーム・静的サイトも同じ範囲で見せられる
  （既定は OFF。相手のゲーム・静的サイトは、この鯖の画面とは別のサイト（`AURORA_APPS_ORIGIN`）でだけ動かす。4.13）。
- 相互監視：相手から来る依頼と、相手から返ってくる中身を全部検査し、不正が続く相手は自動で隔離する。
- 自動公開モード（任意。既定 OFF）：ON にした鯖どうしは招待コードなしでつながる（アドレスで繋ぐ・種・紹介。4.14）。
- 感染時の孤立化：自分の鯖がおかしいとき（管理者の操作・トリップワイヤー・ホストの検知ツール）、
  全部の相手に「孤立します」と知らせてからトンネルを全部切る。解除はコードかホストの操作が要る。

> 共通ログイン（Aurora-Link でつながった鯖に、ホーム鯖のアカウントで入る）の設計と仮の実装は [AuroraLogin.md](AuroraLogin.md)。
> 入れると、下の「相手の鯖の利用者のアカウントは、この鯖には無い」という前提が変わる。

> この文書の「実装の契約」の節は、実装（`backend/aurora-link/`）・フロント・compose・試験が守る約束です。
> 食い違ったら、この文書を直してから実装を合わせてください。

---

## 1. 全体像

```
[相手の鯖]                                          [この鯖]
 aurora-edge ── WireGuard（UDP 51820 / TCP 7443）── aurora-edge  ← 外に開くのはこのコンテナだけ
                 └ トンネルの中：mTLS :443                │  aurora-internal（internal: true）
                                                          ▼
                                                     aurora-core ── aurora-site（internal） ── frontend（nginx）
                                                          │                                  ├ /api/aurora/* → aurora-core:8080
                                                          └─ 公開 API を匿名で読む ───────────┘ └ /api/videos/* など（既存）
```

| コンテナ | 役割 | ネットワーク | 持つ秘密 |
|---|---|---|---|
| `aurora-edge` | トンネル・相手の検査・隔離・自分の孤立化・設定の保存 | `aurora-edge-net`（外へ出る・ポート公開）、`aurora-internal` | ノードの鍵（`/data/identity.json`）、`AURORA_LINK_KEY` |
| `aurora-core` | 利用者・管理者向け API（:8080）、相手への公開データの用意（:8081）、相手のゲーム・静的サイトの配信（:8082。アプリのホストだけ） | `aurora-internal`、`aurora-site`（frontend だけ）。どちらも internal | `AURORA_LINK_KEY` だけ（DB・MinIO・Redis・JWT の鍵は持たない） |

- edge は Atomosidea のどのサービスにも直接届かない（`aurora-internal` には core しかいない）。外へ出るのは `aurora-edge-net` からだけ。
- core はこの鯖の nginx の公開 API を**匿名で**読むだけ。管理者の確認は利用者のトークンで `/api/auth/me`。
  core は `atmosidea-network` に入らないので、Redis・MinIO・各サービスに直接は届かない（`aurora-site` には frontend しかいない）。
  core は外へは出られない（入るネットワークは `aurora-internal`・`aurora-site` だけで、どちらも `internal: true`）。外の鯖とのやり取りは
  edge を通すだけ。隔離・孤立化を Discord などに知らせる仕組みは無い（管理画面の出来事の記録と edge のログで見る）。
- edge・core は起動の直後に自分を Landlock で閉じ込める（何も実行できない、書けるのは edge の `/data` だけ。`internal/sandbox`）。
- 既存のサービスの変更は、nginx に `/api/aurora/` の行き先を足すことと、画面（ページ 3 つ・ヘッダーのリンク）だけ。
  ゲーム・静的サイト（4.13）で足すのは、nginx のアプリのホストの server（`frontend/nginx/aurora-apps.conf`）と起動スクリプト、
  画面の CSP の `frame-src`、ページ 2 つ、トップページの 1 行。game・static-site のサービスは変えない（匿名の公開 API と、
  `<id>.<STATIC_SITE_DOMAIN>` の配信をそのまま読む）。

## 2. 守りたいことと、その手段

| 目標 | 手段 |
|---|---|
| ポートは Atomosidea 同士だけ | WireGuard は鍵を知らない相手のパケットに一切答えない（UDP はスキャンしても閉じて見える）。TCP は接続してから 10 秒のあいだに正しいハンドシェイクが通らなければ、何も返さずに切る（それまでに device へ渡すのは 16 件までで、WireGuard の形でないフレームはその場で切る。未認証の接続の枠が埋まれば古いものから追い出すので、鍵を知らない相手は CPU も接続の枠も奪えない）。外した・隔離した相手の TCP の接続はすぐ切る。登録した相手の公開鍵だけが通る。さらにトンネルの中で mTLS（相手の Ed25519 鍵のピン留め、トンネルのアドレスと鍵の両方が一致すること） |
| 他鯖の動画を見られる | `/aurora`（一覧）・`/aurora/<ノード>/videos/<ID>`（再生、HLS）・トップページの「ほかの鯖の動画」 |
| 他鯖のゲーム・静的サイトを遊べる・見られる（4.13） | `/aurora` のタブ・`/aurora/<ノード>/games/<ID>`・`/aurora/<ノード>/sites/<ID>`・トップページ。中身は **この鯖の画面と別のサイト**（`AURORA_APPS_ORIGIN`。自分で持つドメイン。nip.io などは上書きの印があるときだけ）の、アプリごとに違うオリジンで配信し、CSP（と Chrome の `Connection-Allowlist`）で同じオリジンの外へ出させず、この鯖の画面にだけ埋め込ませる（`frame-ancestors`）。画面の `frame-src` はアプリのページではそのアプリのオリジン 1 つだけ。iframe は sandbox（上の画面を替えさせない・ポップアップなし）。パス・種類・大きさを確かめ、相手のヘッダーは渡さない。見る・見せるは全体と相手ごとに既定 OFF |
| 招待なしでもつながれる（4.14） | 自動公開モード（既定 OFF）。扉は TCP の待ち受けの最初のフレームが `AURJ` ＋ 署名したカードのときだけ答え、OFF なら今までどおり何も返さない。自動の相手は 32 まで、つながらなければ 10 分で消す。自動の相手の知らせは自動の隔離の票に数えない。扉で来た相手の接続先は送信元の IP に絞る |
| 接続は設定で自由に切り替え | 全体の ON/OFF（OFF でポートも閉じる）、共有の ON/OFF、相手ごとに「つなぐ」「見る」「見せる」 |
| 感染したら切って孤立化 | 管理者のボタン・`docker exec <edge> /aurora-edge isolate`・トリップワイヤー（内部 API の鍵の誤りが続く、core から決まりにない依頼が来る）。孤立化の前に全員へ `isolating` を送り、受けた側は自動でその鯖を隔離する。解除は解除コード（edge のログ・`status`）か `docker exec <edge> /aurora-edge release` |
| 他鯖も常に相互監視 | 依頼の検査（決まりにないパス・メソッド・`..`・回数・大きさ）と応答の検査（JSON の形・再生リストの形・TS の同期バイト・画像の種類・大きさ）を点数にし、しきい値で自動隔離。心拍（既定 30 秒ごと）で「最近隔離した相手」を知らせ合い、別々の鯖がしきい値（既定 2）以上同じ相手を知らせたら自分でも隔離（方針 `auto`、既定） |
| コンテナ抜けをさせない | `FROM scratch` の静的バイナリ、uid 65532、`read_only`、`cap_drop: ALL`、`no-new-privileges`、独自の seccomp（使うシステムコールだけ。32 ビットの互換 ABI（`int $0x80`）は通さない）、起動の直後の Landlock（execve 不可・`/proc/self/mem` を書き込みで開けない・書けるのは edge の `/data` だけ）、`ipc: none`（/dev/shm なし）と読み取り専用の /dev/mqueue、`pids_limit`・メモリ・CPU の上限、Docker ソケットなし、ホストのディレクトリのマウントなし。トンネルはユーザー空間（gVisor netstack）なので NET_ADMIN も /dev/net/tun も要らない |
| 専用の通信口から入られない | トンネルの中の API は読み取りだけ（GET）と小さな心拍（POST 16 KiB まで）。管理の API はトンネルからは届かない。edge は DB などの鍵を持たない。core が外に出すのは匿名で見えるものだけ。招待に書かれた接続先がループバック・リンクローカル（クラウドのメタデータ）でも、edge はそこへ送らない |

## 3. 使い方（管理者）

1. `.env` に `COMPOSE_PROFILES=aurora`、`AURORA_LINK_KEY`（`setup.sh` / `setup.bat` がランダムに作る）、
   `AURORA_NODE_NAME`、`AURORA_PUBLIC_ENDPOINTS`（相手がつなぎに来る先。例 `tcp://203.0.113.5:7443,udp://203.0.113.5:51820`。NAT の内側なら空）を書く。
   https の入口（Tailscale Funnel・Cloudflare Tunnel など）しか持たない鯖は `wss://<名前>/aurora-link/v1/tunnel` を書き、`AURORA_WS_LISTEN` で待ち受ける（4.3.1。ID 鯖の compose はこの形）。
   NAT の内側の鯖（手元の PC など）は空のままでよい。相手の招待に接続先があれば、こちらからつなぎに行く（UDP が通らなければ相手の `tcp://`・`wss://` を使う）。
   接続先にループバック（127.0.0.1・localhost）・リンクローカル（169.254.x.x）は書かない（相手の edge が送らない）。
   プライベートのアドレス（192.168.x.x・10.x.x.x・Tailscale の 100.x.x.x など）は使える。
2. `docker compose up -d --build`。ルーター・クラウドのファイアウォールで UDP 51820（または TCP 7443）を開ける。
   proxy.golang.org にも goproxy.io にも届かない環境では、先に
   `docker compose build --build-arg GOPROXY=https://goproxy.cn,direct aurora-edge aurora-core` を流す。
3. 管理者でログインし、ヘッダーのメニューの「Aurora-Link の設定」（`/admin/aurora`）で招待コードを作り、相手の管理者に渡す。
4. 相手の招待コードを「相手を追加」に貼る。**表示されたノード ID を電話などで相手と確かめる。**
5. 両方が追加すると数十秒でつながり、`/aurora` に相手の動画が出る。

切り替え：全体の「Aurora-Link を使う」、「この鯖の動画を見せる」、相手ごとの「つなぐ」「見る」「見せる」。

ゲーム・静的サイト（任意。4.13）：
1. `.env` に `AURORA_APPS_ORIGIN=http://{label}.<自分で持つドメイン>:3001` を書き、`docker compose up -d --build frontend aurora-core`。
   ドメインは画面（`APP_URL`）とは**登録可能なドメインが違う**もので、ワイルドカードのレコード（`*.<ドメイン>`）がこの鯖だけを指すもの。
   nip.io・sslip.io のような「名前の中の IP を引く」公開の DNS は、だれでもその下の名前を好きな IP に向けられるので既定では断る。
   危うさ（§5）を承知で使うなら `AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS=true` も書く（Deskmini の VM の今の試し：
   `AURORA_APPS_ORIGIN=http://{label}.172-16-2-109.nip.io:3001`）。
2. 管理画面で「ほかの鯖のゲーム・静的サイトを見られるようにする」「この鯖のゲーム・静的サイトを見せる」と、相手ごとの
   「アプリを見る」「アプリを見せる」を ON にする（どれも既定は OFF。見る側は自分の「見る」と相手の「見せる」の両方が要る）。
3. `docker logs atmosidea-frontend` に `AURORA_APPS_ORIGIN is invalid` と出ていたら、値の形を直す（4.13.1）。

自動公開モード（任意。4.14）：
1. `AURORA_TCP_PORT`（既定 7443）を外から届くようにし、`AURORA_PUBLIC_ENDPOINTS` に `tcp://...` を書く（扉は TCP だけ）。
2. 管理画面で「自動公開モード」を ON にする。ほかの公開の鯖のアドレスを知っていれば「アドレスで繋ぐ」に `tcp://host:port` を入れる。
   いつも同じ鯖に最初につなぐなら `.env` に `AURORA_PUBLIC_SEEDS=tcp://host:port,...` を書く（自動の相手が 1 つもつながっていないときに使う）。
3. つながった公開の鯖から、ほかの公開の鯖を紹介されて自動でつながる。相手の表の「自動」の相手は、「残す」で招待の相手に変えられる。
   消した自動の相手はブロックの一覧に入り、自動ではつながらない（「解除」で戻す）。

緊急時：「今すぐ孤立する」。解除コードは `docker logs atmosidea-aurora-edge` か `docker exec atmosidea-aurora-edge /aurora-edge status` で見られる
（`status --json` なら `isolation.release_code`）。
ホストのウイルス検知・IDS からは `docker exec atmosidea-aurora-edge /aurora-edge isolate --reason "<理由>"` を呼べばよい。
`AURORA_TRIPWIRES` で `file` を外していると edge は孤立の要求ファイルを読まないので、CLI の `isolate` は書かずに終了コード 1 で断る
（そのときは画面の「今すぐ孤立する」を使う）。解除の `docker exec ... /aurora-edge release` は設定に関係なくいつでも効く。

守りが効いているかは `docker exec atmosidea-aurora-edge /aurora-edge selfcheck`・`docker exec atmosidea-aurora-core /aurora-core selfcheck` で確かめられる
（uid・capability・no-new-privileges・seccomp（自分と PID 1）・書ける場所・シェルの有無・独自の seccomp だけが断る呼び出しを
中から調べて JSON で出す。だめなら終了コード 1）。

---

## 4. 実装の契約

### 4.1 ファイルの置き場所

```
backend/aurora-link/
  go.mod                      module aurora-link（go 1.27.5、直接の依存は wireguard-go だけ。gVisor はその先の依存）
  Dockerfile                  target: edge / core（既定）/ attack・fakesite（試験用）/ unittest。FROM scratch、USER 65532
  seccomp/aurora.json         edge・core（と試験の fakesite・attacker）共通の seccomp（許可リスト）
  seccomp/README.md           許したもの・断るもの・確かめ方（seccomp/probe/main.go は確かめるためのプログラム）
  cmd/aurora-edge/main.go     サブコマンド serve（既定）/ isolate [--reason] / release / status [--json] / healthcheck / selfcheck / version
  cmd/aurora-core/main.go     サブコマンド serve（既定）/ healthcheck / selfcheck
  cmd/aurora-attack/          試験用：鍵ファイルを使って任意の依頼をトンネルに流す（identity / invite / request /
                              serve（登録された悪い相手の鯖として細工した応答を返す。serve.go）/ tcp-garbage /
                              tcp-flood（鍵なしの TCP の洪水・枠埋め。flood.go）/ udp-probe / idle / selfcheck。本番イメージには入れない）
  internal/identity           鍵・ノード ID・トンネルのアドレス・証明書
  internal/protocol           パス・JSON・上限・文字列の整え方
  internal/invite             招待コード
  internal/hls                再生リスト・TS・画像の検査
  internal/apps               ゲーム・静的サイトのファイルの種類（拡張子 → Content-Type）と先頭の確かめ、取り込む側の予算（4.13）
  internal/store              state.json
  internal/monitor            点数・出来事・回数制限・トリップワイヤー
  internal/tcpbind            TCP の conn.Bind（と接続先の決まり CheckDestination）
  internal/tunnel             wireguard-go + netstack + 複合 Bind
  internal/edge               edge の本体
  internal/core               core の本体
  internal/siteclient         この鯖の公開 API の利用者
  internal/selfcheck          動いているコンテナの守りを中から確かめる（selfcheck のサブコマンド。互換 ABI・Landlock は子で試す）
  internal/sandbox            起動の直後に自分を Landlock で閉じ込める（edge・core の serve）
  test/e2e/                   4 ノードの通し試験（compose・偽の Atomosidea・試験スクリプト）
frontend/
  nginx/aurora-apps.conf      アプリのホストの server（nginx.conf の http から include。4.13.9）
  docker-entrypoint.d/40-aurora-apps-origin.sh
                              起動のたびに AURORA_APPS_ORIGIN から /etc/nginx/aurora.d/*.conf を作る（4.13.9）
```

標準ライブラリの `net/http`（Go 1.22 以降のパターン `GET /x/{id}`）を使い、gin などの依存は足さない。
ログは `log/slog` の JSON（標準出力）で、段階は Info 固定（変える環境変数はない）。相手向け・内部 API の HTTP サーバーの
誤り（TLS の失敗など）は Debug なので出ない。隔離・孤立化・トリップワイヤー・解除コード・接続先の拒否は Warn で出る。

### 4.2 環境変数

| 変数 | 使う側 | 既定 | 意味 |
|---|---|---|---|
| `AURORA_LINK_KEY` | edge・core | （必須） | 内部 API の鍵（ヘッダー `X-Aurora-Key`）。32 文字以上（edge は 512 文字まで）で、空白・制御文字・ASCII 以外を含まない（`setup.sh` / `setup.bat` は 16 進 64 文字を作る）。満たさなければ起動しない |
| `AURORA_NODE_NAME` | edge | `Atomosidea` | 最初の状態（`state.json` を作るとき）のノード名。64 文字に整える。あとで画面から変えられる |
| `AURORA_UDP_PORT` / `AURORA_TCP_PORT` | edge | `51820` / `7443` | コンテナの中の待ち受け。0 でその方式を使わない（両方 0 なら起動時に警告。こちらからの `tcp://` だけになる）。UDP が 0 なら相手の `udp://` の接続先も使わない |
| `AURORA_PUBLIC_ENDPOINTS` | edge | 空 | 招待に載せる接続先（カンマ区切り、`udp://`・`tcp://`・`wss://`、4 つまで）。形が違えば起動しない |
| `AURORA_WS_LISTEN` | edge | 空 | WebSocket の待ち受け（例 `:7444`。平文の HTTP。https の入口の後ろに置く。4.3.1）。空なら待ち受けない（`wss://` の相手へつなぎに行くことはできる）。形が違えば起動しない |
| `AURORA_WS_PATH` | edge | `/aurora-link/v1/tunnel` | WebSocket の待ち受けのパス（`/` で始まる 128 文字まで、区切りごとに英数字と `-` `.` `_` `~`）。形が違えば起動しない。**変えるときは、入口の nginx（ID 鯖は `frontend/nginx.id.conf` の `location = /aurora-link/v1/tunnel`）と `AURORA_PUBLIC_ENDPOINTS` のパスも合わせる**（nginx はパスを決め打ちで書いている） |
| `AURORA_WS_TRUSTED_PROXIES` | edge | 空（compose.id.yml は `frontend`） | WebSocket の依頼の `X-Real-IP` を送信元として信じてよい、すぐ前の相手（IP・CIDR・ホスト名、16 個まで）。空なら `X-Real-IP` を使わない（入口の後ろでは相手が全部入口の IP に見え、送信元ごとの上限が鯖全体の上限になる。起動時に警告） |
| `AURORA_PUBLIC_SEEDS` | edge | 空 | 自動公開モードで最初につなぎに行く公開の鯖（カンマ区切り、`tcp://` だけ、8 つまで。形が違えば起動しない。4.14.4） |
| `AURORA_PUBLIC_EXCHANGE` | edge | `5m` | 自動公開モードの紹介の間隔（10 秒〜1 時間。範囲の外・形の誤りなら起動しない。compose には書かない。試験用。4.14.5） |
| `AURORA_DATA_DIR` | edge | `/data` | 鍵と状態（CLI の `isolate`・`release`・`status`・`selfcheck` もここを見る） |
| `AURORA_INTERNAL_LISTEN` | edge | `:8080` | 内部 API（`healthcheck` もここを見る） |
| `AURORA_CORE_EXPORT_URL` | edge | `http://aurora-core:8081` | core の export API（`http(s)://host[:port]` だけ） |
| `AURORA_HEARTBEAT` | edge | `30s` | 心拍の間隔（5 秒〜10 分） |
| `AURORA_TRIPWIRES` | edge | `internal_auth,core_violation,file` | 有効にするトリップワイヤー（カンマ区切り。`none` で全部無効。知らない名前なら起動しない） |
| `AURORA_MTU` | edge | `1280` | トンネルの MTU（1280〜9000） |
| `AURORA_LOGIN_REDIRECT` | edge | 空 | **ID 鯖だけ**（`compose.id.yml` が `1` を書く）。`1` で hello・心拍に `login_redirect` を載せ、作品鯖の「ログイン」から ID 鯖のログイン画面へ飛んで戻る形を受けると名乗る（[AuroraLoginIdServer.md](AuroraLoginIdServer.md) 1.5.1）。ふつうの鯖は名乗らないので、既定のホームをふつうの鯖にした作品鯖はコードの形になる。空と `0` は無効、ほかの値なら起動しない |
| `AURORA_ALLOW_LOOPBACK_ENDPOINTS` | edge | 空 | **試験だけ**。`1` で相手の接続先にループバック（127.0.0.0/8・::1）を許す（起動時に警告を出す。招待の取り込みでも送るときでも）。リンクローカル・未指定・マルチキャストはこれでも断る。空と `0` は無効、ほかの値なら起動しない。本番の compose には書いていない |
| `AURORA_INTERNAL_CLIENTS` | edge | 空（compose は `aurora-core`） | 内部 API に依頼してよい接続元（ホスト名・IP・CIDR、カンマ区切り、16 個まで）。ほかからの依頼は鍵を見る前に 403 で、`internal_auth` に数えない。ホスト名は 30 秒ごとに引き直す（見つからない接続元が来たら 5 秒に 1 回まで引き直す）。`healthz` は誰でも。空なら接続元を問わない（起動時に警告） |
| `AURORA_PEER_MAX_BYTES_PER_SEC` | edge | `8388608`（8 MiB/s） | 1 つの相手へ送るメディア（TS・サムネイル）の速さの上限（バイト/秒）。0 で上限なし、ほかは 65536 以上 |
| `AURORA_LANDLOCK` | edge・core | `required` | 起動の直後に Landlock で自分を閉じ込める（何も実行できない、書けるのは edge の `AURORA_DATA_DIR` の下だけ、`/proc/self/mem` も書き込みで開けない。全部のスレッドに掛ける）。`required` は掛けられなければ起動しない、`best-effort` は警告を出して動く（Landlock の無い古いカーネル用）。ほかの値なら起動しない |
| `AURORA_CORE_LISTEN` / `AURORA_EXPORT_LISTEN` | core | `:8080` / `:8081` | 利用者・管理者向け／export API（core の `healthcheck` は `AURORA_CORE_LISTEN` のポートを見る） |
| `AURORA_EDGE_URL` | core | `http://aurora-edge:8080` | edge の内部 API（`http(s)://host[:port]` だけ） |
| `AURORA_SITE_URL` / `AURORA_SITE_HOST` | core | `http://frontend:80` / `localhost` | この鯖の nginx と、送る Host ヘッダー |
| `AURORA_ADMIN_CHECK_URL` | core | 空（＝`AURORA_SITE_URL`）。compose は `http://auth-service:8080` | 管理者の確かめ（`/api/auth/me`）だけの行き先。nginx を通すとメンテナンス中（`MAINTENANCE_MODE`）は 503 になるので、auth-service へ直接聞く（[Auth.md](Auth.md) の「ID 鯖へまとめて移す」） |
| `AURORA_APPS_ORIGIN` | core・frontend（起動スクリプト） | 空 | 相手のゲーム・静的サイトの配信先（`<scheme>://{label}.<suffix>[:<port>]`。4.13.1）。空ならアプリの機能は無い。core は形が違えば起動しない、frontend の起動スクリプトは何も作らない |
| `AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS` | core・frontend（起動スクリプト） | 空 | ちょうど `true` のときだけ、`AURORA_APPS_ORIGIN` に名前の中の IP を引く公開の DNS（nip.io・sslip.io など。4.13.1）を使ってよい。ほかの値は空と同じ（断る） |
| `AURORA_APPS_LISTEN` | core | `:8082` | アプリのホストの配信口（nginx の `aurora-apps.conf` だけが使う。4.13.8） |
| `AURORA_MAIN_ORIGIN` | core・frontend（起動スクリプト） | 空（compose は `${APP_URL}`） | この鯖の画面のオリジン（`http(s)://host[:port]`）。アプリの CSP の `frame-ancestors` と、ドメインの確かめに使う。`AURORA_APPS_ORIGIN` があるのに空・形が違えば core は起動しない |
| `AURORA_STATIC_SITE_DOMAIN` | core・frontend（起動スクリプト） | `localhost`（compose は `${STATIC_SITE_DOMAIN}`） | この鯖のゲーム・静的サイトを読むときの Host（`<id>.<これ>`）と、ドメインの確かめ |

compose だけが読むもの：`COMPOSE_PROFILES=aurora`（edge・core を動かす）、`AURORA_UDP_PUBLISH` / `AURORA_TCP_PUBLISH`
（ホスト側のポート。既定 51820 / 7443）、`AURORA_PUBLISH_ADDR`（公開するホストの IPv4 アドレス。既定 `0.0.0.0`。4.11）。`AURORA_DATA_DIR`・`AURORA_INTERNAL_LISTEN`・`AURORA_CORE_EXPORT_URL`・core の
`*_LISTEN`・`AURORA_EDGE_URL`・`AURORA_SITE_URL`・`AURORA_ADMIN_CHECK_URL` は compose に決めて書いてあり、`.env` では変えない。`AURORA_MAIN_ORIGIN`・
`AURORA_STATIC_SITE_DOMAIN` も compose が `APP_URL`・`STATIC_SITE_DOMAIN` から渡す（`.env` に書くのは `AURORA_APPS_ORIGIN` と、使うなら
`AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS` だけ）。
compose は edge・core に `GOMEMLIMIT=200MiB`（コンテナの上限 256m より下で GC を急がせる）も渡す。
ログの段階を変える変数はない（試験の攻撃者だけ `AURORA_ATTACK_LOG`）。

鍵の決まり：edge と core は同じ値を持つ。どちらも受け取った鍵と自分の鍵を SHA-256 にしてから定数時間で比べる（長さも漏らさない）。
鍵はログに出さない（edge の `Config` はログに渡しても鍵を伏せる）。`secret-check` は、入れた `AURORA_LINK_KEY` が 32 文字以上で、
見本の値でなく、ほかの秘密値と違うことを確かめる。

### 4.3 トンネル

- 鍵：`identity.LoadOrCreate(AURORA_DATA_DIR)`（`identity.json`、0600）。トンネルのアドレス：`identity.TunnelIPFromWGPub`（`fd61:7572:6f72::/48` の /128）。
- 招待コード：`aurora1.` ＋ base64url(JSON) ＋ `.` ＋ base64url(Ed25519 署名)。4096 文字まで、接続先は 4 つまで、
  期限は既定 7 日（内部 API では 1〜720 時間）、発行時刻は 5 分までの未来のずれを許す。秘密は含まない。
  取り込むときに確かめること：署名・期限・ノード ID と鍵の一致・自分の招待でない・登録済みでない・トンネルのアドレスが
  自分やほかの相手と重ならない（実際には起きないが確かめる）・接続先の形（`invite.ValidateEndpoint`。0.0.0.0・::・
  マルチキャスト・255.255.255.255 は形の誤り。ループバック・リンクローカル・プライベートは形としては通り、送るときに下の決まりで断る）。
  相手は 64 件まで。
- 相手の AllowedIPs は相手のトンネルのアドレスの /128 だけ。接続先がある相手は PersistentKeepalive 25 秒。
- WireGuard に載せる相手＝ `Settings.Enabled && !Isolation.Isolated && peer.Enabled && !peer.Quarantined`（保存に失敗した隔離も含めて見る）。
  `Settings.Enabled == false` か孤立中は相手を全部外して `tunnel.Down()`（ポートを閉じ、つながっている TCP も切る）。
- `tunnel.SetPeers` は差分で当てる（いなくなった相手は `remove`、変わった項目だけ `update_only`）。変わらない相手は WireGuard の
  セッションと、相手からつないできた接続先（ローミング）を保つ。結果として載る相手は渡した一覧とちょうど同じ。
  形の誤った相手（鍵が空・自分の鍵・重複・アドレスの重なり・接続先の書き方の誤り）は飛ばしてほかを当て、誤りを返す。
  device への設定が失敗したら、次の `SetPeers` で丸ごと入れ替える（`replace_peers`）。
- 接続先：`udp://host:port` は IP に解決してから渡す（IPv4 を先に使う）。**名前解決は裏で行い、`SetPeers` は待たない**
  （前に解決できた結果があればそれを使い、なければ接続先なしで載せて、解決できたらすぐ device に当てる。初めての解決が
  終わるまでは keepalive を 0 にしておき、終わったら設定の値に戻すので、device はすぐハンドシェイクを始める）。
  解決できた名前は 5 分ごと、解決できなかった名前は 30 秒ごとに解決し直す。同時に問い合わせるのは 8 件まで、1 件 5 秒まで。
  招待に返らない DNS の名前を書かれても、edge の反映（`applyMu`）と自分の孤立化（`SetPeers(nil)`・`Down`）は止まらない。
  `tcp://host:port` は tcpbind がつなぐたびに解決する。解決できない接続先は空にして続ける（相手からつないでくるのを待つ）。
  UAPI では接続先を消せないので、一度使えた接続先は次に使える接続先が決まるまで残る。
- 相手を外す（無効・隔離・削除）と、その相手が device で今使っている TCP の接続（相手から受け付けたもの・こちらからつないだもの。
  残る相手が使っていないもの）を `SetPeers` の中ですぐ切る（`tcpbind.Bind.Disconnect`。数は `Counters().Disconnected`）。
- 接続先が複数ある相手は、ハンドシェイクが 200 秒より古いまま今の接続先を 90 秒試したら、次の接続先に替える（30 秒ごとの見直し）。
  相手がローミングで別の接続先に移ったあと、ハンドシェイクが 180 秒より古くなるか、相手から受け付けた TCP の接続が切れたら、
  設定の接続先に戻す（30 秒ごと）。`tunnel.Up()` でも全部戻す。
- 接続先の決まり（`tcpbind.CheckDestination`）：**名前を解決したあとの**アドレスが、ループバック（127.0.0.0/8・::1）・
  未指定（0.0.0.0/8・::）・マルチキャスト・リンクローカル（169.254.0.0/16・fe80::/10。クラウドのメタデータもここ）・
  255.255.255.255 なら送らない・つながない。招待に書かれた接続先で、edge 自身の内部 API やホスト・クラウドの中の
  サービスへ届かせないため。UDP は相手を WireGuard に載せるとき（と解決し直すたび）に確かめ、だめならその接続先を使わない
  （相手は接続先なしで載る。ログ `tunnel endpoint not usable ... destination address not allowed`）。TCP は IP で書いた接続先を
  載せるときに断り、ホスト名はつなぐたびに実際につなぐアドレスで確かめる（`net.Dialer.ControlContext`。ログ `tcp endpoint refused`、
  数は `tcpbind.Counters().DialRefused`）。device に渡る直前（複合 Bind の `ParseEndpoint`）でももう一度確かめる。
  プライベートのアドレス（RFC 1918・ULA）は使ってよい。例外は `AURORA_ALLOW_LOOPBACK_ENDPOINTS=1`（試験だけ。ループバックだけを許し、ほかは同じ）。
- TCP の外側（tcpbind）：1 つのパケット＝2 バイト（ビッグエンディアン）の長さ＋本体。長さ 0、WireGuard のメッセージの形でないもの
  （種類 1〜4 以外・種類の上位 3 バイトが 0 でない・種類 1 は 148、2 は 92、3 は 64 バイトちょうど、4 は 32 バイト以上でないもの）は
  誤りとしてその場で切る（`BadFrames`。device に渡さない）。待ち受けの守り：
  - 同時の接続は 256、同じ送信元（IPv4 はアドレス、IPv6 は /64）からは 8 まで。送信元ごとの上限を超えたら、**その送信元のいちばん古い未認証の接続を切って空ける**
    （`Evicted`。同じ送信元の未認証の接続だけで枠を埋めて、同じ NAT・入口の後ろの正しい相手を締め出せないように）。その送信元の接続が全部認証済みなら、受け付けてすぐ閉じる。
    未認証の枠（64）・全体が埋まったときは、全体でいちばん古い未認証の接続を切る。どちらで追い出すときも、**ハンドシェイクの始まり（種類 1）をまだ 1 つも送ってきていない接続から先に選ぶ**
    （正しい相手は 101・つながったあとすぐ種類 1 を送るので、device が負荷の高いときに cookie で答えて未認証のままでも、黙っている接続より後に回る。無ければいちばん古い未認証の接続。PR #58 の見直し 2 のあとで 4）。
  - **同じ送信元からの新しい接続は 5 件/秒まで**（20 件まで続けてよい。`ConnRate`・`ConnBurst`）。超えた接続は受け付けた直後に、
    読み書きを始めず何も割り当てずに閉じる（`RateLimited`）。鍵を持たない相手が「つなぐ → 形の違うフレームで切られる → すぐつなぎ直す」を
    繰り返す洪水（通し試験で 1 つの送信元から毎秒数千本）でも、接続ごとの割り当て（読み取りのバッファ・ゴルーチン・タイマー）が増えない。
    正しい相手がつなぎ直すのは数十秒に 1 回ほどなので当たらない。覚える送信元は 4096 まで（しばらく来ていないものから忘れる）。
  - **未認証の接続（device がまだ 1 度も送っていない接続）は 64 まで**。それを超えるか全体の 256 に達したら、新しい接続を断らずに
    いちばん古い未認証の接続を切って空ける（`Evicted`）。認証した接続は追い出さない（全部が認証済みなら新しい接続を断る）。
    多くの送信元から未認証の接続を開き続けても、正しい相手のハンドシェイク（1 往復で終わる）は通る。
  - **未認証の接続から device へ渡すのは 16 件・32 KiB まで**。それを超えたら、認証するか切られるまで読むのを止める
    （`PreAuthHeld`。TCP の流れの制御で相手も送れなくなる）。正しい相手が認証の前に送るのはハンドシェイクの始まり数回か、
    つなぎ直したあとの今のセッションのデータ数件で、device はその最初の 1 件に答えるので、止まらない。
  - 1 本の接続から読むのは 20000 件/秒まで（2048 件まで溜められる。超えたら待たせる。`Throttled`）。
  - **AuthTimeout 10 秒**：接続してから 10 秒のあいだに WireGuard の device がその接続へ 1 度も送らなければ切る。device が送るのは
    正しいハンドシェイクを受けたあとだけなので、鍵を知らない相手は何も受け取れずに切られる。負荷が高いときに mac1 だけで返す
    cookie reply（種類 3）は、相手の鍵を確かめた印にしない（公開鍵を知っていれば mac1 は作れるので）。
  - 180 秒何も来なければ切る。つなぎに行く側は 10 秒まで待つ。
  - **認証したあとも、300 秒のあいだ device がその接続へ送らなければ切る**（`SendIdle`。受け取るだけでは延びない）。
    WireGuard は使っているかぎり 2〜3 分ごとに鍵を更新し、そのときに必ずこちらから送るので、正しい相手は切られない。
    外した相手・隔離した相手が送り続けて接続（枠とゴルーチン）を持ち続けることはできない。つなぎに行った接続も同じ。
  - 補足：TCP でつなぎ直した相手が keepalive しか送らない（こちらの device が返事をしない）と、その新しい接続は AuthTimeout で切られ、
    相手の次の keepalive（25 秒ごと）でつなぎ直すことを、次の鍵の更新（約 2 分ごと）か本当の通信が流れるまで繰り返す。
    通信は壊れないが、`AuthTimeouts` の数は正しい相手でも少しずつ増える。
- トンネルの中の待ち受けは `[自分のトンネル IP]:443` の TLS だけ。接続の数は相手のアドレスごとに 32、全体で 512 まで。

### 4.3.1 WebSocket（https の入口を通る道。`wss://`）

**なぜ**：ID 鯖（[AuroraLoginIdServer.md](AuroraLoginIdServer.md)）は Tailscale Funnel の https（`https://atomosidea-id.<tailnet>.ts.net/`）でしか
外に出ない。Funnel は TLS の名前で振り分ける https の入口なので、WireGuard の UDP も、TLS でない TCP（`tcp://`）も通らない。
いっぽう手元の PC の作品鯖は NAT の後ろで、外からつなぎに来てもらえない。両方とも受け口が無いので、今までの道ではつながらなかった。
そこで、ID 鯖の https の入口の 1 つのパスで WebSocket を受け、その中で WireGuard を運ぶ。作品鯖は外向きの https（443）が出られればつながる
（UDP を止めている網・社内の網でもふつうは通る。ただし HTTP(S) のプロキシ（`HTTPS_PROXY`・CONNECT）には対応していないので、
プロキシを通さないと外へ出られない網では通らない）。

**形**：
- 接続先の書き方：`wss://host[:port]/path`（ポートの既定は 443。招待・`AURORA_PUBLIC_ENDPOINTS`・状態のファイルで同じ）。`path` は `AURORA_WS_PATH` の決まりと同じ。
  クエリ・利用者情報・フラグメントは誤り。長さは他の接続先と同じく 270 文字まで。この版より古い edge は `wss://` の入った招待を「形の誤り」で取り込めない
  （ID 鯖の招待に `tcp://` も載せれば古い版も `tcp://` でつながる）。**古い版に戻すとき**は、先に `wss://` の接続先を持つ相手を外す（招待を取り込み直す）。
  状態のファイルの相手の接続先に `wss://` が残っていると、古い edge は状態のファイルを「形の誤り」として起動しない。
- 自動公開モード（4.14）のカードの `wss://` は使わない（知らない公開の鯖が紹介したカードで、ほかの公開の鯖に任意のホスト・パスへ https の依頼を
  出させないため。扉・種・「アドレスで繋ぐ」はもともと `tcp://` だけ）。
- 中身は TCP の道（4.3）とまったく同じ（2 バイトの長さ＋WireGuard のメッセージ）。それを WebSocket（RFC 6455）のバイナリのフレームに入れるだけ。
  `tcpbind` の受け付けた接続・つなぎに行った接続として扱うので、4.3 の守り（同時の数・送信元ごとの数と回数・未認証の上限と追い出し・`AuthTimeout`・
  preAuth・`FrameRate`・`SendIdle`・形の誤りで切る・`Disconnect`）が効く。外す・隔離した相手の WebSocket もすぐ切れる。
  4.3 の守りが数えるのは WireGuard のメッセージなので、WebSocket だけにあるもの（制御のフレーム・空のフレーム・細かく分けたフレーム）は下の「フレームの守り」で別に数える。
  数の上限（送信元ごとの回数・数、未認証の枠、全体）は **101 を返す前に**見て、断るときは HTTP の 429（送信元ごと）・503（全体）で答える。
- **相手を確かめるのは今までどおり WireGuard の鍵とトンネルの中の mTLS**。WebSocket と外側の TLS は「https の入口を通るための包み」。
  外側の TLS の証明書はシステムの CA で確かめる（edge のイメージに CA の束を入れた）が、もし入口が乗っ取られても、鍵を持たない相手とは
  ハンドシェイクが通らず、中身も読めない（できるのは止めることだけ）。
- つなぎに行く側：名前を解決したあとのアドレスを `CheckDestination` で確かめてから TCP でつなぎ（ループバック・リンクローカルなどへは行かない）、
  TLS（SNI は host、TLS 1.2 以上）→ `GET <path>`（`Upgrade: websocket`・`Sec-WebSocket-Protocol: aurora-link.v1`）→ 101 と
  `Sec-WebSocket-Accept`・サブプロトコルを確かめる。10 秒（`DialTimeout`）までに済まなければ失敗。答えの頭は 16 KiB まで（超えたら失敗）。
  リダイレクトは追わない（101 以外は失敗）。送るフレームはマスクする。
  **失敗が続いたら待ちを伸ばす**：つなげない・101 以外（429 など）・つながったが相手から WireGuard のメッセージを 1 つも受け取らないまま切れた
  （相手が自分を登録していない・止めた）ときは、次につなぐまで 1 秒 → 2 秒 → … と倍にし、1 分で止める。メッセージを受け取ったら戻す。
  入口の回数の上限（ほかの鯖と共有）を、止められた鯖のつなぎ直しで食わないため。`tcp://` は今までどおり 1 秒。
- 待ち受け側（`AURORA_WS_LISTEN`）：平文の HTTP で `GET <AURORA_WS_PATH>` の Upgrade だけを受ける（ほかのパス・クエリ付きは 404、
  Upgrade・版 13・鍵・サブプロトコルが違えば 400 で `WSRefused` に数える）。依頼の頭は 10 秒・8 KiB まで。まだ WebSocket になっていない接続と
  受け付けた接続を合わせて `MaxConns`＋64 まで（超えたら閉じる）。`Origin` の付いた依頼（ブラウザー）は 403（`WSRefused`。aurora-edge は Origin を送らない）。
  待ち受けは `tunnel.Down()`（全体の OFF・孤立）で閉じ、`Up()` で開け直す（UDP・TCP と同じ）。
- **フレームの守り**（両方の側）：受けるフレームのマスクの向きが違えば切る。テキスト・拡張・知らない種類のフレーム、1 MiB を超えるデータのフレームは切る。
  - 相手を確かめる前（待ち受け側は device がまだ 1 度も送っていない、つなぎに行く側は相手から WireGuard のメッセージをまだ受け取っていない）は、
    **ping・pong・長さ 0 のデータのフレームが来たら切る**（こちらの作りは ping を送らず、正しい相手が確かめる前にこれらを送ることはない）。
    データのフレームも 64 個まで（1 バイトずつ細かく分けて読む側を回させない）。どれも `WSBadFrames` に数える。
  - 確かめたあとは ping に pong を返す。中身を運ばないフレーム（ping・pong・長さ 0 のデータ）は 5 件/秒（20 件まで続けて）まで、超えたら切る。
  - 書き込みはフレームごとに 10 秒の期限を置き直す（pong・close は読む側から書くので、前に置いた期限が過ぎていても誤りにならない）。
- 送信元：すぐ前の相手が `AURORA_WS_TRUSTED_PROXIES` に入るときだけ `X-Real-IP` を使う（ポートは入口からの接続のもの。同じ NAT の後ろの
  2 台を別の接続先にするため）。入口の nginx は `X-Real-IP` を `$remote_addr` で上書きして渡す。
- 相手側の動き：NAT の後ろの作品鯖は、ID 鯖の招待の `wss://` へつなぎに行き、PersistentKeepalive（25 秒）で道を保つ。ID 鯖は作品鯖の接続先を
  知らないまま、その接続（ローミング）で答える。切れたら作品鯖が次の keepalive・送信でつなぎ直す。
  本番の作品鯖も同じく ID 鯖の `wss://` へつなぎに行く（2026-12-25 のオーナーの決定。[AuroraLoginIdServerDeploy.md](AuroraLoginIdServerDeploy.md) 1.3）。

**ID 鯖での置き方**（`compose.id.yml`・`frontend/nginx.id.conf`）：
- aurora-edge は `AURORA_WS_LISTEN=:7444`・`AURORA_WS_TRUSTED_PROXIES=frontend`。frontend と aurora-edge だけの internal の網 `aurora-ws` を足した
  （edge の内部 API（:8080）にも届くが、`AURORA_INTERNAL_CLIENTS=aurora-core` で鍵を見る前に 403、トリップワイヤーにも数えない）。
  **`AURORA_INTERNAL_CLIENTS` を広げない**（compose.id.yml は空でも `aurora-core` になる書き方。`frontend` などを足すと、nginx から内部 API に届く）。
- nginx は `location = /aurora-link/v1/tunnel` を aurora-edge:7444 へ渡す（Upgrade のヘッダー、`proxy_read_timeout 600s`、利用者の Authorization・Cookie は渡さない、
  接続元 IP ごとに 60 回/分（30 まで続けて））。同時の接続は画面・ログインの `conn_ip` とは別の区画で、接続元ごとに 16・鯖全体で 320
  （つながったままのトンネルが画面・ログインの同時接続の枠を食わないように）。Funnel は https の WebSocket をそのまま nginx へ渡す。
  `AURORA_WS_PATH` を変えるなら、この `location` も合わせる。
- `.env` の `AURORA_PUBLIC_ENDPOINTS=wss://atomosidea-id.<tailnet>.ts.net/aurora-link/v1/tunnel`（`APP_URL` の名前と同じ）。
- **本当の接続元（[AuroraLoginIdServerDeploy.md](AuroraLoginIdServerDeploy.md) 1.4）**：Funnel の後ろでは、nginx から見た接続元が全員 tailscaled になる。
  そのままだと nginx の IP ごとの上限と、edge の送信元ごとの上限（同じ送信元から 8 本・5 本/秒）が鯖全体でひとつの枠になり、
  **鍵を持たない人が匿名で、作品鯖の新しい接続（つなぎ直し）を止められる**（回数の枠を使い切るだけでよい。今つながっている作品鯖は切れない）。
  そこで、`compose.id.yml` の `ID_REAL_IP_FROM` に Funnel の tailscaled から来る経路の IP（VM では `atmosidea-network` のゲートウェイ）を 1 つだけ書く。
  nginx（`docker-entrypoint.d/45-real-ip.sh`）がその IP からの依頼のときだけ `X-Forwarded-For` のいちばん後ろを接続元にし、edge へ渡す `X-Real-IP` もそれになる
  （ヘッダーは `ID_REAL_IP_HEADER` で変えられる）。これで送信元ごとの上限が作品鯖ごとの意味に戻り、1 つの送信元が枠を埋めても、ほかの作品鯖はつながる。
  本物の Funnel が `X-Forwarded-For` を付けること・偽れないことは作る段（I6 の 4.1）で確かめる。確かめられなかったときの扱いも 1.4。
  `ID_REAL_IP_FROM` が空のあいだは上の「止められる」が残るので、外に出す ID 鯖では空のまま使わない（空のときは nginx の起動の記録に WARN を出す）。
  nginx の IP ごとの上限も、edge と同じく IPv6 は /64 ごとに数える（`nginx.id.conf` の `$ip_limit_key`）。

**試験**：`internal/tcpbind/ws_test.go`（形・往復・証明書を確かめる・宛先の決まり・形の違う依頼・Origin・マスクの無いフレーム・X-Real-IP を信じる／信じない・開け直し・
確かめる前の ping/pong/空のフレームで切る・細かいフレームの数・確かめたあとの制御のフレームの上限・期限のあとの pong・101 の前の 429・
入口の後ろで 1 つの送信元が未認証で埋めても別の送信元がつながる・つなぎ直しの待ちが伸びる・答えの頭の上限・招待とパスの決まりが同じ）、
`internal/tunnel/ws_test.go`（https の入口の後ろの WebSocket だけで待ち受ける鯖に、待ち受けない鯖がつなぎ、両方向に HTTP が届く・外すと切れる・Down で閉じる）。
NAT の後ろの作品鯖 2 台と、外の ID 鯖を docker の網で作った通しの試験は [AuroraLoginIdServer.md](AuroraLoginIdServer.md) の 1.8。

### 4.4 トンネルの中の mTLS と HTTP（相手向け）

- TLS 1.3 だけ。証明書は `identity.TLSCertificate()`。ALPN は `http/1.1`、セッションチケットは使わない。
- 待ち受け側：`tls.Config.GetConfigForClient` で接続元のトンネル IP から相手を引き（いない・無効・隔離中、または自分が無効・孤立中なら切る）、
  `ClientAuth: RequireAnyClientCert` と `VerifyPeerCertificate`（相手の証明書の Ed25519 公開鍵 == 登録した鍵）。
  依頼ごとにも、接続元のアドレスの相手と証明書の鍵が合うかを確かめる（合わなければ 403）。
  食い違えば `monitor.KindIdentityMismatch`（1000 点＝即隔離。この相手には最後の心拍も送らない）。
- つなぐ側：相手ごとの `http.Client`。`DialTLSContext` はトンネル（`[相手のトンネル IP]:443`。URL のホストは使わない）、
  `InsecureSkipVerify: true` ＋ `VerifyPeerCertificate`（ピン留め）、`ServerName` は相手のノード ID。HTTP/2 は使わない（`TLSNextProto` を空に）。
  リダイレクトは追わない。依頼のヘッダーは `User-Agent: aurora-link`（と心拍の `Content-Type`）だけ。
- サーバーの制限：`ReadHeaderTimeout` 5 秒、`ReadTimeout` 15 秒、`WriteTimeout` 120 秒、`IdleTimeout` 60 秒、`MaxHeaderBytes` 8 KiB。
- 相手ごとの回数制限：1 秒 50 回・最大 200 回（`monitor.RateLimiter`）、同時 16 本。超えたら 429 ＋ `Retry-After: 1` ＋ `KindRateLimited`。
  `signals` はさらに 1 秒 0.5 回・最大 10 回（超えたら 429 ＋ `KindRateLimited`。中身は読まない）。
  TS・サムネイルは相手ごとに同時 8 本（超えたら 503 `busy`、点数なし）。
  `rate_limited` は同じ相手で 1 分に 1 回しか数えない（2 点。これだけでは隔離に届かない。回数の上限そのものは毎回効く）。
- 送る側の上限（正しいこの鯖が相手の上限に当たらないように、どれも相手の受ける上限より小さい）：相手ごとに 1 秒 40 回・最大 150 回、
  同時 12 本（2 秒待つ）、TS・サムネイルは同時 6 本。超えた分は相手に送らず、内部 API に 503 `busy` ＋ `Retry-After: 1`。
  相手の 429 に `Retry-After` があればその間（30 秒まで）は送らず 429 を返す。相手に届かなかったら、トンネルのハンドシェイクが
  新しくなるまで（10 秒まで）その相手への取り次ぎはすぐ 502。接続は使い回す（`MaxIdleConnsPerHost` 16）。
- トンネルの中の新しい接続は、相手のアドレスごとに 1 秒 10 本・最大 40 本（TLS の前に数える）。超えたら TLS をせずに閉じ、
  `KindRateLimited`（「too many new connections」）。
- 読めない依頼（大きすぎるヘッダーの 431、形の違う HTTP の 400 など、ハンドラーまで来ずに net/http が返したもの）は
  接続を閉じたときに `KindMalformedReq`（5 点、1 秒に 1 回まで）。
- mTLS が初めて通ったら、その相手の `verified_at` を保存する（画面と、WireGuard の鍵の重なりの説明に使う）。

相手向けの API（パスは `protocol.ParsePeerPath` で読む）。確かめる順番：相手の確認 → パス → メソッド → 回数 → 同時の数 → 本文 → 中身。
- `..`・`%`・`\`・`//` を含めば 400 ＋ `KindTraversal`、決まりにないパスは 404 ＋ `KindUnknownPath`、メソッド違いは 405 ＋ `KindBadMethod`。
- GET に本文があれば 400 ＋ `KindOversizeReq`（接続も切る）。`?q=` が 100 文字を超えれば 400 ＋ `KindOversizeReq`。
- 自分が無効・孤立中なら 503（ふつうはポートが閉じていて届かない）。

| メソッドとパス | 応答 | 条件 |
|---|---|---|
| `GET /aurora/v1/hello` | `protocol.Hello`（`sharing`、孤立中なら `status: isolating`） | 登録済みで有効・未隔離の相手なら誰でも |
| `GET /aurora/v1/videos?q=` | `protocol.VideoList`（100 件まで） | 共有が ON・その相手の「見せる」が ON（違えば 403、点数なし） |
| `GET /aurora/v1/videos/{id}` | `protocol.Video` | 同上、公開でなければ 404 |
| `GET /aurora/v1/videos/{id}/thumbnail` | 画像（JPEG・PNG・WebP・GIF） | 同上 |
| `GET /aurora/v1/videos/{id}/hls/{path}` | 再生リスト・TS | 同上 |
| `GET /aurora/v1/public/peers` | `protocol.PublicPeers`（4.14.5。edge が自分で答える） | 公開モードが ON（違えば 403、点数なし） |
| `POST /aurora/v1/signals` | 204 | 本文 `protocol.Signal`（16 KiB まで。超えたら 413 ＋ `KindOversizeReq`。`protocol.DecodeSignal` で `reports` を 32 件まで読みながら確かめ、`Clean()`、`NodeID` が mTLS の相手と同じ。違えば 400 ＋ `KindBadSignal`） |
| `GET /aurora/v1/{games,sites}?q=` | `protocol.AppList`（100 件まで） | 4.13.1 の「見せる」条件（違えば 403、点数なし）。4.13.4 |
| `GET /aurora/v1/{games,sites}/{id}`・`.../thumbnail` | `protocol.App`・画像 | 同上、公開でなければ 404 |
| `GET /aurora/v1/{games,sites}/{id}/files/{path}` | ファイル（128 MiB まで。種類は拡張子で決める） | 同上。`{path}` は 4.13.2 |

パスの形：`{id}` は `^[a-z0-9]{10}$`、`{path}` は `playlist.m3u8` か `<数字 3〜4 桁>p/playlist.m3u8`・`<数字 3〜4 桁>p/segment<数字 3〜6 桁>.ts`、
ノード ID は `^[a-z2-7]{32}$`。大きさの上限（`Route.MaxBytes()`）：JSON 1 MiB、再生リスト 256 KiB、TS 64 MiB、サムネイル 5 MiB、
アプリのファイル 128 MiB（4.13.2）。

`?q=` 以外のクエリは無視する。応答には `Cache-Control: no-store`（HLS・サムネイルは `private, max-age=300`）と
`X-Content-Type-Options: nosniff` を付け、Content-Type は `protocol.Route.ContentType()`（サムネイルは `hls.SniffImage`）。

`hls.SniffImage` は先頭のマジックだけでなく形も見る：PNG は最初のチャンクが `IHDR`、JPEG は SOI の次がマーカー（APPn・DQT・DHT・SOFn・DRI・COM）、
GIF は論理画面の記述子まで（10 バイト以上）、WebP は `VP8 `・`VP8L`・`VP8X` のチャンク。さらに、画像の中に HTML・SVG・スクリプトの印
（大文字・小文字を区別せず `<script`・`<!doctype`・`<html`・`<iframe`・`<object`・`<embed `・`<svg `・`<svg>`・`<body`・`javascript:`）が
あれば画像と認めない（画像と HTML の両方として読める「ポリグロット」を渡さない）。先頭 512 バイトは `SniffImage` が、残りは
`hls.MarkupScanner`（edge）・`hls.MarkupReader`（core）が流しながら（チャンクの境目をまたいでも）確かめ、見つけたら接続を切る
（相手から来たものなら `KindInvalidResponse`。この鯖のサイトのものなら export が 404 か途中で切る。途中で切れた応答を相手の edge は点数にしない）。

edge は相手の依頼を core の export API に取り次ぐ：`GET {AURORA_CORE_EXPORT_URL}/export/v1/{rest}`（新しい依頼。相手のヘッダーは渡さない）、
ヘッダー `X-Aurora-Key` と `X-Aurora-Peer: <相手のノード ID>`。時間の上限は TS 110 秒・サムネイル 30 秒・ほか 15 秒。
本文を溜める取り次ぎ（JSON・再生リスト）は全体で同時 16 本、1 つの相手は 6 本まで（5 秒待って空かなければ 503 `{"error":"busy"}`）。
送る側の取り次ぎ（4.7）とは別の枠。TS・サムネイルは相手ごとに `AURORA_PEER_MAX_BYTES_PER_SEC` の速さまでで流す。
core の応答も相手からの応答と同じように検査し、大きさの上限で切る（core の誤りは相手の点数にせず、記録とログだけ）。
一覧は core から 4 MiB まで読み、`Clean()` したうえで 1 MiB に収まるよう後ろの項目を落とす（文字の書き直しで大きくなっても 502 にしない）。
core の 404 と、core の中身が検査で通らない（大きすぎるサムネイルなど）ときは 404。
503（この鯖が混んでいる）は 503 `{"error":"busy"}` ＋ `Retry-After: 5`（警告のログは出さない）、
ほか（3xx・500 など）と core に届かないときは 503 `{"error":"unavailable"}` ＋ `Retry-After: 5`
（この鯖の不調を相手に「壊れた応答」として数えさせない）。

### 4.5 心拍・知らせ・隔離

- 心拍：起動の 3 秒後と、その後 `AURORA_HEARTBEAT`（既定 30 秒）ごとに、有効・未隔離の相手全員へ `POST /aurora/v1/signals`
  （`type: heartbeat`、`status: ok`、`reports`：24 時間以内にこちらが隔離した相手（新しい順、最大 32 件）、`version`：版の
  「メジャー.マイナー」だけ（`1.4.2-abc` なら `1.4`。細かい版から弱点を探されないように））。
  `reports` の `node_id` は対象のノード ID そのものでなく、印 `protocol.ReportTag(対象, 送り手)`
  （HMAC-SHA256、鍵は対象のノード ID、32 文字）。受け手は自分の相手と自分の印だけを引ける（知らない鯖の ID は漏れない）。
  理由は「点数（<種類>）」だけ（自由な文は送らない）。載せるのは、mTLS が一度でも通った（`verified_at`）相手を、
  相手の攻撃と言える種類（`traversal`・`unknown_path`・`bad_method`・`oversize_request`・`bad_signal`・`identity_mismatch`・
  `invalid_response`・`oversize_response`）の点数で隔離したときだけ（`bad_status`・`rate_limited` や管理者の隔離は載せない）。
  8 本ずつ並行、各 10 秒まで。自分が無効・孤立中なら送らない。
  `apps`：この受け手にゲーム・静的サイトを見せているか（4.13.1。受け手ごとに本文を作る）。受けた側はそれを `remote_apps` にする。
  `reports` には、ほかの鯖の知らせで隔離した相手（理由が「… 鯖から隔離の知らせ」）と、相手の孤立で隔離した相手
  （理由が「相手が孤立化：…」）は載せない（知らせが鯖から鯖へ増幅されないように）。
- 最後の心拍：点数か知らせで隔離するときは、WireGuard から外す前にその相手へ心拍を 1 回送る（`reports` にその相手だけ、3 秒まで、
  失敗してもよい）。隔離した側はすぐ外すので、ふだんの心拍では相手の「隔離されています」が出ないため。送っているあいだも
  その相手の依頼にはもう答えない。鍵の食い違い（ピン留めで届かない）と、相手の孤立（`isolating`）による隔離では送らない。
- 受けた側：相手の `last_heartbeat` を更新。`reports` の各件について
  - 対象が自分：`KindReportedUs` を記録（画面に「他の鯖にこの鯖が隔離されています」）。知らせてきた鯖ごとに心拍のたびに入れ替え、
    載っていなければ消す。最後に受けてから 24 時間で消す（最後の心拍のあとは心拍が来ないので、24 時間残る）。方針に関係なく扱う。
  - 対象が自分の相手：方針 `warn`・`auto` なら `monitor.AddReport`（知らせてきた鯖ごとに 24 時間覚える）し、初めての知らせは
    `KindPeerReport` を記録（同じ鯖・同じ対象は 24 時間に 1 回）。`auto` で別々の鯖が `AlertThreshold` 以上なら、その相手を隔離
    （理由「<数> 鯖から隔離の知らせ」）。`warn` は記録だけ。`off` は無視。自分の相手でない対象・知らせてきた鯖自身についての知らせは無視する。
  - 票の数え方：数えるのは今つないでいる（有効・未隔離の）鯖の知らせだけ。心拍から対象が消えたら（取り下げ）その票を消す。
    知らせてきた鯖を隔離・無効・削除したら、その鯖の票を全部消す。`at` が今より 5 分以上先の知らせは数えない。
    管理者が解除した相手については、解除（の 5 分後）より前の `at` の知らせは数えない（同じ古い知らせで隔離し直さない）。
  - 自分についての知らせ（`reported_us`）の記録は、初めてか理由が変わったときだけで、同じ鯖からは 10 分に 1 回まで。最後に
    記録した時刻は、心拍から自分が消えても（相手を消すまで、10 分は）覚えるので、自分を載せたり外したりを繰り返されても
    記録は 10 分に 1 回より増えない（画面の「隔離されています」は毎回の心拍のとおりに出たり消えたりする）。
- `type: isolating` を受けたら（か取り次ぎの `hello` が `isolating` を返したら）、その相手を隔離（理由「相手が孤立化：<理由>」、
  `KindPeerIsolating`）。解除はこちらの管理者が手で行う。
- 隔離＝ `peer.Quarantined = true`（理由・時刻）を保存し（保存に失敗してもメモリで隔離を続ける）、WireGuard からその相手を外し、
  その相手への接続を捨てる。点数は残す。すでに隔離中なら何もしない。
- 解除（管理者）＝ `Quarantined = false`、`monitor.Reset`（点数とその相手についての知らせを消す）、`released_at` を保存、WireGuard に戻す。
  解除より前に付いた点数で隔離しかけていた処理は、解除のあとには隔離しない（世代で確かめる）。
- 相手の削除＝その相手の点数・知らせ・その相手が送ってきた知らせ・接続を全部消す。
- オンライン＝有効・未隔離で、最後のハンドシェイクが 180 秒以内、かつ最後の心拍（送れた・受けた）が 90 秒と `AURORA_HEARTBEAT` の 3 倍の長いほう以内。

点数（`monitor`）：出来事ごとの点数を足し、半減期 10 分で減らす。設定の `quarantine_threshold`（既定 100、10〜10000）以上で隔離する
（理由「点数 <数>（<種類>）」）。`bad_status`・`rate_limited` は同じ相手で 1 分に 1 回、`malformed_request` は 1 秒に 1 回しか
数えない（これらだけでは既定のしきい値に届かない）。
出来事は、隔離・解除・孤立・トリップワイヤー・相手の孤立・鍵の食い違いを別に 200 件、ほかを 500 件覚える（ほかの出来事が多くても
隔離の出来事は押し出されない）。1 つの相手の出来事は 1 分に 30 件まで（超えた分は「N events suppressed」の 1 件にまとめる）。

| 種類 | 点数 | 種類 | 点数 |
|---|---|---|---|
| `unknown_path`・`bad_method` | 10 | `invalid_response`・`oversize_response` | 25 |
| `traversal` | 50 | `bad_status` | 5 |
| `oversize_request`・`bad_signal` | 20 | `rate_limited` | 2 |
| `identity_mismatch` | 1000 | `malformed_request` | 5 |
| `app_budget`（4.13.5。1 分に 1 回、知らせに載せない） | 5 | ほか（記録だけ） | 0 |

設定の既定（`state.json` を作るとき）：全体 ON、共有 ON、方針 `auto`、`alert_threshold` 2、`quarantine_threshold` 100、
ゲーム・静的サイトの `apps_view_enabled`・`apps_share_enabled` は OFF（相手ごとの `allow_apps_view`・`allow_apps_share` も OFF）。

### 4.6 自分の孤立化

- 入口：内部 API `POST /internal/v1/isolate`（管理者の画面から）、CLI `aurora-edge isolate --reason ...`
  （`/data/isolate.request` に `{"reason":...}` を書く。edge が 2 秒ごとに見る）、トリップワイヤー。
- トリップワイヤー（`AURORA_TRIPWIRES`）：
  - `internal_auth`：内部 API の鍵の誤り（鍵なしを含む。401）が 60 秒に 5 回。
  - `core_violation`：正しい鍵の依頼のうち、決まりにないもの（`/internal/v1/` の外・`..` `%` `\` `//` を含むパス、知らないエンドポイント、
    メソッド違い（HEAD を含む）、取り次ぎの形の違うノード ID・パス、`signals`・`public/peers` への取り次ぎ）が 60 秒に 3 回。
    未登録・無効・隔離中・`allow_view` が OFF の相手への取り次ぎは 403/404 を返すだけで**数えない**
    （消した相手の動画を利用者が見ていても孤立しないように）。`?q=` の誤り（400）も数えない。
  - `file`：`/data/isolate.request` が置かれた。`file` を外すと edge はこのファイルを読まず、CLI の `isolate` も断る（終了コード 1）。
  - `none` で全部無効（CLI の `isolate` も断る。管理者の画面からの孤立化と CLI の `release` は使える）。
- 手順：解除コード（ランダム 10 文字、`XXXXX-XXXXX`。I・O・0・1 を除く英大文字と数字）を作り SHA-256 を保存 → 状態を保存（孤立中。
  保存に失敗してもメモリで孤立する）→ 有効な相手全員へ `isolating` を並行に送る（各 3 秒まで）→ WireGuard の相手を全部外し
  `tunnel.Down()` → `/data/release-code.txt`（0600）に書き、ログに解除コードを出す。すでに孤立中なら何もしない。
  起動したときに孤立中なら、`release-code.txt` が保存したハッシュと合えば解除コードをもう一度ログに出す。
- 孤立中：相手向けの API は届かない（ポートが閉じている）。心拍も送らない。内部 API の取り次ぎは 503 `{"error":"isolated"}`。設定の変更はできる。
- 解除：`POST /internal/v1/release-isolation {"code":...}`（大文字・小文字と `-`・空白は問わない。定数時間で比べる。間違いは 403。
  5 回間違えたら 10 分受け付けない＝そのあいだは正しいコードでも 429。孤立し直すと数え直す。孤立していなければ締め出し中でも 409）か、
  CLI `aurora-edge release`（`/data/release.request` を書く。`AURORA_TRIPWIRES` に関係なくいつも読む。ホストの操作なので回数の制限とは
  関係なく解け、制限も消す）。両方のファイルがあれば解除してから孤立する（閉じる側に倒す）。
  解除すると `release-code.txt` を消し、トリップワイヤーの数を消し、`tunnel.Up()` して有効な相手を戻す。
  相手の側でこちらが隔離されている場合は、相手の管理者の解除が要る。
- `aurora-edge status`：`/data` から読んだ状態（ノード ID・設定・孤立・相手）を出す（書き込まない。オンラインかどうかは出さない）。
  `--json` なら JSON（`node_id`・`node_id_display`・`tunnel_ip`・`name`・`settings`・`isolation`・`peers`（`origin`・`introduced_by` を含む）・`public_blocked`。
  `isolation.release_code` に解除コード。`release-code.txt` が保存したハッシュと合うときだけ。鍵・ハッシュは出さない）。

### 4.7 edge の内部 API（core だけ、`X-Aurora-Key` 必須）

すべて JSON。誤りは `{"error":"<英語の短い理由>"}`。鍵の比べ方は SHA-256 どうしの `subtle.ConstantTimeCompare`。
接続元が `AURORA_INTERNAL_CLIENTS` になければ鍵を見ずに 403（数えない）。鍵が違えば 401（`internal_auth` に数える）。
同時の依頼は、取り次ぎ（`fetch`）が全体 256・1 つの相手 32、ほか（状態・設定など）が 64 まで（超えたら待たずに 503 `busy`）。
`isolate`・`release-isolation` はどの枠にも入れない（取り次ぎで枠が埋まっていても孤立できる）。本文は 64 KiB までで、
知らない項目があれば 400。空の本文は `invite` と `isolate` だけ許す。

| メソッドとパス | 本文 → 応答 |
|---|---|
| `GET /internal/v1/healthz` | 鍵なしで `{"ok":true}`（ヘルスチェック用） |
| `GET /internal/v1/status` | `Status`（下） |
| `GET /internal/v1/events?limit=100&since=N` | `{"events":[monitor.Event...]}`（新しい順。`limit` は 1〜500、数でなければ 400。`since` を付ければ通し番号 `seq` が N より大きいものを古い順に。出来事はメモリにあり、再起動で消える） |
| `POST /internal/v1/invite` | `{"ttl_hours":168}`（1〜720、省けば 168）→ 200 `{"code","node_id","name","endpoints","expires_at"}` |
| `POST /internal/v1/invites/inspect` | `{"invite"}` → 200 `{"node_id","node_id_display","name","endpoints","issued_at","expires_at","already_registered","conflict"?}`（登録しない。画面はこのノード ID を相手と別の手段で確かめさせる）。招待の誤りは下と同じ 400 |
| `POST /internal/v1/peers` | `{"invite","allow_view":true,"allow_share":true,"allow_apps_view"?,"allow_apps_share"?,"expected_node_id"?}`（`allow_view`・`allow_share` は省けば true、`allow_apps_*` は省けば false。`expected_node_id` は inspect で確かめたノード ID。表示の形でもよい）→ 200 `PeerStatus`。断るときは 400（形・期限・署名の誤りは全部 `invalid invite`、ほかに `node id differs from the confirmed one`・`this is our own invite`・`peer already registered`・`tunnel address collides ...`（ぶつかる相手が一度もつながっていなければ「has never connected; if that peer is an impostor, delete it ...」と名前を出す）・`invalid invite endpoint`・`invite endpoint ... is not allowed`（IP で書いたループバック・未指定・マルチキャスト・リンクローカル。ホスト名は送るときに確かめる）・`too many peers`）。相手の合計が `MaxPeers`（64）なら自動の相手を 1 つ追い出して足す（隔離中（ブロックの一覧に入れる）→ 一度もつながっていない → 最後にオンラインだったのが古い順。出来事 `public_pruned`）。自動の相手がいなければ `too many peers` |
| `PATCH /internal/v1/peers/{node}` | `{"name"?,"enabled"?,"allow_view"?,"allow_share"?,"allow_apps_view"?,"allow_apps_share"?,"origin"?}` → 200 `PeerStatus`（いなければ 404、空の名前は 400。`origin` は 4.14.9） |
| `DELETE /internal/v1/peers/{node}` | 204（いなければ 404。自動の相手ならブロックの一覧に入れる。4.14.6） |
| `POST /internal/v1/peers/{node}/release` | 隔離を解く → 200 `PeerStatus`（いなければ 404） |
| `PUT /internal/v1/settings` | `store.Settings` の一部（`enabled`,`share_enabled`,`apps_view_enabled`,`apps_share_enabled`,`public_mode`,`node_name`,`alert_policy`（`off`/`warn`/`auto`）,`alert_threshold`（1〜10）,`quarantine_threshold`（10〜10000））→ 200 `Status`（範囲の外は 400） |
| `POST /internal/v1/isolate` | `{"reason"}` → 200 `Status`（全員への知らせを待つので最大 4 秒ほど） |
| `POST /internal/v1/release-isolation` | `{"code"}` → 200 `Status`。違えば 403、締め出し中は 429、孤立していなければ 409 |
| `POST /internal/v1/public/join` | `{"endpoint":"tcp://host:port"}` → 200 `PeerStatus`（4.14.4） |
| `DELETE /internal/v1/public/blocked/{node}` | 204（無ければ 404。4.14.6） |
| `GET /internal/v1/fetch/{node}/{rest...}` | 相手の `GET /aurora/v1/{rest}`（一覧だけ `?q=` を渡す）。応答は検査済みの本文と正しい Content-Type |

`Status`：
```json
{
  "node_id": "...", "node_id_display": "abcd-efgh-...", "name": "...", "version": "...",
  "tunnel_ip": "fd61:...", "endpoints": ["tcp://..."], "listening": {"udp": 51820, "tcp": 7443, "up": true},
  "settings": { ...store.Settings },
  "isolation": {"isolated": false, "reason": "", "source": "", "since": 0},
  "reported_us": [{"by": "<ノード ID>", "reason": "...", "at": 0}],
  "peers": [PeerStatus...],
  "tcp": {"accepted": 0, "rejected": 0, "auth_timeouts": 0, "idle_timeouts": 0, "bad_frames": 0, "dial_failures": 0,
          "dial_refused": 0, "evicted": 0, "pre_auth_held": 0, "throttled": 0, "send_idle": 0, "disconnected": 0,
          "rate_limited": 0, "inbound": 0, "pending": 0, "outbound": 0}
}
```
`tcp` は `tcpbind.Counters`（TCP の待ち受けの守りが働いた回数と今の接続数。管理者が攻撃を見るため。相手には出さない）。
`PeerStatus`：
```json
{
  "node_id": "...", "node_id_display": "...", "name": "...", "endpoints": ["..."],
  "enabled": true, "active": true, "allow_view": true, "allow_share": true,
  "allow_apps_view": false, "allow_apps_share": false, "remote_apps": false,
  "quarantined": false, "quarantine_reason": "", "quarantined_at": 0,
  "online": true, "endpoint": "tcp://...", "last_handshake": 0, "last_heartbeat": 0,
  "remote_status": "ok", "remote_version": "...", "rx_bytes": 0, "tx_bytes": 0,
  "score": 0.0, "reports": [{"by": "...", "reason": "..."}], "added_at": 0, "verified_at": 0
}
```
`isolation.source` は `admin`・`cli`・`tripwire:<名前>`。`endpoint` は今使っている接続先（トンネルの状態から）。
`active` は今やりとりしてよい相手か（edge の `peerActive`：有効・未隔離（保存に失敗した隔離も）、自動の相手は公開モードが ON の
ときだけ）。core は `active` が false の相手を利用者に見せない（4.8。項目が無い前の版の edge なら見ない）。
`remote_apps` は相手がこの鯖にゲーム・静的サイトを見せていると知らせてきたか（4.13.1。メモリだけ）。`settings` には
`apps_view_enabled`・`apps_share_enabled` も入る。

取り次ぎ（`/internal/v1/fetch`）の検査：
- `{node}` が `NodeIDRe` に合い、`{rest}` が `ParsePeerPath` に合い、`KindSignals`・`KindPublicPeers` でないこと。合わなければ 400 と `core_violation`。
- 自分が孤立中なら 503 `isolated`、全体が無効なら 503 `disabled`。未登録の相手は 404、無効・隔離中・`allow_view` が OFF は 403
  （どれもトリップワイヤーにしない）。`?q=` が長すぎれば 400（数えない）。枠（4.4 の送る側の上限）が空かなければ 503 `busy`。
- 相手に届かない・途中で切れた（通信の誤り）は 502（点数にしない）。時間の上限は JSON 8 秒、ほかは 4.4 と同じ。
- 相手の応答：200 以外は 404（相手の 404）・403 をそのまま、429 は 429（`Retry-After` を守る）、503 は 503 `{"error":"busy"}`
  （相手の鯖が混んでいる・相手の core の不調）、ほかの 4xx・5xx は 502 `{"error":"peer error"}`。どれも点数にしない
  （相手の鯖の中の不調で、正しい相手を隔離しない）。1xx・200 以外の 2xx・3xx は 502（`KindBadStatus`、1 分に 1 回まで）。
  JSON は `protocol.DecodeVideoList` などで 1 件ずつ読む（数・型を読みながら確かめ、全体を一度にメモリに広げない）。
  本文は `Route.MaxBytes()` で切り（超えたら `KindOversizeResp`、502）、
  JSON は決まりの型に読み直して `Clean()`（知らない項目は落ちる。hello のノード ID・詳細の動画 ID が依頼と同じこと）、
  再生リストは `hls.ValidatePlaylist`、TS は `hls.CheckTSPrefix`、画像は `hls.SniffImage`（と残りの `hls.MarkupScanner`。4.4）。
  だめなら `KindInvalidResponse`、502。
  TS は長さが 188 の倍数で、先頭を確かめてから流し、流しながら 188 バイトごとの同期バイトと上限も確かめる。
  流し始めたあとに誤りが見つかれば点数にして接続を切る（途中まで送ったものを正しい応答に見せない）。
- 相手が `Hello.Status == isolating` を返したら、その相手を隔離する（`KindPeerIsolating`）。
- `created_at` が今より 24 時間以上先の動画は一覧から落とし、詳細では今の時刻に直す（遠い未来の日付で並びの先頭に居続けさせない）。
  24 時間の内側（今の時刻など）は止められないので、集めた一覧では core が相手ごとに順番に選んで、ほかの相手を押し出させない（4.8）。
- ゲーム・静的サイト（`games`・`sites` の下）は、さらに `apps_view_enabled`・その相手の `allow_apps_view`・`remote_apps` が要る（違えば 403。
  相手に送らない）。枠・時間・応答の検査・予算は 4.13.5。

### 4.8 core の API

**利用者向け**（nginx の `/api/aurora/` から。ログインは要らない。公開動画は匿名でも見られるのと同じ扱い）：

| メソッドとパス | 応答 |
|---|---|
| `GET /api/aurora/healthz` | `{"ok":true}`（ヘルスチェック用） |
| `GET /api/aurora/status` | `{"available":true,"enabled":bool,"isolated":bool,"name":"...","peers_online":n,"apps":{"configured":bool,"enabled":bool,"peers_online":n}}`（`peers_online` は有効・`allow_view`・未隔離・`active`（4.7）でオンラインの相手の数。`apps` は 4.13.7）。edge に届かなければ `{"available":false,"enabled":false,"apps":{...,"enabled":false}}` |
| `GET /api/aurora/peers` | `{"peers":[{"node_id","node_id_display","name","online","videos","apps"}]}`（動画を見てよい（有効・`allow_view`・未隔離・`active`）か、アプリを見てよい（4.13.1）相手だけ。`videos`・`apps` はそれぞれを見てよいか。全体が無効・孤立中なら `online` は false。`apps` は 4.13.7） |
| `GET /api/aurora/videos?q=` | `{"videos":[{...protocol.Video,"node_id","node_name"}],"errors":[{"node_id","error"}]}`（オンラインの相手に並行で問い合わせ：6 本ずつ、各 8 秒、全体 20 秒まで。相手は 32 まで、ほかは `errors` に `skipped`。200 件を相手ごとに順番に選び（下）、新しい順に並べる。全体が無効・孤立中なら空） |
| `GET /api/aurora/peers/{node}/videos?q=` | `{"videos":[{...protocol.Video,"node_id","node_name"}]}` |
| `GET /api/aurora/peers/{node}/videos/{id}` | `protocol.Video` ＋ `node_id`・`node_name` |
| `GET /api/aurora/peers/{node}/videos/{id}/thumbnail` | 画像（edge の Content-Type が許す画像で、中身もその種類のときだけ。残りに HTML などの印（4.4）があれば接続を切る） |
| `GET /api/aurora/peers/{node}/videos/{id}/hls/{path...}` | 再生リスト・TS |
| `GET /api/aurora/media-auth` | nginx の `auth_request` だけが使う（外からは nginx が 404）。`X-Original-URI` の配信の URI の相手が今も見てよい（全体が有効・孤立していない・相手が有効・`allow_view`・未隔離・`active`（公開モードを OFF にした自動の相手はキャッシュにあっても 403）。オンラインかは問わない。アプリのサムネイルは 4.13.1 の「見る」条件）なら 204、ほか（edge の状態が読めないときも）は 403 |
| `GET /api/aurora/{games,sites}?q=`・`/api/aurora/peers/{node}/{games,sites}...` | ゲーム・静的サイトの一覧・詳細・サムネイル（4.13.7） |

アプリのファイルはここ（:8080）では返さない。アプリのホストだけを受ける別の待ち受け（:8082、4.13.8）が返す。

集めた一覧の選び方：相手ごとに自分で新しい順に並べ直し（相手の並べた順は信じない）、1 回ごとに各相手の次の 1 件を取って 200 件まで
選ぶ（最後の回で全部は入らないときは、その回の中で新しいものから）。どの相手も少なくとも 200 ÷ 相手の数（切り捨て）件は載り、
件数の少ない相手の余りはほかの相手に回る。選んだものは `created_at` の新しい順に並べる。`created_at` は相手が書くので、
今の時刻を書いた相手の動画はその相手の取り分の中では先頭に並ぶ（5 章）が、ほかの相手の動画を一覧から押し出すことはできない。
相手ごと・`?q=` ごとの問い合わせは、同時の同じものを 1 本にまとめる（最初の利用者が帰っても、ほかに待つ利用者がいれば
各 8 秒まで続けて返す。待つ利用者が全員帰ったら止める。帰った（時間切れの）依頼のためには新しく問い合わせない）。結果を覚えるのは
`?q=` なしの一覧だけ（相手ごとに 1 つ、5 秒。誤りは 1 秒）で、利用者が好きに選べる `?q=` の一覧は覚えない。

集めた一覧のメモリの上限（`limits.go` に計算を書く。匿名の利用者が依頼をいくつ重ねても、登録した相手が毎回最大の一覧を返しても）：
- 同時に動く集めた一覧は core 全体で 4 本まで（`aggregateSlots`）。空かなければ 3 秒待って 503 `busy` ＋ `Retry-After`
  （core が混んでいるだけなので、相手の点数にはしない）。
- 相手ごとの一覧（Clean したもの）は core 全体で `listBudget`（24 MiB）まで。数えるのは「問い合わせ中の 1 本ごとに、Clean した
  一覧の最大（約 2 MiB、`listFlightReserve`。始める前に取る）」と「持っているもの（覚えている一覧・応答を書き終えていない依頼）が
  いる一覧の実際の大きさ（何人が持っていても 1 回）」の合計。依頼は一覧を応答を書き終えるまで持ち、そのあと返す（持っているものが
  いなくなったら枠が空く）。覚えた一覧を捨てても、依頼がまだ持っていれば、返すまで数えたまま。足りなければ覚えた一覧を期限の近い
  ものから捨て、それでも足りなければその相手は `errors` に `busy`（まとめずに読むことはしない。画面は「読み込めなかった鯖」に出す）。
- 依頼 1 本が一時的に使うのは約 6.7 MiB まで（応答の JSON は 1 件ずつ作る：200 件 × 1 件 32 KiB まで ＝ 6.25 MiB、並べるための写し
  （文字列は一覧と分け合う）約 0.5 MiB）。ゲーム・静的サイトの集めた一覧（4.13.7）は 1 件 40 KiB まで（`entry`・`url` の分）・写し 1 件 256 B で
  約 9 MiB。4 本で約 36 MiB（`aggregateRequestBytes` は動画とアプリの大きいほう）。
- 合わせて 24 ＋ 36 ≈ 60 MiB。一覧を読むあいだの本文と Clean する前の中身は JSON の枠の側（下の 8 MiB の 4 倍、32 MiB まで）。
  最悪でも足して 92 MiB ほどで、GOMEMLIMIT 200 MiB より十分小さい。ふつうの使い方（相手が数個・見る人が 1 人）では 1 本の依頼の
  問い合わせ（同時に 6 本）が全部 `listBudget` に入るので、全部の相手の一覧が届く。

core はパスを `protocol` の正規表現で確かめてから edge の `/internal/v1/fetch/...` を呼ぶ（だめなら 404。edge まで送らない）。
`%xx`・`\`・`//`・`.`・`..` を含むパス、`/api/aurora/` 以外のパスも 404。`?q=` が 100 文字を超えれば 400 `query_too_long`。
時間の上限は JSON 15 秒・サムネイルと再生リスト 30 秒・TS 120 秒。edge の状態は 3 秒（誤りのあとは 2 秒）覚える。
応答を丸ごと読むのは JSON（1 MiB まで）と再生リスト（256 KiB まで）だけで、読むバイト数に core 全体の上限がある：JSON は 8 MiB、
再生リストは別の枠で 4 MiB（一覧・詳細が混んでいても再生リストは止まらない）。枠は edge の応答のヘッダーが届いてから、
Content-Length が分かればその大きさ、分からなければ上限の大きさだけ取る（相手が遅い・止まっているあいだは枠を使わない）。
相手 1 つの一覧・詳細は、読んだものを使って応答を書き終えるまで JSON の枠を持つ（集めた一覧の問い合わせは、読んで Clean したら
返し、そこからは `listBudget` で数える）。core は一覧を要素ごとに読み、100 件を超えたらその場で誤りにする（edge が確かめた後でも）。
3 秒待って空かなければ 503 `busy` ＋ `Retry-After`（edge への問い合わせは済んでいる）。サムネイル（5 MiB まで）と TS は
丸ごと読まず、先頭（画像は 512 バイト、TS は 564 バイト）を確かめてから流す（匿名の依頼を重ねて大きな画像を同時に読ませ、
core を OOM で落とさせない）。
誤りは `{"error":"<コード>"}`（集めた一覧の `errors[].error` も同じコード）：

| edge の応答・誤り | 利用者への応答 |
|---|---|
| 503 `{"error":"busy"}`（相手か edge が混んでいる） | 503 `busy` |
| ほかの 503（孤立中・無効など） | 503 `unavailable` |
| 429 | 429 `rate_limited` |
| 400・404 | 404 `not_found` |
| 403 | 403 `forbidden` |
| ほかのステータス | 502 `bad_gateway` |
| edge に届かない | 502 `edge_unavailable` |
| 時間切れ／取り消し | 504 `timeout`／503 `canceled` |
| core の丸ごと読む枠・集めた一覧の同時の数・`listBudget` が空かない | 503 `busy`（集めた一覧の相手ごとの枠は `errors[]` に `busy`） |
| 大きすぎる・形が違う | 502 `too_large`／502 `bad_response` |

応答には `X-Content-Type-Options: nosniff`（JSON は `Cache-Control: no-store`）、HLS・画像には `Cache-Control: private, max-age=300` と
`Content-Security-Policy: default-src 'none'; img-src 'self' data:; media-src 'self'; style-src 'unsafe-inline'; sandbox` を付ける。
TS とサムネイルは先頭を確かめてから流し、上限を超えた・長さが合わない・途中で切れたときは接続を切る
（流し始める前に分かった誤りは 502 `bad_response`）。

**管理者向け**（`Authorization: Bearer <JWT>` を `/api/auth/me` で確かめ、`isAdmin == true` かつ `status == "active"` だけ）：
- トークンがない・形が違う・受け付けられない（`/api/auth/me` が 401・403・404）は 401 `unauthorized`、
  管理者でない・止められた管理者は 403 `forbidden`、`/api/auth/me` に届かないときは 503 `auth_unavailable`。
- 通ったトークンは SHA-256 で 30 秒覚える（256 件まで）。管理者でなくなっても 30 秒は通る。
- 断ったトークン（401・403）も SHA-256 で 30 秒覚え（4096 件まで）、`/api/auth/me` を呼び直さない。503 は覚えない。
- 覚えていないトークンの `/api/auth/me` は、接続元ごとに 1 秒 2 回・続けて 10 回まで、core 全体で 1 秒 20 回・続けて 60 回まで
  （超えたら 429 `rate_limited` ＋ `Retry-After: 1`）。接続元は nginx が付ける `X-Real-IP`（nginx は `$remote_addr` で上書きするので、
  利用者の送った値は残らない。core の :8080 に届くのは `aurora-site` の nginx と `aurora-internal` の edge だけ）。`X-Real-IP` が
  1 つで IP として読めなければ TCP の接続元で数える。IPv6 は /64 ごとにまとめる。接続元の枠は 4096 件まで覚える（超えたら満タンに
  戻ったもの、なければ一番長く使われていないものから捨てる）。接続元の枠で断った依頼は全体の枠を減らさないので、1 つの接続元が
  ごみのトークンを送り続けても、別の接続元の管理者（新しいトークン・core の再起動のあとも）は確かめられる。全体の上限は、
  nginx が core の依頼を全部 1 つの IP として数える（`req_ip`）ので、トークンを替えながら送るだけで core の枠を使い切らせ、
  相手への export を止められないようにするもの。管理者と確かめたことのあるトークン（12 時間、256 件）はどちらの上限にも掛けない
  （確かめ直しはする）。nginx も `/api/aurora/admin/` を接続元 IP ごとに 1 秒 5 回・続けて 20 回までにする（4.9。core の全体の
  1 秒 20 回よりはっきり小さい）。
- `{node}` の形が違えば 404（edge に送らない）。本文は 64 KiB まで（超えたら 413 `body_too_large`）、JSON のオブジェクトだけ
  （違えば 400 `body_must_be_json_object`。空なら `{}`）。
- edge の 2xx・4xx はそのまま返す（4xx で本文が JSON でなければ `edge_error`）。edge の 502・503 のうち理由が決まった 4 つ（`no answer (the peer may not be in public mode)`・`invalid card`・`isolated`・`disabled`。4.14.4）はそのステータスと理由で返す。ほかの edge の 401（鍵の食い違い）・3xx・5xx は 502 `edge_error`、
  edge に届かなければ 502 `edge_unavailable`、20 秒で 504 `timeout`。`events` の `limit` は 1〜500 に丸める（既定 100）。

| メソッドとパス | edge の内部 API |
|---|---|
| `GET /api/aurora/admin/status` | `GET /internal/v1/status` |
| `GET /api/aurora/admin/events?limit=` | `GET /internal/v1/events` |
| `POST /api/aurora/admin/invite` | `POST /internal/v1/invite` |
| `POST /api/aurora/admin/invite/inspect` | `POST /internal/v1/invites/inspect` |
| `POST /api/aurora/admin/peers` | `POST /internal/v1/peers` |
| `PATCH /api/aurora/admin/peers/{node}` | `PATCH /internal/v1/peers/{node}` |
| `DELETE /api/aurora/admin/peers/{node}` | `DELETE /internal/v1/peers/{node}` |
| `POST /api/aurora/admin/peers/{node}/release` | `POST /internal/v1/peers/{node}/release` |
| `PUT /api/aurora/admin/settings` | `PUT /internal/v1/settings` |
| `POST /api/aurora/admin/isolate` | `POST /internal/v1/isolate` |
| `POST /api/aurora/admin/release-isolation` | `POST /internal/v1/release-isolation` |
| `POST /api/aurora/admin/public/join` | `POST /internal/v1/public/join`（4.14.4） |
| `DELETE /api/aurora/admin/public/blocked/{node}` | `DELETE /internal/v1/public/blocked/{node}`（4.14.6） |

**export API**（`:8081`、edge からだけ、`X-Aurora-Key` と `X-Aurora-Peer` 必須、GET だけ）：

| メソッドとパス | 中身 |
|---|---|
| `GET /export/v1/hello` | edge が自分で答えるので core では 404（予約） |
| `GET /export/v1/videos?q=` | `siteclient.ListPublic` → `protocol.VideoList`（公開・チームなしをもう一度確かめ、最大 100 件） |
| `GET /export/v1/videos/{id}` | `siteclient.PublicVideo` → `protocol.Video`（毎回確かめる） |
| `GET /export/v1/videos/{id}/thumbnail` | 公開を確かめ、`thumbnail_path` が `^/videos/thumbnails/[A-Za-z0-9._-]{1,128}$` なら中身（先頭 512 バイトを `hls.SniffImage` で確かめ、画像でなければ 404。丸ごと読まずに流し、5 MiB を超えたら・残りに HTML などの印（4.4）があれば接続を切る） |
| `GET /export/v1/videos/{id}/hls/{path...}` | 公開を確かめ、`siteclient.OpenHLS`。再生リストは `hls.ValidatePlaylist`、TS は先頭を確かめる（だめなら 404） |
| `GET /export/v1/{games,sites}...` | この鯖の公開ゲーム・静的サイトの一覧・詳細・サムネイル・ファイル（4.13.6） |

サムネイルと HLS の公開の確認は覚える（公開・非公開とも 5 秒、1024 件まで。4.17.2）。丸ごと読む処理（一覧・覚えていない詳細・
再生リスト）は core 全体で同時 8 本まで（利用者向けとは別の枠。3 秒待って空かなければ 503 `busy` ＋ `Retry-After: 5`）。
返すステータス：200、400（`X-Aurora-Peer` の形が違う・`?q=` が長い）、401（鍵が違う）、404（無い・公開でない・外に出せない中身・
上限（サムネイル 5 MiB など）より大きい中身）、
405（GET 以外。HEAD も）、502 `site_unavailable`（この鯖の API に届かない・おかしな応答）、
503 `{"error":"busy"}` ＋ `Retry-After: 5`（この鯖の nginx が 429（回数・同時の数の上限）か 503 を返した。相手の edge は点数にしない）。

siteclient の決まり：Host ヘッダーは固定、Cookie は送らない・覚えない、Authorization は `/api/auth/me` だけ、リダイレクトは追わない、
200 以外は誤り、時間は JSON 10 秒・ファイル 60 秒。

隔離・孤立化を外（Discord など）に知らせることはしない（core は外へ出られない）。管理者は管理画面の出来事の記録
（`/api/aurora/admin/events`）と edge のログで見る。

### 4.9 nginx（frontend/nginx.conf）

`^~` の location の中に、配信だけを受ける正規表現の location を入れ子にする（`^~` なので外側の正規表現 location
（`/api/videos/...` や `/internal` の遮断など）はここに来ない。入れ子の location は `^~` の中でも調べられる）。

```nginx
# Aurora-Link（任意の機能。aurora-core が無くても nginx が起動するよう、変数と resolver で行き先を依頼のたびに解決する）
location ^~ /api/aurora/ {
    limit_req zone=req_api burst=100 nodelay; limit_req zone=req_ip burst=400 nodelay; limit_conn conn_ip 50;
    client_max_body_size 64k;
    resolver 127.0.0.11 valid=10s ipv6=off; resolver_timeout 3s;
    set $aurora_core http://aurora-core:8080;
    proxy_pass $aurora_core;                # URI を付けないので、元の依頼の URI（クエリ込み）がそのまま渡る
    proxy_set_header Host $http_host; ...（X-Real-IP・X-Forwarded-For・X-Forwarded-Proto）
    proxy_set_header Authorization ""; proxy_set_header Cookie ""; proxy_hide_header Set-Cookie;  # 資格情報は core に渡さない
    proxy_read_timeout 30s;                 # 全部の鯖に問い合わせる一覧（20 秒まで）より長く
    proxy_ignore_headers X-Accel-Redirect X-Accel-Expires X-Accel-Limit-Rate X-Accel-Buffering X-Accel-Charset;

    location ~ /internal(/|$) { return 404; }   # 外側の /internal の遮断は ^~ のため効かないので、ここでも

    location ^~ /api/aurora/admin/ {            # Authorization を渡すのはここだけ
        limit_req zone=req_aurora_admin burst=20 nodelay;   # 接続元 IP ごとに 5r/s（トークンを替えても増えない。core の全体の 20r/s より小さい）
        limit_req zone=req_ip burst=400 nodelay; limit_conn conn_ip 20;
        set $aurora_core http://aurora-core:8080; proxy_pass $aurora_core; ...（同じ proxy_set_header）
        proxy_set_header Authorization $http_authorization; proxy_set_header Cookie ""; proxy_hide_header Set-Cookie;
    }

    location = /api/aurora/media-auth {         # 配信の auth_request だけ
        internal;
        set $aurora_core http://aurora-core:8080; proxy_pass $aurora_core;
        proxy_pass_request_body off; proxy_set_header Content-Length "";
        proxy_set_header X-Original-URI $request_uri; proxy_set_header Authorization ""; proxy_set_header Cookie "";
    }

    # 再生リスト（動画・曲のマスターと画質・音質ごと）は覚えない（同じ守りで、キャッシュだけ無い。この location を先に置く）
    location ~ '^/api/aurora/peers/[a-z2-7]{32}/(videos|music)/[a-z0-9]{10}/hls/([0-9]{2,4}[pk]/)?playlist\.m3u8$' { ... }

    location ~ '^/api/aurora/peers/[a-z2-7]{32}/(videos/[a-z0-9]{10}/(hls/|thumbnail$)|music/[a-z0-9]{10}/(hls/|cover$)|(games|sites)/[a-z0-9]{10}/thumbnail$)' {
        limit_except GET HEAD { deny all; }
        if ($request_uri != $uri) { return 404; }   # キャッシュのキーと core に渡る URI を必ず同じにする
        auth_request /api/aurora/media-auth;          # キャッシュを見る前に、相手を今も見てよいかを core に聞く
        limit_req zone=req_static burst=500 nodelay; limit_conn conn_ip 100;
        set $aurora_core http://aurora-core:8080; proxy_pass $aurora_core; ...（同じ proxy_set_header）
        proxy_set_header Authorization ""; proxy_set_header Cookie "";
        proxy_read_timeout 60s;
        proxy_cache minio_cache; proxy_cache_key "a|$uri"; proxy_cache_valid 200 5s; proxy_cache_valid 404 10s;   # 4.17.2
        proxy_cache_valid 502 504 10s;   # 相手の不調も少しだけ覚える（503 busy は覚えない）
        proxy_cache_lock on; proxy_cache_use_stale updating;   # 不調（502・503・504・つながらない）のときに古いものを出さない
        proxy_ignore_headers Cache-Control Expires X-Accel-Redirect ...;   # core の private, max-age=300 を無視して覚える
        proxy_hide_header Set-Cookie;
        proxy_hide_header Content-Security-Policy; proxy_hide_header X-Content-Type-Options;
        add_header Content-Security-Policy "...（4.8 と同じ）" always; add_header X-Content-Type-Options "nosniff" always;
    }
}
```

- 配信の URI は正規の形だけ：クエリ・`%xx`・`//`・`.`・`..` などで `$request_uri` と `$uri` が違えば 404。画面と再生リストは
  クエリのない正規の URL だけを使う（再生リストの中身は `hls.ValidatePlaylist` で相対の正規の名前だけ）。
- `resolver 127.0.0.11` は Docker の DNS なので、frontend がユーザー定義のネットワーク（`aurora-site`）にいること。
  aurora-core がいなければ 502 になり、画面は「Aurora-Link はこの鯖では使われていません」と出す（配信は auth_request が
  core に届かないので 500）。
- 隔離・孤立化・Aurora-Link の停止・相手の無効化・「見る」を切ったら、キャッシュに残っている配信も（core が状態を覚える 3 秒の
  あとは）出さない（auth_request が 403）。core・edge・相手の不調のときに古いものを出し続けることもしない（`use_stale` は
  `updating` だけ）。相手の持ち主が動画の印を外した・非公開にした・消したときは、再生リストは覚えないので相手の core の 5 秒のうちに、
  TS・サムネイル・ジャケットはこの鯖のキャッシュの 5 秒を足して 10 秒のうちに 404 になる（4.17.2）。
- 利用者のトークン・Cookie は core に渡さない（`/api/aurora/admin/` の Authorization だけ）。core の `Set-Cookie` も返さない。
- サイト全体の CSP に `frame-ancestors 'none'`、`X-Frame-Options: DENY`（この鯖の画面はどこの枠にも入らない。利用者が上げたゲーム・
  静的サイト（`<id>.<host>`）・ほかの鯖のアプリが、自分の枠をこの鯖の画面に移したり、`/admin/aurora` を透明な iframe に入れたりして
  押させないように。この鯖の画面に自分を枠に入れるところは無い）。
- ゲーム・静的サイト（4.13.9）：http の中、server 1 より前に `include /etc/nginx/aurora-apps.conf;`（アプリのホストの server）と
  `include /etc/nginx/aurora.d/http*.conf;`（起動スクリプトが作る、配信先のドメインの残りを 404 にする server）。画面の server の CSP の
  `frame-src` は `$aurora_frame_src`：ふつうのページは `http://*.$host http://*.$host:3001`（`'self'` は無い）、ほかの鯖のアプリのページは
  そのアプリのオリジン 1 つだけ（起動スクリプトが作る `main.conf`。無ければ `'none'`）。配信の location の正規表現はアプリの
  サムネイル（`(games|sites)/<ID>/thumbnail`）も受ける。

### 4.10 画面

- `frontend/src/api/aurora.ts`：型と呼び出し。誤りのコード（4.7・4.8）を日本語にする（パターンは先頭から決めて合わせ、相手の名前が
  入る文で別の言い回しにならないように、名前のぶつかりは先に見る。知らないコードはステータスごとの文に `[コード]` を付ける）。
  - 公開の呼び出し（状態・相手の一覧・2 つの動画の一覧・詳細・サムネイル）は、共通の axios とは別のインスタンス（`publicHttp`、
    fetch アダプター・`credentials: "omit"`）を使う。AuthContext の interceptor は掛からず、送る前に Authorization・Cookie の
    ヘッダーを消し、このサイトの `/api/aurora/` の下（`/api/aurora/admin` を除く）以外の URL は断る。ログインのトークンも Cookie も送らない。
  - Aurora-Link のうち `Authorization` が付くのは `/api/aurora/admin/*` の呼び出しだけ：これだけが共通の axios（AuthContext の
    interceptor がトークンを付ける）を使う。
  `/api/aurora/status` が JSON でない・502 なら「この鯖では使われていない」、`available: false` なら「edge に届かない」。
- `/aurora`（`AuroraPage.tsx`）：状態の帯（無効・孤立中・オンラインの鯖の数）、鯖の絞り込み、検索、動画カード（サムネイル・題・鯖の名前）。
- トップページ（`HomePage.tsx` の「すべて」「動画」のタブ）：`AuroraHomeSection.tsx` が「ほかの鯖の動画」を新しい順に 8 本まで出す
  （トップページの検索語でほかの鯖も探す、続きは「すべて見る」で `/aurora`）。Aurora-Link が無い・止まっている・孤立中・
  つながっている鯖が無いときは何も出さない。読めない（混雑の 503 など）ときは一言だけ出す。カードは `AuroraVideoCard.tsx` を `/aurora` と共有する。
  サムネイルは `<img src>` にしない（Cookie が付く）：見えそうになったら `publicHttp` で読み、JPEG・PNG・WebP・GIF の 5 MiB までだけを
  blob: の URL で出し、使い終わったら解放する（サイトの CSP は `img-src blob:` を許している）。
- `/aurora/:node/videos/:id`（`AuroraVideoPage.tsx`）：hls.js の再生（fetch のローダー。`auroraHlsFetchSetup` が URL の形を確かめ、
  Cookie・Authorization なし・同じオリジンだけ・リダイレクトを追わない・リファラーなしで読む。fetch の無いブラウザーは XHR に戻り、
  同じオリジンの Cookie は付くが Authorization は付かない）、題・説明（文字としてだけ表示。リンクにしない）、「<鯖の名前> の動画」。
- `/admin/aurora`（`AuroraAdminPage.tsx`、管理者だけ）：この鯖（名前・ノード ID・接続先・招待コードの作成とコピー）、
  設定（全体・共有・知らせの方針としきい値・隔離の点数）、相手の表（オンライン・最後の通信・点数・隔離の理由、
  つなぐ／見る／見せるの切り替え、隔離の解除、削除）、相手の追加（招待コードを貼る → ノード ID を確かめてから追加）、
  緊急の孤立化と解除、出来事の記録。15 秒ごとに更新。
  - 取り返しのつかない操作は、言葉を打ち込むまで実行のボタンを押せない確認の画面（`ConfirmDialog` の `typeWord`）を出す：
    自分の孤立化は `ISOLATE` と打つ、相手の削除・隔離の解除はその相手のノード ID の
    先頭（`abcd-efgh`）を打つ（全角・半角・大文字小文字・空白・ダッシュの違いは見ない。解除の画面にはほかの鯖からの隔離の知らせの数も出す）。
    つなぐ／見る／見せるは押してすぐには替えず、何が起こるかを出してから替える。設定の保存は変わる項目を（前 → 後）で並べ、
    全体を止める・共有を始める・自動の隔離を弱める変更には注意を出す。
  - 相手の追加は `POST /api/aurora/admin/invite/inspect` で core が読んだノード ID を出す。ブラウザーで読んだものと違う・
    すでに登録してある・トンネルのアドレスがぶつかるときは追加させない。追加の依頼には `expected_node_id` を付ける。
  - 孤立化の解除で 10 分の締め出しの文を出すのは edge の「間違ったコードが多すぎる」429 だけ（core の `rate_limited`・nginx の 429 は別の文）。
- ヘッダー：だれにでも「Aurora」のリンク、管理者のメニューに「Aurora-Link の設定」。
- ゲーム・静的サイト（4.13.10）：`/aurora` のタブ「すべて」「動画」「ゲーム」「静的サイト」、`/aurora/:node/games/:id`（`AuroraGamePage.tsx`）・
  `/aurora/:node/sites/:id`（`AuroraSitePage.tsx`）、トップページの「ほかの鯖の新着」（すべて）・「ほかの鯖のゲーム」「ほかの鯖の静的サイト」、管理画面の全体の
  2 つのスイッチと相手ごとの「アプリを見る」「アプリを見せる」。

### 4.11 compose

- `docker-compose.yml` に `aurora-edge`（`container_name: atmosidea-aurora-edge`）・`aurora-core`（`atmosidea-aurora-core`）を
  `profiles: ["aurora"]` で足す（既存の起動には影響しない）。共通の守りは `x-aurora-hardening` にまとめる。
- 両方：`restart: always`、`read_only: true`、`user: "65532:65532"`、`cap_drop: [ALL]`、
  `security_opt: [no-new-privileges:true, seccomp=./backend/aurora-link/seccomp/aurora.json]`（seccomp は no-new-privileges と組みで使う）、
  `pids_limit: 64`、`deploy.resources.limits`（CPU 1.0・メモリ 256m・pids 64。compose は pids_limit と同じ値でないと受け付けない）、
  `ipc: none`（/dev/shm を作らない。`private` だと /dev/shm に書ける）と `tmpfs: [/dev/mqueue:ro,size=4k,mode=0555]`
  （メッセージキューのファイルも作れないように、読み取り専用の空の tmpfs で覆う）、`ulimits.nofile` 4096、
  ログは json-file の 10m × 3。healthcheck はサブコマンド（30 秒ごと・5 秒まで・3 回・起動の猶予 20 秒）。
  書けるのは edge の `/data` だけ（core はどこにも書けない）。`selfcheck` のサブコマンドで中から確かめられる。
  `AURORA_LANDLOCK`（既定 `required`）を両方に渡す。seccomp の `archMap` は x86_64・aarch64 だけ（32 ビットの互換 ABI なし）。
- `selfcheck` は今までの確かめに加えて、自分のバイナリを子として 3 回動かす（`compat_abi`：`int $0x80` の socketcall(AF_UNIX)・
  old_mmap(PROT_EXEC) が通らないこと（seccomp に殺されれば `killed`）、`sandbox`：サーバーと同じ Landlock を掛けた子が
  `/proc/self/mem` を書き込みで開けず、execve できず、書いてよい場所には書けること）。どれかが通れば `ok:false`。
  子を待つので seccomp は `wait4` を許す。
- edge：`ports: ["${AURORA_PUBLISH_ADDR:-0.0.0.0}:${AURORA_UDP_PUBLISH:-51820}:51820/udp", "${AURORA_PUBLISH_ADDR:-0.0.0.0}:${AURORA_TCP_PUBLISH:-7443}:7443/tcp"]`
  （IPv4 にだけ公開する。`aurora-edge-net` は IPv4 だけなので、`[::]` にも公開すると Docker の userland-proxy が IPv6 の相手を全員
  ゲートウェイの IP に見せ、tcpbind の送信元ごとの上限（8）を 1 人で埋められる。IPv6 で受けたいときは `aurora-edge-net` に
  `enable_ipv6` を付けるか、Docker の `userland-proxy` を切ってから `AURORA_PUBLISH_ADDR` を外す）、
  ボリューム `aurora_edge_data:/data`（消すと別のノードになる）、ネットワーク `aurora-edge-net`（通常のブリッジ）・`aurora-internal`（`internal: true`）。
  どちらのネットワークも `name:` で名前を決めてある（Docker のホストで 1 つ）。`AURORA_ALLOW_LOOPBACK_ENDPOINTS` は渡さない。
  `AURORA_INTERNAL_CLIENTS` は既定 `aurora-core`（同じ `aurora-internal` にいる core だけが内部 API を使える）、
  `AURORA_PEER_MAX_BYTES_PER_SEC` は既定 8 MiB/s。edge・core とも `GOMEMLIMIT=200MiB`。
- core：ネットワーク `aurora-internal`・`aurora-site`（`internal: true`。frontend と core だけ。frontend もここに入る）だけ。
  どちらも `internal: true` なので core は外へ出られない（外向きのネットワークは無い）。`atmosidea-network` にも入れない（Redis・MinIO・
  各サービスに直接届かない）。ボリュームなし。`depends_on: aurora-edge（service_started）`。
  外へ HTTPS で送るものが無いので、イメージに CA 証明書の束は入れない（`FROM scratch` にバイナリ 1 つだけ）。
- ゲーム・静的サイト（4.13.12）：core に `AURORA_APPS_LISTEN`・`AURORA_APPS_ORIGIN`・`AURORA_MAIN_ORIGIN`・`AURORA_STATIC_SITE_DOMAIN`、
  frontend に `AURORA_APPS_ORIGIN`・`AURORA_MAIN_ORIGIN`・`AURORA_STATIC_SITE_DOMAIN` と `aurora-apps.conf` の読み取り専用のマウント。
- ビルドの引数（`GOPROXY`・`VERSION`）は compose から渡さない（版は `dev`）。Dockerfile の既定の `GOPROXY` は
  proxy.golang.org → goproxy.io → direct の順に試す。

### 4.12 試験

- 単体：各パッケージの `_test.go`（Docker の `golang:1.27.5` で `go vet ./...` と `go test -race -count=1 ./...`。Dockerfile の
  `unittest` の段でも `go vet` と `go test` を回す）。`protocol.ParsePeerPath`・`hls.ValidatePlaylist`・`hls.CheckTSPrefix`・
  `invite.Parse`・`invite.ValidateEndpoint` はファズも。攻撃と負荷への守りは `internal/edge/security_test.go`
  （正しい相手の 5xx で隔離しない・利用者の大量の依頼で相手の回数の上限に当たらない・Retry-After・数の配列の一覧・
  inspect と `expected_node_id`・知らせの洪水と出来事・遅い相手と枠・管理の枠・票・印・内部 API の接続元・読めない依頼と接続の回数・
  帯域・招待の接続先・WireGuard の鍵の重なりと `verified_at`・締め出し中の 409）、`monitor/spacing_test.go`、
  `protocol/decode_test.go`、`identity/identity_test.go`、`invite/casefold_test.go`。画像と HTML のポリグロットは
  `hls`（`TestSniffImage`・`TestMarkupScanner`）・edge（`TestFetchThumbnailPolyglotMidStream` と `TestFetchRejectsMaliciousResponses`）・
  core（`TestThumbnailStreamChecks`）。
  core の上限は `internal/core/limits_test.go`（ごみのトークンの洪水で `/api/auth/me` が増えない・1 つの接続元の洪水でほかの
  接続元の管理者は締め出されない・接続元の表の上限・サムネイルを溜めずに流す・バイトで量る枠・止まった相手で再生リストが
  詰まらない・同じ一覧の問い合わせをまとめる・`media-auth`）と `core_test.go`（集めた一覧の相手ごとの取り分 `TestAggregationFairShare`・`TestFairMergeLastRoundByTime`）・
  `listflights_test.go`（`?q=` を替えても一覧を覚えない・問い合わせ中と覚えた一覧の合計が `listBudget` を超えない・悪い相手が
  1 MiB 近い一覧を返し匿名の 100 本が `?q=` を替えて同時に開いてゆっくり受け取っても、測ったメモリが上の上限（51 MiB）を超えず、
  あふれた依頼は 503 `busy` でそのあとの正直な依頼は通る `TestAggregationHostilePeerMemoryBounded`・覚えた一覧を捨てても依頼が
  持っていれば数えたまま・枠が無ければ相手は `busy`・同時の数の上限・帰った利用者のために問い合わせを始めない・待つ利用者が
  全員帰ったら止める）、Landlock は `internal/sandbox`（自分を子として動かして掛け、
  `/proc/self/mem`・execve・書ける場所を試す。`-race` の試験のバイナリは cgo なので全部のスレッドの試験は飛ばす。
  `CGO_ENABLED=0 go test ./internal/sandbox/ ./internal/selfcheck/` で全部動く）、seccomp の形は `internal/selfcheck/profile_test.go`。
- 通し（`backend/aurora-link/test/e2e/`、`python -I run_e2e.py`。`--keep`・`--no-build`・`--only 2,4,10`・`--self-check`。
  場面の順は 1〜9・11・12・13・14・15・16・17・10）：
  compose のプロジェクト `aurora-e2e`（`compose.e2e.yml`）。偽の Atomosidea 5 つ（公開・非公開・チーム限定の動画、本物の形の HLS。
  C は細工した中身・壊れた応答（500）・混んでいる応答（429）を返す）と、本物の edge・core を 5 組、攻撃者 1 つ
  （守った 16 個のコンテナはどれも本番と同じ制限・seccomp。`AURORA_ALLOW_LOOPBACK_ENDPOINTS` は付けない。心拍は 10 秒、
  紹介の間隔 `AURORA_PUBLIC_EXCHANGE` は 10 秒）：
  - 接続先：A は `udp://edge-a:51820`、B は `tcp://edge-b:7443`、C は両方、D は `udp://edge-d:51820`、E は `tcp://edge-e:7443`
    （E は自動公開モードの場面 17 だけで使う）。
  - ネットワーク：`wan`（edge と攻撃者だけ。インターネットの代わり、`internal`）、ノードごとに `x-int`（edge と core）・`x-site`
    （core と偽の Atomosidea）・`x-ctl`（core の 8080 を `127.0.0.1:18181〜18185` に出すためだけ）。アドレスは 10.231.0.0/16 に決めてある。
  - 管理者の確認（なし・誤り 401、利用者・止められた管理者 403、管理者 200）、つなぐ・見る（一覧・詳細・サムネイル・HLS・TS の中身）・
    非公開は 404、集めた一覧、切り替え（見せない・つながない・全体を止める）。
  - C の細工した中身は A に 200 で届かない。混んでいる（503 busy）も、C のサイトの壊れた応答（500。C の edge は 503 unavailable を返す）も
    点数にならず、隔離しない（正しい鯖の不調で隔離しない）。C を点数で隔離させる場面は、C の鍵を使った攻撃者の
    決まりにないパス・`..` で起こす。
  - 攻撃者（鍵を持つ）の決まりにないパス・`..`・メソッドで隔離。招待の接続先が IP で書いたループバック・リンクローカルなら
    取り込みで 400、`tcp://localhost` のようなホスト名なら送るときに断る（ログで確かめる）。
  - 未登録の鍵・鍵なしの TCP（本体の届かないフレームは AuthTimeout ごろに、WireGuard の形でないフレームはすぐに、0 バイトで
    切られる）・UDP には何も返さない。
  - 登録された悪い相手の鯖（場面 11。`aurora-attack serve` が自分の鍵の mTLS でトンネルの中から答える。A へは TCP でつなぐ）：
    比べるための正しい動画は A の利用者に届き、細工した応答（絶対 URL・`EXT-X-KEY`・`../` の再生リスト、HTML のセグメント、
    SVG・HTML・PNG と HTML のポリグロット（先頭だけのものと、正しい PNG の 64 KiB 後ろに隠したもの）のサムネイル、
    Content-Length 6 MiB のサムネイル・70 MiB のセグメント（言うものと言わないもの）・2 MiB の詳細、1 バイトずつの再生リスト、
    302、別の動画の ID）は 1 つも 200 で届かず、細工の印（`<script`・`<svg`・`evil.example` など）も届かない。違う Content-Type の
    正しい中身は A の決めた Content-Type（と `nosniff`）でだけ渡す。2099 年の `created_at` の項目は一覧から落ちる。A は
    `invalid_response`・`oversize_response`・`bad_status` を点数にし、しきい値（100）で隔離する。隔離するとその TCP の接続を
    すぐ切り（`tcp.disconnected`）、つなぎ直しは認証されない（`tcp.auth_timeouts`）。A はリダイレクトを追わない。
    隔離の前に、その相手の印だけを載せた最後の心拍が悪い鯖に届く（`farewell`）。
  - TCP の待ち受けへの攻撃（場面 12。B は TCP だけ）：長さ 1 のフレームの洪水はすぐ切られ（`tcp.bad_frames`）、形だけ正しい
    type 4 のフレームの洪水は少し渡したあと読むのを止めて（`tcp.pre_auth_held`）AuthTimeout で切る。その間も B の edge の CPU は
    低く（`docker stats` の中央値が 50% 未満。送信元ごとの新しい接続の回数（`tcp.rate_limited`）で抑える）、登録した TCP だけの相手（UDP を使わない `aurora-attack request`）の hello が通る。
    9 つの送信元から 72 本の黙った接続で未認証の枠（64）を埋め続けても、古いものから追い出して（`tcp.evicted`）TCP だけの相手は
    つながる。
  - 相手ごとの公平さ（場面 13）：登録された悪い相手の鯖 2 つ（`aurora-attack serve --list-flood 100 --list-delay 1500ms`）が `created_at` を今の時刻にした
    動画を 100 件ずつ返しても、A のすべての鯖の一覧（200 件）には B の公開動画が全部残り、悪い鯖はそれぞれ取り分
    （200 ÷ 見ている相手の数、切り捨て）以上を持つ（13a。全部をまとめて新しい順に切ると B が押し出される）。同じ `?q=` の一覧を
    4 人（core が同時に動かす集めた一覧の上限）が同時に開いても、相手ごとの問い合わせは 2 回まで（13b。`?q=` の一覧は覚えないので、
    まとまるのは問い合わせ中に重なった依頼だけ。悪い鯖は一覧を 1.5 秒待たせ、4 本はそろえて出す）。`?q=` を替えた一覧を 20 本
    同時に開くと、core が動かすのは 4 本ずつで、少なくとも 8 本は 503 `busy`（`Retry-After` 付き）、そのあとの一覧は 200（13d）。1 つの接続元（`X-Real-IP`）からのごみのトークン 80 回で
    その接続元は 429 `rate_limited` を受け続け、別の接続元の、core がまだ確かめていない管理者のトークン（偽の Atomosidea の
    `second-admin-token`）は 200（13c）。
  - 孤立化：管理者の API と CLI、間違ったコードは 403、5 回で 429（正しいコードも）、`status --json` のコードで 200、CLI の解除（締め出し中も）。
  - 乗っ取られた C（C の edge の鍵のボリュームを読み取り専用で付けた攻撃者）が A に UDP で、B に TCP で `..` を送り、A・B が C を
    `traversal` で隔離する。D（方針 `auto`・しきい値 2）は、C の中身を一度も取りに行かないのに A・B の心拍の知らせで C を隔離する。
    本物の C には D の最後の心拍で D からの `reported_us` が出る（A・B の最後の心拍は、隔離のきっかけを作った「C の鍵を持つ攻撃者」の
    接続先へ行くので、本物の edge-c には届かない。本当に乗っ取られた C ならそこが C）。D は知らせで隔離した C を自分の知らせに載せない。
  - コンテナの制限：`docker inspect`（uid 65532・`read_only`・`cap_drop: ALL`・`no-new-privileges`・この seccomp・`ipc: none`・上限）と、
    中からの `selfcheck`（capability なし・seccomp が効く・書けるのは `/data` だけ（core はどこにも）・シェルがない・
    `compat_abi` がどれも `killed`・edge と core は `sandbox.results.landlock` が `applied`）、core のイメージに CA 証明書の束が無いこと（10d）。
  - core は外へ出られない：本番の compose で aurora-core が internal のネットワークにだけいてポートも network_mode も無いこと（10e）と、
    core-d から試験だけの d-ctl を外した名前空間（d-int・d-site だけ）で外の IP（1.1.1.1）が `network is unreachable`、
    外の名前（example.com）が引けないこと（10f。外したあとの対照として、d-ctl があるうちは両方に届くのを先に見る。
    ホストが外へ出られないときは SKIP）。
  - 通しには nginx がいないので、nginx の `auth_request`（隔離・孤立化のあとキャッシュの配信を出さない）・資格情報を core に
    渡さないこと・`/api/aurora/admin/` の IP ごとの上限・`frame-ancestors` は、本物の nginx の設定と偽の core で手で確かめた
    （アプリのホストの nginx だけは場面 16 で本物を動かす。4.13.11）。
  - ゲーム・静的サイト（場面 14・15・16）は 4.13.11。自動公開モード（場面 17）は 4.14.11。チーム（場面 18）は 4.15.7。
    公開するコンテンツ（ジャンルの ✓）と音楽（場面 19）は 4.16.6・4.17.2。

### 4.13 ゲーム・静的サイト（アプリ）

動画に加えて、相手の鯖で公開されているゲーム・静的サイト（まとめて「アプリ」）を、この鯖の利用者が遊べる・見られるようにする。
アプリは相手の鯖の利用者が作った HTML・JavaScript・WebAssembly で、この鯖では中身の安全を確かめきれない（動画のように形を
決め打ちで検査できない）。そこで次を守る：

- **相手のアプリは、この鯖の画面（`APP_URL`）とは別のサイト（登録可能なドメインが違う）でだけ配信する。** この鯖のオリジン・
  そのサブドメイン（この鯖の利用者のゲーム・静的サイトの `<id>.<STATIC_SITE_DOMAIN>` を含む）では決して出さない。
  1 つのアプリに 1 つのオリジン（ホスト名のラベルに種類・ID・ノード ID）を使い、アプリどうしも別のオリジンにする。
- 配信先のドメインは 1 つの設定 `AURORA_APPS_ORIGIN` で決める（自分で持つドメイン。nip.io などは上書きの印があるときだけ。4.13.1）。空なら機能は無い
  （一覧にも出ず、nginx も何も返さない）。
- 見せる・見るはどちらも既定で OFF（全体と相手ごと）。相手が「見せている」と知らせてこない限り、相手にアプリの依頼を送らない。
- 中身は相手の言い分を使わない：パスは決まった字と形だけ、Content-Type は拡張子からこちらで決め、相手のヘッダーは渡さない。
  画像などは先頭（と画像は全体）を確かめる。HTML・JavaScript・SVG は確かめようがないので、隔てたオリジンと CSP で閉じ込める。

#### 4.13.1 設定と、見せる・見る条件

`AURORA_APPS_ORIGIN` の形：`<scheme>://{label}.<suffix>[:<port>]`
- `scheme` は `http` か `https`。`{label}` はそのままの文字で、ホストの先頭のラベル全体に 1 回だけ書く。
- `suffix` は小文字の DNS 名：ラベル 2 つ以上、各ラベル 1〜63 文字の `[a-z0-9-]`（先頭と末尾は `-` でない）、最後のラベルは英字を含む
  （IP アドレスは不可。ラベルの下に IP は書けない）、全体 200 文字まで。`port` は 1〜65535（省けば scheme の既定）。
- 確かめる正規表現（core と nginx の起動スクリプトで同じもの。ほかに「最後のラベルが英字を含む」「ポートが 1〜65535」を見る）：
  `^https?://\{label\}\.([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(:[0-9]{1,5})?$`
- 例：`http://{label}.apps.example.net:3001`（画面は `https://www.example.jp` など、登録可能なドメインが違うもの）。
- **名前の中の IP を引く公開の DNS は既定で断る**（core は起動しない、起動スクリプトは何も作らない）：suffix が `nip.io`・`sslip.io`・
  `xip.io`・`traefik.me`・`backname.io`・`localtls.com`・`1u.ms`・`rbndr.us` か、その下（`.<それ>` で終わる）、またはどれかのラベルが
  `^[0-9]{1,3}(-[0-9]{1,3}){3}$`（ダッシュで書いた IPv4。同じ仕組みのほかの DNS）。こうした DNS では `1-2-3-4.<suffix>`・
  `x.1-2-3-4.<suffix>` が（いちばん左の IP の）攻撃者のサーバーを指す（8.8.8.8 で確かめた）。配信先のドメインの下の名前は
  この鯖だけを指していなければならない（アプリの枠が自分を移せる先・アプリどうしの Cookie のドメインになるため）。
  `AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS=true`（ちょうど `true`）のときだけ使える（起動スクリプトは `WARNING` を 1 行出す。危うさは §5）。
  Deskmini の VM の今の試し `http://{label}.172-16-2-109.nip.io:3001`（画面は `http://172-16-2-109.sslip.io:3001`）・この PC の手での試し
  `http://{label}.127-0-0-1.nip.io:3102` はこの上書きで動かす。**nip.io・sslip.io は Public Suffix List に載っていない**（前の版の
  この文書の「載っている」は誤り）：登録可能なドメインは `nip.io`・`sslip.io` そのものなので、`*.nip.io` と `*.sslip.io` は別のサイトだが、
  `*.sslip.io` の名前はどれも（世界中のだれの名前でも）`172-16-2-109.sslip.io` と同じサイト、`*.nip.io` の名前どうしも同じサイト。
- `suffix` と、`AURORA_MAIN_ORIGIN` のホスト・`AURORA_STATIC_SITE_DOMAIN` は、同じでも、どちらかがもう一方の下（`.<相手>` で終わる）
  でもいけない。core はこれを満たさなければ起動しない（nginx の起動スクリプトは何も作らない＝機能が無い）。登録可能なドメイン
  （PSL）まで違うことは確かめられない（§5）。同じ `example.jp` の下の 2 つの名前（`app.example.jp` と `apps.example.jp`）は
  同じサイトなので**使ってはいけない**（本物のドメインにするときは別の登録可能なドメインを使う）。

アプリのラベルとオリジン：
- ラベル＝ `<g|s>-<ID 10 文字>-<ノード ID 32 文字>`（`g` はゲーム、`s` は静的サイト。45 文字で DNS のラベルの 63 文字に収まる。
  字は `[a-z0-9-]` だけ）。正規表現 `^([gs])-([a-z0-9]{10})-([a-z2-7]{32})$`。
- アプリのオリジン＝ `<scheme>://<ラベル>.<suffix>[:<port>]`。例 `http://g-abc0123456-<ノード ID>.apps.example.net:3001`。
- ブラウザーが送る Host は `<ラベル>.<suffix>[:<port>]`（既定のポートなら無し。`AURORA_APPS_ORIGIN` に `http://...:80`・`https://...:443` と
  書いても、core は Host・`url` からポートを落とす。ポートの先頭の 0（`:03001`）は形の誤りで起動しない）。core はこれと**バイトまで同じ**（小文字・同じポートの書き方）
  Host だけを受ける。前に別の逆プロキシを置いて Host やポートが変わるなら、`AURORA_APPS_ORIGIN` をブラウザーが使う形に合わせる。

状態（`state.json`）に足す項目（どれも bool、既定 false、`omitempty`）：

| 場所 | 項目 | 意味 |
|---|---|---|
| `Settings` | `apps_view_enabled` | この鯖の利用者が、ほかの鯖のアプリを見る（全体） |
| `Settings` | `apps_share_enabled` | この鯖のアプリを相手に見せる（全体） |
| `Peer` | `allow_apps_view` | この相手のアプリを見る |
| `Peer` | `allow_apps_share` | この相手にこの鯖のアプリを見せる |

- 移行：`state.json` の版は 1 のまま。古い `state.json`（項目が無い）は全部 false（OFF）として読む（`DisallowUnknownFields` は知らない
  項目だけを断る）。`DefaultState` も全部 false。招待の取り込み（`POST /internal/v1/peers`）で省けば false。
- `omitempty` なので、全部 false のあいだは保存する中身が今と同じ（古い版の edge に戻せる）。どれかを ON にしたあとで古い版に戻すなら、
  先に全部 OFF にする（でなければ古い edge は知らない項目で起動しない）。

条件（全部の AND。動画の `share_enabled`・`allow_share`・`allow_view` とは独立で、動画を見せずにアプリだけを見せることもできる）：

| こと | 条件 |
|---|---|
| 相手にアプリを見せる（相手の依頼に答える・心拍と hello の `apps: true`） | 全体が有効 ∧ 孤立していない ∧ 相手が有効・未隔離 ∧ `apps_share_enabled` ∧ その相手の `allow_apps_share` |
| この鯖の利用者が相手のアプリを見る | 全体が有効 ∧ 孤立していない ∧ 相手が有効・未隔離（core は `active` も。4.7） ∧ core に `AURORA_APPS_ORIGIN` がある ∧ `apps_view_enabled` ∧ その相手の `allow_apps_view` ∧ その相手の `remote_apps` |

`remote_apps`：相手が最後の心拍・hello で `apps: true` を送ってきたか（edge のメモリだけ。起動したとき・その相手を隔離・無効・削除したとき・
`apps` の無い心拍（古い版の相手）を受けたときは false）。**こちらから相手にアプリの依頼（`games`・`sites` の下）を送るのは `remote_apps` が
true の相手だけ**（古い版の相手に送ると、相手はそれを `unknown_path` の点数にし、こちらを隔離しうるため）。`ProtocolVersion` は 1 のまま
（足したものは `apps` の印で知らせ合う）。

#### 4.13.2 パスと中身の種類（`protocol`・`internal/apps`）

相手向けの API の `rest`（`/aurora/v1/` の後ろ）に足す形（`protocol.ParsePeerPath`）：
`games`・`games/{id}`・`games/{id}/thumbnail`・`games/{id}/files/{path}`、`sites` も同じ。`{id}` は `^[a-z0-9]{10}$`。
`rest` の長さの上限は `files/` の形だけ 640 バイト（ほかは今までどおり 128 バイト）。`Route` に `App`（`protocol.AppGame = "game"`・
`protocol.AppSite = "site"`）・`AppID`・`FilePath`・`Encoded` を足し、`Kind` に `KindAppList`・`KindAppDetail`・`KindAppThumbnail`・
`KindAppFile`（`String()` は `app_list`・`app_detail`・`app_thumbnail`・`app_file`）を足す。

`{path}`（`protocol.ParseAppPath`。ファイルの決まり）：
- 1〜512 バイト。`/` で区切ったセグメント 1〜16 個。
- 各セグメントは 1〜100 バイトで `^[A-Za-z0-9_@+-][A-Za-z0-9._@+-]*$`、`..` を含まず、`.` で終わらない
  （`.` で始まる名前（隠しファイル・`.`・`..`）、空のセグメント（`//`・末尾の `/`）は書けない）。
- `%`・`\`・`?`・`#`・空白・ASCII 以外は書けない（その名前のファイルは共有しない。§5）。大文字・小文字は区別する。
- 最後のセグメントの拡張子（小文字にして見る）が下の表にあること。`<名前>.<内側>.gz`・`<名前>.<内側>.br` は、内側が「圧縮の印を
  付けてよい」拡張子のときだけ（`Encoded = true`、種類は内側で決める）。表に無い拡張子・`.html.gz` などは形の違い。
- 依頼の検査の順と点数は 4.4 と同じ（生のパスに `..`・`%`・`\`・`//` があれば `traversal`、ほかの形の違いは `unknown_path`）。

拡張子と Content-Type（`apps.TypeFor(path)`。相手やこの鯖のサイトの言う Content-Type は使わない。charset は付けない（Shift_JIS の
静的サイトを壊さないよう、文書の meta に任せる））：

| 拡張子 | Content-Type | 先頭の確かめ（`apps.CheckPrefix`。圧縮の印のあるものは `1F 8B 08`） | `.gz`・`.br` の内側にしてよいか |
|---|---|---|---|
| `html` `htm` | `text/html` | なし（動く中身。オリジンと CSP で閉じ込める） | 不可 |
| `js` `mjs` | `text/javascript` | なし | `js` だけ可 |
| `css` | `text/css` | なし | 不可 |
| `json` | `application/json` | なし | 可 |
| `wasm` | `application/wasm` | `00 61 73 6D` | 可 |
| `data` `bin` `mem` `unityweb` | `application/octet-stream` | なし | 可 |
| `png` `jpg` `jpeg` `gif` `webp` | `image/png`・`image/jpeg`・`image/gif`・`image/webp` | `hls.SniffImage` が拡張子と同じ種類。残りも `MarkupScanner`（4.4）で確かめる | 不可 |
| `ico` | `image/x-icon` | `00 00 01 00`。残りも `MarkupScanner` | 不可 |
| `svg` | `image/svg+xml` | なし（動く中身。HTML と同じ扱い） | 不可 |
| `woff` / `woff2` | `font/woff` / `font/woff2` | `wOFF` / `wOF2` | 不可 |
| `ttf` / `otf` | `font/ttf` / `font/otf` | `00 01 00 00` か `true` / `OTTO` | 不可 |
| `mp3` | `audio/mpeg` | `ID3`、または 1 バイト目 `FF` で 2 バイト目の上位 3 ビットが 1 | 不可 |
| `ogg` | `audio/ogg` | `OggS` | 不可 |
| `wav` | `audio/wav` | `RIFF` と、8 バイト目から `WAVE` | 不可 |
| `mp4` | `video/mp4` | 4 バイト目から `ftyp` | 不可 |
| `webm` | `video/webm` | `1A 45 DF A3` | 不可 |
| `txt` | `text/plain` | なし | 不可 |
| `xml` | `application/xml` | なし（XHTML として動きうる。HTML と同じ扱い） | 不可 |

先頭は 512 バイト（短いファイルは全部）で確かめる。空のファイル（0 バイト）は確かめのない種類だけ通す。

圧縮（Unity の `.gz`・`.br`）：
- この鯖のサイトが `Content-Encoding: gzip` を付けて返すもの（game-worker は `.gz` に付け、`.br` は gzip に詰め直して付ける。
  ブラウザーは HTTP では br を展開しないため）だけを「gzip」として扱う。種類は内側の拡張子のもの、印は `X-Aurora-Encoding: gzip`、
  先頭は `1F 8B 08`、利用者には `Content-Encoding: gzip` で出す（ブラウザーが展開する）。
- 印が無い `.gz`・`.br` は圧縮なしとして `application/octet-stream`（Unity の `decompressionFallback` が JavaScript で展開する）、確かめなし。
- 印の値は `gzip` だけ（`br`・`deflate` などは無い）。edge・core はどれも展開しない（gzip のまま流す）。

上限（`protocol`）：

| 項目 | 値 |
|---|---|
| 1 ファイル（`MaxAppFileBytes`） | 128 MiB |
| 1 アプリ（取り込む側の予算 `MaxAppFiles`・`MaxAppBytes`。4.13.5） | 200 を返したファイル 2000 個・合計 1 GiB |
| 一覧（`MaxAppListItems`）・一覧と詳細の JSON | 100 件・1 MiB |
| サムネイル | 5 MiB（動画と同じ） |
| パス | 512 バイト・16 段・1 段 100 バイト |

#### 4.13.3 JSON

`protocol.App`（一覧の項目と詳細）：
```json
{"id":"abc0123456","kind":"game","title":"...","description":"...","created_at":"2026-12-16T00:00:00Z",
 "has_thumbnail":true,"entry":"index.html","width":960,"height":600,"scale":1,"offset_x":0,"offset_y":0}
```
`protocol.AppList` は `{"apps":[App...]}`。`App.Clean`：
- `id` は `^[a-z0-9]{10}$`、`kind` は依頼の種類と同じ（`game`・`site`）。違えば誤り。
- `title`・`description`・`created_at` は `Video` と同じ（題は 200 文字・説明は 5000 文字に整え、空の題は「(無題)」、24 時間より先の
  日付は一覧から落とし詳細では今の時刻に直す）。
- `entry` は `ParseAppPath` が通り、拡張子が `html`・`htm` で圧縮の印のないもの。違えば誤り。
- `width`・`height`（ゲームの元の大きさ）は 1〜8192 でなければ 0（分からない）。`scale` は 0.1〜10 でなければ 1（NaN も 1）、
  `offset_x`・`offset_y` は −4096〜4096 に収める。サイト（`kind: site`）ではこの 5 つを 0 にする（JSON では省く）。
- 知らない項目は作り直しで落ちる。
一覧の `Clean`：100 件まで、全部が依頼の種類、ID の重複なし。どれかの項目が誤りなら一覧全体が誤り（動画の一覧と同じ）。
`protocol.DecodeAppList`（要素を 1 つずつ読む）・`protocol.MarshalAppList(l, max)`（収まらなければ後ろの項目を落とす）は動画と同じ作り。

`protocol.Hello` と `protocol.Signal` に `apps`（bool、`omitempty`）を足す：送り手がこの受け手にアプリを見せているか（4.13.1）。
心拍の本文は受け手ごとに作る（`apps` が相手ごとに違うため）。最後の心拍・孤立の知らせには付けない（false）。
古い版の相手は送らない（false として読む）。受けた心拍・hello のたびに `remote_apps` を置き換える。

#### 4.13.4 相手向けの API（edge が答える側）

| メソッドとパス | 応答 | 条件 |
|---|---|---|
| `GET /aurora/v1/games?q=`・`/aurora/v1/sites?q=` | `protocol.AppList`（100 件まで） | 4.13.1 の見せる条件。違えば 403 `not shared`（点数なし） |
| `GET /aurora/v1/{games,sites}/{id}` | `protocol.App` | 同上。公開でなければ 404 |
| `GET /aurora/v1/{games,sites}/{id}/thumbnail` | 画像（JPEG・PNG・WebP・GIF、5 MiB） | 同上 |
| `GET /aurora/v1/{games,sites}/{id}/files/{path}` | ファイル（128 MiB まで） | 同上。無い・公開でない・外に出せない中身は 404 |

- ファイルの応答のヘッダーは `Content-Type`（表）・`Content-Length`（分かれば）・`X-Aurora-Encoding: gzip`（あれば）・
  `Cache-Control: private, max-age=300`・`X-Content-Type-Options: nosniff` だけ。
- 回数・同時の数は 4.4 と同じ枠（1 秒 50 回・最大 200 回・同時 16 本）。ファイルは相手ごとに同時 10 本（`peerAppConcurrency`。
  超えたら 503 `busy`、点数なし。取り込む側は 8 本までにするので、正しい鯖どうしでは当たらない）。サムネイルは動画のサムネイルと
  同じ `mediaPool`（相手ごとに 8）。ファイルとサムネイルは `AURORA_PEER_MAX_BYTES_PER_SEC` の速さを動画と分け合う。
- 一覧・詳細は本文を溜める取り次ぎ（4.4 の `inBuf`）。ファイル・サムネイルは流す。
- 書き込みの時間の上限：ファイルだけ `http.ResponseController.SetWriteDeadline` で依頼ごとに 300 秒に延ばす（ほかは `WriteTimeout` 120 秒の
  まま）。core の export への問い合わせはファイル 290 秒、サムネイル 30 秒、ほか 15 秒。
- core の応答は、取り込む側が相手の応答を確かめるのと同じ決まり（4.13.5 の 1〜7）で確かめる。core の誤りは点数にせず記録だけ
  （中身が決まりに合わなければ 404、流し始めたあとなら切る）。

#### 4.13.5 取り次ぎ（edge が取り込む側）の検査

core からの `GET /internal/v1/fetch/{node}/{games|sites}/...`：
- 形（ノード ID・`ParsePeerPath`）が違えば 400 と `core_violation`（4.7 と同じ）。
- 次はどれも 403（トリップワイヤーにしない）：`apps_view_enabled` が false、相手の `allow_apps_view` が false、相手の `remote_apps` が false
  （`{"error":"apps not shared"}`。相手には送らない）。ほか（未登録・無効・隔離中・孤立・全体の停止）は 4.7 と同じ。
- 送る側の上限：一覧・詳細は動画と同じ枠、サムネイルは `outMedia`（相手ごとに 6）。ページを開くと数十〜数百のファイルを一度に読むので、
  ファイルはすぐには断らずに待つ（待てなければ 503 `busy`）が、**待つあいだはほかの種類の枠を持たない**（待っているファイルで
  `fetchPool`・`outInfl`・回数を埋めて、同じ相手の動画・一覧・詳細・サムネイルを 503 にさせない）。ファイルはこの順で取る：
  1. 相手ごとのファイルの枠 `outApps`（同時 8 本。空くまで 10 秒待つ。これ以外は何も持たずに待つ）。
  2. 回数 `outRL`（相手ごとに 1 秒 40 回・最大 150 回）を、**`appRateReserve`（50 回分）を残して**使う（`RateLimiter.AllowAbove`。
     残りが 51 回分以上のときだけ取る。空くまで 10 秒待つ。持っているのは `outApps` だけ）。動画・一覧などは待たずに 1 回だけ
     `Allow` するので、ファイルが空くたびに取り切ると 503 になる。残した 50 回分はファイル以外の依頼だけが使える。
  3. 内部 API の取り次ぎの枠 `fetchPool`（相手ごとに 32・全体 256、待たない）。ファイルは `outApps` の 8 本までしかここに来ないので、
     ほかの種類には少なくとも 24 本が残る。
  4. 相手ごとの送る依頼の数 `outInfl`（12。ファイルは 10 秒まで待つ。ファイルが持てるのは 8 まで）。
  届かない相手・429 の待ちの間（`fetchHold`）は、どの種類も枠・回数を取る前に断る。
- 時間の上限：一覧・詳細 8 秒、サムネイル 30 秒、ファイル 300 秒。
- 相手のステータスの扱いは 4.7 と同じ（3xx は `bad_status` で 502。リダイレクトは追わない）。
- 一覧・詳細：`DecodeAppList`・`App.Clean`（詳細は ID と種類が依頼と同じ）。だめなら `invalid_response`。
- サムネイル：動画のサムネイルと同じ（`SniffImage`・`MarkupScanner`・5 MiB）。
- ファイル（この順で確かめる。どれも 502 で、流し始めたあとなら接続を切る）：
  1. 相手の応答に `Content-Encoding`（値を問わない）があれば `invalid_response`（決まりどおりの edge は付けない）。
  2. `X-Aurora-Encoding` は無いか、ちょうど `gzip` の 1 つ。`gzip` はパスが `Encoded` のときだけ。ほかは `invalid_response`。
  3. `Content-Length` が 128 MiB を超えれば `oversize_response`。
  4. 予算（下）。超えれば 403 `{"error":"app too large"}` と `app_budget`。
  5. 先頭を表の決まりで確かめる（印があれば `1F 8B 08`）。だめなら `invalid_response`。
  6. 流しながら：128 MiB を超えたら `oversize_response`、画像（`png` など・`ico`）の残りに HTML などの印があれば `invalid_response`、
     帯域（`AURORA_PEER_MAX_BYTES_PER_SEC`）。上流が途中で切れたのは点数にしない。
  7. 相手のほかのヘッダー（`Content-Type`・`Set-Cookie`・`Content-Security-Policy`・`Access-Control-*`・`Location` など）は読まない・渡さない。
     core へ返すのは表の `Content-Type`・`Content-Length`（分かれば）・`X-Aurora-Encoding: gzip`（確かめたとき）・
     `Cache-Control: private, max-age=300`・`nosniff` だけ。

予算（`appBudget`、edge のメモリ）：
- アプリ（相手・種類・ID）ごとに、200 を返し始めたファイルのパス（SHA-256 の先頭 8 バイト）と大きさを覚える。同じパスは 2 回数えない
  （同じファイルを何度読んでも減らない）。404 など 200 以外は数えない（利用者が無いパスを好きに頼んでも、正しい相手の予算は減らない。
  決まりどおりの相手はある分のファイルしか 200 を返さない）。
- 新しいパスで 2000 個を超える、または覚えた大きさの合計が 1 GiB を超える（`Content-Length` が分かれば流す前に、分からなければ流しながら
  実際のバイト数で）なら、そのファイルは渡さない（403。流し始めていれば切る）。`app_budget` を記録し（5 点、同じ相手で 1 分に 1 回まで。
  知らせには載せない）、そのアプリの新しいファイルは 24 時間取りに行かない（覚えたファイルは今までどおり）。
  「取りに行かない」は相手に送る前に確かめる（`apps.Budget.Refuses`。内部 API の取り次ぎで「見る」条件の次、枠を取る前）：
  403 `{"error":"app too large"}` を返し、相手には依頼を送らない（`app_budget` は超えたときの 1 回だけ）。
- 最後に使ってから 24 時間で忘れる。覚えるアプリは全体で 512 個まで（しばらく使っていないものから忘れる。1 個 2000 件 × 16 バイト ≈ 32 KiB、
  全体で 16 MiB まで）。再起動で消える（§5）。

監視の種類に `app_budget`（5 点。`bad_status` と同じく 1 分に 1 回、これだけでは既定のしきい値に届かない）を足す。アプリの中身の
不正は今までの `invalid_response`・`oversize_response`・`bad_status`・`traversal`・`unknown_path` で数える（知らせに載せる種類も今までどおり）。

#### 4.13.6 core の export（この鯖のアプリを読む）

core は今までどおり、この鯖の nginx の**匿名の**公開 API だけを読む（DB・MinIO の鍵は持たない）。

| メソッドとパス | 中身 |
|---|---|
| `GET /export/v1/games?q=` | `/api/games?q=`（匿名。nginx の game-upload-api は `status='public'` かつ `team_id IS NULL` を 50 件まで返す）。`status == "public"` かつ `team_id == ""` をもう一度確かめ、`App` に詰め直して Clean（100 件まで） |
| `GET /export/v1/sites?q=` | `/api/static-sites?q=`（匿名）。この一覧は件数の上限が無いので、配列を 1 件ずつ読み（8 MiB まで）、通った項目が 100 件そろったら読むのをやめる |
| `GET /export/v1/games/{id}`・`/export/v1/sites/{id}` | `/api/games/{id}`・`/api/static-sites/{id}`（匿名）。200 で、ID が同じ・公開・チームなしのときだけ。ほかは 404 |
| `GET /export/v1/{games,sites}/{id}/thumbnail` | 公開を確かめ、`thumbnail_url` が `^/games/thumbnails/[A-Za-z0-9._-]{1,128}$`（サイトは `^/static-sites/thumbnails/[A-Za-z0-9._-]{1,128}$`。名前が `.`・`..` でない）なら、動画のサムネイルと同じ確かめで流す |
| `GET /export/v1/{games,sites}/{id}/files/{path}` | 公開を確かめ（`publicCache` を動画と分け合う。キーは `g:<id>`・`s:<id>`。公開・非公開とも 5 秒。4.17.2）、`siteclient.OpenAppFile` |

詰め直し：
- ゲーム：`id`・`title`・`description`・`created_at`・`thumbnail_url`（`has_thumbnail`）・`native_width`・`native_height`（`width`・`height`）・
  `scale`・`offset_x`・`offset_y`。`entry` は `index.html`（game-worker が置く入口）。
- サイト：`id`・`title`・`description`・`created_at`・`thumbnail_url`（null あり）・`entry_point_path`（`entry`。`ParseAppPath` で
  `html`・`htm` でなければその項目を落とす）。
- `game_url`・`minio_path`・`user_id`・`uploader_id`・`processing_details`・`team_id`・`status` などは出さない。

`siteclient.OpenAppFile(ctx, kind, id, path)`：
- `GET {AURORA_SITE_URL}/<path>` を、Host `<id>.<AURORA_STATIC_SITE_DOMAIN>` で送る（frontend の nginx の server 1。`games/<id>/` を先に、
  無ければ `static-sites/<id>/` を読む。この鯖の利用者が見るのと同じ nginx のキャッシュを使う）。`Cookie`・`Authorization`・`Accept-Encoding`
  は送らない（`Accept-Encoding` が無いので nginx が圧縮し直すこともない）。リダイレクトは追わない。時間は 300 秒まで。
- 200 だけ（404・403 は無い扱い、429・503 は混んでいる＝ 503 `busy`、ほかは 502）。
- `Content-Length` が 128 MiB を超えれば無い扱い（404。相手が何度も取りに来ないよう 502 にしない）。
- `Content-Encoding`：無し → 圧縮なし。`gzip` でパスが `Encoded` → gzip（印を付ける）。ほか（`br`・`deflate`・`Encoded` でないパスの
  `gzip`）→ 404（出さない）。
- 先頭（512 バイト）を表の決まりで確かめる。だめなら 404（この鯖の利用者が上げた「png という名前の HTML」などは外に出さない）。
  流しながら 128 MiB と画像の印を確かめ、だめなら切る（相手の edge は途中で切れた応答を点数にしない）。
- 種類（ゲームかサイトか）は API で確かめるが、ファイルは nginx の server 1 が ID だけで探す（ゲームとサイトの ID は別々にランダムに
  作るので重ならない前提。§5）。
- 丸ごと読まない（流す）。ファイルの同時の数は core 全体で 64 本（`exportAppStreams`。超えたら 503 `busy`）。一覧・詳細は今の `expBuf`。
  export のサーバーの書き込みの時間は、ファイルだけ依頼ごとに 300 秒に延ばす。

#### 4.13.7 core の利用者向け API（`/api/aurora/`、:8080）

- `GET /api/aurora/status` に `"apps":{"configured":bool,"enabled":bool,"peers_online":n}` を足す。`configured` は `AURORA_APPS_ORIGIN` があるか、
  `enabled` は `configured` ∧ 全体が有効 ∧ 孤立していない ∧ `apps_view_enabled`、`peers_online` はオンラインで 4.13.1 の「見る」条件を
  満たす相手の数（`enabled` が false なら 0）。edge に届かなければ `"apps":{"configured":<設定>,"enabled":false,"peers_online":0}`。
- `GET /api/aurora/peers` の各項目に `"apps":bool`（4.13.1 の「見る」条件。オンラインかは問わない）と `"videos":bool`（動画を見てよいか）。
  一覧には動画かアプリのどちらかを見てよい相手を載せる（アプリだけ見る相手も出す。画面は `videos`・`apps` で分ける）。

| メソッドとパス | 応答 |
|---|---|
| `GET /api/aurora/games?q=`・`/api/aurora/sites?q=` | `{"apps":[{...protocol.App,"node_id","node_name","url"}],"errors":[{"node_id","error"}]}`。`/api/aurora/videos` と同じ作り（オンラインで「見る」条件を満たす相手に 6 本ずつ・各 8 秒・全体 20 秒、相手は 32 まで、200 件を相手ごとに順番に選んで新しい順）。相手の 403（見せるのをやめたばかり）は `errors` に入れず黙って飛ばす。`apps.enabled` が false なら `{"apps":[],"errors":[]}` |
| `GET /api/aurora/peers/{node}/{games,sites}?q=` | `{"apps":[...同じ項目]}` |
| `GET /api/aurora/peers/{node}/{games,sites}/{id}` | `protocol.App` ＋ `node_id`・`node_name`・`url` |
| `GET /api/aurora/peers/{node}/{games,sites}/{id}/thumbnail` | 画像（動画のサムネイルと同じ確かめ） |

- `apps.enabled` が false、またはその相手が「見る」条件を満たさなければ、相手 1 つの一覧・詳細・サムネイルは 404 `not_found`（edge に送らない）。
- `url` は core だけが作る：アプリのオリジン（4.13.1）＋ `/` ＋ `entry`。画面はこの URL をさらに確かめる（4.13.10）。
- 集めた一覧は動画と同じ `aggSlots`（4 本）・`listFlights`・`listBudget`（24 MiB）を使う。キーに種類を入れ（`<種類>\x00<相手>\x00<?q=>`）、
  `?q=` なしの結果は（種類・相手）ごとに 5 秒覚える。`listFlightReserve` は動画とアプリの Clean した一覧の大きいほう（`entry` の 512 バイトの分。
  `limits.go` に計算、`TestListBudgetConstants`・`TestAppsListBudget` でアプリも確かめる）。動画のキーは前と同じ（`<相手>\x00<?q=>`）にし、
  アプリだけ先頭に種類を付ける（ノード ID は 32 文字なので重ならない）。集めた一覧の 1 件の JSON は `url`・`entry` の分だけ大きい
  （最大約 33 KB、`aggAppItemMaxJSON` 40 KiB）。`url` は選んだ 200 件にだけ作る。
- `media-auth` の `X-Original-URI` の正規表現を
  `^/api/aurora/peers/([a-z2-7]{32})/(videos/[a-z0-9]{10}/(hls/|thumbnail$)|(games|sites)/[a-z0-9]{10}/thumbnail$)` にし、アプリのサムネイルは
  4.13.1 の「見る」条件で 204 にする。

#### 4.13.8 core のアプリの配信口（`AURORA_APPS_LISTEN`、既定 :8082）

nginx のアプリのホストの server（4.13.9）だけがここに送る。:8080（`/api/aurora/`）にはファイルを返す道が無く、:8082 には `/api/aurora/` が
無い（この鯖の画面のオリジンから相手のファイルを読む道を作らない）。:8082 も `aurora-site` の中だけ（ポートは公開しない）。

依頼ごとに：
1. メソッドは GET・HEAD だけ（ほかは 405）。
1b. `Service-Worker` ヘッダー（ブラウザーが Service Worker の登録・更新のスクリプトの依頼に付ける `script`）があれば 403
  `service_worker_refused`（edge に送らない。nginx も同じく断る。4.13.9）。HTTPS のオリジンでは、登録した Service Worker が
  CacheStorage から答え続け、隔離・「アプリを見る」を切ったあとも nginx の `auth_request` を通らないため（更新の取り直しが 403 でも、
  ブラウザーは前の Service Worker を残す）。HTTP の今は Service Worker が使えないが、HTTPS にしたときのために先に閉じる。
2. Host はちょうど 1 つ・300 バイトまでで、4.13.1 の形（`<ラベル>.<suffix>[:<port>]`）と**バイトまで同じ**こと。ラベルからアプリ
  （`g`→ゲーム・`s`→サイト、ID、ノード ID）を読む。違えば 404（edge に送らない）。`AURORA_APPS_ORIGIN` が無ければどれも 404。
3. `GET /.aurora-auth`（nginx の `auth_request` だけが使う）：Host が 2 の決まりに合い、4.13.1 の「見る」条件を満たせば 204、ほか
   （Host が違う・`AURORA_APPS_ORIGIN` が無い・edge の状態が読めないときも）は 403（ここだけは 404 を返さない。`auth_request` は
   204・401・403 以外を 500 にするため）。状態は `statusCache`（3 秒）。`Cache-Control: no-store`。
4. `GET /robots.txt`：core が自分で `User-agent: *` `Disallow: /` を返す（相手に聞かない）。
5. パス：`cleanRequestPath`（4.8）が通り、`RawPath` が空。クエリは見ない（捨てる）。`/` か `/` で終わるパスは `index.html` を足す。
   先頭の `/` を除いて `ParseAppPath` が通らなければ 404。
6. 「見る」条件を満たさなければ 403。
7. edge の `GET /internal/v1/fetch/{node}/{games|sites}/{id}/files/{path}`（300 秒）。誤りの対応は 4.8 の表と同じコード。
8. 確かめ直し：edge の `Content-Type` が表の種類と同じ、`X-Aurora-Encoding: gzip` は `Encoded` のときだけ、`Content-Length` が 128 MiB 以下、
   先頭（`CheckPrefix`）。だめなら 502 `bad_response`。流しながら上限と画像の印（`markupGuard`）を確かめ、だめなら切る。
9. 同時に流すのは core 全体で 128 本まで（`appStreams`。超えたら 503 `busy`）。`http.Server` は `ReadHeaderTimeout` 5 秒・`ReadTimeout` 15 秒・
   `WriteTimeout` 330 秒・`IdleTimeout` 60 秒・`MaxHeaderBytes` 16 KiB。

応答のヘッダー（誤りの応答にも付ける。誤りの本文は `text/plain; charset=utf-8` の 1 行 `Aurora-Link: <コード>`）：

| ヘッダー | 値 |
|---|---|
| `Content-Type` | 表の種類。`Content-Encoding: gzip`（印のあるときだけ） |
| `Content-Length` | 分かれば |
| `Cache-Control` | 200 は `private, max-age=300`、誤りは `no-store` |
| `Content-Security-Policy` | 下の `APPS_CSP` |
| `X-Content-Type-Options` | `nosniff` |
| `Referrer-Policy` | `no-referrer` |
| `Cross-Origin-Opener-Policy` | `same-origin`（新しいタブで開いたとき、開いた側（この鯖の画面）と切り離す） |
| `Cross-Origin-Resource-Policy` | `same-origin`（ほかのアプリ・この鯖の画面・外のサイトから `<img>`・`<script>` で読ませない） |
| `Origin-Agent-Cluster` | `?1` |
| `Permissions-Policy` | 下の `APPS_PP` |
| `X-Robots-Tag` | `noindex, nofollow, noarchive` |
| `Connection-Allowlist` | `(response-origin)`（Chrome 152 から。外への接続をそのアプリのオリジンだけにする。CSP が止めない WebRTC・`dns-prefetch`・`preconnect`・リダイレクト・移動も止める。既定で `redirects=block`・`webrtc=block`。`data:`・`blob:` は対象外。ほかのブラウザーは無視する。§5） |
| `X-DNS-Prefetch-Control` | `off`（自動の DNS の先読みだけを止める。`<link rel=dns-prefetch>` は止めない） |
| `Vary` | `Service-Worker`（ブラウザーの HTTP キャッシュにある、ふつうの依頼で読んだ `.js` を Service Worker の登録に使わせない） |

付けないもの：`Set-Cookie`、`Access-Control-*`、`X-Frame-Options`（`frame-ancestors` で決める。`SAMEORIGIN` にするとこの鯖の画面に
埋め込めない）、`Location`、`Content-Disposition`、`ETag`・`Last-Modified`。範囲の依頼（Range）は受けない（nginx が答える）。

`APPS_CSP`（1 行。`'self'` はそのアプリのオリジンだけ）：
```
default-src 'self'; script-src 'self' 'unsafe-inline' 'unsafe-eval' 'wasm-unsafe-eval' blob:; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' data: blob:; font-src 'self' data:; connect-src 'self' data: blob:; worker-src 'self' blob:; frame-src 'self' blob:; manifest-src 'self'; object-src 'none'; base-uri 'self'; form-action 'self'; webrtc 'block'; frame-ancestors <AURORA_MAIN_ORIGIN>
```
- スクリプトのインライン・`eval`・WebAssembly は許す（Unity などのゲームが使う）。代わりに `connect-src`・`img-src` などをそのアプリの
  オリジンに閉じる：ほかのアプリ・この鯖の画面と API・外のサイトへは読み書きできない（オンラインの機能は動かない。§5）。
- `frame-ancestors` は `AURORA_MAIN_ORIGIN`（この鯖の画面）だけ：ほかのサイトに埋め込ませて、この鯖の鯖として見せかけさせない。
- `webrtc 'block'`：CSP3 の WebRTC の決まり。`connect-src` などは `RTCPeerConnection`（STUN・TURN・データチャネル）を止めないため。
  2026 年 12 月の時点で守るブラウザーは無い（知らない決まりとして無視される）が、守るようになれば効く。今の Chrome は
  `Connection-Allowlist` で止める。Firefox・Safari では止まらない（§5）。

`APPS_PP`：
```
accelerometer=(), autoplay=(self), bluetooth=(), camera=(), display-capture=(), encrypted-media=(), fullscreen=(self), gamepad=(self), geolocation=(), gyroscope=(), hid=(), identity-credentials-get=(), idle-detection=(), local-fonts=(), magnetometer=(), microphone=(), midi=(), payment=(), picture-in-picture=(), publickey-credentials-create=(), publickey-credentials-get=(), screen-wake-lock=(self), serial=(), usb=(), web-share=(), xr-spatial-tracking=(), clipboard-read=(), clipboard-write=(self)
```

起動時の確かめ（満たさなければ core は起動しない）：`AURORA_APPS_ORIGIN` が空か 4.13.1 の形、空でなければ `AURORA_MAIN_ORIGIN` が
`http(s)://host[:port]`（パスなし。`APP_URL` の末尾の `/` 1 つは落とす。大文字は小文字にする）で、4.13.1 のドメインの関係を満たすこと。
`AURORA_STATIC_SITE_DOMAIN` はホスト名の形（小文字の英数字・`-`・`.`、ポートなし）。

#### 4.13.9 nginx（frontend）

nginx.conf そのものは今までどおり静的なファイル（compose で読み取り専用で付ける）。ドメインが要るところは次の 2 つに分ける：
- `frontend/nginx/aurora-apps.conf`（静的。nginx.conf の http から include。Dockerfile で `/etc/nginx/aurora-apps.conf` に COPY し、compose でも
  同じ場所に読み取り専用で付ける）：アプリのホストの server。ドメインの部分は見ず、ラベルの形だけで受ける。Host が `AURORA_APPS_ORIGIN` と
  同じかは core が確かめる（違えば 404）。
- `frontend/docker-entrypoint.d/40-aurora-apps-origin.sh`（イメージに 0755 で COPY。nginx の公式イメージの入口が起動のたびに動かす）：
  `AURORA_APPS_ORIGIN`・`AURORA_MAIN_ORIGIN`・`AURORA_STATIC_SITE_DOMAIN` を読み、`/etc/nginx/aurora.d/` の中を消してから作り直す。
  - 空、4.13.1 の形と違う、ドメインの関係を満たさない、名前の中の IP を引く公開の DNS（4.13.1。`AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS=true`
    でないとき）→ 何も作らない（ログに 1 行：`aurora-apps: AURORA_APPS_ORIGIN is empty; peer games/sites are off`
    か `aurora-apps: AURORA_APPS_ORIGIN is invalid; peer games/sites are off (<理由>)`（標準エラー）。アプリは無いが、サイトは今までどおり動く）。
    改行を含む値・`AURORA_MAIN_ORIGIN`・`AURORA_STATIC_SITE_DOMAIN` の形の誤りも同じく何も作らない（core は起動しない）。
    スクリプトはどの場合も終了コード 0 で終わる（nginx の起動を止めない）。通ったときは `aurora-apps: peer games/sites are served on <scheme>://{label}.<suffix>[:port]`。
    nginx の設定に書くのは確かめた字（`[a-z0-9.-]` のドメイン・数字のポート・`http`/`https`）だけ。
  - 通れば 2 つのファイルを作る（`<suffix>` は 4.13.1 の suffix、`<suffix の正規表現>` はその `.` を `\.` にしたもの、`<:port>` は書いてあれば）：
    - `main.conf`（画面の server の中に入る）：ほかの鯖のアプリのページの `frame-src` を、そのアプリのオリジン 1 つにする（ワイルドカードは書かない）：
      ```nginx
      if ($aurora_app_page_label) {
          set $aurora_frame_src "<scheme>://${aurora_app_page_label}.<suffix><:port>";
      }
      ```
    - `http.conf`：配信先のドメインの残り（ラベルの形でない名前・ドメインそのもの・この鯖の利用者のゲームの `<10 文字>.<suffix>`）を 404 にする server：
      ```nginx
      server {
          listen 80;
          server_name "~^(?:.+\.)?<suffix の正規表現>$";
          return 404;
      }
      ```

nginx.conf の変更：
```nginx
    # （http の中、server 1 より前。正規表現の server_name は書いた順に調べるので、この順にする：アプリ → ドメインの残り → server 1）
    include /etc/nginx/aurora-apps.conf;
    include /etc/nginx/aurora.d/http*.conf;      # 無ければ何もしない（AURORA_APPS_ORIGIN が無い・形が違う）

    # （server 2（この鯖の画面）の中、add_header より前。server の段の rewrite なので location より前・try_files の内部の移動でも同じ値）
    set $aurora_frame_src "http://*.$host http://*.$host:3001";   # ふつうのページ：この鯖の利用者のゲーム・静的サイトだけ（'self' は無い）
    if ($aurora_app_page_label) {                                 # ほかの鯖のアプリのページ（aurora-apps.conf の map）
        set $aurora_frame_src "'none'";                           # AURORA_APPS_ORIGIN が無ければ何も埋め込ませない
    }
    include /etc/nginx/aurora.d/main*.conf;                       # あれば、そのアプリのオリジン 1 つにする
    add_header Content-Security-Policy "... frame-src $aurora_frame_src; frame-ancestors 'none';" always;
    add_header X-Frame-Options "DENY" always;

    # （/api/aurora/ の中の配信の location の正規表現を、アプリのサムネイルも受けるように）
    location ~ '^/api/aurora/peers/[a-z2-7]{32}/(videos/[a-z0-9]{10}/(hls/|thumbnail$)|(games|sites)/[a-z0-9]{10}/thumbnail$)' { ...今までどおり... }
```

`frontend/nginx/aurora-apps.conf`：
```nginx
# アプリのファイルのキャッシュ（ローカルのゲーム・動画のキャッシュ minio_cache を押し出させないよう別にする）
proxy_cache_path /var/cache/nginx/aurora-apps levels=1:2 keys_zone=aurora_apps_cache:20m max_size=1g inactive=30m use_temp_path=off;
# 回数・同時の数（接続元 IP ごと）。ゲームは開くと数十〜数百のファイルを一度に読むので、配信（req_static）と同じくらい
limit_req_zone  $binary_remote_addr zone=req_aurora_apps:10m rate=100r/s;
limit_conn_zone $binary_remote_addr zone=conn_aurora_apps:10m;

# この鯖の画面のうち、ほかの鯖のアプリを埋め込むページ（/aurora/<ノード ID>/games/<ID>・/sites/<ID>）なら、そのアプリのラベル。
# 画面の server（nginx.conf の server 2）が、そのページの CSP の frame-src をそのアプリのオリジン 1 つだけにする（Docs/AuroraLink.md 4.13.9）。
# $request_uri（元の依頼の URI）で見る（try_files の /index.html への内部の移動でも変わらない）。%xx・大文字などの別の書き方は
# どれにも合わない（画面も同じ形の URL でしか枠を出さない）
map $request_uri $aurora_app_page_label {
    default "";
    "~^/aurora/([a-z2-7]{32})/games/([a-z0-9]{10})/?(?:\?.*)?$" "g-$2-$1";
    "~^/aurora/([a-z2-7]{32})/sites/([a-z0-9]{10})/?(?:\?.*)?$" "s-$2-$1";
}

# 元の依頼のパス（クエリの前まで）。$uri（%xx を戻し、. と .. と // を整えたもの）と同じときだけ受ける
map $request_uri $aurora_apps_raw_path {
    "~^(?<aurora_p>[^?]*)" $aurora_p;
}

server {
    listen 80;
    # <g|s>-<ID 10 文字>-<ノード ID 32 文字>.<なにか>（ポートは server_name では見ない。ドメインは core が確かめる）
    server_name "~^[gs]-[a-z0-9]{10}-[a-z2-7]{32}\.[a-z0-9.-]+$";
    client_max_body_size 1k;
    # Docker の DNS（aurora-core が無くても起動できるよう、依頼のたびに引く）
    resolver 127.0.0.11 valid=10s ipv6=off;
    resolver_timeout 3s;

    # nginx が自分で返す誤り（403・404・429・500）にも付ける（下の location / は自分で付け直す）
    add_header Content-Security-Policy "default-src 'self'; script-src 'self' 'unsafe-inline' 'unsafe-eval' 'wasm-unsafe-eval' blob:; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' data: blob:; font-src 'self' data:; connect-src 'self' data: blob:; worker-src 'self' blob:; frame-src 'self' blob:; manifest-src 'self'; object-src 'none'; base-uri 'self'; form-action 'self'; webrtc 'block'" always;
    add_header X-Content-Type-Options "nosniff" always;
    add_header Referrer-Policy "no-referrer" always;
    add_header Cross-Origin-Opener-Policy "same-origin" always;
    add_header Cross-Origin-Resource-Policy "same-origin" always;
    add_header X-Robots-Tag "noindex, nofollow, noarchive" always;
    # 外への接続をこのオリジンだけに（Chrome 152 から。WebRTC・リダイレクト・dns-prefetch・preconnect・移動も止める。
    # CSP の connect-src などは WebRTC・DNS の先読みを止めない）。ほかのブラウザーは知らないヘッダーとして無視する（§5）
    add_header Connection-Allowlist "(response-origin)" always;
    add_header X-DNS-Prefetch-Control "off" always;

    # 相手を今も見てよいか（Host が AURORA_APPS_ORIGIN のラベルの形・Aurora-Link が有効・孤立していない・相手が有効・
    # 「アプリを見る」・未隔離・相手が見せている）。core は 204 か 403 だけを返す
    location = /.aurora-auth {
        internal;
        set $aurora_apps http://aurora-core:8082;
        proxy_pass $aurora_apps;
        proxy_pass_request_body off;
        # 利用者のヘッダーは何も渡さない（Host だけ下で付ける）
        proxy_pass_request_headers off;
        proxy_set_header Content-Length "";
        proxy_set_header Host $http_host;
        # core が止まった直後（名前を覚えている間）に 60 秒待たせない
        proxy_connect_timeout 3s;
        proxy_read_timeout 5s;
    }

    location / {
        limit_except GET HEAD { deny all; }
        # Service Worker は登録させない（登録や更新の依頼には Service-Worker: script が付く）。HTTPS のオリジンでは
        # 登録した Service Worker がキャッシュから答え続け、隔離・「アプリを見る」を切ったあとも auth_request を通らないため
        if ($http_service_worker) {
            return 403;
        }
        # 正規の形だけ（%xx・//・.・..・決まりにない字は 404。クエリは捨てる）。
        # キャッシュのキー（$uri）と core に渡る URI（元の依頼の URI のパス）を必ず同じにする
        if ($aurora_apps_raw_path != $uri) {
            return 404;
        }
        if ($uri !~ "^/(?:[A-Za-z0-9_@+-][A-Za-z0-9._@+-]{0,99}/){0,15}(?:[A-Za-z0-9_@+-][A-Za-z0-9._@+-]{0,99})?$") {
            return 404;
        }
        # 相手を今も見てよいときだけ（キャッシュにあっても）。だめなら 403、core に届かなければ 500
        auth_request /.aurora-auth;
        limit_req zone=req_aurora_apps burst=500 nodelay;
        limit_conn conn_aurora_apps 100;

        set $aurora_apps http://aurora-core:8082;
        # URI を付けない（元の URI。core はクエリを見ない）
        proxy_pass $aurora_apps;
        # Cookie・Authorization・Referer・Origin・Range なども渡さない
        proxy_pass_request_headers off;
        proxy_set_header Host $http_host;
        proxy_set_header X-Real-IP $remote_addr;
        # 上で断るので届かないが、core も同じく断る（どちらか 1 つでも止まるように）
        proxy_set_header Service-Worker $http_service_worker;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_connect_timeout 5s;
        proxy_read_timeout 120s;
        # 範囲の依頼（音声・動画）は nginx が答える（core は 200 だけ）
        proxy_force_ranges on;
        max_ranges 1;

        proxy_cache aurora_apps_cache;
        # Host はそのまま（違う Host・ポートで 404 を覚えさせても、正しい Host のキーには効かない）
        proxy_cache_key "p|$http_host|$uri";
        proxy_cache_valid 200 10m;
        proxy_cache_valid 404 10s;
        # 相手の不調（502・504）も少しだけ覚える。503（混んでいる）は覚えない
        proxy_cache_valid 502 504 10s;
        proxy_cache_lock on;
        proxy_cache_lock_timeout 30s;
        # 古いものを出すのは、同じものを取り直している間だけ（孤立化・停止のあとも出し続けないように）
        proxy_cache_use_stale updating;
        proxy_ignore_headers Cache-Control Expires Set-Cookie Vary X-Accel-Redirect X-Accel-Expires X-Accel-Limit-Rate X-Accel-Buffering X-Accel-Charset;
        proxy_hide_header Set-Cookie;
        proxy_hide_header X-Content-Type-Options;
        proxy_hide_header Referrer-Policy;
        proxy_hide_header Cross-Origin-Opener-Policy;
        proxy_hide_header Cross-Origin-Resource-Policy;
        proxy_hide_header X-Robots-Tag;
        proxy_hide_header Connection-Allowlist;
        proxy_hide_header X-DNS-Prefetch-Control;
        proxy_hide_header Vary;
        # core は付けないが、念のため（ほかのオリジンに読ませる・よそへ移す・保存させるヘッダーは出さない）
        proxy_hide_header Access-Control-Allow-Origin;
        proxy_hide_header Access-Control-Allow-Credentials;
        proxy_hide_header Access-Control-Allow-Methods;
        proxy_hide_header Access-Control-Allow-Headers;
        proxy_hide_header Access-Control-Expose-Headers;
        proxy_hide_header Location;
        proxy_hide_header Refresh;
        proxy_hide_header Link;
        proxy_hide_header Content-Disposition;
        # core の CSP（frame-ancestors に AURORA_MAIN_ORIGIN）・Permissions-Policy・Origin-Agent-Cluster はそのまま渡し、
        # CSP はここでもう 1 つ足す（ブラウザーは両方を守る。どちらかが誤っても同じオリジンに閉じたまま）。
        # (location 内で add_header を使うと server レベルのヘッダーは継承されない点に注意)
        add_header Content-Security-Policy "default-src 'self'; script-src 'self' 'unsafe-inline' 'unsafe-eval' 'wasm-unsafe-eval' blob:; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' data: blob:; font-src 'self' data:; connect-src 'self' data: blob:; worker-src 'self' blob:; frame-src 'self' blob:; manifest-src 'self'; object-src 'none'; base-uri 'self'; form-action 'self'; webrtc 'block'" always;
        add_header X-Content-Type-Options "nosniff" always;
        add_header Referrer-Policy "no-referrer" always;
        add_header Cross-Origin-Opener-Policy "same-origin" always;
        add_header Cross-Origin-Resource-Policy "same-origin" always;
        add_header X-Robots-Tag "noindex, nofollow, noarchive" always;
        add_header Connection-Allowlist "(response-origin)" always;
        add_header X-DNS-Prefetch-Control "off" always;
        # ブラウザーの HTTP キャッシュにある（Service-Worker の無い依頼で読んだ）ものを、Service Worker の登録に使わせない
        add_header Vary "Service-Worker" always;
    }
}
```
- 上の `map $request_uri $aurora_app_page_label` は画面の server（nginx.conf の server 2）が使う：`/aurora/<ノード ID>/games/<ID>`・
  `/aurora/<ノード ID>/sites/<ID>`（末尾の `/`・クエリは可）なら `g-<ID>-<ノード ID>`・`s-<ID>-<ノード ID>`、ほかは空。`$uri` でなく
  `$request_uri`（元の URI）で見るので、`try_files` の `/index.html` への内部の移動のあとも同じ値。`%xx`・大文字の別の書き方は合わない
  （画面も同じ形の URL でしか枠を出さない。4.13.10）。
- Service Worker：`Service-Worker` ヘッダーのある依頼は、キャッシュを見る前に 403（core も 403。4.13.8 の 1b）。`Vary: Service-Worker`。
- `Connection-Allowlist`・`X-DNS-Prefetch-Control`・`Vary` は core のものを隠して、ここで 1 つずつ付ける（nginx が自分で返す誤りにも付く）。
- 2 つの CSP：nginx のもの（静的。同じオリジンだけ）と core のもの（`frame-ancestors` 付き）の両方が効く。どちらかが誤っても、
  もう一方で同じオリジンに閉じたまま。`Permissions-Policy`・`Origin-Agent-Cluster` は core のものをそのまま渡す。
- キャッシュは配信（4.9）と同じく `auth_request` の後ろ：隔離・孤立化・停止・相手ごとの「アプリを見る」を切った・相手が見せるのをやめた
  （心拍の `apps: false`）ときは、キャッシュにあっても数秒（core が状態を覚える 3 秒 ＋ 心拍の間隔）で出さない。相手の持ち主がアプリを
  非公開にした・消したときは、ここに 10 分まで残る（§5）。
- 利用者の `Cookie`・`Authorization`・`Referer` は core に届かない（`proxy_pass_request_headers off`）。応答の `Set-Cookie` も出さない。
- aurora-core が無い・`AURORA_APPS_ORIGIN` が無いときは、アプリのホストの依頼は 500（`auth_request` が届かない）か 404。
- 確かめたこと（`nginx:1.30.8-alpine` の使い捨てのコンテナと偽の core で）：起動スクリプトの通る形・断る形（空・ポートの先頭の 0・65536・
  IP の suffix・大文字・改行・`";` 入り・画面と同じ／上のドメイン・`AURORA_STATIC_SITE_DOMAIN` と同じ・パス付きの `AURORA_MAIN_ORIGIN`）で
  どれも `nginx -t` が通る。アプリのホストで 200 とヘッダーの組（CSP 2 つ・`Set-Cookie`・`Access-Control-Allow-Origin` は出ない）、
  core に `Cookie`・`Authorization`・`Referer` が届かない、`/a/../x`・`//x`・`/./x`・`%20`・`.env`・`~` は 404、`%2e%2e` は nginx の 400、
  POST は 403、HEAD 200、Range 206、クエリだけ違う依頼は同じキャッシュ、`auth` が 403 になるとキャッシュにあるものも 403、
  ドメインそのもの・`<10 文字>.<ドメイン>`・ラベルの形でない名前は 404、core が止まると 3 秒で 500（画面は 200 のまま）。
  画面の `frame-src`・Service Worker・名前の中の IP を引く DNS の確かめは通し試験の 16a・16b'・16d'・16d''（4.13.11）。

#### 4.13.10 画面

ファイル：`api/aurora.ts`（足す）、`pages/AuroraGamePage.tsx`・`pages/AuroraSitePage.tsx`（どちらも `components/AuroraAppView.tsx` に種類を
渡すだけ）、`components/AuroraAppView.tsx`・`components/AuroraAppFrame.tsx`・`components/AuroraAppCard.tsx`、`AuroraPage.tsx`・
`AuroraHomeSection.tsx`・`AuroraAdminPage.tsx`・`App.tsx`（経路 2 つと `AuroraAppDocumentGuard`）、`api/auroraAppPage.ts`・
`components/AuroraAppDocumentGuard.tsx`（文書の読み直し。下）。`HomePage.tsx` は 1 行だけ（下）。

`api/aurora.ts`：
- 型 `AuroraApp`（`kind: 'game' | 'site'`・`id`・`node_id`・`node_name`・`title`・`description`・`created_at`・`has_thumbnail`・`entry`・`url`・
  `width`・`height`・`scale`・`offset_x`・`offset_y`）。`AuroraPublicStatus` に `apps: {configured, enabled, peers_online}`、
  `AuroraPeerSummary` に `apps`。
- `auroraApi.apps(kind, q, signal)`・`peerApps(kind, node, q, signal)`・`app(kind, node, id, signal)`・`appThumbnail(kind, node, id, signal)`
  （どれも `publicHttp`。サムネイルは動画と同じく blob で読む）。返ってきた項目は動画と同じく形を確かめ、違うものは捨てる。
- `isSafeAppUrl(url, kind, node, id)`：`new URL` で読めて、`http:`・`https:`、利用者名・パスワード・クエリ・`#`・空白・`\` が無く、
  読み直した `origin + pathname` が元の文字列とちょうど同じ（`/a/../b`・大文字・既定のポートの書き方・`%xx` で別の URL にならない）、ホストの先頭の
  ラベルがちょうど `<g|s>-<id>-<node>`、残りが 2 つ以上の DNS のラベルで最後のラベルに英字がある、オリジンが `window.location.origin` と違い、
  ホストとその残りが `window.location.hostname` と同じでもその下（`.<hostname>` で終わる）でもその上（`hostname` が `.<ホストのラベルを除いた残り>`
  で終わる）でもなく、残りがビルドの `NEXT_PUBLIC_STATIC_SITE_DOMAIN`（あれば。compose のビルド引数は `VITE_STATIC_SITE_DOMAIN` のまま）とも同じ・上・下でなく、パスが `/` ＋ 入口（`isAppEntry`：4.13.2 の形で
  `html`・`htm`）。一覧・詳細の `url` が通らなければ空にし（項目は残す）、詳細の画面は「開く URL が正しくないので、開けません」と出して
  iframe もリンクも出さない（`AuroraAppFrame` も出す直前にもう一度確かめる）。
- 誤りの文（4.8 のコード）：404 は「そのゲームは見つからないか、今は遊べません。」「その静的サイトは見つからないか、今は見られません。」、
  403 は「この鯖のゲーム・静的サイトは今は見られません。」。

`/aurora`（`AuroraPage.tsx`）：
- 上にタブ「動画」「ゲーム」「静的サイト」（`?kind=games`・`?kind=sites`。無ければ動画）。ゲーム・静的サイトのタブは `status.apps.enabled` のときだけ出す
  （無いのに `?kind=` が付いていれば動画を出す）。鯖の絞り込み（`?node=`）・検索はタブをまたいで使う。鯖のチップは、動画のタブでは `videos`、
  ゲーム・静的サイトのタブでは `apps` が true の鯖だけ。状態の帯の「N 台の鯖とつながっています」は、ゲーム・静的サイトのタブでは `apps.peers_online`。
- 説明の 1 行：「Aurora-Link でつながっている他の Atomosidea の鯖で公開されているゲームです。相手の鯖の人が作ったもので、この鯖とは
  別のサイトで動きます。」（静的サイトは「静的サイトです。」）。空のとき「見られるゲームはまだありません。」「見られる静的サイトはまだありません。」
  （検索中は「見つかりませんでした。」）。
- カード（`AuroraAppCard.tsx`）：サムネイル（動画のカードと同じく blob）・題・鯖の名前・投稿日。右上の印（`AuroraKindBadge.tsx`）は
  この鯖のトップページと同じ種類のアイコン（動画・ゲーム・静的サイト）と「ほかの鯖」（`HubIcon`）。動画のカードも同じ印にし、
  種類を混ぜた一覧でも同じ高さ・同じ見え方にする。リンクは `/aurora/<node>/games/<id>`・`/aurora/<node>/sites/<id>`。
- `/aurora` の最初のタブは「すべて」（`?kind` なし）：動画 → ゲーム → 静的サイトの順に 1 つずつ読み、読めた分から混ぜて新しい順に出す
  （`AuroraTimeline.tsx` の `mergeTimeline`。この鯖のトップページの「すべて」と同じ並び・同じ Grid）。1 つの種類が読めなくてもほかは出し、
  「いまは〜を読み込めませんでした。」と出す（鯖を絞っていて、その鯖が見せていない種類の 403・404 は何も言わない）。
  「動画」は `?kind=videos`。ほかの鯖のアプリを見られないときはタブを出さず動画だけ。

トップページ：
- `HomePage.tsx` の変更はこの 1 行だけ：
  `{(tabIndex === 0 || tabIndex === 1) && <AuroraHomeSection query={debouncedSearchTerm} />}` →
  `<AuroraHomeSection query={debouncedSearchTerm} tab={tabIndex} />`。
- `AuroraHomeSection` が `tab` で決める：0（すべて）は「ほかの鯖の新着」1 つ（動画・ゲーム・静的サイトを混ぜて新しい順に 12 件まで。
  この鯖の「すべて」と同じタイムライン）、1 は動画、2 はゲーム、3 は静的サイト（それぞれ 8 件まで）。見出しの下に「Aurora-Link でつながっている N 台の鯖で公開されているゲームです。」。それぞれ今の動画と同じく、
  使えない・つながっている鯖が無い・検索していないのに 0 件なら何も出さない。読めなければ一言だけ。「すべて見る」は
  `/aurora`（すべて）・`/aurora?kind=videos`・`/aurora?kind=games`・`/aurora?kind=sites`。ゲーム・静的サイトは `status.apps.enabled` かつ `apps.peers_online > 0` のときだけ。
- 「すべて」のタブでは 3 つの一覧を順に読む（動画 → ゲーム → 静的サイト。前が終わってから次。core の集めた一覧の枠（4 本）を
  1 人で埋めない）。読めた分から混ぜて出す。カードの並びはこの鯖の一覧と同じ Grid（xs 1 列・sm 2・md 3・lg 4）。

`/aurora/:node/games/:id`・`/aurora/:node/sites/:id`（`AuroraAppView.tsx`）：
- `:node`・`:id` の形が違えば「見つかりません」。状態の `apps.enabled` が false なら「この鯖ではほかの鯖のゲーム・静的サイトは見られません。」。
- 題（h4）、その下に「<鯖の名前> のゲーム」（静的サイトは「の静的サイト」）と「ほかの鯖」のチップ、投稿日。説明は文字としてだけ出す（リンクにしない）。
- 枠の上に、いつも注意を出す（`Alert severity="warning"`）：「このゲームは、Aurora-Link でつながっているほかの鯖（<鯖の名前>）の
  利用者が作ったものです。安全のため、この鯖とは別のサイト（<アプリのホスト>）で動かしています。中でこの鯖のパスワードや
  個人情報を入力しないでください。」（静的サイトは「この静的サイトは」）。
- 枠（`AuroraAppFrame.tsx`）：ゲームは `GameDetailPage` と同じ 800×450 の枠に元の大きさ（`width`・`height`、無ければ 960×600）で描き、
  `scale`・`offset_x`・`offset_y` で動かす。静的サイトは幅いっぱい・高さ 70vh。どちらも枠の右下に「全画面」のボタン（この鯖の枠を全画面にする。
  ゲームは画面に収まる最大の倍率で真ん中に）。
- 文書の読み直し（`api/auroraAppPage.ts`・`components/AuroraAppDocumentGuard.tsx`）：画面の CSP の `frame-src` は nginx がページごとに
  決め（アプリのページはそのアプリのオリジン 1 つ、ほかは `*.<host>`。4.13.9）、SPA の中の移動では最初に読んだ文書の CSP が続く。
  そこで、
  - `AuroraAppFrame` は、この文書をちょうどそのアプリのページの URL（`^/aurora/[a-z2-7]{32}/(games|sites)/[a-z0-9]{10}/?$`。nginx の map と
    同じ形。生の `location.pathname` で比べるので `%xx`・大文字では出さない）で読んだとき（文書を読んだときのパス＝今のパス、ノード・
    ID・種類が同じ）だけ iframe を出す。違えば「安全のため、このページを読み直してから表示します。」と「読み直す」だけ。
  - `AuroraAppDocumentGuard`（`App.tsx` の Router の中）は、アプリのページへ・アプリのページから SPA の中で移ったら
    `location.reload()` する（読み直したあとは文書のパスと同じなので繰り返さない）。一覧・トップのカードから開くと 1 回読み直す。
  - この画面が枠の中（`window.self !== window.top`）なら iframe を出さない（「この画面は枠の中では開けません。」）。nginx の
    `frame-ancestors 'none'`・`X-Frame-Options: DENY` と合わせて二重に。
- iframe：`src={url}`（`isSafeAppUrl` が通ったものだけ）、`title`、
  `sandbox="allow-scripts allow-same-origin allow-forms allow-pointer-lock allow-orientation-lock"`、`allow="fullscreen; autoplay; gamepad"`、
  `allowFullScreen`、`referrerPolicy="no-referrer"`。
  - `allow-same-origin` を付ける理由：付けないとアプリは不透明なオリジンになり、自分のファイルを `fetch` で読めない（CSP の `'self'` と
    CORS で断られる。Unity の `.data`・`.wasm` は fetch で読む）うえ、セーブに使う localStorage・IndexedDB も使えない。
    `allow-scripts` と `allow-same-origin` を一緒に付けると sandbox を外せる、という危うさは、枠の中身が**埋め込む側と同じオリジン**の
    ときだけのもの。ここでは中身はいつも別のサイト（4.13.1。画面も `isSafeAppUrl` で確かめる）なので、付けても中身は自分のオリジンの
    ものしか触れない。
  - 付けないもの：`allow-top-navigation*`（この画面を偽のページに替えさせない）、`allow-popups*`（外へのウィンドウを開かせない）、
    `allow-modals`（alert・confirm・prompt で偽のダイアログを出させない）、`allow-downloads`、`allow-presentation`、
    `allow-storage-access-by-user-activation`。`camera`・`microphone` などは `allow` に書かない（Permissions-Policy でも断る）。
  - sandbox は枠が**自分を**よそへ移す（`location.href = ...`）ことは止めない。止めるのは画面の CSP の `frame-src`（そのアプリの
    オリジン 1 つだけ。4.13.9）と、アプリの `Connection-Allowlist`（Chrome）。移せないので、枠の中でアプリの CSP の外に出る・
    この鯖の画面を枠に入れて重ねる（画面は `frame-ancestors 'none'`）ことはできない。
  - この画面は `message` のイベントを聞かない・`postMessage` しない（枠の中身から何も受け取らない）。
- 「新しいタブで開く」：`<Button component="a" href={url} target="_blank" rel="noopener noreferrer" referrerPolicy="no-referrer">`。
  下に小さく「新しいタブでは、枠の中の制限（ポップアップ・ダイアログなど）がかからないかわりに、この注意書きも出ません。」。

`/admin/aurora`（`AuroraAdminPage.tsx`）：
- 設定に 2 つのスイッチ：
  - 「ほかの鯖のゲーム・静的サイトを見られるようにする」（`apps_view_enabled`）。説明「相手の鯖の利用者が作ったゲーム・静的サイト
    （HTML・JavaScript）を、この鯖とは別のサイト（AURORA_APPS_ORIGIN で決めたドメイン）で動かして、この鯖の利用者に見せます。相手ごとの
    「アプリを見る」も ON のときだけです。」（`AURORA_APPS_ORIGIN` の値そのものは状態の API に載せないので出さない）。公開の
    `/api/aurora/status` の `apps.configured` が false なら ON にできず（ON のままのものを OFF に戻すことはできる）、「AURORA_APPS_ORIGIN が
    設定されていないので使えません（Docs/AuroraLink.md 4.13）。」。
  - 「この鯖のゲーム・静的サイトを見せる」（`apps_share_enabled`）。説明「見せるのは、ログインしていない人にも遊べる・見られるもの
    （公開・チームなし）だけです。相手ごとの「アプリを見せる」も ON のときだけ見せます。」。
  - 保存の確かめ（今の「変わる項目（前 → 後）」の画面）で、どちらかを ON にする変更は `risky` にして注意を出す：
    見る「ほかの鯖の利用者が作ったプログラムを、この鯖の利用者のブラウザーで動かすようになります（この鯖とは別のサイトに閉じ込めます）。」、
    見せる「相手ごとの「アプリを見せる」が ON の相手に、この鯖の公開ゲーム・静的サイトを見せ始めます。」。確かめの画面の色も注意にする。
  - 保存の依頼（`PUT /api/aurora/admin/settings`）には、この 2 つは変えたときだけ載せる（載せなければ edge は今の値のまま）。
- 相手の表の切り替えに 2 つ足す（今の `TOGGLES` と同じく、押すと何が起きるかを出してから替える）：
  - `allow_apps_view`：ラベル「アプリを見る」、help「この鯖の利用者が相手のゲーム・静的サイトを見る」、on「この鯖の利用者が、相手の鯖の
    ゲーム・静的サイトを遊べる・見られるようにします。中身は相手の鯖の人が作ったプログラムで、この鯖とは別のサイトで動かします。
    全体の「ほかの鯖のゲーム・静的サイトを見られるようにする」も ON のときだけ見られます。」、off「この鯖の利用者は、相手の鯖の
    ゲーム・静的サイトを見られなくなります（キャッシュにあるものも数秒で出なくなります）。」
  - `allow_apps_share`：ラベル「アプリを見せる」、help「相手にこの鯖のゲーム・静的サイトを見せる」、on「相手の鯖に、この鯖の公開ゲーム・
    静的サイト（ログインしていない人にも見えるもの）を見せます。全体の「この鯖のゲーム・静的サイトを見せる」も ON のときだけ見せます。」、
    off「相手の鯖に、この鯖のゲーム・静的サイトを見せなくなります（相手の鯖のキャッシュに 10 分ほど残ることがあります）。」
  - 相手の詳しい表示に「相手はこの鯖にアプリを見せて{いる／いない}」（`remote_apps`）。
- 相手の追加の画面には足さない（追加したあとに表で ON にする。既定は OFF）。

#### 4.13.11 試験

単体：
- `protocol`：`ParseAppPath`（表とファズ：`..`・`.`・`./`・`%2e`・`\`・`//`・末尾の `/`・空白・ASCII 以外・17 段・513 バイト・101 バイトの段・
  表に無い拡張子・`.html.gz`・大文字の拡張子・`a.js.br`）、`ParsePeerPath` の新しい形（今のファズに足す）、`App.Clean`・
  `AppList.Clean`・`DecodeAppList`（数の配列・101 件・種類の混ざった一覧・重複・悪い `entry`）・`MarshalAppList`、`apps` の無い古い
  Hello・Signal を読めること。
- `internal/apps`：表の全部の拡張子で、正しい先頭が通り違う先頭が断られること、画像の 64 KiB 後ろの `<script`（`MarkupScanner`）、
  印の決まり（`Encoded` でない gzip・`br` の印・`1F 8B 08` でない gzip）、空のファイル。
- `store`：古い `state.json` が全部 false で読め、保存し直しても中身が変わらない（`omitempty`）、新しい項目の往復。
- edge：見せる条件（403 で点数なし・hello と心拍の `apps` が相手ごと）、`remote_apps` が false の相手には送らない（相手に依頼が届かない）、
  ファイルの取り次ぎで 4.13.5 の 1〜7 のそれぞれが決まった点数になる・`Set-Cookie` などが core に渡らない、予算（2000 個・1 GiB を
  Content-Length あり・なしで、同じパスは 1 回、404 は数えない、24 時間、512 個）、書き込みの時間の延長、`outApps`・`outRL` の待ち、
  一覧の `?q=` を相手に渡す（`TestAppListForwardsQuery`）、ファイルを待つ依頼が `fetchPool`・`outInfl` を持たず回数の
  `appRateReserve` を残す（`TestAppFileWaitersDoNotStarveOtherKinds`：48 本のファイルを一度に頼み、8 本が相手で止まっているあいだも
  一覧・詳細が 200）。`monitor`：`RateLimiter.AllowAbove`（`TestRateLimiterAllowAbove`）。
- core：export（非公開・チームの項目を落とす、`entry` の確かめ、`Content-Encoding` の決まり、128 MiB、この鯖の「png という名前の HTML」は
  404、Host が `<id>.<AURORA_STATIC_SITE_DOMAIN>`、Cookie・Accept-Encoding を送らない、サイトの一覧を 100 件で読みやめる）、利用者向け（`url`、
  使えないときの 404、集めた一覧で 403 を飛ばす、`media-auth` のアプリのサムネイル）、配信口（Host の完全一致：ポート違い・大文字・
  sslip.io の名前・種類違いのラベル、`/.aurora-auth` の 204・403、`robots.txt`、ヘッダーの組（表のとおり・`Set-Cookie` なし）、HEAD、
  クエリを捨てる、`/` で `index.html`、`Service-Worker: script` は 403 で edge に送らない、`Connection-Allowlist`・`X-DNS-Prefetch-Control`・
  `Vary`・CSP の `webrtc 'block'`）、設定の確かめ（`AURORA_APPS_ORIGIN`・`AURORA_MAIN_ORIGIN` の通る形・断る形の表、名前の中の IP を
  引く公開の DNS は上書きの印のあるときだけ（`TestParseAppsOriginPublicWildcardDNS`））、
  `listFlightReserve`。
- frontend：`npx tsc --noEmit` と `npm run build`。
- 試験の道具：`test/e2e/fakesite/apps_test.go`（本物の `siteclient` で偽の Atomosidea を読む）、`cmd/aurora-attack/serveapps_test.go`（悪い鯖の正しい中身は通り、細工はどれも断られる形）。

通し（`run_e2e.py`。場面の順は 1〜9・11・12・13・14・15・16・10）：
- compose：core-a・core-b・core-c は `AURORA_APPS_ORIGIN=http://{label}.apps.aurora-e2e.test:3102`（名前は引かない。Host を付けて送るだけ）、どの core も `AURORA_MAIN_ORIGIN=http://127.0.0.1:3102`・
  `AURORA_STATIC_SITE_DOMAIN=localhost`・`AURORA_APPS_LISTEN=:8082`。core-d は `AURORA_APPS_ORIGIN` なし（使えない鯖）。core-a の :8082 を
  `127.0.0.1:18191`、core-d の :8082 を `127.0.0.1:18194` に出す（`x-ctl`）。試験はブラウザーの代わりに Host を付けて送る
  （3102 は Host の中の形だけ。ホストのポート 3102 は使わない）。
- `web-a`（場面 15・16）：`nginx:1.30.8-alpine` に `frontend/nginx/aurora-apps.conf` と起動スクリプトを読み取り専用で付け、
  http の中で `include` するだけの小さな nginx.conf（`test/e2e/web/nginx.conf`。本番の nginx.conf と同じ順で `aurora-apps.conf` →
  `aurora.d/http*.conf` を include し、default_server が「画面」の代わりに `$aurora_apps_frame` を `X-E2E-Frame-Src` で見せる）で動かす。
  起動スクリプトは入口の前に `install -m 0755` で `/docker-entrypoint.d/` に写す（Windows のバインドマウントは実行の印が当てにならない）。
  `a-web`（internal）で core-a を `aurora-core` という別名で引き、`127.0.0.1:18192` に出す。試験だけのコンテナ（10a の守りの対象外）。
- 偽の Atomosidea（fakesite。`fakesite/apps.go`）：`/api/games`・`/api/games/{id}`（匿名：チームは 403、公開でないものは 404）・
  `/api/static-sites`・`/api/static-sites/{id}`（公開でないものは 404）、`/games/thumbnails/<id>.png`・`/static-sites/thumbnails/<id>.png`、
  Host が `<10 文字の ID>.<なにか>` の依頼でファイルを返す口（nginx の server 1 の代わり。本物と同じく公開でないもののファイルも返す）。
  応答には外に出してはいけない項目（`uploader_id`・`game_url`・`processing_details`・`minio_path`・`user_id`・`team_id`・`status`）も入れる。
  依頼の記録に `host`・`cookie`・`auth`・`accept_encoding` を出す。normal の鯖だけが持つ（C の evil の鯖は持たない）：
  - 公開ゲーム `gpub`（Unity の WebGL の形：`index.html`・`main.js`・`style.css`・`Build/game.loader.js`・`Build/game.framework.js.gz`・
    `Build/game.wasm.gz`・`Build/game.data.gz`（3 つとも `Content-Encoding: gzip`）・`Build/game.data`・`TemplateData/logo.png`・`sound.ogg`、
    元の大きさ 960×600・倍率 0.8・ずらし −12／4）、非公開のゲーム `gpriv`、チームのゲーム `gteam`。
  - 公開サイト `spub`（`index.html`・`docs/page.html`・`img/photo.jpg`・`font.woff2`・`data.json`・`readme.txt`、中身が HTML の `fake.png`）、
    非公開のサイト `spriv`、チームのサイト `steam`、公開だが `entry_point_path` が `start.php` のサイト `sbadentry`（一覧から落ちる・詳細は 404）。
  - `fakesite/apps_test.go` が本物の `siteclient`（`ListApps`・`PublicApp`・`OpenAppThumbnail`・`OpenAppFile`）と `apps.CheckPrefix` で
    この形を確かめる（`fake.png` だけが `CheckPrefix` で断られる）。
- 場面 14（ふつうに見る）：
  - 14a：既定はどれも OFF（A の `status.apps` は `configured: true, enabled: false`、両方の `allow_apps_*`・`apps_*_enabled`・`remote_apps` が false）。
    `/api/aurora/games` は `{"apps":[],"errors":[]}`、相手 1 つの一覧は 404、:8082 は 403。A だけが見る側を ON にしても（心拍と状態の覚えを
    過ぎても）`remote_apps` は false・`peers_online` は 0・一覧は空・:8082 は 403。B の偽の Atomosidea には `/api/games`・`/api/static-sites`・
    ファイルの依頼が 1 つも届かず、B の出来事に A の `unknown_path`・`traversal` が無い。
  - 14b：B が `apps_share_enabled` と A への `allow_apps_share` を ON → 心拍のあと A の `remote_apps` が true、`status.apps` は `enabled: true`・
    `peers_online: 1`。
  - 14c：A の集めた一覧・B 1 つの一覧に公開ゲーム・公開サイトだけ（非公開・チーム・`start.php` のサイトは出ない、`errors` は空）。詳細の `url` が
    `http://g-<id>-<B のノード ID>.apps.aurora-e2e.test:3102/index.html`（サイトは `s-`）、ゲームの大きさ・倍率・ずらしが届き、サイトには無い。
    外に出してはいけない項目は無い。非公開・チーム・`start.php` の詳細は 404。
  - 14d：core-a の :8082 に正しい Host で、ゲームとサイトの全部のファイル（`fake.png` を除く）が 200 で B のファイルと同じバイト、
    Content-Type は表のとおり（charset なし）、`.gz` は `Content-Encoding: gzip` で圧縮されたまま。`/`・`/index.html?v=1&x=%2e%2e` は
    `index.html`、HEAD は本文なしで `Content-Length` 付き、`/robots.txt` は `Disallow: /`。どの応答もヘッダーが 4.13.8 の表のとおり
    （CSP は `APPS_CSP` ＋ `frame-ancestors http://127.0.0.1:3102` の 1 つ、`Set-Cookie`・ACAO・`ETag`・`Last-Modified`・`X-Frame-Options` なし）。
    利用者の `Cookie`・`Authorization`・`Referer` を付けて送っても、B の偽の Atomosidea の依頼には `Cookie`・`Authorization`・
    `Accept-Encoding` が無い。
  - 14e：Host 違い（`.sslip.io`・ポート違い・ポートなし・大文字のドメイン・大文字のラベル・画面の Host・この鯖のゲームの形・ドメインそのもの）は
    404（`/.aurora-auth` は 403）で B に依頼が届かない。形は正しいが登録していないノード ID のラベルは 403。`s-` のラベルでゲームの ID は
    B の core が公開のサイトに無いので 404（誤りの応答にもヘッダーの組と `no-store`）。`/.aurora-auth` は 204、B への `allow_apps_view` を切ると
    数秒で 403（ファイルも 403）、戻すと 204。
  - 14f：サムネイル（ゲーム・サイト）が 200 `image/png`・`nosniff`。
  - 14g：非公開・チームのゲーム、非公開のサイトのファイルは 404（B の core が公開を確かめる）。B のサイトの `fake.png`・無いファイルは 404 で、
    A は B を点数にせず出来事も増えない。
  - 14h：B が `allow_apps_share` を切る → 心拍のあと A の一覧は空で `errors` も空、ファイルは 403。A が `apps_view_enabled` を切る →
    `status.apps.enabled` が false、ファイルは 403（どちらも戻す）。core-d の `status.apps` は `configured: false, enabled: false` で、
    :8082 は `/index.html`・`/robots.txt` が 404、`/.aurora-auth` が 403。
- 場面 15（悪い相手のアプリ）：`aurora-attack serve --apps`（`cmd/aurora-attack/serveapps.go`。心拍・hello で `apps: true` を送り、細工したアプリを
  返す）を A に TCP でつなぎ、A はその相手の `allow_apps_view` を ON（点数を 1 つずつ見るため、しばらくしきい値を 10000 にする）。
  `serveapps_test.go` が、比べるための正しい中身は決まりに合い、細工したものはどれも決まりのどれかに外れることを確かめる。
  - 15：つながり、`remote_apps` が true。core は edge の状態を 3 秒覚えるので、core-a の `/.aurora-auth` が 204 になるまで待ってから
    15a に進む。
  - 15a：比べるための正しいアプリは届く：一覧（2099 年の `created_at` の項目は落ちる）・詳細の `url`・サムネイル・`index.html`・`main.js`・
    `Build/game.wasm.gz`（gzip）・`logo.png`（ヘッダーの組も表のとおり）・サイトの `index.html`。
  - 15b：一覧の細工（`?q=` で選ぶ：`entry` が `../x.html`・`https://evil.example/`・`a/./b.html`・`x.js`、ID の重複、種類違いの項目、
    101 件、2 MiB）・詳細の細工（同じ `entry`、種類違い、2 MiB、別の ID、302）は 1 つも 200 で届かず、`evil.example`・`../x.html` も
    出ない。集めた一覧（`?q=entrytrv`）では悪い鯖は `errors` に入り、項目は出ない。
  - 15c：ファイルの細工：中身が HTML の `evil.png`、正しい PNG の 64 KiB 後ろに `<script` を隠した `poly.png`、`Content-Length` 200 MiB の
    `big.data`、長さを言わずに 130 MiB 流す `big2.data`、302 の `redir.js`、`X-Aurora-Encoding: gzip` なのに gzip でない `bad.wasm.gz`、
    `X-Aurora-Encoding: br` の `x.js.br`、`Content-Encoding: gzip` の `y.js`、先頭の違う `w.wasm`・`f.woff2` は、どれも全部は 200 で届かず
    （502 か、流し始めたあとなら切る）、細工の印（`<script`・`evil.example`・`EVILCOOKIE`・`default-src *`・`<!DOCTYPE`）は本文のどこにも
    無い。`Set-Cookie`・`Content-Security-Policy: default-src *`・ACAO・`Refresh`・`Link`・`Content-Type: text/html` を付けた `cookie.js`
    （中身は正しい JavaScript）は、A の決めた `text/javascript` と A のヘッダーの組でだけ届く。
  - 15d：どのパスにも 200 を返すゲーム：A の利用者が 2001 個の違うパスを 8 本ずつ読むと、2000 個が 200・1 個が 403 で `app_budget` が
    記録される。そのあとの新しいパスは 403 で相手に取りに行かない、読んだパスは 200。
  - 15e：鍵を持つ別の相手（`/data/appprobe`。A は見せていない）が A に送る：正しい形のアプリの依頼（ファイル・一覧）は 403 で点数も出来事も
    無い（"peer added" の `info` は除く）。`files/.env`・`files/a.exe`・17 段・513 バイト（`unknown_path`）、`files/../../x`（`traversal`）で
    隔離される。しきい値を 100 に戻したあとに確かめるので、15g のあとに行う。
  - 15f：A は悪い鯖を `invalid_response`・`oversize_response`・`bad_status`・`app_budget` で点数にした。
  - 15g：悪い鯖の正しいファイルを web-a（nginx）のキャッシュに入れてから、しきい値を 100 に戻して次の細工で隔離する → `/.aurora-auth` は 403、
    キャッシュにあったファイルも web-a で 403、:8082 も 403。
  - 15h：悪い鯖の記録：リダイレクトを追っていない、細工したファイルはどれも実際に相手から来た、予算を試すゲームへの依頼はちょうど
    2001 回（＋読み直した既知のパスの分）。
- 場面 16（アプリのホストの nginx。web-a）：
  - 16a：起動スクリプト：正しい `AURORA_APPS_ORIGIN` で `main.conf`（`set $aurora_frame_src "http://${aurora_app_page_label}.apps.aurora-e2e.test:3102";`。
    `*.` は無い）・`http.conf` ができ、ログに `aurora-apps: peer games/sites are served on ...`。空・ポートの先頭の 0・65536・IP の suffix・大文字・`";` 入り・
    画面と同じドメイン（`AURORA_MAIN_ORIGIN=http://www.apps.aurora-e2e.test:3102`）・`AURORA_STATIC_SITE_DOMAIN` と同じ・nip.io・sslip.io・
    `10-0-0-5.` のラベル・上書きの値が `true` でない（`yes`）では何も作らず、`nginx -t` が通る（`compose run web-a nginx -T` で、公式の入口から
    起動スクリプトを通す）。`AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS=true` なら nip.io でも作り、`WARNING` を出す。
  - 16b：正しい Host で 200、B のファイルと同じバイト、CSP が 2 つ（nginx の静的なものと core の `frame-ancestors` 付き）、ほかのヘッダーは
    1 つずつ表のとおり（`Connection-Allowlist`・`X-DNS-Prefetch-Control`・`Vary` も 1 つずつ）、`Set-Cookie` なし、gzip はそのまま。
    `Cookie`・`Authorization`・`Referer` を付けても B には届かない。
  - 16b'：`Service-Worker: script` を付けた依頼は web-a（nginx）でも core-a の :8082 でも 403（core は `service_worker_refused`）で、B に届かない。
  - 16c：`%2e%2e`・`%2E%2E`・`//`・`/./`・`/a/../`・`/x/..`・`%20`・`~`・`.env`・`%00`・`%69`・17 段は 404（`%2e%2e` などは nginx の 400）で
    B に依頼が届かない。POST は 403。クエリだけ違う依頼（`?v=1`・`?v=2`・なし）は同じキャッシュから（B への依頼は 1 回）。
  - 16d：配信先のドメインの残り（ドメインそのもの・`foo.`・この鯖のゲームの形の `<10 文字>.`・`x-` のラベル）は 404。
    `Range: bytes=0-9` に 206（10 バイト・`Content-Range`）。
  - 16d'：画面（web-a の default_server。`test/e2e/web/nginx.conf` は本番の nginx.conf の server 2 と同じ 4 行を持つ）の `frame-src`：
    `/aurora/<B>/games/<ID>`（末尾の `/`・`?n=1` も）は `http://g-<ID>-<B>.apps.aurora-e2e.test:3102` だけ、`/sites/` は `s-`、形の違うもの
    （`/x` 付き・`/Aurora/`・大文字のノード ID・`%xx`・`/videos/`・`/gamesx/`・`/aurora`・`/`）は `http://*.127.0.0.1 http://*.127.0.0.1:3001`。
    本番の `frontend/nginx.conf` に同じ 4 行と `frame-src $aurora_frame_src; frame-ancestors 'none';`・`X-Frame-Options "DENY"` があり、
    `$aurora_apps_frame`・`frame-src 'self'`・`frame-ancestors 'self'`・`SAMEORIGIN` が無い。
  - 16d''：`main.conf` の無い nginx（起動スクリプトを通さない `compose run`）では、アプリのページの `frame-src` は `'none'`、ほかは今までどおり。
  - 16e：キャッシュに入ったファイルが、A が `allow_apps_view` を切ると数秒で、B が `allow_apps_share` を切ると次の心拍のあとで 403 になる
    （戻すと 200）。相手の隔離でキャッシュのファイルが出なくなることは 15g。

#### 4.13.12 compose・`.env`

- `.env`：`AURORA_APPS_ORIGIN`（既定は空＝無い）。例 `AURORA_APPS_ORIGIN=http://{label}.apps.example.net:3001`。秘密ではない。
  nip.io などを使うなら `AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS=true` も（4.13.1・§5。例 `http://{label}.172-16-2-109.nip.io:3001`）。
- `aurora-core`：`AURORA_APPS_LISTEN: ":8082"`、`AURORA_APPS_ORIGIN: ${AURORA_APPS_ORIGIN:-}`、`AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS: ${AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS:-}`、`AURORA_MAIN_ORIGIN: ${APP_URL:-http://localhost:3001}`、
  `AURORA_STATIC_SITE_DOMAIN: ${STATIC_SITE_DOMAIN:-localhost}`。ネットワーク・守り（seccomp・Landlock・`read_only` など）は変えない
  （待ち受けが 1 つ増えるだけ）。
- `frontend`：`environment` に `AURORA_APPS_ORIGIN: ${AURORA_APPS_ORIGIN:-}`・`AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS: ${AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS:-}`・`AURORA_MAIN_ORIGIN: ${APP_URL:-http://localhost:3001}`・
  `AURORA_STATIC_SITE_DOMAIN: ${STATIC_SITE_DOMAIN:-localhost}`（起動スクリプトだけが読む）、`volumes` に
  `./frontend/nginx/aurora-apps.conf:/etc/nginx/aurora-apps.conf:ro`。Dockerfile は `aurora-apps.conf` と起動スクリプトを COPY する
  （スクリプトは `chmod 0755`。compose では付けない）。`aurora-apps.conf` の読み取り専用の取り付けは、そのファイルを足す変更（frontend・nginx）と
  一緒に足す（ファイルが無いうちに書くと、Docker が同じ名前の空のディレクトリを作り、nginx の include が失敗する）。
- 値を変えたら `docker compose up -d --build frontend aurora-core`（どちらも起動のときにだけ読む）。

### 4.14 自動公開モード（招待コードなしでつながる）

招待コードを渡し合わずに、**公開モードを ON にした鯖どうし**が自動でつながる仕組み。既定は OFF。
ON にすると、この鯖は「公開の鯖」になり、次の 3 つでほかの公開の鯖とつながる。

1. **扉（door）**：相手の TCP の接続先（`tcp://host:port`）だけを知っていれば、その鯖に自分の「公開カード」を送り、
   相手のカードを受け取って、両方が互いを相手に足す（管理者の「アドレスで繋ぐ」と、`AURORA_PUBLIC_SEEDS`）。
2. **紹介（PEX）**：つながっている公開の鯖どうしで、ほかの公開の鯖のカードを教え合い、知らない公開の鯖に自動でつなぐ。
3. **掃除**：つながらない自動の相手・隔離した自動の相手を自動で消し、枠を空ける。

招待で足した相手（「招待の相手」）の扱いは何も変わらない。自動で足した相手（「自動の相手」、`origin: "public"`）だけが
この節の決まりに従う。公開モードを OFF にすると、扉を閉じ、紹介をやめ、自動の相手を WireGuard から外す（消さない。
ON に戻せばまた載る）。OFF のあいだ自動の相手は `active` が false（4.7）で、この鯖の利用者にも見せない（一覧・`media-auth` で
キャッシュにある配信も 403）。`remote_apps`・`remote_public` も忘れる（ON に戻したら次の心拍・hello で知る）。

#### 4.14.1 公開カード（`internal/invite`）

- 招待と同じ中身（`Invite` の構造体）を、別の頭と別の署名の文脈で作る：`auroracard1.` ＋ base64url(JSON) ＋ `.` ＋ base64url(Ed25519 署名)。
  署名の対象は `aurora-link/card/v1\n` ＋ payload の base64url（招待の `aurora-link/invite/v1\n` とは別なので、カードを招待として、
  招待をカードとして読ませることはできない）。
- `invite.CreateCard(id, name, endpoints, now)`・`invite.ParseCard(code, now)`。期限は 24 時間ちょうど（`CardTTL`）。
  ほかの決まり（4096 文字まで、接続先 4 つまで、発行時刻の未来のずれ 5 分まで、ノード ID と鍵の一致、接続先の形）は招待と同じ。
- edge は自分のカードを 1 時間ごと（と名前・接続先が変わったとき）に作り直して覚える。接続先は `AURORA_PUBLIC_ENDPOINTS`。

#### 4.14.2 扉（`internal/tcpbind`。TCP の待ち受けだけ）

WireGuard の TCP の待ち受け（`AURORA_TCP_PORT`）で、**受け付けた接続の最初のフレーム**が次の形のときだけ扉として扱う。

- 依頼：1 フレーム（2 バイトの長さ＋本体）。本体は `AURJ` ＋ カード（ASCII）。本体は 4100 バイトまで。
- 応答：1 フレーム。受け入れたら `AURA` ＋ こちらのカード、断ったら `AURN` ＋ 理由（`invalid`・`full`・`refused`・`busy`）。書いたら閉じる。
- 扉が閉じている（公開モード OFF・全体が無効・孤立中。tcpbind に扉の関数が無い）ときは、今までと同じく WireGuard の形でない
  フレームとして**何も返さずに**切る（`bad_frames`）。2 つ目以降のフレームの `AURJ` も同じ。
- 扉の守り：送信元（IPv4 はアドレス、IPv6 は /64）ごとに 10 秒に 1 回・続けて 3 回まで、全体で 1 秒 5 回・続けて 20 回まで
  （超えたら何も返さずに切る。`door_limited`）。同時に処理するのは 8 本まで（超えたら `AURN busy`）。処理は 5 秒まで。
  覚える送信元は 4096 まで。TCP の待ち受けのほかの守り（4.3）はそのまま効く（扉の接続も未認証の接続として数える）。
- 数：`door_requests`（扉の形の依頼）・`door_accepted`・`door_refused`・`door_limited` を `tcpbind.Counters` に足す。
- つなぎに行く側：`tcpbind.DoorRequest(ctx, endpoint, body, allowLoopback)`。`tcp://` だけ。名前を解決したアドレスを
  `CheckDestination` で確かめてからつなぎ（`ControlContext`）、全体 10 秒、依頼を書いて応答のフレームを 1 つ（4100 バイトまで）読む。
  頭が `AURA`・`AURN` でなければ誤り。
- UDP の待ち受けには扉は無い（知らない鍵には今までどおり何も答えない）。扉を使うには公開の鯖は TCP で待ち受けること。

#### 4.14.3 扉で受けたとき（edge）

確かめる順番：
1. カードを `ParseCard`（誤り・自分のカード → `invalid`）。
2. ブロックの一覧（4.14.6）にある、または登録済みで隔離中・無効 → `refused`。
3. 登録済み（招待・自動どちらでも）で有効 → 何も変えずにこちらのカードを返す。
4. 新しい相手：自動の相手（**隔離中も数える**）が `MaxPublicPeers`（32）以上か、相手の合計が `MaxPeers`（64）以上なら、自動の相手を
   1 つ消して空ける。順番は、隔離中のもの（隔離した時刻の古い順。ブロックの一覧に隔離の理由で入れる）、無ければ一度もつながって
   いない（`verified_at` が 0）・足してから（扉を開けたのがあとならそこから。4.14.7）10 分を過ぎたもの（足した時刻の古い順。4.14.7 と
   同じく、紹介で足した相手だけ 1 時間は紹介で足さない）。出来事 `public_pruned`。空かなければ `full`。ここでは確かめるだけで、
   消すのは 7 の保存と同時（足せたときだけ）。隔離中も数えるのは、鍵を替えて扉から入り、自分で「孤立した」と知らせて隔離させるのを
   繰り返して相手の合計を埋めさせないため（自動の相手は 32 を超えないので、招待の相手には少なくとも 32 が残る）。
5. 接続先は、カードの接続先のうち**ホストが IP で、扉につないできた送信元の IP と同じもの**だけを残す（ホスト名・ほかの IP は落とす。
   知らない鯖に、この鯖から内側のアドレスへ送らせないため）。送るときに断る宛先（`checkEndpointPolicy`。送信元がループバックなど）も
   落とす（確かめの誤りにはしない）。残らなければ接続先なし（相手からつないでくるのを待つ）。
6. 招待と同じ確かめ（`peerFromInvite`：ノード ID と鍵・自分の鍵・トンネルのアドレスの重なり。誤りは `refused`）。
7. 保存：`origin: "public"`、`introduced_by: ""`、`enabled`・`allow_view`・`allow_share` は true、`allow_apps_*` は false。
   出来事 `public_added`（点数 0）を記録し、`AURA` ＋ こちらのカードを返す。扉が開いていること（公開モード ON・全体が有効・
   孤立していない）・登録済み・ブロック・鍵とトンネルのアドレスの重なり・枠は保存の中で確かめる（閉じていれば保存せず何も返さない。
   紹介・アドレスで繋ぐも同じ。OFF・孤立のあとに途中の依頼が足さないように）。
   鍵・トンネルのアドレスが、一度もつながっていない（`verified_at` が 0）・隔離中でない自動の相手と重なれば、それを消して
   （ブロックせず、「最近消した」にも入れない。出来事 `public_pruned`）新しい相手を足す（他人の WireGuard の鍵を載せたカードで
   先に登録させても、本物が来れば入れ替わる。§5）。招待の相手・一度でもつながった自動の相手と重なれば今までどおり断る（`refused`）。
   扉の処理の期限（5 秒）が過ぎていたら保存せず何も返さない（片側だけの登録を作らない。相手がやり直せば 3 で受け取る）。
   扉の関数は `applyMu` を取らない（反映は後で頼む）。待つのは状態の短い書き込みだけ。
- 扉を閉じたあと（公開モード OFF・全体が無効・孤立中）に関数まで届いた依頼には何も返さない（閉じた扉と同じ）。

#### 4.14.4 アドレスで繋ぐ（管理者）と種

- 内部 API `POST /internal/v1/public/join {"endpoint":"tcp://host:port"}` → 200 `PeerStatus`。
  - 公開モードが OFF なら 409 `public mode is off`、孤立中は 503 `isolated`、全体が無効は 503 `disabled`。
  - `tcp://` でない・`invite.ValidateEndpoint`・`checkEndpointPolicy` を通らない → 400 `invalid endpoint`。
  - 扉に自分のカードを送る（相手が登録済みに見えても、ノード ID は答えを見るまで分からないので必ず先に送る）。
    何も返らない・切られた・時間切れ・つなげない・`AURA`/`AURN` でない答え → 502 `no answer (the peer may not be in public mode)`。
    ホスト名を解決したら送ってはいけない宛先だった（`ErrDestinationNotAllowed`）→ 400 `invalid endpoint`。
    `AURN <理由>` → 409 `peer refused: <理由>`（理由は `invalid`・`full`・`refused`・`busy` だけをそのまま出し、ほかは `refused`）。
    返ったカードが読めない・自分・招待と同じ確かめ（`peerFromInvite`）を通らない → 502 `invalid card`。
  - 返ったカードの相手がすでに登録済みなら、そのまま 200（変えない）。ブロックの一覧にあれば一覧から外して足す（管理者がはっきり選んだので）。
  - 枠（4.14.3 の 4）が空かなければ 409 `too many public peers`。鍵・トンネルのアドレスがほかの相手と重なれば 409（招待の取り込みと同じ文。
    一度もつながっていない自動の相手とは 4.14.3 の 7 と同じく入れ替える）。保存のときに扉が閉じていれば、上の 409・503 と同じ。
  - 接続先は、つないだ接続先を先頭に、カードの接続先（形と `checkEndpointPolicy` を通るものだけ）を 4 つまで。
  - 足し方は 4.14.3 の 7 と同じ（`introduced_by: ""`）。
- 種：`AURORA_PUBLIC_SEEDS`（カンマ区切り、`tcp://` だけ、8 つまで。形が違えば起動しない）。公開モードが ON・全体が有効・
  孤立していないで、オンラインの自動の相手が 1 つも無いとき、起動（か ON にした・全体を有効に戻した・孤立を解いた。扉を開けたとき）10 秒後と、
  その後 10 分ごとに、種へ順にアドレスで繋ぐのと同じことをする（誤りはログだけ）。ただし種は**ブロックの一覧にある鯖と、
  最近消した（4.14.7。1 時間）鯖を足さない**（管理者が消した鯖・掃除で消した鯖を、オンラインの自動の相手が無いたびに足し直さないように。
  ブロックの一覧から外すのは管理者の操作だけ。管理者のアドレスで繋ぐはどちらでも足す）。
  種は起動時に、IP で書いたものが送るときに断る宛先（ループバック・未指定・マルチキャスト・リンクローカル）でないことも確かめる。

#### 4.14.5 紹介（PEX）

- 相手向けの API `GET /aurora/v1/public/peers` → `protocol.PublicPeers`：
  `{"self":"<こちらのカード>","cards":["<カード>",...]}`（`cards` は 32 件まで、全体 256 KiB まで（`Route.MaxBytes()`）。`KindPublicPeers`）。
  edge が自分で答える（core には取り次がない）。公開モードが OFF なら 403（点数なし）。
  `cards` に入れるのは、こちらの相手のうち有効・未隔離・オンラインで、相手が公開モード（`remote_public`）で、相手のカードを
  覚えていて期限まで 1 時間以上あり、依頼してきた相手でないもの（最後の心拍の新しい順）。
- 相手が公開モードかは、心拍（`protocol.Signal.Public`）と hello（`protocol.Hello.Public`）の `public` で知る（メモリだけ。`remote_public`）。
  古い版の相手は送らない（＝ false）ので、古い版の相手には紹介を頼まない。
- 紹介の回り（公開モードが ON・全体が有効・孤立していないとき）：起動（か ON にした）5 秒後と、その後 `AURORA_PUBLIC_EXCHANGE`
  （既定 5 分、10 秒〜1 時間）ごとに、オンラインで `remote_public` の相手（招待・自動どちらでも）全員へ、4 本ずつ並行、各 10 秒まで、
  `GET /aurora/v1/public/peers` を送る。
  - 送る側の上限（4.4：429 の待ち・同時の数・回数・本文を溜める枠）は取り次ぎと同じものを使う。応答の状態の扱いも取り次ぎと同じ
    （403・404・429・503 などの 4xx・5xx は点数にしない。1xx・200 以外の 2xx・3xx は `bad_status`。256 KiB を超えれば `oversize_response`、
    `DecodePublicPeers` の誤りは `invalid_response`）。
  - `self` は `ParseCard` が通り、ノード ID がその相手と同じこと（違えば `invalid_response`）。通ればそのカードを覚える（メモリ）。
    `self` の時刻だけの誤り（期限切れ・発行が 5 分より先）は点数にせず、その相手の `cards` を見ない（カードに書かれた発行時刻で
    読み直して通れば形と署名は正しい。時計のずれた正しい鯖を隔離しないように）。
  - **点数にするのは本文（`DecodePublicPeers`）と `self` の誤りだけ**。`cards` の各件の誤り（形・署名・期限・時計のずれ）は飛ばすだけ
    （ログは Debug。紹介元はほかの鯖のカードを渡しているだけで、版の違う鯖のカードを読めないこともあるので、正しい紹介元を隔離しない）。
    自分・登録済み・ブロックの一覧・最近消した（4.14.7。1 時間）も飛ばす。自動の相手の枠が空いていない・扉が閉じたら止める。
    1 回の回りで新しく足すのは全体で 8 件まで。
  - 足し方：`origin: "public"`、`introduced_by: <教えてくれた相手のノード ID>`、接続先はカードの接続先のうち形と
    `checkEndpointPolicy` を通るもの、ほかは 4.14.3 の 7 と同じ。出来事 `public_added`。
  - 紹介された鯖どうしは、お互いが同じ紹介元から相手のカードを受け取って足すまで（紹介の間隔ほど）ハンドシェイクが通らない。

#### 4.14.6 ブロックの一覧

- `state.json` の `public_blocked`：`[{"node_id","reason","at"}]`（256 件まで。超えたら古いものから落とす）。
- 入る：管理者が自動の相手を消した（理由「管理者が削除」）、隔離した自動の相手を 24 時間後に自動で消した・枠を空けるために
  追い出した（4.14.3 の 4・4.7 の `POST /internal/v1/peers`。理由は隔離の理由）。
- 出る：`DELETE /internal/v1/public/blocked/{node}`（204、無ければ 404）、管理者のアドレスで繋ぐ（4.14.4）。
- 一覧にある鯖は、扉でも紹介でも足さない。招待で足すことはできる（管理者の判断。足したら一覧から外す）。

#### 4.14.7 掃除（edge の 30 秒ごとの見直し。公開モードが ON で扉を開けたあとだけ）

時間は、扉が閉じていたあいだ（公開モード OFF・全体が無効・孤立中。自動の相手はつながれない）を数えない：最後に扉を開けた時刻
（メモリ。`doorOpenedAt`）より前は数えない（ON に戻してすぐ全部を消さないように）。

- 一度もつながっていない（`verified_at` が 0）で、足してから（扉を開けたのがあとならそこから）10 分を過ぎた自動の相手を消す
  （出来事 `public_pruned`）。紹介で足した相手（`introduced_by` あり）なら消したノード ID を 1 時間覚え、紹介と種では足さない
  （扉で来たら足す）。扉で足した相手（`introduced_by` なし。アドレスで繋ぐ・種も）は覚えない（だれでもほかの公開の鯖のカードを
  扉に送って登録させられるので、それが消えるたびにその鯖の紹介を 1 時間止めさせないように）。
- この edge が動いてから・足してから・扉を開けてから（いちばん遅いものから）24 時間続けてオフラインの自動の相手を消す
  （ブロックの一覧には入れない）。
- 隔離して 24 時間（`quarantined_at` から。閉じていたあいだも数えるが、消すのは開いているときだけ）たった自動の相手を消し、
  ブロックの一覧に入れる。隔離中の自動の相手は（一度もつながっていなくても）これだけで扱う
  （先に 1 つ目で消すとブロックの一覧に入らないので）。保存に失敗した（メモリだけの）隔離は時刻が無いので消さない。
- 全体が無効・孤立中は掃除しない。
- 招待の相手は消さない。

#### 4.14.8 自動の相手の守り

- **知らせの票**：自動の相手からの「隔離した」という知らせ（`reports`）は記録（`peer_report`）するが、**自動の隔離の票には数えない**
  （鍵はだれでも作れるので、知らない鯖を 2 つ作って正しい相手を隔離させられないように）。票に数えるのは招待の相手の知らせだけ。
  自動の相手についての知らせは、招待の相手からのものなら今までどおり数える。
- 点数・隔離・相手向けの API の検査・回数の上限は招待の相手と同じ。
- 自動の相手にもこの鯖の公開動画を見せる（`allow_share` が true。全体の「この鯖の動画を見せる」が OFF なら見せない）。
  アプリ（4.13）は既定で見せない・見ない（相手ごとに管理者が ON にできる）。
- 管理者は自動の相手を「残す」（`PATCH ... {"origin":"invite"}`）と招待の相手に変えられる（掃除されず、公開モードと関係なくつながる）。
  招待の相手を自動にはできない。

#### 4.14.9 API・状態の足し算

- 設定：`store.Settings.PublicMode`（`public_mode`、omitempty、既定 false）。`PUT /internal/v1/settings` で変える。
- `Peer`：`origin`（空＝招待、`"public"`＝自動。omitempty）・`introduced_by`（omitempty）。`State`：`public_blocked`（omitempty）。
  どれも OFF・空のあいだは `state.json` が前の版と同じ（前の版の edge に戻せる）。自動の相手が残っている・`public_blocked` が空でない・
  `public_mode` が ON のままだと、前の版の edge は知らない項目で起動しない（戻す前に公開モードを OFF にし、自動の相手を消すか「残す」、
  ブロックの一覧を空にする）。
- `Status` に `"public":{"enabled":bool,"peers":n,"max_peers":32,"seeds":[...],"blocked":[{"node_id","node_id_display","reason","at"}],"last_exchange":0}`
  （`enabled` は公開モードが ON で扉が開いている、`peers` は枠に数える自動の相手（隔離中も数える）の数、`last_exchange` は最後に
  紹介の回りを終えた時刻（Unix 秒。0 はまだ））、`tcp` に `door_requests`・`door_accepted`・`door_refused`・`door_limited`。
- `PeerStatus` に `"origin":"invite"|"public"`・`"introduced_by":"<ノード ID か空>"`・`"remote_public":bool`・`"active":bool`（4.7。
  OFF のあいだの自動の相手は false）。
- `PATCH /internal/v1/peers/{node}` に `"origin":"invite"`（自動 → 招待だけ。ほかの値は 400 `origin can only be set to invite`。
  招待の相手に送っても何も変えずに 200）。「残す」と `introduced_by` も消す（前の版と同じ形に戻せるように）。
- `POST /internal/v1/public/join`・`DELETE /internal/v1/public/blocked/{node}`（どちらも「ほか」の枠）。
- core の管理者向け：`POST /api/aurora/admin/public/join` → `POST /internal/v1/public/join`、
  `DELETE /api/aurora/admin/public/blocked/{node}` → `DELETE /internal/v1/public/blocked/{node}`（`{node}` の形が違えば 404）。
- 出来事の種類：`public_added`・`public_pruned`（どちらも 0 点）。
- 環境変数：`AURORA_PUBLIC_SEEDS`（edge、空）・`AURORA_PUBLIC_EXCHANGE`（edge、`5m`、10 秒〜1 時間。compose には書かない。試験用）。
  compose は edge に `AURORA_PUBLIC_SEEDS: ${AURORA_PUBLIC_SEEDS:-}` を渡す。

#### 4.14.10 画面

- `/admin/aurora` の設定に「自動公開モード」のスイッチ。ON にするときは確認の画面で、招待なしで知らない鯖とつながること・
  この鯖の名前・ノード ID・接続先がだれにでも見えること・公開動画を見せること・自動の相手は 32 まで・扉は TCP の待ち受けだけ、を出す。
- 「アドレスで繋ぐ」（`tcp://host:port` を入れて押す。公開モードが ON のときだけ出す）。
- 相手の表に「自動」の印と紹介元（`introduced_by` の名前か ID の先頭）、自動の相手には「残す」のボタン。
- ブロックの一覧（ノード ID・理由・時刻・「解除」）。
- 誤りのコードの日本語：`public mode is off`・`no answer ...`・`peer refused: full|refused|invalid|busy`・`too many public peers`・
  `invalid endpoint`・`invalid card`・`origin can only be set to invite`。

#### 4.14.11 試験

- 単体：`invite`（カードの作成・読み・招待との取り違え・期限・ファズ）、`tcpbind`（扉の往復・扉が無いときは 0 バイトで切る・
  2 つ目のフレームの扉は切る・送信元と全体の回数・同時の数・DoorRequest の宛先の確かめ）、`protocol`（`public/peers` の経路と
  `DecodePublicPeers`）、`store`（新しい項目の保存と確かめ・OFF のとき前の版と同じ JSON）、`edge`（扉の受け入れの順番・接続先を
  送信元の IP に絞る・枠と追い出し（隔離中も数えて先に追い出す・招待の相手を足すときの追い出し）・鍵の重なりの入れ替え・OFF・孤立の
  あとに足さない・ブロック・紹介（`cards` の誤りは点数にしない）・票に数えない・掃除（閉じていた時間を数えない・扉で足した相手は
  覚えない）・種は最近消した鯖を足さない・OFF で外れる（`active`・`remote_apps` を忘れる）・残す）、`core`（2 つの取り次ぎ・
  `active` が false の相手を一覧・数・`media-auth`・アプリの配信口で見せない）。
- 通し（場面 17。`--only 17` だけでも動く）：B と D と新しいノード E（edge・core・偽の Atomosidea。B・D とは招待を交わさない）。
  扉は攻撃者の `aurora-attack door`（正しいカード・ごみのカード・`--raw` で受け取ったバイトを数える）で叩く。
  - 17a〜c：B・D・E を管理者の設定で公開モードにし（A は OFF のまま）、E が B にアドレスで繋ぐ（200）→ 互いに自動の相手
    （`introduced_by` は空、`remote_public`）としてオンライン。B は E のカードのホスト名の接続先を落とす。B の `door_accepted` が増える。
  - 17d〜f：D は B とつながる（全部を通すときは場面 9 の招待、17 だけのときは D も B にアドレスで繋ぐ）→ B の紹介で D と E が
    互いを `introduced_by` B で足してオンラインになり、E の利用者が D の公開動画（公開のものだけ）を一覧・再生できる。
  - 17g・h：公開モード OFF の A の扉は正しいカードでも 0 バイトで切る（`bad_frames`、`door_requests` は増えない）。B にごみのカードは
    `AURN invalid`（`door_refused`）。
  - 17i：攻撃者の鍵 2 つが扉で E の自動の相手になり（`AURA`）、`aurora-attack serve --report <D>` の心拍で「D を隔離した」と
    知らせ続けても、E（方針 auto・しきい値 2）は知らせを記録するだけで D を隔離しない。
  - 17j・k：B を OFF にすると自動の相手 E を WireGuard から外し（消さない。両側でオフライン）、扉は 0 バイトで切る（招待の相手は
    そのまま）。ON に戻すと E がまたつながる。
  - 17l〜n：B が E を消すとブロックの一覧に入り、E のアドレスで繋ぐは 409 `peer refused: refused`、E の鍵（ボリュームを読み取り専用で
    付けた攻撃者）の扉は `AURN refused`。ブロックを解く（204、2 回目は 404）と E はまた繋げる。
  - 17o：最後に B・D・E の公開モードを OFF に戻す（場面 10 はそのあと）。

### 4.15 チーム（team-service）

動画・アプリに加えて、相手の鯖の**公開チーム**（team-service の `is_public = true`）とその投稿を、この鯖の利用者が読めるようにする。
読むだけ（加入・投稿・申請はできない。相手の鯖の利用者のアカウントは、この鯖には無い）。

#### 4.15.1 見せる範囲と、見せる・見る条件

見せるのは「その鯖にログインしていない人に見えるもの」だけ（core は今までどおり nginx の匿名の公開 API だけを読む）：

| 出す | 出さない |
|---|---|
| 公開チームのトークン（24 文字。URL の識別子）・名前・説明・作った日時・メンバーの数（`member_count`） | 非公開チーム（一覧にも詳細にも出さない。トークンを知っていても 404）。チームの UUID・`created_by`（作った人の利用者 ID）・`auto_approve`・`allow_member_invite` |
| 公開チームの投稿（新しい順に 50 件まで）：ID（UUID）・題・本文（10000 文字まで）・投稿者の表示名・日時 | 投稿者の利用者 ID（`author_id`）・`team_id`。メンバーの一覧（利用者 ID・ロール・参加日時）・加入申請・`/permission`・メール（そもそも team-service は持たない） |

- メンバーは数だけ（team-service の匿名の `GET /api/teams`・`GET /api/teams/{token}` に、公開チームのときだけ `member_count` を足す。
  非公開チームでは出さない）。メンバーの一覧は team-service でもログインが要るので出さない。
- チームの動画（`team_id` のある動画）は出さない（動画の共有は今までどおり公開・チームなしだけ。§5）。

状態（`state.json`）に足す項目（どれも bool、既定 false、`omitempty`。移行・古い版への戻し方は 4.13.1 と同じ）：

| 場所 | 項目 | 意味 |
|---|---|---|
| `Settings` | `teams_view_enabled` | この鯖の利用者が、ほかの鯖のチームを見る（全体） |
| `Settings` | `teams_share_enabled` | この鯖のチームを相手に見せる（全体） |
| `Peer` | `allow_teams_view` | この相手のチームを見る |
| `Peer` | `allow_teams_share` | この相手にこの鯖のチームを見せる |

条件（全部の AND。動画・アプリのスイッチとは独立）：

| こと | 条件 |
|---|---|
| 相手にチームを見せる（相手の依頼に答える・心拍と hello の `teams: true`） | 全体が有効 ∧ 孤立していない ∧ 相手が有効・未隔離 ∧ `teams_share_enabled` ∧ その相手の `allow_teams_share` |
| この鯖の利用者が相手のチームを見る | 全体が有効 ∧ 孤立していない ∧ 相手が有効・未隔離（core は `active` も） ∧ `teams_view_enabled` ∧ その相手の `allow_teams_view` ∧ その相手の `remote_teams` |

`remote_teams`：相手が最後の心拍・hello で `teams: true` を送ってきたか（edge のメモリだけ。扱いは `remote_apps` と同じ：起動時・隔離・無効・削除・
`teams` の無い心拍で false、公開モードを OFF にしたら自動の相手のものを忘れる）。**こちらから相手にチームの依頼を送るのは `remote_teams` が true の
相手だけ**（古い版の相手は `teams` を `unknown_path` の点数にするため）。`ProtocolVersion` は 1 のまま。
招待の取り込み（`POST /internal/v1/peers`）・`PATCH /internal/v1/peers/{node}` に `allow_teams_view`・`allow_teams_share`（省けば false／変えない）、
`PUT /internal/v1/settings` に `teams_view_enabled`・`teams_share_enabled` を足す。`PeerStatus` に `allow_teams_view`・`allow_teams_share`・`remote_teams`、
`Status.settings` に 2 つの項目を足す。

#### 4.15.2 パスと JSON（`protocol/teams.go`）

相手向けの API の `rest` に足す形（`ParsePeerPath`。128 バイトの上限の中）：`teams`・`teams/{token}`・`teams/{token}/posts`。
`{token}` は `^[a-z0-9]{24}$`。`Route.TeamToken`、`Kind` に `KindTeamList`・`KindTeamDetail`・`KindTeamPosts`（`team_list`・`team_detail`・`team_posts`。
`Kind.IsTeam()`）。応答はどれも JSON（`MaxJSONBytes` 1 MiB、`application/json; charset=utf-8`）。

```json
{"teams":[{"token":"abcdefghijklmnopqrstu012","name":"...","description":"...","created_at":"2026-12-16T00:00:00Z","member_count":3}]}
{"token":"...","name":"...","description":"...","created_at":"...","member_count":3}
{"posts":[{"id":"0f0e0d0c-0b0a-4908-8706-050403020100","title":"...","body":"...","author_name":"...","created_at":"..."}]}
```

- `Team.Clean`：トークンの形（違えば誤り）、名前は 255 文字（空は「(無題)」）・説明は 5000 文字（改行あり）を `SanitizeText`、`member_count` は
  0〜1000000 でなければ 0（分からない）、`created_at` は動画と同じ（24 時間より先は一覧から落とし、詳細では今の時刻に直す）。
- `TeamPost.Clean`：ID は UUID の小文字の形（違えば誤り）、題 255 文字（空は「(無題)」）、本文 10000 文字（改行あり。長ければ切る）、
  `author_name` 64 文字、`created_at` は同じ。
- 一覧：チーム 100 件・投稿 50 件まで、重複なし、どれかが誤りなら全体が誤り。`DecodeTeamList`・`DecodeTeamPostList`（要素を 1 つずつ読む）・
  `MarshalTeamList`・`MarshalTeamPostList`（1 MiB に収まらなければ後ろを落とす）。
- `Hello`・`Signal` に `teams`（bool、`omitempty`）を足す。心拍の本文は受け手ごと（`apps` と同じ）。

#### 4.15.3 相手向けの API（edge が答える側）と取り次ぎ（取り込む側）

| メソッドとパス | 応答 | 条件 |
|---|---|---|
| `GET /aurora/v1/teams?q=` | `TeamList`（100 件） | 4.15.1 の見せる条件。違えば 403 `not shared`（点数なし） |
| `GET /aurora/v1/teams/{token}` | `Team` | 同上。公開でなければ 404 |
| `GET /aurora/v1/teams/{token}/posts` | `TeamPostList`（50 件） | 同上。公開でなければ 404 |

- 回数・同時の数・本文を溜める取り次ぎは動画の一覧・詳細と同じ枠。core の export への問い合わせは 15 秒。
  core の応答は取り込む側と同じ決まりで確かめる（だめなら 404。点数にしない）。
- 取り込む側（core からの `GET /internal/v1/fetch/{node}/teams...`）：形が違えば 400 と `core_violation`。`teams_view_enabled`・`allow_teams_view`・
  `remote_teams` のどれかが false なら 403 `{"error":"teams not shared"}`（相手には送らない）。ほかは 4.7 と同じ。時間の上限 8 秒、
  相手の応答は `DecodeTeamList`・`DecodeTeamPostList`・`Team.Clean`（詳細はトークンが依頼と同じ）を通し、だめなら `invalid_response`。

#### 4.15.4 core の export（この鯖のチームを読む）

| メソッドとパス | 中身 |
|---|---|
| `GET /export/v1/teams?q=` | `GET /api/teams`（匿名。公開チームだけを新しい順に返す。件数の上限が無いので配列を 1 件ずつ読み（8 MiB まで）、`is_public == true` をもう一度確かめ、`q`（あれば）を名前・説明に大文字小文字を区別せず含むものだけにし、100 件そろったら読むのをやめる） |
| `GET /export/v1/teams/{token}` | `GET /api/teams/{token}`（匿名。この API は非公開チームも返すので、`is_public == true` でトークンが同じときだけ。ほかは 404） |
| `GET /export/v1/teams/{token}/posts` | 先に詳細で公開を確かめ（`publicCache`。キー `t:<token>`）、`GET /api/teams/{token}/content`（匿名。新しい順。1 件ずつ読み 8 MiB まで、50 件で止める） |

詰め直しは 4.15.1 の「出す」項目だけ（`id`（チームの UUID）・`created_by`・`author_id`・`team_id`・`auto_approve`・`allow_member_invite` は落とす）。

#### 4.15.5 core の利用者向け API（`/api/aurora/`、:8080）

- `GET /api/aurora/status` に `"teams":{"enabled":bool,"peers_online":n}`（`enabled` は全体が有効 ∧ 孤立していない ∧ `teams_view_enabled`）。
- `GET /api/aurora/peers` の各項目に `"teams":bool`（「見る」条件）。チームだけ見てよい相手も一覧に載せる。

| メソッドとパス | 応答 |
|---|---|
| `GET /api/aurora/teams?q=` | `{"teams":[{...Team,"node_id","node_name"}],"errors":[{"node_id","error"}]}`。動画の集め方と同じ（相手の 403 は黙って飛ばす）。`teams.enabled` が false なら `{"teams":[],"errors":[]}` |
| `GET /api/aurora/peers/{node}/teams?q=` | `{"teams":[...同じ項目]}` |
| `GET /api/aurora/peers/{node}/teams/{token}` | `Team` ＋ `node_id`・`node_name` |
| `GET /api/aurora/peers/{node}/teams/{token}/posts` | `{"posts":[TeamPost...]}` |

「見る」条件を満たさなければ 404 `not_found`（edge に送らない）。管理者向け（`/api/aurora/admin/...`）は設定・相手の項目を edge にそのまま渡す。

#### 4.15.6 画面

- `/aurora` に「チーム」のタブ（`teams.enabled` のときだけ）。カードは名前・説明・メンバーの数・鯖の名前。
- `/aurora/<ノード ID>/teams/<トークン>`：チームの名前・説明・メンバーの数・作った日と、投稿の一覧（題・投稿者の表示名・日時・本文）。
  本文は文字としてだけ出す（HTML として解釈しない。改行は保つ）。加入・投稿のボタンは出さない。
- 管理画面：全体の「チームを見る」「チームを見せる」、相手ごとの「チームを見る」「チームを見せる」のスイッチ（どれも既定 OFF）。

#### 4.15.7 試験

- 単体：`protocol/teams_test.go`（パス・Clean・読み書きの上限）、`siteclient/teams_test.go`（非公開・漏らさない項目・件数で止める）、
  `edge/teams_test.go`（見せる・見る条件、`remote_teams`、`core_violation`・`invalid_response`）、`store/teams_test.go`（古い `state.json`）、
  `core` の `TestUserTeams*`・`TestExportTeams*`・`TestTeamsListBudget`、`fakesite/teams_test.go`。
- 通し（場面 18。`--only 1,18` でも動く）：偽の Atomosidea は B に公開チーム 2 つ（投稿 2 件・0 件）と非公開チーム 1 つ（投稿 1 件）を持ち、
  どの応答にも外に出してはいけない項目（`id`・`created_by`・`author_id`・`team_id`・`auto_approve`・`allow_member_invite`・メール）を混ぜる。
  - 18a・b：既定は全部 OFF で何も見えず、B のサイトに `/api/teams` の依頼も来ない。B が見せて A が見ると `remote_teams` が true になる。
  - 18c〜e：A の一覧・`?q=`・詳細・投稿に B の公開チームだけが出て、漏らさない項目が無い。非公開チームはトークンを知っていても 404。
  - 18f・g：B が A への見せるを切る・全体を切る、A が全体の見るを切ると、一覧から消え、詳細は 404/403、B に依頼が届かない。18h で全部 OFF に戻す。

### 4.16 音楽（music-api）

動画・アプリ・チームに加えて、相手の鯖の曲（music-api）を、この鯖の利用者が一覧・再生できるようにする。作りは動画にならう。

#### 4.16.1 見せる範囲と、見せる・見る条件・古い版の相手

- 出すのは「その鯖にログインしていない人に見える（`status = 'public'` ∧ `team_id` なし）曲」で、公開するコンテンツの「音楽」に ✓ が
  付いているときだけ（4.17）。項目は ID・題・アーティスト・説明・投稿日・長さ（秒）・ジャケットの有無。`uploader_id`・`team_id`・`processing_details`・
  `playlist_path`・`cover_path`（ファイル名）・`cover_scanning` は出さない。
- 見せるのは、全体が有効 ∧ 孤立していない ∧ 相手が有効・未隔離 ∧ 音楽のジャンル（`music_share_enabled`。4.17）∧ その相手の
  `allow_share`（相手ごとは動画と同じ）。見るのは動画の「見る」（`allow_view`）∧ `remote_music`。
- `remote_music`：相手が最後の心拍・hello で `music: true` を送ってきたか（edge のメモリだけ。扱いは `remote_apps`・`remote_teams` と同じ：
  起動時・隔離・無効・削除・`music` の無い心拍・孤立の知らせで false、公開モードを OFF にしたら自動の相手のものを忘れる）。
  `music: true` は「音楽の口（`music...`）を持ち、いま相手に音楽を見せている」という印で、見せる条件（上）と同じ値。
- **古い版の相手との互換**：音楽を知らない古い版の edge は `music/...` を `unknown_path`（隔離の点数）にするので、**こちらから相手に音楽の依頼を
  送るのは `remote_music` が true の相手だけ**。古い版は hello・心拍に `music` を付けないので false のまま：取り込む側の edge は
  `GET /internal/v1/fetch/{node}/music...` に 403 `{"error":"music not shared"}` を返し（相手に送らない）、core は集めた一覧
  （`/api/aurora/music`）にその相手を入れず（`errors` にも出さない）、相手ごとの API は 403 `forbidden`。古い版の側は新しい版の
  hello・心拍の `music` を読み飛ばすだけ。`ProtocolVersion` は 1 のまま。
- `PeerStatus` に `remote_music` を足す（core の `/api/aurora/peers` の `music` に使う）。

#### 4.16.2 パスと JSON（`protocol/music.go`）

相手向けの API の `rest` に足す形（`ParsePeerPath`。128 バイトの上限の中）：

| rest | Kind（`String()`） | 応答・上限 |
|---|---|---|
| `music` | `KindMusicList`（`music_list`） | `MusicList`（100 件）、JSON 1 MiB |
| `music/{id}` | `KindMusicDetail`（`music_detail`） | `Music`、JSON 1 MiB |
| `music/{id}/cover` | `KindMusicCover`（`music_cover`） | 画像（JPEG・PNG・WebP・GIF。サムネイルと同じ検査）、5 MiB |
| `music/{id}/hls/playlist.m3u8` | `KindMusicPlaylist`（`music_playlist`） | マスター（`hls.MusicMaster`：URI は `^[0-9]{2,4}k/playlist\.m3u8$` だけ）、256 KiB |
| `music/{id}/hls/{n}k/playlist.m3u8` | `KindMusicPlaylist` | メディア（`hls.Media`。動画と同じ `segment<3〜6 桁>.ts`）、256 KiB |
| `music/{id}/hls/{n}k/segment{NNN}.ts` | `KindMusicSegment`（`music_segment`） | MPEG-TS（動画と同じ検査）、64 MiB |

- `{id}` は `^[a-z0-9]{10}$`（music-api の ID は 16 進 10 文字。nginx の形に合わせる）。HLS のパスは `MusicHLSPathRe`
  `^(playlist\.m3u8|[0-9]{2,4}k/(playlist\.m3u8|segment[0-9]{3,6}\.ts))$`（music-api の `transcode.go`：音質ごとのディレクトリ
  `profileDir` = `"<kbps>k"`（64k・128k・256k）、`segment%03d.ts`、マスターは `#EXT-X-STREAM-INF:BANDWIDTH=..,CODECS="mp4a.40.2"`）。
  動画の画質の名前（`360p`）は通らない（逆も同じ）。`Route.MusicID`・`Route.HLSPath`、`Kind.IsMusic()`。
- 大きさ・時間の上限・帯域（`AURORA_PEER_MAX_BYTES_PER_SEC`）・相手ごとの同時の数（ジャケット・TS は動画の TS・サムネイルと同じ `mediaPool`・`outMedia`）は
  動画と同じ。マスタープレイリストは `Cache-Control: no-cache`、ほかは `private, max-age=300`。

```json
{"music":[{"id":"0a1b2c3d4e","title":"...","artist":"...","description":"...","created_at":"2026-12-16T00:00:00Z","duration_seconds":215.4,"has_cover":true}]}
```

- `Music.Clean`：ID の形（違えば誤り）、題 200 文字（空は「(無題)」）・アーティスト 200 文字・説明 5000 文字（改行あり）を `SanitizeText`、
  `duration_seconds` は 0〜7 日でなければ（NaN・負・無限も）0、`created_at` は動画と同じ（24 時間より先は一覧から落とし、詳細では今に直す）。
- 一覧は 100 件まで・重複なし・どれかが誤りなら全体が誤り。`DecodeMusicList`（要素を 1 つずつ読む）・`MarshalMusicList`（1 MiB に収まらなければ後ろを落とす）。
- `Hello`・`Signal` に `music`（bool、`omitempty`）を足す。心拍の本文は受け手ごと（`apps`・`teams`・`music` の 8 通りを先に作る）。

#### 4.16.3 相手向けの API（edge が答える側）と取り次ぎ（取り込む側）

- 答える側：上の表のパス。見せる条件（4.16.1）を満たさなければ 403 `not shared`（点数なし・core に届かない）。満たせば core の
  `/export/v1/music...` に取り次ぎ、core の応答を取り込む側と同じ決まりで確かめる（だめなら 404。点数にしない）。
- 取り込む側（core からの `GET /internal/v1/fetch/{node}/music...`）：形が違えば 400 と `core_violation`。`allow_view`・`remote_music` のどれかが
  false なら 403（相手に送らない）。相手の応答は `DecodeMusicList`・`Music.Clean`（詳細は ID が依頼と同じ）・`hls.ValidatePlaylist`
  （`hls.MusicKindForPath`）・TS と画像の検査を通し、だめなら `invalid_response`・`oversize_response`。

#### 4.16.4 core の export（この鯖の曲を読む）

| メソッドとパス | 中身 |
|---|---|
| `GET /export/v1/music?q=` | `siteclient.ListMusic`：`GET /api/music?aurora=1&q=`（匿名。新しい順 50 件）を 1 件ずつ読み（2 MiB まで）、`status`・`team_id`・`aurora_share` をもう一度確かめる |
| `GET /export/v1/music/{id}` | `siteclient.PublicMusic`：`GET /api/music/{id}`（匿名。毎回確かめる。`aurora_share` が true でなければ 404） |
| `GET /export/v1/music/{id}/cover` | 先に確かめ（`publicCache`。キー `m:<id>`）、`cover_path` が `/api/music/<同じ id>/cover/<[A-Za-z0-9._-]{1,128}>` なら中身（画像の検査はサムネイルと同じ） |
| `GET /export/v1/music/{id}/hls/{path}` | 先に確かめ、`GET /api/music/{id}/stream/{path}`（nginx → MinIO。ID を知っていれば読めてしまうので必ず先に確かめる）。再生リストは `hls.ValidatePlaylist`、TS は先頭を確かめる |

#### 4.16.5 core の利用者向け API（`/api/aurora/`、:8080）

包み・誤りの形・ノードの項目は動画と同じ（曲の項目は `Music` ＋ `node_id`・`node_name`）。

| メソッドとパス | 応答 |
|---|---|
| `GET /api/aurora/music?q=` | `{"music":[{...Music,"node_id","node_name"}],"errors":[{"node_id","error"}]}`。動画の集め方と同じ（`aggSlots`・`listFlights`・`listBudget` を分け合い、?q= なしは 5 秒覚える。200 件。相手の 403 は黙って飛ばす）。全体が無効・孤立中なら `{"music":[],"errors":[]}` |
| `GET /api/aurora/peers/{node}/music?q=` | `{"music":[...同じ項目]}` |
| `GET /api/aurora/peers/{node}/music/{id}` | `Music` ＋ `node_id`・`node_name` |
| `GET /api/aurora/peers/{node}/music/{id}/cover` | 画像（動画のサムネイルと同じ検査・ヘッダー） |
| `GET /api/aurora/peers/{node}/music/{id}/hls/{path}` | 再生リスト・TS（動画の HLS と同じ検査・ヘッダー） |

- 相手ごとの API は、見る条件（4.16.1）を満たさなければ 403 `forbidden`（edge に送らない）、知らない相手は 404。
- `GET /api/aurora/peers` の各項目に `"music":bool`（見る条件）。
- `GET /api/aurora/status` に `"music":{"enabled":bool,"peers_online":n}`（`enabled` は全体が有効 ∧ 孤立していない、`peers_online` は
  オンラインで見る条件を満たす相手＝`remote_music` を知らせてきた相手の数）。トップページはこれが 0 なら音楽を問い合わせない。
- ジャケット・HLS は動画と同じく nginx の `auth_request /api/aurora/media-auth` で守る（`mediaURIRe` に `music/{id}/(hls/|cover$)` を足し、
  条件は 4.16.1 の「見る」）。nginx は動画と同じ location に曲を足し、再生リストはどれも覚えない（4.17.2）。
- メモリの見積もり：`musicListReserve`（約 2.2 MiB）を `listFlightReserve` の最大に入れ、集めた一覧の 1 件は `aggMusicItemMaxJSON`（40 KiB）。

#### 4.16.6 試験

- 単体：`protocol/music_test.go`（パス・Clean・読み書き・hello と心拍の `music`）、`hls/music_test.go`（音楽のマスター・メディア）、
  `siteclient/share_test.go`（`ListMusic`・`PublicMusic`・ジャケットと HLS のパス）、`edge/music_test.go`（見せる条件・`remote_music`・
  古い版の相手に送らない・中身の検査）、`core/share_test.go`（export の形・利用者 API・media-auth・古い版の相手・メモリの見積もり）。
- 通し（場面 19。`--only 1,19` でも動く）：偽の Atomosidea（B）は曲を 4 つ持つ（公開 2 つ・非公開・チーム）。
  HLS は music-api と同じ 64k・128k の形で、中身は本物の音（`fakesite/tone/`。8 秒・32 kbps のトーン。ブラウザで鳴らせる）。
  - 19h：A の相手ごと・すべての鯖の一覧は公開の 2 曲だけ（新しい順、`?q=` はアーティストにも当たる）。`/api/aurora/peers` の B は
    `music: true`。中の項目（`uploader_id`・`cover_path`・`aurora_share` など）は出ない。
  - 19i：詳細の項目、ジャケット（JPEG・同じバイト。ジャケットの無い曲は 404）、HLS（マスター → `64k/playlist.m3u8` → セグメントが同じバイト）。
  - 19j：非公開・チームの曲は ID を知っていても詳細・ジャケット・HLS が 404。形の違う ID・音質のパスは 404/400。
    B の偽の Atomosidea に届く `/api/music` には Cookie・Authorization が無い。
  - 19k：B が音楽のジャンルを切ると `remote_music` が false、相手ごとは 403/404、すべての鯖の一覧から消える（errors は空）。動画は見えたまま。

### 4.17 公開するコンテンツ（ジャンルの ✓）

#### 4.17.1 ジャンルで決める

ほかの鯖に何を見せるかは、管理画面（`/admin/aurora` の設定）の表「公開するコンテンツ」で、ジャンルごとに ✓ で決める。
✓ を付けたジャンルの「ログインしていない人に見える」作品（公開・チームなし・リンク限定でない。チームは公開チーム）をすべて見せる。
作品ごと・チームごとには選ばない。

| ジャンル | edge の設定（`PUT /internal/v1/settings`・状態の `settings`） | 相手ごと |
|---|---|---|
| 動画 | `share_enabled` | `allow_share` |
| 音楽 | `music_share_enabled` | `allow_share` |
| ゲーム | `apps_share_enabled` | `allow_apps_share` |
| 静的サイト | `sites_share_enabled` | `allow_apps_share` |
| チーム | `teams_share_enabled` | `allow_teams_share` |

- 前の版では、音楽は動画と、静的サイトはゲームと 1 つの切り替えだった。前の版の `state.json`（`music_share_enabled`・`sites_share_enabled`
  が無い）は今の値を引き継ぎ（動画が ON なら音楽も ON）、送られるまでは動画・ゲームの値に従う（前の版の画面・API で動画・ゲームだけを
  変えると一緒に変わる）。画面は保存のたびに 2 つとも送るので、それからは別々。状態にはいつも 5 つとも載る（画面は 2 つが無ければ古い edge
  として、音楽・静的サイトを動画・ゲームと同じ値で見せ、変えさせない）。
- 切ったジャンルへの相手の依頼は 403（点数なし）。hello・心拍の `apps` はゲームか静的サイトのどちらかを見せていれば true（見る側は
  見せていないほうの一覧を 403 で受け、黙って飛ばす）、`music` は音楽のジャンルに従う。
- 作品ごとの印（`aurora_share` の列と `PUT /api/my/aurora-share`・`PATCH /api/teams/{token}` の `aurora_share`。前の版で足したもの）は
  DB と API に残すが、Aurora-Link は**見ない**：siteclient は一覧に `?aurora=1` を付けず、各項目の `aurora_share` も確かめない
  （`IsPublic()`・`SiteTeam.Shared()` は公開かどうかだけ）。画面から印の ✓ は外した。

#### 4.17.2 外したらすぐ見えなくなる（キャッシュの長さ）

ジャンルの ✓ を外して（または作品を非公開にして）から、相手の鯖で一覧・詳細・HLS が見えなくなるまで **10 秒以内** になるよう、
覚える長さを決める（ジャンルを切ったときは edge が次の依頼から 403 を返すので、実際はもっと早い）：

| どこ | 覚えるもの | 長さ |
|---|---|---|
| 見せる側の core（export） | 一覧・詳細 | 覚えない（毎回サイトに聞く） |
| 見せる側の core（`publicCache`） | HLS・サムネイル・ジャケット・アプリのファイル・チームの投稿の前の確認 | 公開・非公開とも 5 秒（前は 60 秒・10 秒） |
| 見る側の core（`listFlights`） | 集めた一覧（?q= なし） | 5 秒（前から） |
| 見る側の edge | なし | — |
| 見る側の nginx | 再生リスト（動画・曲のマスターと画質・音質ごと） | 覚えない（前は画質ごとを 2 分） |
| 見る側の nginx | TS・サムネイル・ジャケット | 200 を 5 秒（前は 2 分）、404 を 10 秒 |
| 見る側の nginx | アプリのファイル | 10 分（変えない。4.13.9） |
| ブラウザー | HLS・画像 | `private, max-age=300`（変えない。消せない） |

- 一覧：外したあとの次の一覧から消える（見る側の core の 5 秒まで）。詳細：すぐ 404。HLS：再生リストは見せる側の 5 秒まで、
  TS・サムネイル・ジャケットは見る側の nginx の 5 秒を足して 10 秒まで。
- 負荷との兼ね合い：`publicCache` を 5 秒にしたので、相手が再生しているあいだ、1 つの作品につき 5 秒に 1 回この鯖の詳細の API
  （nginx → video-worker など。軽い 1 行の SELECT）に問い合わせる（前は 60 秒に 1 回）。見る側の nginx は同じ TS を 5 秒しか覚えない
  ので、同じ動画を何人もが少しずつずらして見ると、そのぶん相手の鯖へトンネル越しに取りに行く（同時に開いたものは
  `proxy_cache_lock` で 1 本にまとめる）。再生リストは小さく、1 回の再生で数回しか読まないので、覚えなくても負荷はほとんど変わらない。
  帯域・同時の数の上限（`AURORA_PEER_MAX_BYTES_PER_SEC`・`mediaPool`）はそのまま効く。
- 試験：単体は `edge/genres_test.go`（`TestGenreSettingsSplit`：前の版の値の引き継ぎと、送ってからは別々、`TestGenreSharePerKind`：ジャンルごとの 403 と
  hello の `apps`・`music`）、`core/share_test.go`（`TestExportIgnoresAuroraShare`：印の無い作品・チームも出す、`?aurora=` を送らない）、
  `siteclient/share_test.go`。通しは場面 19：
  - 19a：B が 5 つのジャンルを公開し、状態に `music_share_enabled`・`sites_share_enabled` が載る。
  - 19b：偽の Atomosidea の試験だけの入口 `GET /_test/aurora-share?kind=…&slot=…&on=0|1`（ループバックだけ）で印を外しても、A から見えたまま。
  - 19c〜19g：動画・音楽・ゲーム・静的サイト・チームのそれぞれを切ると、そのジャンルだけが 10 秒ほど（測って 12.5 秒まで）で A から消え、
    ほかのジャンルは見えたまま。戻すとまた見える。
  - 19l：最後に印と設定を始めの値に戻す。

## 5. 既知の制限

- **チーム：非公開にした・ジャンルを切ったチームが数秒見える**：export の公開の確認（`t:<トークン>`）は 5 秒、見る側の core の集めた一覧は 5 秒覚える
  （4.17.2）。外してから 10 秒ほどは、相手の鯖の利用者がその投稿を読めることがある（一覧と詳細は 5 秒）。
- **チーム：本文に書かれた個人情報は消さない**：team-service が持たない個人情報（メールなど）は出さないが、利用者が公開チームの
  説明・投稿の本文に書いたメールアドレスなどは、この鯖でログインしていない人に見えるのと同じく相手にも見える。
- **チーム：投稿は新しい 50 件まで・チームの動画は出さない**：それより古い投稿、チームに属する動画（`team_id` のある動画）は相手から見えない。
- **nginx の IP ごとの上限を core が全部で分け合う**：core の匿名の依頼（相手の鯖のための一覧・詳細・HLS）は、この鯖の nginx から見て
  全部 core の 1 つの IP から来る。`req_ip`（200 回/秒）・`req_static`（100 回/秒）・`req_api`（Authorization がないので IP ごとの 30 回/秒）・
  `conn_ip` に当たると、export は 503 `busy` を返す（相手の edge は点数にしない）。相手の利用者には「混み合っています」と出る。
- **非公開にした動画・曲が数秒見える**：export の公開の確認は 5 秒覚える。見る側の nginx は配信（TS・サムネイル・ジャケット）の
  200 を 5 秒覚え（再生リストは覚えない）、ブラウザーにも `private, max-age=300` を返す。外してから 10 秒ほどは、相手の鯖で新しく
  再生を始められることがあり、すでに再生リストを読んだブラウザーは自分で覚えた分を再生し続けられる（隔離・孤立化・停止・
  「見る」を切ったときは nginx の auth_request で 3 秒ほどで止まるが、ブラウザーがすでに持っているものは消せない。4.17.2）。
- **配信のたびに core に問い合わせる**：nginx は配信（キャッシュにあるものも）のたびに auth_request で core に聞く。core は edge の状態を
  3 秒覚えるので edge への問い合わせは増えないが、core が落ちているとキャッシュにあるものも 500 になる。
- **管理者の確認の上限は接続元ごと（と core 全体）**：1 つの接続元のごみのトークンでは、ほかの接続元の管理者は締め出されない。
  ただし Tailscale 経由のように全員が同じ IP に見える間は、接続元ごとの上限（core の 1 秒 2 回、nginx の 1 秒 5 回）を攻撃者と
  管理者で分け合うので、攻撃中は新しくログインした管理者（まだ確かめたことのないトークン、core の再起動のあとも同じ）が 429 を
  受けることがある（確かめたことのあるトークンは 12 時間、core の上限には掛からない。nginx の 1 秒 5 回は掛かる）。
  多くの IP を持つ攻撃者は core 全体の 1 秒 20 回を埋められる（同じく、確かめたことのあるトークンは通る）。トークンの形（JWT）は
  見ない（形はだれでも作れるので、上限の代わりにならない）。nginx の `auth_request` で管理者を確かめて core にトークンを
  渡さない形にはしていない（管理者向けの API では、core は管理者のトークンを受け取る）。
- **Landlock は新しいカーネルが要る**：Linux 5.13 以上で Landlock が有効なこと（Ubuntu 22.04 以降の既定は有効）。無ければ
  edge・core は起動しない（`AURORA_LANDLOCK=best-effort` なら警告を出して Landlock なしで動き、`selfcheck` は `ok:false`）。
  Landlock はファイルの実行・書き込みだけを絞り、読むこと・ネットワーク（TCP の bind・connect）は絞らない。
  サーバー本体（PID 1）に掛かっていることは外から確かめられないので、`selfcheck` は同じものを子に掛けて確かめる
  （`required` ならサーバーは掛けられなければ起動しない）。
- **知らせで隔離した相手の解除**：管理者が解除すると、解除より前の日付の知らせではもう隔離しない。ただし知らせてきた鯖がその相手を
  解除して**また**隔離すれば（新しい日付の知らせ）、もう一度隔離される。知らせの `at` は送り手が書くので、悪い鯖が今の時刻で
  知らせ続けることはできる（数えるのは今つないでいる別々の鯖だけで、`alert_threshold` 以上が要る）。
- **Safari・iOS（MSE なし）の再生は Cookie が付く**：hls.js が使えないブラウザーは HLS をブラウザーそのものが読むので、
  同じオリジンの Cookie は付く（Authorization は付かない。nginx は `/api/aurora/` の Cookie を core に渡さない）。fetch の無い
  ブラウザーの hls.js（XHR）も同じ。
- **`protocol.SanitizeText` が消さない見えない文字がある**：制御文字・方向の制御・U+200B・U+FEFF は消すが、ほかの書式文字
  （U+00AD・U+2060〜2064・タグ文字など）は残る。画面は文字としてだけ出す。
- **seccomp は x86_64 と runc v1.3.5 でだけ確かめた**：aarch64 は同じ名前で通る想定だが試していない。Docker・runc を上げると、
  seccomp を掛けたあとに使うシステムコールが変わって起動しなくなることがある（`seccomp/README.md` の手順で確かめ直す）。
- **本番の compose は `config -q` でしか確かめていない**：`ipc: none` と /dev/mqueue の覆いは通し試験の compose で同じ設定を確かめたが、
  本番の `docker-compose.yml` そのものでは動かしていない。最初に `COMPOSE_PROFILES=aurora` で上げたら、edge と core で `selfcheck` を流す。
- **招待の接続先のホスト名は取り込みでは確かめない**：IP で書いたループバック・未指定・マルチキャスト・リンクローカルは取り込みで 400 に
  するが、ホスト名（`tcp://localhost` など）は名前を引く時に変わりうるので送るときにだけ断る（つながらない相手が残る）。
- **起動の直後**：保存した状態が「無効」か「孤立中」でも、edge が読んで閉じるまでの数ミリ秒はポートが開いている（相手はまだ載せていないので
  ハンドシェイクは通らない）。閉じられなければ edge は止まる（再起動させる）。
- **同時に登録し合うと最初のハンドシェイクがぶつかる**：WireGuard のふつうの動きで、最初につながるまで 5 秒ほど余計にかかる。
- **TCP の AuthTimeout の数**：4.3 の補足のとおり、正しい相手でも `AuthTimeouts` が少しずつ増えることがある。
- **外した相手の古い TCP の接続**：相手を外したときにすぐ切るのは、device がその相手に今使っている接続だけ。同じ相手が前に
  開いて認証した別の接続（ローミングで使わなくなったもの）は、300 秒（`SendIdleTimeout`）で切れるまで残る。そのあいだ相手が
  送るフレームは device が捨てる（接続ごとに 20000 件/秒まで）。
- **TCP の未認証の枠の追い出し**：未認証の接続を 1 往復（正しい相手のハンドシェイクにかかる時間）のあいだに 64 本以上開ける
  攻撃者には、正しい相手のつなぎかけが追い出されることがある（相手は次の送信でつなぎ直す）。送信元ごとの上限（8）があるので、
  少なくとも 8 つの送信元が要る。UDP には同じ形の上限はなく、WireGuard そのものの cookie の仕組みに任せている。
- **鍵を持つ相手のフレームの量**：認証した相手（登録した鯖）が小さなフレームを流すと、接続ごとに 20000 件/秒までは device が
  処理する。全体の上限は設けていない（device の受信の待ち行列が詰まれば、全部の接続の読み取りが待つ）。悪い相手は監視の点数・
  隔離で外す（外すと接続も切れる）。
- **IPv6 で待ち受けない**：既定では IPv4 にだけ公開する（4.11）。IPv6 しか無い相手は、この鯖が `enable_ipv6` か
  `userland-proxy: false` にしないとつなげない。
- **出来事はメモリだけ・外へは知らせない**：edge の出来事はメモリ（重い種類 200 件・ほか 500 件）だけで、再起動で消える。
  隔離・孤立化を Discord などに知らせる仕組みは無い（core は外へ出られない）ので、管理者が管理画面の出来事の記録か edge のログを
  見るまで気づかない。
- **点数はメモリだけ**：監視の点数・知らせの票は再起動で消える（隔離そのものは `state.json` に残る）。
- **WireGuard の鍵を持っていることは確かめない**：招待の WireGuard の公開鍵は Ed25519 の署名で守られるが、その鍵の秘密鍵を持つことは
  確かめない。悪い鯖が他人の WireGuard の鍵を載せた招待を先に取り込ませると、本物の招待は「tunnel address collides」で断られる。
  ぶつかった相手が一度もつながっていなければ（`verified_at` が 0）その名前を出して消すよう案内し、画面は inspect で
  ノード ID を相手と確かめさせるが、仕組みとして防いではいない。
- **知らせの印からノード ID を当てられる**：`reports` の印は対象のノード ID を鍵にした HMAC なので、ノード ID の候補を持つ鯖
  （同じ相手につながっている鯖）は照らし合わせられる。知らない鯖の ID を一覧から読まれないようにするだけのもの。
- **集めた一覧（`/api/aurora/videos`）は `?q=` なしだけを 5 秒しか覚えない**：`?q=` の付いた一覧は同時の同じ問い合わせを
  まとめるだけなので、`?q=` を替えれば利用者が開くたびに全部の相手に問い合わせる。edge の送る側の上限で相手には迷惑をかけないが、
  上限に当たった相手は `errors` に出る。メモリを守るため、集めた一覧は core 全体で同時に 4 本までで、相手ごとの一覧の枠
  （`listBudget`）が埋まっていればその相手は `busy` になる。匿名の利用者が依頼を重ねれば、ほかの利用者の集めた一覧は 503 `busy`
  や一部の相手が `busy` になりうる（メモリと引き換えの、集めた一覧の止まりやすさ。相手 1 つの一覧と再生は別の枠で止まらない）。
- **集めた一覧の先頭は相手が決められる**：`created_at` は相手が書くので（24 時間先まで）、今の時刻を書き続ける相手の動画は、
  その相手の取り分（少なくとも 200 ÷ 相手の数）の中では一覧の先頭に並ぶ。ほかの相手の動画を押し出すことはできない（4.8）。
  並びを相手ごとの順番（交互）にはしていない（新しい順に見せるため）。
- **5 MiB を超えるサムネイルは共有しない**：core が 404 にする（大きなサムネイルの動画は相手の画面で画像なしになる）。
  上限を 1 MiB に下げることはしていない（サムネイルは流すので大きさはメモリに効かない。上限を変えると版の違う鯖どうしで
  `oversize_response` の点数になる）。Content-Length を返さないサイトで 5 MiB を超えたときは、404 でなく接続を切る。
- **送る側の上限は相手ごと**：相手の数だけ取り次ぎの枠（全体 256）を分け合う。相手がとても多いと、全体の枠に先に当たる。
- **ログの段階は変えられない**：相手向け・内部 API の HTTP サーバーの誤り（TLS の失敗など）は Debug なので見えない。

自動公開モード（4.14）：
- **知らない鯖とつながる**：公開モードの鯖どうしは、招待のときのように管理者がノード ID を確かめない。鍵はだれでも作れるので、
  悪い鯖も自動の相手になれる（32 まで。点数・隔離・相手向けの API の検査は招待の相手と同じ）。鍵を替えながら何度も来る相手を
  ブロックの一覧で止めることはできない（扉は送信元ごとに 10 秒に 1 回まで、自動の相手は隔離中も含めて 32 まで）。多くの送信元を持つ
  攻撃者は 32 の枠を埋め続けられ、そのあいだ正しい公開の鯖は扉で `full` になることがある（招待の相手の枠は埋められない。
  招待の相手を足せば自動の相手が追い出される）。
- **他人の WireGuard の鍵で先に登録できる**：カードの WireGuard の鍵は秘密鍵を持つことを確かめないので、攻撃者は自分の Ed25519 の鍵で
  署名した、他人 X の WireGuard の鍵を載せたカードを扉に送れる。一度もつながっていない自動の相手どうしの重なりは新しく来たほうに
  入れ替える（4.14.3 の 7）ので、攻撃者と X は扉に来るたびに入れ替わり合える（ping-pong）。X が先に mTLS まで通れば（`verified_at`
  が付けば）もう入れ替わらず、攻撃者のカードは断る。攻撃者が先につながることはできない（X の秘密鍵が無いのでハンドシェイクが
  通らない）。招待の相手との重なりは入れ替えない（4.7・下の「WireGuard の鍵を持っていることは確かめない」）。
- **扉で足した相手は掃除しても覚えない**：消した直後に同じ鯖が扉で来れば足し直す（10 分ごとに消しては足すことがある）。代わりに、
  ほかの公開の鯖のカードを扉に送り直して、その鯖の紹介を止めさせることはできない。
- **公開の鯖であることが分かる**：公開モードのあいだ、TCP の待ち受けは `AURJ` の依頼にこちらのカード（名前・ノード ID・WireGuard の
  公開鍵・接続先）を返すので、ポートを調べれば Aurora-Link の鯖と分かる（UDP は今までどおり何も答えない）。カードは紹介でも広がる。
- **帯域**：自動の相手にも公開動画を見せる（相手ごとに 8 MiB/s まで、32 の相手で最大 256 MiB/s）。回線が細ければ「この鯖の動画を
  見せる」を切るか、相手ごとの「見せる」を切る。
- **紹介で知った接続先へ送る**：紹介で足した相手の接続先はカードの持ち主が書いたもの（扉で来た相手のような送信元の IP の絞りは無い）。
  ループバック・リンクローカルなどは今までどおり送らないが、プライベートのアドレス（192.168.x.x など）へは WireGuard の
  ハンドシェイク（中身は選べない 148 バイト）を送りうる。
- **紹介の偏り**：紹介する相手を選ぶのは紹介元なので、悪い紹介元は悪い鯖ばかりを紹介できる（自動の相手の枠を埋める）。
  つながらない相手は 10 分で消え、隔離した相手は 24 時間でブロックの一覧に入る。
- **自動の相手の知らせは票にならない**：そのため、自動の相手だけでつながっている鯖では、ほかの鯖の知らせによる自動の隔離は起きない
  （自分で点数を付けて隔離するのは同じ）。
- **時計**：カードの期限は 24 時間で、発行時刻の未来のずれは 5 分まで。時計が大きくずれた鯖のカードは受け取られない。

ゲーム・静的サイト（4.13）：
- **相手のアプリは自分のオリジンの中では何でもできる**：HTML・JavaScript の中身は確かめられない。偽のログイン画面を出す・
  この鯖の名前をかたる・利用者が入力したものを自分のオリジンに保存する、はできる。iframe の中では sandbox でこの画面を
  替えられず、ポップアップ・ダイアログも出せず、自分の枠をよそへ移すこともできない（画面の `frame-src` はそのアプリのオリジン 1 つ）。
  画面は注意書きを出すだけで、仕組みとして見分けさせることはできない。
- **入力したものや利用者の IP は外へ出うる（ブラウザーによる）**：CSP の `connect-src` などは WebRTC（`RTCPeerConnection` の STUN・TURN・
  データチャネル）・`<link rel=dns-prefetch>`・`preconnect` を止めない。アプリは自分の TURN サーバーのユーザー名や DNS の名前に
  入力したものを載せて送れ、STUN で利用者の本当の IP（この鯖が取り次ぐので、ほかでは相手に見えないもの）を知れる。
  Chrome 152 以降は `Connection-Allowlist: (response-origin)` がこれらと、新しいタブで開いたときのよそへの移動も止める。CSP の
  `webrtc 'block'` は守るブラウザーがまだ無い（守るようになれば効く）。**Firefox・Safari（iOS のどのブラウザーも）では止まらない**。
  `X-DNS-Prefetch-Control: off` は自動の先読みだけ。新しいタブで開けば（`Connection-Allowlist` の無いブラウザーでは）ページそのものを
  別のサイトへ移せる（移動は CSP で止められない）。
- **新しいタブで開いたアプリは、画面の守りの外**：iframe の sandbox は掛からない（`frame-src` も関係ない）。その代わり、どこからでも
  開けるふつうのページと同じで、この鯖の画面とは別のサイトのまま（アプリの `Cross-Origin-Opener-Policy: same-origin` と `noopener` で開いた側と切り離す）。
- **nip.io などを使うとき（`AURORA_APPS_ALLOW_PUBLIC_WILDCARD_DNS=true`）**：既定では断る（4.13.1）。使うと次を受け入れることになる。
  - 第三者の DNS に頼る：nip.io が止まればアプリは開けない。nip.io の持ち主や経路の途中の人が名前を別の IP に向ければ、iframe に
    別の中身を出せる（ただしそれも nip.io の、この鯖とは別のサイトの中だけ）。
  - 配信先のドメインの下の名前（`1-2-3-4.172-16-2-109.nip.io` など）を、だれでも好きな IP に向けられる。画面の `frame-src` は
    アプリのページでそのアプリのオリジン 1 つだけにした（ワイルドカードにすると、枠の中のアプリがその名前の攻撃者のサーバーへ
    自分の枠を移し、CSP の外に出られた）ので、枠の中からは行けない。新しいタブで開いたアプリ・ほかのどのサイトからでも行けるのは同じ。
  - nip.io は PSL に載っていないので、登録可能なドメインは `nip.io` そのもの：世界中の nip.io の名前とアプリが同じサイト。
    だれでも `Domain=nip.io` の Cookie を置け、アプリに送られる（次の Cookie の項）。
- **画面が sslip.io にあること（`APP_URL=http://172-16-2-109.sslip.io:3001`）**：Aurora-Link とは別の、今の Deskmini の VM の構成の弱さ。
  sslip.io も PSL に載っていないので、`1-2-3-4.sslip.io` のような**だれのサーバーでも**この鯖の画面と同じサイトになる。そうした名前の
  ページは `Domain=172-16-2-109.sslip.io`・`Domain=sslip.io` の Cookie を置け（Cookie の詰め込みで画面を 400 にする・`atm_refresh` を
  差し替える）、`SameSite=Strict` の Cookie も画面への依頼に付く。画面の `frame-src`（`*.$host`）と `frame-ancestors 'none'` で、アプリ・
  この鯖の利用者のサイトの枠からそこへ移ること・画面を枠に入れることは止めたが、ふつうのリンクで開いたページからは防げない。
  画面と `STATIC_SITE_DOMAIN` を自分のドメインに移すのが本当の直し方。
  本物のドメインに替えるときは `AURORA_APPS_ORIGIN` を替えるだけ（この鯖の画面とは**登録可能なドメインが違う**ものにする。
  同じドメインのサブドメインにすると、アプリがこの鯖の画面と同じサイトになり、同じサイトの Cookie（`atm_refresh` は
  `SameSite=Strict` でも同じサイトなら送られる）などで攻められる）。
- **PSL は確かめられない**：core と起動スクリプトが確かめるのは「同じ名前・その下・その上でない」ことと、知っている「名前の中の IP を
  引く DNS」でないことだけ。`app.example.jp` と `apps.example.jp` のような、同じ登録可能なドメインの別の名前は見分けられない（管理者が選ぶ）。
  一覧に無い同じ仕組みの DNS（ダッシュの IPv4 のラベルも無いもの）も見分けられない。
- **HTTP**：今は HTTP なので、経路の途中でアプリの中身を書き換えられる（この鯖の画面も同じ）。HTTPS にするときは
  `AURORA_APPS_ORIGIN` を `https://` にし、ワイルドカードの証明書を前に置く。HTTPS のオリジンでは Service Worker が使えるようになるが、
  登録・更新の依頼（`Service-Worker: script`）は nginx と core が 403 にする（4.13.8・4.13.9）ので登録できない。HTTP の今は登録が
  そもそもできない。
- **アプリどうしは同じサイト**：オリジンはアプリごとに違う（localStorage・IndexedDB・`'self'` は分かれる）が、全部が同じ登録可能な
  ドメインの下なので、あるアプリが `Domain=<ドメイン>` の Cookie を置けば、ほかのアプリにも送られる（Cookie を使うアプリの状態を
  ほかの鯖のアプリが書き換えうる）。この鯖も nginx も、そのドメインで Cookie を使わない・渡さない。
- **Cookie の詰め込みでアプリ全部が開けなくなる**：あるアプリ（どの鯖のものでも。nip.io などなら世界中のどの nip.io のページでも）が
  `Domain=<配信先のドメイン>`（nip.io なら `Domain=nip.io` も）に大きな Cookie を 10 個ほど置くと、その利用者のブラウザーからアプリの
  ホストへの依頼は Cookie のヘッダーが nginx の上限（`large_client_header_buffers` の既定 8 KiB）を超え、どのアプリも 400 になる
  （nginx は Cookie を core に渡さないが、読むことはする）。iframe の中で置けるかはブラウザーによる（Firefox は置ける）が、
  新しいタブで開けばどのブラウザーでも置ける。期限まで（1 年など）続き、利用者が手でそのドメインの Cookie を消すまで直らない。
  HTTP なので `Clear-Site-Data` も効かない。この鯖の画面（別のサイト）には影響しない。直すには、配信先のドメインを Public Suffix List
  の private の部に載せる（アプリのラベルごとに別のサイトになり、ほかのアプリのドメインに Cookie を置けない）。HTTPS にしたら、
  アプリのホストの 400 に `Clear-Site-Data: "cookies"` を付けることも考えられる（今はしていない）。
- **アプリの中から外へ出られない**：`connect-src 'self'` などで、オンラインの機能（よそのサーバーとの通信・広告・解析・外のフォント）は
  動かない。`Cross-Origin-Embedder-Policy` を付けないので `SharedArrayBuffer`（Unity のマルチスレッドなど）は使えない。カメラ・マイク・
  位置は使えない。iframe の中ではポップアップ・`alert` が出ない（新しいタブで開けば出る）。
- **ASCII でない名前のファイルは共有しない**：パスは `[A-Za-z0-9._@+-]` と `/` だけ（`%` を通さないので、日本語・空白・括弧の名前は
  書けない）。そういう名前のファイルを使う静的サイトは、相手の鯖では一部が欠ける。表に無い拡張子（`glb`・`csv` など）も同じ。
- **大きさ**：1 ファイル 128 MiB、1 アプリ 2000 ファイル・1 GiB（取り込む側が 24 時間、200 を返したものを数える）まで。数はメモリだけで、
  edge の再起動で数え直す。この鯖（見せる側）の 1 ファイルが 128 MiB を超えるアプリは、相手の鯖では欠ける。
- **非公開にした・印を外したアプリのファイルがしばらく見える**：export の公開の確認は 5 秒（一覧・詳細は 10 秒のうちに消える）だが、
  取り込む側の nginx はアプリのファイルを 10 分、ブラウザーは 5 分覚える（ゲームは大きいので短くしない。4.17.2）。
  隔離・停止・「アプリを見る」を切った・相手が見せるのをやめた（心拍の 30 秒ほど後）ときは `auth_request` で数秒で止まる。
- **gzip はそのまま流す**：`.gz` の中身は確かめず、展開もしない（展開はブラウザー。gzip 爆弾でも、この鯖のメモリ・ディスクには
  影響しない）。この鯖が br のまま保存している古いゲームのファイル（`Content-Encoding: br`）は共有しない。
- **ゲームとサイトの ID は重ならない前提**：export はファイルを nginx の server 1（ゲームを先に、無ければ静的サイト）で ID だけで
  探すので、同じ ID のゲームと静的サイトがあれば、サイトとして見せたつもりでゲームのファイルが出る（ID は別々にランダムに作るので
  実際には起きない）。
- **アプリのホストの nginx はドメインを見ない**：nginx.conf は静的なので、アプリの server はラベルの形だけで受け、Host が
  `AURORA_APPS_ORIGIN` と同じかは core が確かめる。`AURORA_APPS_ORIGIN` の配信先のドメインの残りを 404 にする server は、起動
  スクリプトが作ったときだけある（作れなかったときは、ほかの名前はこの鯖の画面（default_server）に落ちる。そのときはアプリも出ない）。
- **古い版の相手**：アプリを知らない相手は心拍で `apps` を送らないので、こちらから依頼しない（点数にされない）。こちらが
  ON にした設定のまま古い版の edge に戻すと、`state.json` を読めずに起動しない（先に全部 OFF にする。4.13.1）。
