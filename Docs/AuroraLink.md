# Aurora-Link（Atomosidea の鯖同士をつなぐ仕組み）

Aurora-Link は、Atomosidea をセルフホストしている鯖同士を、**専用の暗号化トンネル**でつなぎ、
相手の鯖で公開されている動画を自分の鯖の画面から見られるようにする機能です。

- 通信路：WireGuard（無料の OSS、`golang.zx2c4.com/wireguard`）をユーザー空間で動かす。外側は UDP か TCP。
  下に Tailscale などの VPN があってもよい（Deskmini の検証では Tailscale の上を通す）。
- トンネルの中：相手の公開鍵をピン留めした mTLS（TLS 1.3、Ed25519）の HTTP/1.1。
- 見せるもの：**ログインしていない人に見えるもの（公開・チームなしの動画）だけ**。
- 相互監視：相手から来る依頼と、相手から返ってくる中身を全部検査し、不正が続く相手は自動で隔離する。
- 感染時の孤立化：自分の鯖がおかしいとき（管理者の操作・トリップワイヤー・ホストの検知ツール）、
  全部の相手に「孤立します」と知らせてからトンネルを全部切る。解除はコードかホストの操作が要る。

> この文書の「実装の契約」の節は、実装（`backend/aurora-link/`）・フロント・compose・試験が守る約束です。
> 食い違ったら、この文書を直してから実装を合わせてください。

---

## 1. 全体像

```
[相手の鯖]                                          [この鯖]
 aurora-edge ── WireGuard（UDP 51820 / TCP 7443）── aurora-edge  ← 外に開くのはこのコンテナだけ
                 └ トンネルの中：mTLS :443                │  aurora-internal（internal: true）
                                                          ▼
                                                     aurora-core ── atmosidea-network ── frontend（nginx）
                                                          │                                  ├ /api/aurora/* → aurora-core:8080
                                                          └─ 公開 API を匿名で読む ───────────┘ └ /api/videos/* など（既存）
```

| コンテナ | 役割 | ネットワーク | 持つ秘密 |
|---|---|---|---|
| `aurora-edge` | トンネル・相手の検査・隔離・自分の孤立化・設定の保存 | `aurora-edge-net`（外へ出る・ポート公開）、`aurora-internal` | ノードの鍵（`/data/identity.json`）、`AURORA_LINK_KEY` |
| `aurora-core` | 利用者・管理者向け API、相手への公開データの用意 | `aurora-internal`、`atmosidea-network` | `AURORA_LINK_KEY` と Discord の Webhook の URL だけ（DB・MinIO・Redis・JWT の鍵は持たない） |

- edge は Atomosidea のどのサービスにも直接届かない（`aurora-internal` には core しかいない）。外へ出るのは `aurora-edge-net` からだけ。
- core はこの鯖の nginx の公開 API を**匿名で**読むだけ。管理者の確認は利用者のトークンで `/api/auth/me`。
  外へ出るのは Discord の Webhook だけ（`atmosidea-network` から）。
- 既存のサービスの変更は、nginx に `/api/aurora/` の行き先を足すことと、画面（ページ 3 つ・ヘッダーのリンク）だけ。

## 2. 守りたいことと、その手段

| 目標 | 手段 |
|---|---|
| ポートは Atomosidea 同士だけ | WireGuard は鍵を知らない相手のパケットに一切答えない（UDP はスキャンしても閉じて見える）。TCP は接続してから 10 秒のあいだに正しいハンドシェイクが通らなければ、何も返さずに切る。登録した相手の公開鍵だけが通る。さらにトンネルの中で mTLS（相手の Ed25519 鍵のピン留め、トンネルのアドレスと鍵の両方が一致すること） |
| 他鯖の動画を見られる | `/aurora`（一覧）・`/aurora/<ノード>/videos/<ID>`（再生、HLS） |
| 接続は設定で自由に切り替え | 全体の ON/OFF（OFF でポートも閉じる）、共有の ON/OFF、相手ごとに「つなぐ」「見る」「見せる」 |
| 感染したら切って孤立化 | 管理者のボタン・`docker exec <edge> /aurora-edge isolate`・トリップワイヤー（内部 API の鍵の誤りが続く、core から決まりにない依頼が来る）。孤立化の前に全員へ `isolating` を送り、受けた側は自動でその鯖を隔離する。解除は解除コード（edge のログ・`status`）か `docker exec <edge> /aurora-edge release` |
| 他鯖も常に相互監視 | 依頼の検査（決まりにないパス・メソッド・`..`・回数・大きさ）と応答の検査（JSON の形・再生リストの形・TS の同期バイト・画像の種類・大きさ）を点数にし、しきい値で自動隔離。心拍（既定 30 秒ごと）で「最近隔離した相手」を知らせ合い、別々の鯖がしきい値（既定 2）以上同じ相手を知らせたら自分でも隔離（方針 `auto`、既定） |
| コンテナ抜けをさせない | `FROM scratch` の静的バイナリ、uid 65532、`read_only`、`cap_drop: ALL`、`no-new-privileges`、独自の seccomp（使うシステムコールだけ）、`ipc: none`（/dev/shm なし）と読み取り専用の /dev/mqueue、`pids_limit`・メモリ・CPU の上限、Docker ソケットなし、ホストのディレクトリのマウントなし。トンネルはユーザー空間（gVisor netstack）なので NET_ADMIN も /dev/net/tun も要らない |
| 専用の通信口から入られない | トンネルの中の API は読み取りだけ（GET）と小さな心拍（POST 16 KiB まで）。管理の API はトンネルからは届かない。edge は DB などの鍵を持たない。core が外に出すのは匿名で見えるものだけ。招待に書かれた接続先がループバック・リンクローカル（クラウドのメタデータ）でも、edge はそこへ送らない |

## 3. 使い方（管理者）

1. `.env` に `COMPOSE_PROFILES=aurora`、`AURORA_LINK_KEY`（`setup.bat` がランダムに作る）、
   `AURORA_NODE_NAME`、`AURORA_PUBLIC_ENDPOINTS`（相手がつなぎに来る先。例 `tcp://203.0.113.5:7443,udp://203.0.113.5:51820`。NAT の内側なら空）を書く。
   接続先にループバック（127.0.0.1・localhost）・リンクローカル（169.254.x.x）は書かない（相手の edge が送らない）。
   プライベートのアドレス（192.168.x.x・10.x.x.x・Tailscale の 100.x.x.x など）は使える。
2. `docker compose up -d --build`。ルーター・クラウドのファイアウォールで UDP 51820（または TCP 7443）を開ける。
   proxy.golang.org にも goproxy.io にも届かない環境では、先に
   `docker compose build --build-arg GOPROXY=https://goproxy.cn,direct aurora-edge aurora-core` を流す。
3. 管理者でログインし、ヘッダーのメニューの「Aurora-Link の設定」（`/admin/aurora`）で招待コードを作り、相手の管理者に渡す。
4. 相手の招待コードを「相手を追加」に貼る。**表示されたノード ID を電話などで相手と確かめる。**
5. 両方が追加すると数十秒でつながり、`/aurora` に相手の動画が出る。

切り替え：全体の「Aurora-Link を使う」、「この鯖の動画を見せる」、相手ごとの「つなぐ」「見る」「見せる」。

緊急時：「今すぐ孤立する」。解除コードは `docker logs atmosidea-aurora-edge` か `docker exec atmosidea-aurora-edge /aurora-edge status` で見られる
（`status --json` なら `isolation.release_code`）。
ホストのウイルス検知・IDS からは `docker exec atmosidea-aurora-edge /aurora-edge isolate --reason "<理由>"` を呼べばよい。
`AURORA_TRIPWIRES` で `file` を外していると edge は孤立の要求ファイルを読まないので、CLI の `isolate` は書かずに終了コード 1 で断る
（そのときは画面の「今すぐ孤立する」を使う）。解除の `docker exec ... /aurora-edge release` は設定に関係なくいつでも効く。

守りが効いているかは `docker exec atmosidea-aurora-edge /aurora-edge selfcheck`・`docker exec atmosidea-aurora-core /aurora-core selfcheck` で確かめられる
（uid・capability・no-new-privileges・seccomp（自分と PID 1）・書ける場所・シェルの有無・独自の seccomp だけが断る呼び出しを
中から調べて JSON で出す。core は CA 証明書の数も見る。だめなら終了コード 1）。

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
  cmd/aurora-attack/main.go   試験用：鍵ファイルを使って任意の依頼をトンネルに流す（identity / invite / request /
                              tcp-garbage / udp-probe / idle / selfcheck。本番イメージには入れない）
  internal/identity           鍵・ノード ID・トンネルのアドレス・証明書
  internal/protocol           パス・JSON・上限・文字列の整え方
  internal/invite             招待コード
  internal/hls                再生リスト・TS・画像の検査
  internal/store              state.json
  internal/monitor            点数・出来事・回数制限・トリップワイヤー
  internal/tcpbind            TCP の conn.Bind（と接続先の決まり CheckDestination）
  internal/tunnel             wireguard-go + netstack + 複合 Bind
  internal/edge               edge の本体
  internal/core               core の本体
  internal/siteclient         この鯖の公開 API の利用者
  internal/selfcheck          動いているコンテナの守りを中から確かめる（selfcheck のサブコマンド）
  test/e2e/                   4 ノードの通し試験（compose・偽の Atomosidea・試験スクリプト）
```

標準ライブラリの `net/http`（Go 1.22 以降のパターン `GET /x/{id}`）を使い、gin などの依存は足さない。
ログは `log/slog` の JSON（標準出力）で、段階は Info 固定（変える環境変数はない）。相手向け・内部 API の HTTP サーバーの
誤り（TLS の失敗など）は Debug なので出ない。隔離・孤立化・トリップワイヤー・解除コード・接続先の拒否は Warn で出る。

### 4.2 環境変数

| 変数 | 使う側 | 既定 | 意味 |
|---|---|---|---|
| `AURORA_LINK_KEY` | edge・core | （必須） | 内部 API の鍵（ヘッダー `X-Aurora-Key`）。32 文字以上（edge は 512 文字まで）で、空白・制御文字・ASCII 以外を含まない（`setup.bat` は 16 進 64 文字を作る）。満たさなければ起動しない |
| `AURORA_NODE_NAME` | edge | `Atomosidea` | 最初の状態（`state.json` を作るとき）のノード名。64 文字に整える。あとで画面から変えられる |
| `AURORA_UDP_PORT` / `AURORA_TCP_PORT` | edge | `51820` / `7443` | コンテナの中の待ち受け。0 でその方式を使わない（両方 0 なら起動時に警告。こちらからの `tcp://` だけになる）。UDP が 0 なら相手の `udp://` の接続先も使わない |
| `AURORA_PUBLIC_ENDPOINTS` | edge | 空 | 招待に載せる接続先（カンマ区切り、`udp://` か `tcp://`、4 つまで）。形が違えば起動しない |
| `AURORA_DATA_DIR` | edge | `/data` | 鍵と状態（CLI の `isolate`・`release`・`status`・`selfcheck` もここを見る） |
| `AURORA_INTERNAL_LISTEN` | edge | `:8080` | 内部 API（`healthcheck` もここを見る） |
| `AURORA_CORE_EXPORT_URL` | edge | `http://aurora-core:8081` | core の export API（`http(s)://host[:port]` だけ） |
| `AURORA_HEARTBEAT` | edge | `30s` | 心拍の間隔（5 秒〜10 分） |
| `AURORA_TRIPWIRES` | edge | `internal_auth,core_violation,file` | 有効にするトリップワイヤー（カンマ区切り。`none` で全部無効。知らない名前なら起動しない） |
| `AURORA_MTU` | edge | `1280` | トンネルの MTU（1280〜9000） |
| `AURORA_ALLOW_LOOPBACK_ENDPOINTS` | edge | 空 | **試験だけ**。`1` で相手の接続先にループバック（127.0.0.0/8・::1）を許す（起動時に警告を出す）。空と `0` は無効、ほかの値なら起動しない。本番の compose には書いていない |
| `AURORA_CORE_LISTEN` / `AURORA_EXPORT_LISTEN` | core | `:8080` / `:8081` | 利用者・管理者向け／export API（core の `healthcheck` は `AURORA_CORE_LISTEN` のポートを見る） |
| `AURORA_EDGE_URL` | core | `http://aurora-edge:8080` | edge の内部 API（`http(s)://host[:port]` だけ） |
| `AURORA_SITE_URL` / `AURORA_SITE_HOST` | core | `http://frontend:80` / `localhost` | この鯖の nginx と、送る Host ヘッダー |
| `ALERT_DISCORD_WEBHOOK_URL` | core | 空 | 隔離・孤立化を Discord に知らせる（`https://discord.com/api/webhooks/...` か `discordapp.com` だけ。ほかの URL なら警告を出して送らない） |

compose だけが読むもの：`COMPOSE_PROFILES=aurora`（edge・core を動かす）、`AURORA_UDP_PUBLISH` / `AURORA_TCP_PUBLISH`
（ホスト側のポート。既定 51820 / 7443）。`AURORA_DATA_DIR`・`AURORA_INTERNAL_LISTEN`・`AURORA_CORE_EXPORT_URL`・core の
`*_LISTEN`・`AURORA_EDGE_URL`・`AURORA_SITE_URL` は compose に決めて書いてあり、`.env` では変えない。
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
- 接続先：`udp://host:port` は IP に解決してから渡し（IPv4 を先に使う）、5 分ごとに解決し直す。`tcp://host:port` は tcpbind が
  つなぐたびに解決する。解決できない接続先は空にして続ける（相手からつないでくるのを待つ）。UAPI では接続先を消せないので、
  一度使えた接続先は次に使える接続先が決まるまで残る。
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
- TCP の外側（tcpbind）：1 つのパケット＝2 バイト（ビッグエンディアン）の長さ＋本体（長さ 0 は誤りとして切る）。待ち受けの守り：
  - 同時の接続は 256、同じ送信元（IPv4 はアドレス、IPv6 は /64）からは 8 まで。超えたら受け付けてすぐ閉じる。
  - **AuthTimeout 10 秒**：接続してから 10 秒のあいだに WireGuard の device がその接続へ 1 度も送らなければ切る。device が送るのは
    正しいハンドシェイクを受けたあとだけなので、鍵を知らない相手は何も受け取れずに切られる。負荷が高いときに mac1 だけで返す
    cookie reply（種類 3）は、相手の鍵を確かめた印にしない（公開鍵を知っていれば mac1 は作れるので）。
  - 180 秒何も来なければ切る。つなぎに行く側は 10 秒まで待つ。
  - 補足：TCP でつなぎ直した相手が keepalive しか送らない（こちらの device が返事をしない）と、その新しい接続は AuthTimeout で切られ、
    相手の次の keepalive（25 秒ごと）でつなぎ直すことを、次の鍵の更新（約 2 分ごと）か本当の通信が流れるまで繰り返す。
    通信は壊れないが、`AuthTimeouts` の数は正しい相手でも少しずつ増える。
- トンネルの中の待ち受けは `[自分のトンネル IP]:443` の TLS だけ。接続の数は相手のアドレスごとに 32、全体で 512 まで。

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
- 相手ごとの回数制限：1 秒 50 回・最大 200 回（`monitor.RateLimiter`）、同時 16 本。超えたら 429 ＋ `KindRateLimited`。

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
| `POST /aurora/v1/signals` | 204 | 本文 `protocol.Signal`（16 KiB まで。超えたら 413 ＋ `KindOversizeReq`。`Clean()`、`NodeID` が mTLS の相手と同じ。違えば 400 ＋ `KindBadSignal`） |

パスの形：`{id}` は `^[a-z0-9]{10}$`、`{path}` は `playlist.m3u8` か `<数字 3〜4 桁>p/playlist.m3u8`・`<数字 3〜4 桁>p/segment<数字 3〜6 桁>.ts`、
ノード ID は `^[a-z2-7]{32}$`。大きさの上限（`Route.MaxBytes()`）：JSON 1 MiB、再生リスト 256 KiB、TS 64 MiB、サムネイル 5 MiB。

`?q=` 以外のクエリは無視する。応答には `Cache-Control: no-store`（HLS・サムネイルは `private, max-age=300`）と
`X-Content-Type-Options: nosniff` を付け、Content-Type は `protocol.Route.ContentType()`（サムネイルは `hls.SniffImage`）。

edge は相手の依頼を core の export API に取り次ぐ：`GET {AURORA_CORE_EXPORT_URL}/export/v1/{rest}`（新しい依頼。相手のヘッダーは渡さない）、
ヘッダー `X-Aurora-Key` と `X-Aurora-Peer: <相手のノード ID>`。時間の上限は TS 110 秒・サムネイル 30 秒・ほか 15 秒。
本文を溜める取り次ぎ（JSON・再生リスト）は全体で同時 16 本まで（5 秒待って空かなければ 503 `{"error":"busy"}`）。
core の応答も相手からの応答と同じように検査し、大きさの上限で切る（core の誤りは相手の点数にせず、記録とログだけ）。
core の 404 は 404、503（この鯖が混んでいる）は 503 `{"error":"busy"}` ＋ `Retry-After: 5`（警告のログは出さない）、
ほか（3xx を含む）と core に届かないときは 502。

### 4.5 心拍・知らせ・隔離

- 心拍：起動の 3 秒後と、その後 `AURORA_HEARTBEAT`（既定 30 秒）ごとに、有効・未隔離の相手全員へ `POST /aurora/v1/signals`
  （`type: heartbeat`、`status: ok`、`reports`：24 時間以内にこちらが隔離した相手（新しい順、最大 32 件）、`version`）。
  8 本ずつ並行、各 10 秒まで。自分が無効・孤立中なら送らない。
  `reports` には、ほかの鯖の知らせで隔離した相手（理由が「… 鯖から隔離の知らせ」）と、相手の孤立で隔離した相手
  （理由が「相手が孤立化：…」）は載せない（知らせが鯖から鯖へ増幅されないように）。
- 最後の心拍：点数か知らせで隔離するときは、WireGuard から外す前にその相手へ心拍を 1 回送る（`reports` にその相手だけ、3 秒まで、
  失敗してもよい）。隔離した側はすぐ外すので、ふだんの心拍では相手の「隔離されています」が出ないため。送っているあいだも
  その相手の依頼にはもう答えない。鍵の食い違い（ピン留めで届かない）と、相手の孤立（`isolating`）による隔離では送らない。
- 受けた側：相手の `last_heartbeat` を更新。`reports` の各件について
  - 対象が自分：`KindReportedUs` を記録（画面に「他の鯖にこの鯖が隔離されています」）。知らせてきた鯖ごとに心拍のたびに入れ替え、
    載っていなければ消す。最後に受けてから 24 時間で消す（最後の心拍のあとは心拍が来ないので、24 時間残る）。方針に関係なく扱う。
  - 対象が自分の相手：方針 `warn`・`auto` なら `monitor.AddReport`（知らせてきた鯖ごとに 24 時間覚える）し、初めての知らせは
    `KindPeerReport` を記録。`auto` で別々の鯖が `AlertThreshold` 以上なら、その相手を隔離（理由「<数> 鯖から隔離の知らせ」）。
    `warn` は記録だけ。`off` は無視。自分の相手でない対象・知らせてきた鯖自身についての知らせは無視する。
- `type: isolating` を受けたら（か取り次ぎの `hello` が `isolating` を返したら）、その相手を隔離（理由「相手が孤立化：<理由>」、
  `KindPeerIsolating`）。解除はこちらの管理者が手で行う。
- 隔離＝ `peer.Quarantined = true`（理由・時刻）を保存し（保存に失敗してもメモリで隔離を続ける）、WireGuard からその相手を外し、
  その相手への接続を捨てる。点数は残す。すでに隔離中なら何もしない。
- 解除（管理者）＝ `Quarantined = false`、`monitor.Reset`（点数とその相手についての知らせを消す）、WireGuard に戻す。
- 相手の削除＝その相手の点数・知らせ・その相手が送ってきた知らせ・接続を全部消す。
- オンライン＝有効・未隔離で、最後のハンドシェイクが 180 秒以内、かつ最後の心拍（送れた・受けた）が 90 秒と `AURORA_HEARTBEAT` の 3 倍の長いほう以内。

点数（`monitor`）：出来事ごとの点数を足し、半減期 10 分で減らす。設定の `quarantine_threshold`（既定 100、10〜10000）以上で隔離する
（理由「点数 <数>（<種類>）」）。

| 種類 | 点数 | 種類 | 点数 |
|---|---|---|---|
| `unknown_path`・`bad_method` | 10 | `invalid_response`・`oversize_response` | 25 |
| `traversal` | 50 | `bad_status` | 5 |
| `oversize_request`・`bad_signal` | 20 | `rate_limited` | 2 |
| `identity_mismatch` | 1000 | ほか（記録だけ） | 0 |

設定の既定（`state.json` を作るとき）：全体 ON、共有 ON、方針 `auto`、`alert_threshold` 2、`quarantine_threshold` 100。

### 4.6 自分の孤立化

- 入口：内部 API `POST /internal/v1/isolate`（管理者の画面から）、CLI `aurora-edge isolate --reason ...`
  （`/data/isolate.request` に `{"reason":...}` を書く。edge が 2 秒ごとに見る）、トリップワイヤー。
- トリップワイヤー（`AURORA_TRIPWIRES`）：
  - `internal_auth`：内部 API の鍵の誤り（鍵なしを含む。401）が 60 秒に 5 回。
  - `core_violation`：正しい鍵の依頼のうち、決まりにないもの（`/internal/v1/` の外・`..` `%` `\` `//` を含むパス、知らないエンドポイント、
    メソッド違い（HEAD を含む）、取り次ぎの形の違うノード ID・パス、`signals` への取り次ぎ）が 60 秒に 3 回。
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
  5 回間違えたら 10 分受け付けない＝そのあいだは正しいコードでも 429。孤立し直すと数え直す。孤立していなければ 409）か、
  CLI `aurora-edge release`（`/data/release.request` を書く。`AURORA_TRIPWIRES` に関係なくいつも読む。ホストの操作なので回数の制限とは
  関係なく解け、制限も消す）。両方のファイルがあれば解除してから孤立する（閉じる側に倒す）。
  解除すると `release-code.txt` を消し、トリップワイヤーの数を消し、`tunnel.Up()` して有効な相手を戻す。
  相手の側でこちらが隔離されている場合は、相手の管理者の解除が要る。
- `aurora-edge status`：`/data` から読んだ状態（ノード ID・設定・孤立・相手）を出す（書き込まない。オンラインかどうかは出さない）。
  `--json` なら JSON（`node_id`・`node_id_display`・`tunnel_ip`・`name`・`settings`・`isolation`・`peers`。
  `isolation.release_code` に解除コード。`release-code.txt` が保存したハッシュと合うときだけ。鍵・ハッシュは出さない）。

### 4.7 edge の内部 API（core だけ、`X-Aurora-Key` 必須）

すべて JSON。誤りは `{"error":"<英語の短い理由>"}`。鍵の比べ方は SHA-256 どうしの `subtle.ConstantTimeCompare`。
鍵が違えば 401（`internal_auth` に数える）。同時の依頼は 256 まで（超えたら 503 `busy`）。本文は 64 KiB までで、
知らない項目があれば 400。空の本文は `invite` と `isolate` だけ許す。

| メソッドとパス | 本文 → 応答 |
|---|---|
| `GET /internal/v1/healthz` | 鍵なしで `{"ok":true}`（ヘルスチェック用） |
| `GET /internal/v1/status` | `Status`（下） |
| `GET /internal/v1/events?limit=100` | `{"events":[monitor.Event...]}`（新しい順。`limit` は 1〜500、数でなければ 400。出来事はメモリに 500 件まで、再起動で消える） |
| `POST /internal/v1/invite` | `{"ttl_hours":168}`（1〜720、省けば 168）→ 200 `{"code","node_id","name","endpoints","expires_at"}` |
| `POST /internal/v1/peers` | `{"invite","allow_view":true,"allow_share":true}`（`allow_*` は省けば true）→ 200 `PeerStatus`。断るときは 400（形・期限・署名の誤りは全部 `invalid invite`、ほかに `this is our own invite`・`peer already registered`・`tunnel address collides ...`・`invalid invite endpoint`・`too many peers`） |
| `PATCH /internal/v1/peers/{node}` | `{"name"?,"enabled"?,"allow_view"?,"allow_share"?}` → 200 `PeerStatus`（いなければ 404、空の名前は 400） |
| `DELETE /internal/v1/peers/{node}` | 204（いなければ 404） |
| `POST /internal/v1/peers/{node}/release` | 隔離を解く → 200 `PeerStatus`（いなければ 404） |
| `PUT /internal/v1/settings` | `store.Settings` の一部（`enabled`,`share_enabled`,`node_name`,`alert_policy`（`off`/`warn`/`auto`）,`alert_threshold`（1〜10）,`quarantine_threshold`（10〜10000））→ 200 `Status`（範囲の外は 400） |
| `POST /internal/v1/isolate` | `{"reason"}` → 200 `Status`（全員への知らせを待つので最大 4 秒ほど） |
| `POST /internal/v1/release-isolation` | `{"code"}` → 200 `Status`。違えば 403、締め出し中は 429、孤立していなければ 409 |
| `GET /internal/v1/fetch/{node}/{rest...}` | 相手の `GET /aurora/v1/{rest}`（一覧だけ `?q=` を渡す）。応答は検査済みの本文と正しい Content-Type |

`Status`：
```json
{
  "node_id": "...", "node_id_display": "abcd-efgh-...", "name": "...", "version": "...",
  "tunnel_ip": "fd61:...", "endpoints": ["tcp://..."], "listening": {"udp": 51820, "tcp": 7443, "up": true},
  "settings": { ...store.Settings },
  "isolation": {"isolated": false, "reason": "", "source": "", "since": 0},
  "reported_us": [{"by": "<ノード ID>", "reason": "...", "at": 0}],
  "peers": [PeerStatus...]
}
```
`PeerStatus`：
```json
{
  "node_id": "...", "node_id_display": "...", "name": "...", "endpoints": ["..."],
  "enabled": true, "allow_view": true, "allow_share": true,
  "quarantined": false, "quarantine_reason": "", "quarantined_at": 0,
  "online": true, "endpoint": "tcp://...", "last_handshake": 0, "last_heartbeat": 0,
  "remote_status": "ok", "remote_version": "...", "rx_bytes": 0, "tx_bytes": 0,
  "score": 0.0, "reports": [{"by": "...", "reason": "..."}], "added_at": 0
}
```
`isolation.source` は `admin`・`cli`・`tripwire:<名前>`。`endpoint` は今使っている接続先（トンネルの状態から）。

取り次ぎ（`/internal/v1/fetch`）の検査：
- `{node}` が `NodeIDRe` に合い、`{rest}` が `ParsePeerPath` に合い、`KindSignals` でないこと。合わなければ 400 と `core_violation`。
- 自分が孤立中なら 503 `isolated`、全体が無効なら 503 `disabled`。未登録の相手は 404、無効・隔離中・`allow_view` が OFF は 403
  （どれもトリップワイヤーにしない）。`?q=` が長すぎれば 400（数えない）。本文を溜める枠が空かなければ 503 `busy`。
- 相手に届かない・途中で切れた（通信の誤り）は 502（点数にしない）。時間の上限は 4.4 と同じ。
- 相手の応答：200 以外は 404（相手の 404）・403 をそのまま、429 は 429、503 は 503 `{"error":"busy"}`（相手の鯖が混んでいる。
  429 と同じく点数にしない＝負荷を不正に見せない）、ほか（3xx・500 など）は 502（`KindBadStatus`）。
  本文は `Route.MaxBytes()` で切り（超えたら `KindOversizeResp`、502）、
  JSON は決まりの型に読み直して `Clean()`（知らない項目は落ちる。hello のノード ID・詳細の動画 ID が依頼と同じこと）、
  再生リストは `hls.ValidatePlaylist`、TS は `hls.CheckTSPrefix`、画像は `hls.SniffImage`。だめなら `KindInvalidResponse`、502。
  TS は長さが 188 の倍数で、先頭を確かめてから流し、流しながら 188 バイトごとの同期バイトと上限も確かめる。
  流し始めたあとに誤りが見つかれば点数にして接続を切る（途中まで送ったものを正しい応答に見せない）。
- 相手が `Hello.Status == isolating` を返したら、その相手を隔離する（`KindPeerIsolating`）。

### 4.8 core の API

**利用者向け**（nginx の `/api/aurora/` から。ログインは要らない。公開動画は匿名でも見られるのと同じ扱い）：

| メソッドとパス | 応答 |
|---|---|
| `GET /api/aurora/healthz` | `{"ok":true}`（ヘルスチェック用） |
| `GET /api/aurora/status` | `{"available":true,"enabled":bool,"isolated":bool,"name":"...","peers_online":n}`（`peers_online` は有効・`allow_view`・未隔離でオンラインの相手の数）。edge に届かなければ `{"available":false,"enabled":false}` |
| `GET /api/aurora/peers` | `{"peers":[{"node_id","node_id_display","name","online"}]}`（有効・`allow_view`・未隔離の相手だけ。全体が無効・孤立中なら `online` は false） |
| `GET /api/aurora/videos?q=` | `{"videos":[{...protocol.Video,"node_id","node_name"}],"errors":[{"node_id","error"}]}`（オンラインの相手に並行で問い合わせ：8 本ずつ、各 8 秒、全体 20 秒まで。相手は 32 まで、ほかは `errors` に `skipped`。新しい順に 200 件まで。全体が無効・孤立中なら空） |
| `GET /api/aurora/peers/{node}/videos?q=` | `{"videos":[{...protocol.Video,"node_id","node_name"}]}` |
| `GET /api/aurora/peers/{node}/videos/{id}` | `protocol.Video` ＋ `node_id`・`node_name` |
| `GET /api/aurora/peers/{node}/videos/{id}/thumbnail` | 画像（edge の Content-Type が許す画像で、中身もその種類のときだけ） |
| `GET /api/aurora/peers/{node}/videos/{id}/hls/{path...}` | 再生リスト・TS |

core はパスを `protocol` の正規表現で確かめてから edge の `/internal/v1/fetch/...` を呼ぶ（だめなら 404。edge まで送らない）。
`%xx`・`\`・`//`・`.`・`..` を含むパス、`/api/aurora/` 以外のパスも 404。`?q=` が 100 文字を超えれば 400 `query_too_long`。
時間の上限は JSON 15 秒・サムネイルと再生リスト 30 秒・TS 120 秒。edge の状態は 3 秒（誤りのあとは 2 秒）覚える。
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
| 大きすぎる・形が違う | 502 `too_large`／502 `bad_response` |

応答には `X-Content-Type-Options: nosniff`（JSON は `Cache-Control: no-store`）、HLS・画像には `Cache-Control: private, max-age=300` と
`Content-Security-Policy: default-src 'none'; img-src 'self' data:; media-src 'self'; style-src 'unsafe-inline'; sandbox` を付ける。
TS は先頭を確かめてから流し、上限を超えた・長さが合わないときは接続を切る。

**管理者向け**（`Authorization: Bearer <JWT>` を `/api/auth/me` で確かめ、`isAdmin == true` かつ `status == "active"` だけ）：
- トークンがない・形が違う・受け付けられない（`/api/auth/me` が 401・403・404）は 401 `unauthorized`、
  管理者でない・止められた管理者は 403 `forbidden`、`/api/auth/me` に届かないときは 503 `auth_unavailable`。
- 通ったトークンは SHA-256 で 30 秒覚える（256 件まで）。管理者でなくなっても 30 秒は通る。
- `{node}` の形が違えば 404（edge に送らない）。本文は 64 KiB まで（超えたら 413 `body_too_large`）、JSON のオブジェクトだけ
  （違えば 400 `body_must_be_json_object`。空なら `{}`）。
- edge の 2xx・4xx はそのまま返す（4xx で本文が JSON でなければ `edge_error`）。edge の 401（鍵の食い違い）・3xx・5xx は 502 `edge_error`、
  edge に届かなければ 502 `edge_unavailable`、20 秒で 504 `timeout`。`events` の `limit` は 1〜500 に丸める（既定 100）。

| メソッドとパス | edge の内部 API |
|---|---|
| `GET /api/aurora/admin/status` | `GET /internal/v1/status` |
| `GET /api/aurora/admin/events?limit=` | `GET /internal/v1/events` |
| `POST /api/aurora/admin/invite` | `POST /internal/v1/invite` |
| `POST /api/aurora/admin/peers` | `POST /internal/v1/peers` |
| `PATCH /api/aurora/admin/peers/{node}` | `PATCH /internal/v1/peers/{node}` |
| `DELETE /api/aurora/admin/peers/{node}` | `DELETE /internal/v1/peers/{node}` |
| `POST /api/aurora/admin/peers/{node}/release` | `POST /internal/v1/peers/{node}/release` |
| `PUT /api/aurora/admin/settings` | `PUT /internal/v1/settings` |
| `POST /api/aurora/admin/isolate` | `POST /internal/v1/isolate` |
| `POST /api/aurora/admin/release-isolation` | `POST /internal/v1/release-isolation` |

**export API**（`:8081`、edge からだけ、`X-Aurora-Key` と `X-Aurora-Peer` 必須、GET だけ）：

| メソッドとパス | 中身 |
|---|---|
| `GET /export/v1/hello` | edge が自分で答えるので core では 404（予約） |
| `GET /export/v1/videos?q=` | `siteclient.ListPublic` → `protocol.VideoList`（公開・チームなしをもう一度確かめ、最大 100 件） |
| `GET /export/v1/videos/{id}` | `siteclient.PublicVideo` → `protocol.Video`（毎回確かめる） |
| `GET /export/v1/videos/{id}/thumbnail` | 公開を確かめ、`thumbnail_path` が `^/videos/thumbnails/[A-Za-z0-9._-]{1,128}$` なら中身（`hls.SniffImage` で確かめ、画像でなければ 404） |
| `GET /export/v1/videos/{id}/hls/{path...}` | 公開を確かめ、`siteclient.OpenHLS`。再生リストは `hls.ValidatePlaylist`、TS は先頭を確かめる（だめなら 404） |

サムネイルと HLS の公開の確認は覚える（公開 60 秒・非公開 10 秒、1024 件まで）。
返すステータス：200、400（`X-Aurora-Peer` の形が違う・`?q=` が長い）、401（鍵が違う）、404（無い・公開でない・外に出せない中身）、
405（GET 以外。HEAD も）、502 `site_unavailable`（この鯖の API に届かない・おかしな応答）、
503 `{"error":"busy"}` ＋ `Retry-After: 5`（この鯖の nginx が 429（回数・同時の数の上限）か 503 を返した。相手の edge は点数にしない）。

siteclient の決まり：Host ヘッダーは固定、Cookie は送らない・覚えない、Authorization は `/api/auth/me` だけ、リダイレクトは追わない、
200 以外は誤り、時間は JSON 10 秒・ファイル 60 秒。

core は 30 秒ごとに edge の出来事を読み、`quarantine`・`self_isolation`・`peer_isolating`・`reported_us` を Discord に送る
（Webhook があるとき。1 回に 5 件まで、5 秒あける。起動の 60 秒より前の出来事は送らない。送るのに失敗してもやり直さない。
解除コードの形の文字列は `*****-*****` に伏せる）。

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
    proxy_read_timeout 30s;                 # 全部の鯖に問い合わせる一覧（20 秒まで）より長く
    proxy_ignore_headers X-Accel-Redirect X-Accel-Expires X-Accel-Limit-Rate X-Accel-Buffering X-Accel-Charset;

    location ~ /internal(/|$) { return 404; }   # 外側の /internal の遮断は ^~ のため効かないので、ここでも

    location ~ '^/api/aurora/peers/[a-z2-7]{32}/videos/[a-z0-9]{10}/(hls/|thumbnail$)' {
        limit_except GET HEAD { deny all; }
        if ($request_uri != $uri) { return 404; }   # キャッシュのキーと core に渡る URI を必ず同じにする
        limit_req zone=req_static burst=500 nodelay; limit_conn conn_ip 100;
        set $aurora_core http://aurora-core:8080; proxy_pass $aurora_core; ...（同じ proxy_set_header）
        proxy_set_header Authorization ""; proxy_set_header Cookie "";
        proxy_read_timeout 60s;
        proxy_cache minio_cache; proxy_cache_key "a|$uri"; proxy_cache_valid 200 10m; proxy_cache_valid 404 10s;
        proxy_cache_lock on; proxy_cache_use_stale error timeout updating http_500 http_502 http_503 http_504;
        proxy_ignore_headers Cache-Control Expires X-Accel-Redirect ...;   # core の private, max-age=300 を無視して覚える
        proxy_hide_header Set-Cookie;
        proxy_hide_header Content-Security-Policy; proxy_hide_header X-Content-Type-Options;
        add_header Content-Security-Policy "...（4.8 と同じ）" always; add_header X-Content-Type-Options "nosniff" always;
    }
}
```

- 配信の URI は正規の形だけ：クエリ・`%xx`・`//`・`.`・`..` などで `$request_uri` と `$uri` が違えば 404。画面と再生リストは
  クエリのない正規の URL だけを使う（再生リストの中身は `hls.ValidatePlaylist` で相対の正規の名前だけ）。
- `resolver 127.0.0.11` は Docker の DNS なので、frontend がユーザー定義のネットワーク（`atmosidea-network`）にいること。
  aurora-core がいなければ 502 になり、画面は「Aurora-Link はこの鯖では使われていません」と出す。

### 4.10 画面

- `frontend/src/api/aurora.ts`：型と呼び出し（axios。認証ヘッダーは AuthContext の interceptor が付ける）。誤りのコード（4.7・4.8）を日本語にする。
  `/api/aurora/status` が JSON でない・502 なら「この鯖では使われていない」、`available: false` なら「edge に届かない」。
- `/aurora`（`AuroraPage.tsx`）：状態の帯（無効・孤立中・オンラインの鯖の数）、鯖の絞り込み、検索、動画カード（サムネイル・題・鯖の名前）。
- `/aurora/:node/videos/:id`（`AuroraVideoPage.tsx`）：hls.js の再生、題・説明（文字としてだけ表示。リンクにしない）、「<鯖の名前> の動画」。
- `/admin/aurora`（`AuroraAdminPage.tsx`、管理者だけ）：この鯖（名前・ノード ID・接続先・招待コードの作成とコピー）、
  設定（全体・共有・知らせの方針としきい値・隔離の点数）、相手の表（オンライン・最後の通信・点数・隔離の理由、
  つなぐ／見る／見せるの切り替え、隔離の解除、削除）、相手の追加（招待コードを貼る → ノード ID を確かめてから追加）、
  緊急の孤立化と解除、出来事の記録。15 秒ごとに更新。
- ヘッダー：だれにでも「Aurora」のリンク、管理者のメニューに「Aurora-Link の設定」。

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
- edge：`ports: ["${AURORA_UDP_PUBLISH:-51820}:51820/udp", "${AURORA_TCP_PUBLISH:-7443}:7443/tcp"]`、
  ボリューム `aurora_edge_data:/data`（消すと別のノードになる）、ネットワーク `aurora-edge-net`（通常のブリッジ）・`aurora-internal`（`internal: true`）。
  どちらのネットワークも `name:` で名前を決めてある（Docker のホストで 1 つ）。`AURORA_ALLOW_LOOPBACK_ENDPOINTS` は渡さない。
- core：ネットワーク `aurora-internal`・`atmosidea-network`。ボリュームなし。`depends_on: aurora-edge（service_started）`。
  イメージに CA 証明書の束（`/etc/ssl/certs/ca-certificates.crt`、Dockerfile の `certs` 段で 50 件以上あることを確かめる）を入れる（Discord の HTTPS のため）。
- ビルドの引数（`GOPROXY`・`VERSION`）は compose から渡さない（版は `dev`）。Dockerfile の既定の `GOPROXY` は
  proxy.golang.org → goproxy.io → direct の順に試す。

### 4.12 試験

- 単体：各パッケージの `_test.go`（Docker の `golang:1.27.5` で `go vet ./...` と `go test -race -count=1 ./...`。Dockerfile の
  `unittest` の段でも `go vet` と `go test` を回す）。`protocol.ParsePeerPath`・`hls.ValidatePlaylist`・`hls.CheckTSPrefix`・
  `invite.Parse`・`invite.ValidateEndpoint` はファズも。
- 通し（`backend/aurora-link/test/e2e/`、`python -I run_e2e.py`。`--keep`・`--no-build`・`--only 2,4,10`・`--self-check`）：
  compose のプロジェクト `aurora-e2e`（`compose.e2e.yml`）。偽の Atomosidea 4 つ（公開・非公開・チーム限定の動画、本物の形の HLS。
  C は細工した中身・壊れた応答（500）・混んでいる応答（429）を返す）と、本物の edge・core を 4 組、攻撃者 1 つ
  （守った 13 個のコンテナはどれも本番と同じ制限・seccomp。`AURORA_ALLOW_LOOPBACK_ENDPOINTS` は付けない。心拍は 10 秒）：
  - 接続先：A は `udp://edge-a:51820`、B は `tcp://edge-b:7443`、C は両方、D は `udp://edge-d:51820`。
  - ネットワーク：`wan`（edge と攻撃者だけ。インターネットの代わり、`internal`）、ノードごとに `x-int`（edge と core）・`x-site`
    （core と偽の Atomosidea）・`x-ctl`（core の 8080 を `127.0.0.1:18181〜18184` に出すためだけ）。アドレスは 10.231.0.0/16 に決めてある。
  - 管理者の確認（なし・誤り 401、利用者・止められた管理者 403、管理者 200）、つなぐ・見る（一覧・詳細・サムネイル・HLS・TS の中身）・
    非公開は 404、集めた一覧、切り替え（見せない・つながない・全体を止める）。
  - C の細工した中身は A に 200 で届かない。混んでいる（503 busy）は点数にならず、壊れた応答（502）は点数になり隔離。
  - 攻撃者（鍵を持つ）の決まりにないパス・`..`・メソッドで隔離。招待の接続先がループバック・リンクローカルなら送らない（ログで確かめる）。
  - 未登録の鍵・鍵なしの TCP（AuthTimeout ごろに 0 バイトで切られる）・UDP には何も返さない。
  - 孤立化：管理者の API と CLI、間違ったコードは 403、5 回で 429（正しいコードも）、`status --json` のコードで 200、CLI の解除（締め出し中も）。
  - D（方針 `auto`・しきい値 2）は、C の中身を一度も取りに行かないのに A・B の心拍の知らせで C を隔離する。C には A・B・D からの
    `reported_us` が出る。D は知らせで隔離した C を自分の知らせに載せない。
  - コンテナの制限：`docker inspect`（uid 65532・`read_only`・`cap_drop: ALL`・`no-new-privileges`・この seccomp・`ipc: none`・上限）と、
    中からの `selfcheck`（capability なし・seccomp が効く・書けるのは `/data` だけ（core はどこにも）・シェルがない）、core の CA 証明書。

## 5. 既知の制限

- **nginx の IP ごとの上限を core が全部で分け合う**：core の匿名の依頼（相手の鯖のための一覧・詳細・HLS）は、この鯖の nginx から見て
  全部 core の 1 つの IP から来る。`req_ip`（200 回/秒）・`req_static`（100 回/秒）・`req_api`（Authorization がないので IP ごとの 30 回/秒）・
  `conn_ip` に当たると、export は 503 `busy` を返す（相手の edge は点数にしない）。相手の利用者には「混み合っています」と出る。
- **非公開にした動画がしばらく見える**：export の公開の確認は 60 秒覚える。見る側の nginx は配信（HLS・サムネイル）の 200 を 10 分覚え、
  ブラウザーにも `private, max-age=300` を返す。非公開にしてもしばらくは相手の鯖で再生できることがある。
- **知らせで隔離した相手の解除**：方針 `auto` で知らせから隔離した相手を解除しても、知らせてきた鯖がまだ隔離していれば、次の心拍で
  また隔離される。その鯖の側の解除を待つか、方針を `warn`・`off` にする。
- **Ed25519 の小さな位数の公開鍵を断っていない**：`identity`・`invite` は、署名を偽れる特別な公開鍵を弾かない。悪用には相手が自分で
  そういう招待を作り、こちらが取り込む必要があり（WireGuard の鍵も要る）、影響は小さいとみている。
- **`protocol.SanitizeText` が消さない見えない文字がある**：制御文字・方向の制御・U+200B・U+FEFF は消すが、ほかの書式文字
  （U+00AD・U+2060〜2064・タグ文字など）は残る。画面は文字としてだけ出す。
- **seccomp は x86_64 と runc v1.3.5 でだけ確かめた**：aarch64 は同じ名前で通る想定だが試していない。Docker・runc を上げると、
  seccomp を掛けたあとに使うシステムコールが変わって起動しなくなることがある（`seccomp/README.md` の手順で確かめ直す）。
- **本番の compose は `config -q` でしか確かめていない**：`ipc: none` と /dev/mqueue の覆いは通し試験の compose で同じ設定を確かめたが、
  本番の `docker-compose.yml` そのものでは動かしていない。最初に `COMPOSE_PROFILES=aurora` で上げたら、edge と core で `selfcheck` を流す。
- **悪い edge に対する受け手の検査は単体試験だけ**：通し試験の C は本物の edge・core なので、細工した中身は C の側で 404 になり、
  A の edge の応答の検査（形の違う再生リスト・TS の同期・画像の種類・大きさ）は通しでは動かない。edge の単体試験（`fetch_test.go` など）だけで確かめている。
- **招待の接続先はループバック・リンクローカルでも取り込める**：形としては通る（追加は 200）。送るときに断るので届かないが、つながらない相手が残る。
- **起動の直後**：保存した状態が「無効」か「孤立中」でも、edge が読んで閉じるまでの数ミリ秒はポートが開いている（相手はまだ載せていないので
  ハンドシェイクは通らない）。閉じられなければ edge は止まる（再起動させる）。
- **同時に登録し合うと最初のハンドシェイクがぶつかる**：WireGuard のふつうの動きで、最初につながるまで 5 秒ほど余計にかかる。
- **TCP の AuthTimeout の数**：4.3 の補足のとおり、正しい相手でも `AuthTimeouts` が少しずつ増えることがある。
- **core の待ち受けは `atmosidea-network` のほかのコンテナからも届く**：:8080 は管理者の API に利用者のトークンが要り、:8081 は鍵が要るので
  守られているが、ネットワークでは分けていない（nginx の回数の上限を通らない）。
- **出来事と Discord**：edge の出来事はメモリに 500 件までで、再起動で消える。Discord への送信は失敗してもやり直さない。
- **ログの段階は変えられない**：相手向け・内部 API の HTTP サーバーの誤り（TLS の失敗など）は Debug なので見えない。
