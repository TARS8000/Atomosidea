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
| `aurora-core` | 利用者・管理者向け API、相手への公開データの用意 | `aurora-internal`、`atmosidea-network` | `AURORA_LINK_KEY` だけ（DB・MinIO・Redis・JWT の鍵は持たない） |

- edge は Atomosidea のどのサービスにも直接届かない（`aurora-internal` には core しかいない）。
- core はこの鯖の nginx の公開 API を**匿名で**読むだけ。管理者の確認は利用者のトークンで `/api/auth/me`。
- 既存のサービスの変更は、nginx に `/api/aurora/` の行き先を足すことと、画面（ページ 3 つ・ヘッダーのリンク）だけ。

## 2. 守りたいことと、その手段

| 目標 | 手段 |
|---|---|
| ポートは Atomosidea 同士だけ | WireGuard は鍵を知らない相手のパケットに一切答えない（UDP はスキャンしても閉じて見える）。TCP は 10 秒以内にハンドシェイクが通らない接続を切る。登録した相手の公開鍵だけが通る。さらにトンネルの中で mTLS（相手の Ed25519 鍵のピン留め、トンネルのアドレスと鍵の両方が一致すること） |
| 他鯖の動画を見られる | `/aurora`（一覧）・`/aurora/<ノード>/videos/<ID>`（再生、HLS） |
| 接続は設定で自由に切り替え | 全体の ON/OFF（OFF でポートも閉じる）、共有の ON/OFF、相手ごとに「つなぐ」「見る」「見せる」 |
| 感染したら切って孤立化 | 管理者のボタン・`docker exec <edge> /aurora-edge isolate`・トリップワイヤー（内部 API の鍵の誤りが続く、core から決まりにない依頼が来る）。孤立化の前に全員へ `isolating` を送り、受けた側は自動でその鯖を隔離する。解除は解除コード（edge のログ）か `docker exec <edge> /aurora-edge release` |
| 他鯖も常に相互監視 | 依頼の検査（決まりにないパス・メソッド・`..`・回数・大きさ）と応答の検査（JSON の形・再生リストの形・TS の同期バイト・画像の種類・大きさ）を点数にし、しきい値で自動隔離。30 秒ごとの心拍で「最近隔離した相手」を知らせ合い、別々の 2 鯖以上が同じ相手を知らせたら自分でも隔離（方針 `auto`） |
| コンテナ抜けをさせない | `FROM scratch` の静的バイナリ、uid 65532、`read_only`、`cap_drop: ALL`、`no-new-privileges`、独自の seccomp（使うシステムコールだけ）、`pids_limit`・メモリ・CPU の上限、Docker ソケットなし、ホストのディレクトリのマウントなし。トンネルはユーザー空間（gVisor netstack）なので NET_ADMIN も /dev/net/tun も要らない |
| 専用の通信口から入られない | トンネルの中の API は読み取りだけ（GET）と小さな心拍（POST 16 KiB まで）。管理の API はトンネルからは届かない。edge は DB などの鍵を持たない。core が外に出すのは匿名で見えるものだけ |

## 3. 使い方（管理者）

1. `.env` に `COMPOSE_PROFILES=aurora`、`AURORA_LINK_KEY`（`setup.bat` がランダムに作る）、
   `AURORA_NODE_NAME`、`AURORA_PUBLIC_ENDPOINTS`（相手がつなぎに来る先。例 `tcp://203.0.113.5:7443,udp://203.0.113.5:51820`。NAT の内側なら空）を書く。
2. `docker compose up -d --build`。ルーター・クラウドのファイアウォールで UDP 51820（または TCP 7443）を開ける。
3. 管理者でログインし、ヘッダーのメニューの「Aurora-Link の設定」（`/admin/aurora`）で招待コードを作り、相手の管理者に渡す。
4. 相手の招待コードを「相手を追加」に貼る。**表示されたノード ID を電話などで相手と確かめる。**
5. 両方が追加すると数十秒でつながり、`/aurora` に相手の動画が出る。

切り替え：全体の「Aurora-Link を使う」、「この鯖の動画を見せる」、相手ごとの「つなぐ」「見る」「見せる」。

緊急時：「今すぐ孤立する」。解除コードは `docker logs <edge のコンテナ>` か `docker exec <edge> /aurora-edge status` で見られる。
ホストのウイルス検知・IDS からは `docker exec <edge> /aurora-edge isolate --reason "<理由>"` を呼べばよい。

---

## 4. 実装の契約

### 4.1 ファイルの置き場所

```
backend/aurora-link/
  go.mod                      module aurora-link（go 1.27.5、依存は wireguard-go と gVisor だけ）
  Dockerfile                  target: edge / core / attack（試験用）。FROM scratch、USER 65532
  seccomp/aurora.json         edge・core 共通の seccomp（許可リスト）
  cmd/aurora-edge/main.go     サブコマンド serve（既定）/ isolate / release / status / healthcheck
  cmd/aurora-core/main.go     サブコマンド serve（既定）/ healthcheck
  cmd/aurora-attack/main.go   試験用：鍵ファイルを使って任意の依頼をトンネルに流す（本番イメージには入れない）
  internal/identity           鍵・ノード ID・トンネルのアドレス・証明書（実装済み）
  internal/protocol           パス・JSON・上限・文字列の整え方（実装済み）
  internal/invite             招待コード
  internal/hls                再生リスト・TS・画像の検査
  internal/store              state.json
  internal/monitor            点数・出来事・回数制限・トリップワイヤー
  internal/tcpbind            TCP の conn.Bind
  internal/tunnel             wireguard-go + netstack + 複合 Bind
  internal/edge               edge の本体
  internal/core               core の本体
  internal/siteclient         この鯖の公開 API の利用者
  test/e2e/                   2〜3 ノードの通し試験（compose・偽の Atomosidea・試験スクリプト）
```

標準ライブラリの `net/http`（Go 1.22 以降のパターン `GET /x/{id}`）を使い、gin などの依存は足さない。
ログは `log/slog` の JSON（標準出力）。

### 4.2 環境変数

| 変数 | 使う側 | 既定 | 意味 |
|---|---|---|---|
| `AURORA_LINK_KEY` | edge・core | （必須、32 文字以上、16 進 64 文字を推奨） | 内部 API の鍵（ヘッダー `X-Aurora-Key`）。短い・空なら起動しない |
| `AURORA_NODE_NAME` | edge | `Atomosidea` | 最初の状態のノード名（あとで画面から変えられる） |
| `AURORA_UDP_PORT` / `AURORA_TCP_PORT` | edge | `51820` / `7443` | コンテナの中の待ち受け。0 で使わない |
| `AURORA_PUBLIC_ENDPOINTS` | edge | 空 | 招待に載せる接続先（カンマ区切り、`udp://` か `tcp://`） |
| `AURORA_DATA_DIR` | edge | `/data` | 鍵と状態 |
| `AURORA_INTERNAL_LISTEN` | edge | `:8080` | 内部 API |
| `AURORA_CORE_EXPORT_URL` | edge | `http://aurora-core:8081` | core の export API |
| `AURORA_HEARTBEAT` | edge | `30s` | 心拍の間隔 |
| `AURORA_TRIPWIRES` | edge | `internal_auth,core_violation,file` | 有効にするトリップワイヤー（`none` で全部無効） |
| `AURORA_MTU` | edge | `1280` | トンネルの MTU |
| `AURORA_CORE_LISTEN` / `AURORA_EXPORT_LISTEN` | core | `:8080` / `:8081` | |
| `AURORA_EDGE_URL` | core | `http://aurora-edge:8080` | |
| `AURORA_SITE_URL` / `AURORA_SITE_HOST` | core | `http://frontend:80` / `localhost` | この鯖の nginx と、送る Host ヘッダー |
| `ALERT_DISCORD_WEBHOOK_URL` | core | 空 | 隔離・孤立化を Discord に知らせる |

### 4.3 トンネル

- 鍵：`identity.LoadOrCreate(AURORA_DATA_DIR)`。トンネルのアドレス：`identity.TunnelIPFromWGPub`（`fd61:7572:6f72::/48` の /128）。
- 相手の AllowedIPs は相手のトンネルのアドレスの /128 だけ。接続先がある相手は PersistentKeepalive 25 秒。
- 相手のアドレスが自分・ほかの相手と同じになる招待は取り込まない（実際には起きないが確かめる）。
- WireGuard に載せる相手＝ `Settings.Enabled && !Isolation.Isolated && peer.Enabled && !peer.Quarantined`。
  `Settings.Enabled == false` か孤立中は `tunnel.Down()`（ポートを閉じる）。
- 接続先：`udp://host:port` は IP に解決してから渡し、5 分ごとに解決し直す。`tcp://host:port` は tcpbind がつなぐたびに解決。
- トンネルの中の待ち受けは `[自分のトンネル IP]:443` の TLS だけ。

### 4.4 トンネルの中の mTLS と HTTP（相手向け）

- TLS 1.3 だけ。証明書は `identity.TLSCertificate()`。
- 待ち受け側：`tls.Config.GetConfigForClient` で接続元のトンネル IP から相手を引き（いなければ切る）、
  `ClientAuth: RequireAnyClientCert` と `VerifyPeerCertificate`（相手の証明書の Ed25519 公開鍵 == 登録した鍵）。
  食い違えば `monitor.KindIdentityMismatch`（即隔離）。
- つなぐ側：相手ごとの `http.Client`。`DialContext` はトンネル（`[相手のトンネル IP]:443`）、`InsecureSkipVerify: true` ＋
  `VerifyPeerCertificate`（ピン留め）、`ServerName` は相手のノード ID。HTTP/2 は使わない（`TLSNextProto` を空に）。
- サーバーの制限：`ReadHeaderTimeout` 5 秒、`ReadTimeout` 15 秒、`WriteTimeout` 120 秒、`IdleTimeout` 60 秒、`MaxHeaderBytes` 8 KiB。
- 相手ごとの回数制限：1 秒 50 回・最大 200 回（`monitor.RateLimiter`）、同時 16 本。超えたら 429 ＋ `KindRateLimited`。

相手向けの API（パスは `protocol.ParsePeerPath` で読む。合わなければ 404 ＋ `KindUnknownPath`、`..` `%` `\` を含めば `KindTraversal`、メソッド違いは 405 ＋ `KindBadMethod`）：

| メソッドとパス | 応答 | 条件 |
|---|---|---|
| `GET /aurora/v1/hello` | `protocol.Hello` | 登録済みの相手なら誰でも |
| `GET /aurora/v1/videos?q=` | `protocol.VideoList` | 共有が ON・その相手の「見せる」が ON（違えば 403、点数なし） |
| `GET /aurora/v1/videos/{id}` | `protocol.Video` | 同上、公開でなければ 404 |
| `GET /aurora/v1/videos/{id}/thumbnail` | 画像（JPEG・PNG・WebP・GIF） | 同上 |
| `GET /aurora/v1/videos/{id}/hls/{path}` | 再生リスト・TS | 同上 |
| `POST /aurora/v1/signals` | 204 | 本文 `protocol.Signal`（16 KiB まで、`Clean()`、`NodeID` が mTLS の相手と同じ。違えば 400 ＋ `KindBadSignal`） |

`?q=` 以外のクエリは無視する。応答には `Cache-Control: no-store`（HLS・サムネイルは `private, max-age=300`）と
`X-Content-Type-Options: nosniff` を付け、Content-Type は `protocol.Route.ContentType()`（サムネイルは `hls.SniffImage`）。

edge は相手の依頼を core の export API に取り次ぐ：`GET {AURORA_CORE_EXPORT_URL}/export/v1/{rest}`、
ヘッダー `X-Aurora-Key` と `X-Aurora-Peer: <相手のノード ID>`。core の応答も edge が大きさの上限で切る。

### 4.5 心拍・知らせ・隔離

- 30 秒ごとに有効な相手全員へ `POST /aurora/v1/signals`（`type: heartbeat`、`status: ok`、
  `reports`：24 時間以内にこちらが隔離した相手（最大 32 件）、`version`）。
- 受けた側：相手の `last_heartbeat` を更新。`reports` の各件について
  - 対象が自分：`KindReportedUs` を記録（画面に「他の鯖にこの鯖が隔離されています」）。
  - 対象が自分の相手：`monitor.AddReport`。方針 `auto` で別々の鯖が `AlertThreshold` 以上なら、その相手を隔離（理由「<数> 鯖から隔離の知らせ」）。`warn` は記録だけ。`off` は無視。
- `type: isolating` を受けたら、その相手を隔離（理由「相手が孤立化：<理由>」、`KindPeerIsolating`）。解除はこちらの管理者が手で行う。
- 隔離＝ `peer.Quarantined = true`（理由・時刻）を保存し、WireGuard からその相手を外す。点数は残す。
- 解除（管理者）＝ `Quarantined = false`、`monitor.Reset`、WireGuard に戻す。
- オンライン＝最後のハンドシェイクが 180 秒以内、かつ最後の心拍（送れた・受けた）が 90 秒以内。

### 4.6 自分の孤立化

- 入口：内部 API `POST /internal/v1/isolate`（管理者の画面から）、CLI `aurora-edge isolate --reason ...`（`/data/isolate.request` を書く。edge が 2 秒ごとに見る）、トリップワイヤー。
- トリップワイヤー（`AURORA_TRIPWIRES`）：
  - `internal_auth`：内部 API の鍵の誤りが 60 秒に 5 回。
  - `core_violation`：core から決まりにない取り次ぎ（形の違うノード ID・パス、未登録の相手）が 60 秒に 3 回。
  - `file`：`/data/isolate.request` が置かれた。
- 手順：解除コード（ランダム 10 文字、`XXXXX-XXXXX`）を作り SHA-256 を保存 → 状態を保存（孤立中）→ 有効な相手全員へ
  `isolating` を並行に送る（各 3 秒まで）→ WireGuard の相手を全部外し `tunnel.Down()` → ログに解除コードを出し、`/data/release-code.txt`（0600）に書く。
- 孤立中：相手向けの API は届かない（ポートが閉じている）。内部 API の取り次ぎは 503 `{"error":"isolated"}`。設定の変更はできる。
- 解除：`POST /internal/v1/release-isolation {"code":...}`（定数時間で比べる。5 回間違えたら 10 分受け付けない）か、
  CLI `aurora-edge release`（`/data/release.request` を書く）。解除すると `tunnel.Up()` して有効な相手を戻す。
  相手の側でこちらが隔離されている場合は、相手の管理者の解除が要る。

### 4.7 edge の内部 API（core だけ、`X-Aurora-Key` 必須）

すべて JSON。誤りは `{"error":"<英語の短い理由>"}`。鍵の比べ方は `subtle.ConstantTimeCompare`。

| メソッドとパス | 本文 → 応答 |
|---|---|
| `GET /internal/v1/healthz` | 鍵なしで `{"ok":true}`（ヘルスチェック用） |
| `GET /internal/v1/status` | `Status`（下） |
| `GET /internal/v1/events?limit=100` | `{"events":[monitor.Event...]}`（新しい順、最大 500） |
| `POST /internal/v1/invite` | `{"ttl_hours":168}` → `{"code","node_id","name","endpoints","expires_at"}` |
| `POST /internal/v1/peers` | `{"invite","allow_view":true,"allow_share":true}` → `PeerStatus`（自分の招待・登録済み・期限切れ・署名違いは 400） |
| `PATCH /internal/v1/peers/{node}` | `{"name"?,"enabled"?,"allow_view"?,"allow_share"?}` → `PeerStatus` |
| `DELETE /internal/v1/peers/{node}` | 204 |
| `POST /internal/v1/peers/{node}/release` | 隔離を解く → `PeerStatus` |
| `PUT /internal/v1/settings` | `store.Settings` の一部（`enabled`,`share_enabled`,`node_name`,`alert_policy`,`alert_threshold`,`quarantine_threshold`）→ `Status` |
| `POST /internal/v1/isolate` | `{"reason"}` → `Status` |
| `POST /internal/v1/release-isolation` | `{"code"}` → `Status`（違えば 403） |
| `GET /internal/v1/fetch/{node}/{rest...}` | 相手の `GET /aurora/v1/{rest}`（`?q=` だけ渡す）。応答は検査済みの本文と正しい Content-Type |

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

取り次ぎ（`/internal/v1/fetch`）の検査：
- `{node}` が `NodeIDRe` に合い、登録済みで、`allow_view`・有効・未隔離。`{rest}` が `ParsePeerPath` に合い、`KindSignals` でない。
  合わなければ 400/404 と `core_violation` のトリップワイヤー（未登録・無効・隔離中・`allow_view` が OFF は 403/404 だけでトリップワイヤーにしない）。
- 相手の応答：200 以外は 404（相手の 404）・403・429 をそのまま、ほかは 502（`KindBadStatus`）。
  本文は `Route.MaxBytes()` で切り（超えたら `KindOversizeResp`、502）、
  JSON は `Clean()`、再生リストは `hls.ValidatePlaylist`、TS は `hls.CheckTSPrefix`、画像は `hls.SniffImage`。
  だめなら `KindInvalidResponse`、502。セグメントは先頭を確かめてから流し、途中で上限を超えたら接続を切る。
- 相手が `Hello.Status == isolating` を返したら、その相手を隔離する（`KindPeerIsolating`）。

### 4.8 core の API

**利用者向け**（nginx の `/api/aurora/` から。ログインは要らない。公開動画は匿名でも見られるのと同じ扱い）：

| メソッドとパス | 応答 |
|---|---|
| `GET /api/aurora/status` | `{"enabled":bool,"isolated":bool,"name":"...","peers_online":n}`（edge に届かなければ `{"enabled":false,"available":false}`） |
| `GET /api/aurora/peers` | `{"peers":[{"node_id","node_id_display","name","online"}]}`（有効・`allow_view`・未隔離の相手だけ） |
| `GET /api/aurora/videos?q=` | `{"videos":[{...protocol.Video,"node_id","node_name"}],"errors":[{"node_id","error"}]}`（オンラインの相手に並行で問い合わせ、各 8 秒まで、新しい順） |
| `GET /api/aurora/peers/{node}/videos?q=` | `{"videos":[...]}` |
| `GET /api/aurora/peers/{node}/videos/{id}` | `protocol.Video` ＋ `node_id`・`node_name` |
| `GET /api/aurora/peers/{node}/videos/{id}/thumbnail` | 画像 |
| `GET /api/aurora/peers/{node}/videos/{id}/hls/{path...}` | 再生リスト・TS |

core はパスを `protocol` の正規表現で確かめてから edge の `/internal/v1/fetch/...` を呼ぶ（だめなら 404。edge まで送らない）。
応答には `X-Content-Type-Options: nosniff`、HLS・画像には
`Content-Security-Policy: default-src 'none'; img-src 'self' data:; media-src 'self'; style-src 'unsafe-inline'; sandbox` を付ける。

**管理者向け**（`Authorization: Bearer <JWT>` を `/api/auth/me` で確かめ、`isAdmin == true` かつ `status == "active"` だけ。違えば 403）：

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

本文は 64 KiB まで。`/api/aurora/` 以外のパスは 404。

**export API**（`:8081`、edge からだけ、`X-Aurora-Key` と `X-Aurora-Peer` 必須）：

| メソッドとパス | 中身 |
|---|---|
| `GET /export/v1/hello` | edge が自分で答えるので core では 404（予約） |
| `GET /export/v1/videos?q=` | `siteclient.ListPublic` → `protocol.VideoList`（最大 100 件） |
| `GET /export/v1/videos/{id}` | `siteclient.PublicVideo` → `protocol.Video` |
| `GET /export/v1/videos/{id}/thumbnail` | 公開を確かめ、`thumbnail_path` が `^/videos/thumbnails/[A-Za-z0-9._-]{1,128}$` なら中身（`hls.SniffImage` で確かめる） |
| `GET /export/v1/videos/{id}/hls/{path...}` | 公開を確かめ（60 秒覚える）、`siteclient.OpenHLS`。再生リストは `hls.ValidatePlaylist`、TS は先頭を確かめる |

core は 30 秒ごとに edge の出来事を読み、`quarantine`・`self_isolation`・`peer_isolating`・`reported_us` を Discord に送る（Webhook があるとき）。

### 4.9 nginx（frontend/nginx.conf）

```nginx
# Aurora-Link（任意の機能。aurora-core が無くても nginx が起動するよう、変数と resolver で行き先を遅れて解決する）
location ~ '^/api/aurora/peers/[a-z2-7]{32}/videos/[a-z0-9]{10}/(hls/|thumbnail$)' {
    limit_except GET HEAD { deny all; }
    limit_req zone=req_static burst=500 nodelay;
    limit_conn conn_ip 100;
    resolver 127.0.0.11 valid=10s ipv6=off;
    set $aurora_core http://aurora-core:8080;
    proxy_pass $aurora_core;
    proxy_cache minio_cache; proxy_cache_key "a|$uri"; proxy_cache_valid 200 10m; proxy_cache_valid 404 10s;
    ...（CSP・nosniff は core が付ける）
}
location /api/aurora/ {
    limit_req zone=req_api burst=100 nodelay; limit_conn conn_ip 50;
    resolver 127.0.0.11 valid=10s ipv6=off;
    set $aurora_core http://aurora-core:8080;
    proxy_pass $aurora_core;
    client_max_body_size 64k;
}
```

### 4.10 画面

- `frontend/src/api/aurora.ts`：型と呼び出し（axios。認証ヘッダーは AuthContext の interceptor が付ける）。
- `/aurora`（`AuroraPage.tsx`）：状態の帯（無効・孤立中・オンラインの鯖の数）、鯖の絞り込み、検索、動画カード（サムネイル・題・鯖の名前）。
- `/aurora/:node/videos/:id`（`AuroraVideoPage.tsx`）：hls.js の再生、題・説明（文字としてだけ表示。リンクにしない）、「<鯖の名前> の動画」。
- `/admin/aurora`（`AuroraAdminPage.tsx`、管理者だけ）：この鯖（名前・ノード ID・接続先・招待コードの作成とコピー）、
  設定（全体・共有・知らせの方針としきい値・隔離の点数）、相手の表（オンライン・最後の通信・点数・隔離の理由、
  つなぐ／見る／見せるの切り替え、隔離の解除、削除）、相手の追加（招待コードを貼る → ノード ID を確かめてから追加）、
  緊急の孤立化と解除、出来事の記録。15 秒ごとに更新。
- ヘッダー：だれにでも「Aurora」のリンク、管理者のメニューに「Aurora-Link の設定」。

### 4.11 compose

- `docker-compose.yml` に `aurora-edge`・`aurora-core` を `profiles: ["aurora"]` で足す（既存の起動には影響しない）。
- 両方：`read_only: true`、`user: "65532:65532"`、`cap_drop: [ALL]`、
  `security_opt: [no-new-privileges:true, seccomp=./backend/aurora-link/seccomp/aurora.json]`、`pids_limit: 64`、
  メモリ 256m・CPU 1、`ipc: private`、healthcheck はサブコマンド。
- edge：`ports: ["${AURORA_UDP_PUBLISH:-51820}:51820/udp", "${AURORA_TCP_PUBLISH:-7443}:7443/tcp"]`、
  ボリューム `aurora_edge_data:/data`、ネットワーク `aurora-edge-net`（通常のブリッジ）・`aurora-internal`（`internal: true`）。
- core：ネットワーク `aurora-internal`・`atmosidea-network`。ボリュームなし。

### 4.12 試験

- 単体：各パッケージの `_test.go`（`go test ./...`）。`protocol.ParsePeerPath`・`hls.ValidatePlaylist`・`invite.Parse` はファズも。
- 通し（`backend/aurora-link/test/e2e/`）：偽の Atomosidea 2 つ（公開・非公開・チーム限定の動画、本物の形の HLS）と
  edge・core を 2 組（本番と同じ制限・seccomp）、つなぐ・見る・切り替え・隔離・孤立化・攻撃（未登録の鍵、
  鍵なしの TCP・UDP、決まりにないパス、細工した再生リスト・巨大な応答）・コンテナの制限（root でない、書けない、シェルがない）を確かめる。
