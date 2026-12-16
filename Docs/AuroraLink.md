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
                                                     aurora-core ── aurora-site（internal） ── frontend（nginx）
                                                          │                                  ├ /api/aurora/* → aurora-core:8080
                                                          └─ 公開 API を匿名で読む ───────────┘ └ /api/videos/* など（既存）
```

| コンテナ | 役割 | ネットワーク | 持つ秘密 |
|---|---|---|---|
| `aurora-edge` | トンネル・相手の検査・隔離・自分の孤立化・設定の保存 | `aurora-edge-net`（外へ出る・ポート公開）、`aurora-internal` | ノードの鍵（`/data/identity.json`）、`AURORA_LINK_KEY` |
| `aurora-core` | 利用者・管理者向け API、相手への公開データの用意 | `aurora-internal`、`aurora-site`（frontend だけ）。どちらも internal | `AURORA_LINK_KEY` だけ（DB・MinIO・Redis・JWT の鍵は持たない） |

- edge は Atomosidea のどのサービスにも直接届かない（`aurora-internal` には core しかいない）。外へ出るのは `aurora-edge-net` からだけ。
- core はこの鯖の nginx の公開 API を**匿名で**読むだけ。管理者の確認は利用者のトークンで `/api/auth/me`。
  core は `atmosidea-network` に入らないので、Redis・MinIO・各サービスに直接は届かない（`aurora-site` には frontend しかいない）。
  core は外へは出られない（入るネットワークは `aurora-internal`・`aurora-site` だけで、どちらも `internal: true`）。外の鯖とのやり取りは
  edge を通すだけ。隔離・孤立化を Discord などに知らせる仕組みは無い（管理画面の出来事の記録と edge のログで見る）。
- edge・core は起動の直後に自分を Landlock で閉じ込める（何も実行できない、書けるのは edge の `/data` だけ。`internal/sandbox`）。
- 既存のサービスの変更は、nginx に `/api/aurora/` の行き先を足すことと、画面（ページ 3 つ・ヘッダーのリンク）だけ。

## 2. 守りたいことと、その手段

| 目標 | 手段 |
|---|---|
| ポートは Atomosidea 同士だけ | WireGuard は鍵を知らない相手のパケットに一切答えない（UDP はスキャンしても閉じて見える）。TCP は接続してから 10 秒のあいだに正しいハンドシェイクが通らなければ、何も返さずに切る（それまでに device へ渡すのは 16 件までで、WireGuard の形でないフレームはその場で切る。未認証の接続の枠が埋まれば古いものから追い出すので、鍵を知らない相手は CPU も接続の枠も奪えない）。外した・隔離した相手の TCP の接続はすぐ切る。登録した相手の公開鍵だけが通る。さらにトンネルの中で mTLS（相手の Ed25519 鍵のピン留め、トンネルのアドレスと鍵の両方が一致すること） |
| 他鯖の動画を見られる | `/aurora`（一覧）・`/aurora/<ノード>/videos/<ID>`（再生、HLS）・トップページの「ほかの鯖の動画」 |
| 接続は設定で自由に切り替え | 全体の ON/OFF（OFF でポートも閉じる）、共有の ON/OFF、相手ごとに「つなぐ」「見る」「見せる」 |
| 感染したら切って孤立化 | 管理者のボタン・`docker exec <edge> /aurora-edge isolate`・トリップワイヤー（内部 API の鍵の誤りが続く、core から決まりにない依頼が来る）。孤立化の前に全員へ `isolating` を送り、受けた側は自動でその鯖を隔離する。解除は解除コード（edge のログ・`status`）か `docker exec <edge> /aurora-edge release` |
| 他鯖も常に相互監視 | 依頼の検査（決まりにないパス・メソッド・`..`・回数・大きさ）と応答の検査（JSON の形・再生リストの形・TS の同期バイト・画像の種類・大きさ）を点数にし、しきい値で自動隔離。心拍（既定 30 秒ごと）で「最近隔離した相手」を知らせ合い、別々の鯖がしきい値（既定 2）以上同じ相手を知らせたら自分でも隔離（方針 `auto`、既定） |
| コンテナ抜けをさせない | `FROM scratch` の静的バイナリ、uid 65532、`read_only`、`cap_drop: ALL`、`no-new-privileges`、独自の seccomp（使うシステムコールだけ。32 ビットの互換 ABI（`int $0x80`）は通さない）、起動の直後の Landlock（execve 不可・`/proc/self/mem` を書き込みで開けない・書けるのは edge の `/data` だけ）、`ipc: none`（/dev/shm なし）と読み取り専用の /dev/mqueue、`pids_limit`・メモリ・CPU の上限、Docker ソケットなし、ホストのディレクトリのマウントなし。トンネルはユーザー空間（gVisor netstack）なので NET_ADMIN も /dev/net/tun も要らない |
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
| `AURORA_ALLOW_LOOPBACK_ENDPOINTS` | edge | 空 | **試験だけ**。`1` で相手の接続先にループバック（127.0.0.0/8・::1）を許す（起動時に警告を出す。招待の取り込みでも送るときでも）。リンクローカル・未指定・マルチキャストはこれでも断る。空と `0` は無効、ほかの値なら起動しない。本番の compose には書いていない |
| `AURORA_INTERNAL_CLIENTS` | edge | 空（compose は `aurora-core`） | 内部 API に依頼してよい接続元（ホスト名・IP・CIDR、カンマ区切り、16 個まで）。ほかからの依頼は鍵を見る前に 403 で、`internal_auth` に数えない。ホスト名は 30 秒ごとに引き直す（見つからない接続元が来たら 5 秒に 1 回まで引き直す）。`healthz` は誰でも。空なら接続元を問わない（起動時に警告） |
| `AURORA_PEER_MAX_BYTES_PER_SEC` | edge | `8388608`（8 MiB/s） | 1 つの相手へ送るメディア（TS・サムネイル）の速さの上限（バイト/秒）。0 で上限なし、ほかは 65536 以上 |
| `AURORA_LANDLOCK` | edge・core | `required` | 起動の直後に Landlock で自分を閉じ込める（何も実行できない、書けるのは edge の `AURORA_DATA_DIR` の下だけ、`/proc/self/mem` も書き込みで開けない。全部のスレッドに掛ける）。`required` は掛けられなければ起動しない、`best-effort` は警告を出して動く（Landlock の無い古いカーネル用）。ほかの値なら起動しない |
| `AURORA_CORE_LISTEN` / `AURORA_EXPORT_LISTEN` | core | `:8080` / `:8081` | 利用者・管理者向け／export API（core の `healthcheck` は `AURORA_CORE_LISTEN` のポートを見る） |
| `AURORA_EDGE_URL` | core | `http://aurora-edge:8080` | edge の内部 API（`http(s)://host[:port]` だけ） |
| `AURORA_SITE_URL` / `AURORA_SITE_HOST` | core | `http://frontend:80` / `localhost` | この鯖の nginx と、送る Host ヘッダー |

compose だけが読むもの：`COMPOSE_PROFILES=aurora`（edge・core を動かす）、`AURORA_UDP_PUBLISH` / `AURORA_TCP_PUBLISH`
（ホスト側のポート。既定 51820 / 7443）、`AURORA_PUBLISH_ADDR`（公開するホストの IPv4 アドレス。既定 `0.0.0.0`。4.11）。`AURORA_DATA_DIR`・`AURORA_INTERNAL_LISTEN`・`AURORA_CORE_EXPORT_URL`・core の
`*_LISTEN`・`AURORA_EDGE_URL`・`AURORA_SITE_URL` は compose に決めて書いてあり、`.env` では変えない。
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
  - 同時の接続は 256、同じ送信元（IPv4 はアドレス、IPv6 は /64）からは 8 まで。送信元ごとの上限を超えたら受け付けてすぐ閉じる。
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
| `POST /aurora/v1/signals` | 204 | 本文 `protocol.Signal`（16 KiB まで。超えたら 413 ＋ `KindOversizeReq`。`protocol.DecodeSignal` で `reports` を 32 件まで読みながら確かめ、`Clean()`、`NodeID` が mTLS の相手と同じ。違えば 400 ＋ `KindBadSignal`） |

パスの形：`{id}` は `^[a-z0-9]{10}$`、`{path}` は `playlist.m3u8` か `<数字 3〜4 桁>p/playlist.m3u8`・`<数字 3〜4 桁>p/segment<数字 3〜6 桁>.ts`、
ノード ID は `^[a-z2-7]{32}$`。大きさの上限（`Route.MaxBytes()`）：JSON 1 MiB、再生リスト 256 KiB、TS 64 MiB、サムネイル 5 MiB。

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
| ほか（記録だけ） | 0 | | |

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
  5 回間違えたら 10 分受け付けない＝そのあいだは正しいコードでも 429。孤立し直すと数え直す。孤立していなければ締め出し中でも 409）か、
  CLI `aurora-edge release`（`/data/release.request` を書く。`AURORA_TRIPWIRES` に関係なくいつも読む。ホストの操作なので回数の制限とは
  関係なく解け、制限も消す）。両方のファイルがあれば解除してから孤立する（閉じる側に倒す）。
  解除すると `release-code.txt` を消し、トリップワイヤーの数を消し、`tunnel.Up()` して有効な相手を戻す。
  相手の側でこちらが隔離されている場合は、相手の管理者の解除が要る。
- `aurora-edge status`：`/data` から読んだ状態（ノード ID・設定・孤立・相手）を出す（書き込まない。オンラインかどうかは出さない）。
  `--json` なら JSON（`node_id`・`node_id_display`・`tunnel_ip`・`name`・`settings`・`isolation`・`peers`。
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
| `POST /internal/v1/peers` | `{"invite","allow_view":true,"allow_share":true,"expected_node_id"?}`（`allow_*` は省けば true。`expected_node_id` は inspect で確かめたノード ID。表示の形でもよい）→ 200 `PeerStatus`。断るときは 400（形・期限・署名の誤りは全部 `invalid invite`、ほかに `node id differs from the confirmed one`・`this is our own invite`・`peer already registered`・`tunnel address collides ...`（ぶつかる相手が一度もつながっていなければ「has never connected; if that peer is an impostor, delete it ...」と名前を出す）・`invalid invite endpoint`・`invite endpoint ... is not allowed`（IP で書いたループバック・未指定・マルチキャスト・リンクローカル。ホスト名は送るときに確かめる）・`too many peers`） |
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
  "enabled": true, "allow_view": true, "allow_share": true,
  "quarantined": false, "quarantine_reason": "", "quarantined_at": 0,
  "online": true, "endpoint": "tcp://...", "last_handshake": 0, "last_heartbeat": 0,
  "remote_status": "ok", "remote_version": "...", "rx_bytes": 0, "tx_bytes": 0,
  "score": 0.0, "reports": [{"by": "...", "reason": "..."}], "added_at": 0, "verified_at": 0
}
```
`isolation.source` は `admin`・`cli`・`tripwire:<名前>`。`endpoint` は今使っている接続先（トンネルの状態から）。

取り次ぎ（`/internal/v1/fetch`）の検査：
- `{node}` が `NodeIDRe` に合い、`{rest}` が `ParsePeerPath` に合い、`KindSignals` でないこと。合わなければ 400 と `core_violation`。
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

### 4.8 core の API

**利用者向け**（nginx の `/api/aurora/` から。ログインは要らない。公開動画は匿名でも見られるのと同じ扱い）：

| メソッドとパス | 応答 |
|---|---|
| `GET /api/aurora/healthz` | `{"ok":true}`（ヘルスチェック用） |
| `GET /api/aurora/status` | `{"available":true,"enabled":bool,"isolated":bool,"name":"...","peers_online":n}`（`peers_online` は有効・`allow_view`・未隔離でオンラインの相手の数）。edge に届かなければ `{"available":false,"enabled":false}` |
| `GET /api/aurora/peers` | `{"peers":[{"node_id","node_id_display","name","online"}]}`（有効・`allow_view`・未隔離の相手だけ。全体が無効・孤立中なら `online` は false） |
| `GET /api/aurora/videos?q=` | `{"videos":[{...protocol.Video,"node_id","node_name"}],"errors":[{"node_id","error"}]}`（オンラインの相手に並行で問い合わせ：6 本ずつ、各 8 秒、全体 20 秒まで。相手は 32 まで、ほかは `errors` に `skipped`。200 件を相手ごとに順番に選び（下）、新しい順に並べる。全体が無効・孤立中なら空） |
| `GET /api/aurora/peers/{node}/videos?q=` | `{"videos":[{...protocol.Video,"node_id","node_name"}]}` |
| `GET /api/aurora/peers/{node}/videos/{id}` | `protocol.Video` ＋ `node_id`・`node_name` |
| `GET /api/aurora/peers/{node}/videos/{id}/thumbnail` | 画像（edge の Content-Type が許す画像で、中身もその種類のときだけ。残りに HTML などの印（4.4）があれば接続を切る） |
| `GET /api/aurora/peers/{node}/videos/{id}/hls/{path...}` | 再生リスト・TS |
| `GET /api/aurora/media-auth` | nginx の `auth_request` だけが使う（外からは nginx が 404）。`X-Original-URI` の配信の URI の相手が今も見てよい（全体が有効・孤立していない・相手が有効・`allow_view`・未隔離。オンラインかは問わない）なら 204、ほか（edge の状態が読めないときも）は 403 |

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
  （文字列は一覧と分け合う）約 0.5 MiB）。4 本で約 27 MiB。
- 合わせて 24 ＋ 27 ≈ 51 MiB。一覧を読むあいだの本文と Clean する前の中身は JSON の枠の側（下の 8 MiB の 4 倍、32 MiB まで）。
  最悪でも足して 83 MiB ほどで、GOMEMLIMIT 200 MiB より十分小さい。ふつうの使い方（相手が数個・見る人が 1 人）では 1 本の依頼の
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
- edge の 2xx・4xx はそのまま返す（4xx で本文が JSON でなければ `edge_error`）。edge の 401（鍵の食い違い）・3xx・5xx は 502 `edge_error`、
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

**export API**（`:8081`、edge からだけ、`X-Aurora-Key` と `X-Aurora-Peer` 必須、GET だけ）：

| メソッドとパス | 中身 |
|---|---|
| `GET /export/v1/hello` | edge が自分で答えるので core では 404（予約） |
| `GET /export/v1/videos?q=` | `siteclient.ListPublic` → `protocol.VideoList`（公開・チームなしをもう一度確かめ、最大 100 件） |
| `GET /export/v1/videos/{id}` | `siteclient.PublicVideo` → `protocol.Video`（毎回確かめる） |
| `GET /export/v1/videos/{id}/thumbnail` | 公開を確かめ、`thumbnail_path` が `^/videos/thumbnails/[A-Za-z0-9._-]{1,128}$` なら中身（先頭 512 バイトを `hls.SniffImage` で確かめ、画像でなければ 404。丸ごと読まずに流し、5 MiB を超えたら・残りに HTML などの印（4.4）があれば接続を切る） |
| `GET /export/v1/videos/{id}/hls/{path...}` | 公開を確かめ、`siteclient.OpenHLS`。再生リストは `hls.ValidatePlaylist`、TS は先頭を確かめる（だめなら 404） |

サムネイルと HLS の公開の確認は覚える（公開 60 秒・非公開 10 秒、1024 件まで）。丸ごと読む処理（一覧・覚えていない詳細・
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

    location ~ '^/api/aurora/peers/[a-z2-7]{32}/videos/[a-z0-9]{10}/(hls/|thumbnail$)' {
        limit_except GET HEAD { deny all; }
        if ($request_uri != $uri) { return 404; }   # キャッシュのキーと core に渡る URI を必ず同じにする
        auth_request /api/aurora/media-auth;          # キャッシュを見る前に、相手を今も見てよいかを core に聞く
        limit_req zone=req_static burst=500 nodelay; limit_conn conn_ip 100;
        set $aurora_core http://aurora-core:8080; proxy_pass $aurora_core; ...（同じ proxy_set_header）
        proxy_set_header Authorization ""; proxy_set_header Cookie "";
        proxy_read_timeout 60s;
        proxy_cache minio_cache; proxy_cache_key "a|$uri"; proxy_cache_valid 200 2m; proxy_cache_valid 404 10s;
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
  `updating` だけ）。相手の持ち主が動画を非公開にした・消したときは、この鯖のキャッシュに 2 分まで残る。
- 利用者のトークン・Cookie は core に渡さない（`/api/aurora/admin/` の Authorization だけ）。core の `Set-Cookie` も返さない。
- サイト全体の CSP に `frame-ancestors 'self'`、`X-Frame-Options: SAMEORIGIN`（利用者が上げたゲーム・静的サイト
  （`<id>.<host>`、同じサイトで localStorage のトークンが使える）が `/admin/aurora` を透明な iframe に入れて押させないように）。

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
  場面の順は 1〜9・11・12・13・10）：
  compose のプロジェクト `aurora-e2e`（`compose.e2e.yml`）。偽の Atomosidea 4 つ（公開・非公開・チーム限定の動画、本物の形の HLS。
  C は細工した中身・壊れた応答（500）・混んでいる応答（429）を返す）と、本物の edge・core を 4 組、攻撃者 1 つ
  （守った 13 個のコンテナはどれも本番と同じ制限・seccomp。`AURORA_ALLOW_LOOPBACK_ENDPOINTS` は付けない。心拍は 10 秒）：
  - 接続先：A は `udp://edge-a:51820`、B は `tcp://edge-b:7443`、C は両方、D は `udp://edge-d:51820`。
  - ネットワーク：`wan`（edge と攻撃者だけ。インターネットの代わり、`internal`）、ノードごとに `x-int`（edge と core）・`x-site`
    （core と偽の Atomosidea）・`x-ctl`（core の 8080 を `127.0.0.1:18181〜18184` に出すためだけ）。アドレスは 10.231.0.0/16 に決めてある。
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
    （通しに nginx を足すなら、ここを場面にする）。

## 5. 既知の制限

- **nginx の IP ごとの上限を core が全部で分け合う**：core の匿名の依頼（相手の鯖のための一覧・詳細・HLS）は、この鯖の nginx から見て
  全部 core の 1 つの IP から来る。`req_ip`（200 回/秒）・`req_static`（100 回/秒）・`req_api`（Authorization がないので IP ごとの 30 回/秒）・
  `conn_ip` に当たると、export は 503 `busy` を返す（相手の edge は点数にしない）。相手の利用者には「混み合っています」と出る。
- **非公開にした動画がしばらく見える**：export の公開の確認は 60 秒覚える。見る側の nginx は配信（HLS・サムネイル）の 200 を 2 分覚え、
  ブラウザーにも `private, max-age=300` を返す。非公開にしてもしばらくは相手の鯖で再生できることがある（隔離・孤立化・停止・
  「見る」を切ったときは nginx の auth_request で 3 秒ほどで止まるが、ブラウザーがすでに持っているものは消せない）。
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
