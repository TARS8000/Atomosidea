# ID 鯖を出す案（I6：公開の名前・https・Google・VM・出す順番）

> **2026-12-25：案（文書だけ）。** 設定・VM・Google・Tailscale にはまだ何も手を付けていない。
> 設計は [AuroraLoginIdServer.md](AuroraLoginIdServer.md)（6.1 の I6）。移す日の手順は [Auth.md](Auth.md) の「ID 鯖へまとめて移す」。
> 前提（オーナーの決定）：ID 鯖は別の小さい VM 1 台＋毎日のバックアップ。Google ログインは ID 鯖だけ。ID 鯖を作ってから本番に出す。
> Atomosidea の Tailscale 公開は、GitHub の専用 org で作る**専用の tailnet**（個人の tailnet ではない。試しは API トークン方式）。
>
> 決めることは 5 章。**オーナーは 10 個ともおすすめのままで決めた（2026-12-25）。9（テナント）は見直し（PR #57）を受けて決め直し、「ID 鯖用の新しい隔離テナントを作る」になった。**
> 週 1 回のバックアップの置き先は「家の NAS か PC（どれかはあとで教える）」（オーナーの答え）。
> PR #57 の見直しの「マージ前に直すもの」1〜4 と「あとでよいもの」を直した（本文に「見直し 1」などと書いた）。

## 0. 要点

| | おすすめ |
|---|---|
| 公開の名前 | 専用 tailnet の Funnel：`https://atomosidea-id.<tailnet>.ts.net/`（1 章の案 A） |
| 証明書 | tailscaled が Let's Encrypt で自動で取り、自動で更新する。オーナーの手は「tailnet で HTTPS を有効にする」の 1 回だけ |
| 本番から ID 鯖へのつながり | **本番の edge が ID 鯖の `wss://atomosidea-id.<tailnet>.ts.net/aurora-link/v1/tunnel`（Funnel の https の中の WebSocket）へつなぎに行く**（1.3。2026-12-25 のオーナーの決定）。手元の作品鯖と同じ道。ポリシーの grant と本番の `--aurora-tcp` は使わない。ID 鯖の VM のホストの tailscale は Funnel のために置く |
| Google の戻り先 | `https://atomosidea-id.<tailnet>.ts.net/api/auth/google/callback`（`APP_URL` ＋ `/api/auth/google/callback`。コードがこの形で作る） |
| VM | 2 vCPU / 2 GB / 20 GB ＋スワップ 4 GB、`docker: true`、`ports` なし。**ID 鯖用の新しい隔離テナントに置く（5 章の 9。オーナーの決定）。** **全体の RAM の上限（40 GB）を今 39 GB 使っているので、先にサーバー側の上限を 42 GB に上げる**（3 章） |
| Tailscale のポリシー | ID 鯖まわりは**手で書く**（`setup.sh` の「鯖どうしを見えなくする」はタグが 2 つだと穴を開けるため、使わない。1.3。見直し 1） |
| バックアップ | VM の中で毎日 `backup.sh` → tars-server が引き取って storage VM へ。週 1 回、家の NAS か PC にも（どれかはオーナーがあとで決める） |

---

## 1. 公開の名前と https

### 1.1 名前の案

ID 鯖は利用者のブラウザが開く（登録・ログイン・コードの入力・Google から戻る先）ので、インターネットから届く https の名前が要る。
deskmini の VM はふつう Tailscale からしか届かない（[vms の README](https://github.com/TARS-WorkStation/vms)「接続」）ので、外へ出す道が要る。

| | **案 A：専用 tailnet の Funnel（おすすめ）** | 案 B：自分のドメイン＋Cloudflare Tunnel | 案 C：個人の tailnet の Funnel |
|---|---|---|---|
| 名前 | `https://atomosidea-id.<tailnet>.ts.net/` | `https://id.<自分のドメイン>/` | `https://<名前>.<個人の tailnet>.ts.net/` |
| 証明書 | tailscaled が Let's Encrypt で取る・更新する（下の 1.2） | Cloudflare が出す（端は Cloudflare、Cloudflare → ID 鯖は cloudflared のトンネル） | A と同じ |
| 費用・新しいもの | 無し（専用 tailnet は作る予定のもの） | ドメインの年額。Cloudflare のアカウントと cloudflared | 無し |
| Google | 戻り先に使える（`ts.net` は公開のサフィックスの一覧に載っている）。ただしドメインの持ち主の確かめ（ブランドの確認）は通らない見込みで、同意画面にアプリ名・ロゴが出ないことがある。ログインそのものはできる | ドメインの確かめができ、同意画面にアプリ名・ロゴを出せる | A と同じ |
| 弱いところ | 名前に tailnet の名前が入り、あとで変えられない（変えると Google・`APP_URL`・本番の設定を全部直す）。証明書の公開台帳（CT ログ）に名前が載る。Tailscale に頼る | TLS を Cloudflare が解く（中身が Cloudflare に見える）。ドメインの更新を忘れると全部止まる。`nginx.id.conf` の接続元 IP の扱いを cloudflared 向けに変える | **オーナーの決定で使わない**（個人の tailnet の名前が公開台帳に載る・個人の機器と同じ tailnet に公開の鯖が入る） |

**案 A にする。** 本番も同じ専用 tailnet で出す予定なので、名前の付け方・道具・証明書の取り方がそろう。
あとで案 B に移るのは難しくない（ID 鯖の `APP_URL` と Google の戻り先を足し替え、本番の画面のリンクが変わるだけ。Aurora-Link はノードの鍵でつながるので名前に関係しない）。

**名前の決め方**（5 章の 1・2）

- `<tailnet>`：専用 tailnet の DNS の名前（`tailXXXX.ts.net` のような番号か、Tailscale が出す候補から選ぶ読みやすい名前）。
  **最初の証明書を取る前に決め、そのあと変えない**（変えると URL が全部変わる）。
- ホスト名：`atomosidea-id`（VM の名前と同じにして取り違えを防ぐ）。ほかの案は `id`・`login`（短いが、何の鯖か分かりにくい）。
- 本番は同じ tailnet の別の名前（`tailscale/setup.sh` の既定は `atomosidea-web`）。Google の戻り先に入るのは ID 鯖の名前だけ。

### 1.2 証明書の取り方と更新

- 専用 tailnet で**一度だけ「HTTPS を有効にする」**（管理画面の DNS の画面。API で断られたら管理画面で押す。[Tailscale.md](Tailscale.md) 2 章の 2）。
  このとき、公開台帳にマシン名と tailnet の名前が載ることに同意する。
- Funnel（`tailscale funnel`）を始めると、tailscaled が Let's Encrypt から `atomosidea-id.<tailnet>.ts.net` の証明書を取り、期限の前に自動で更新する。cron も certbot も要らない。
- 気をつけること：
  - **ノードを作り直すときは、先に tailnet から前のノードを消す。** 同じ名前のノードが残っていると、新しいノードは `atomosidea-id-1` になり、URL が変わる（Google の戻り先と食い違い、Google のログインが `redirect_uri_mismatch` で止まる）。
  - Let's Encrypt には同じ名前で週 5 枚の上限がある。ノードを何度も作り直さない（tailscaled の状態 `/var/lib/tailscale` を残す）。
  - タグつきのノードは鍵の期限が既定で切れない。切れる設定にした tailnet なら、ID 鯖のノードだけ期限を外す。
  - 月 1 回ほど期限を見る：`echo | openssl s_client -connect atomosidea-id.<tailnet>.ts.net:443 -servername atomosidea-id.<tailnet>.ts.net 2>/dev/null | openssl x509 -noout -enddate`（残り 30 日を切っていたら tailscaled のログを見る）。

### 1.3 本番から ID 鯖へのつながり方

つながりは 2 つある。

1. **利用者のブラウザ → 本番・ID 鯖**：どちらも Funnel の https。特別なことは無い。
2. **本番 ↔ ID 鯖（Aurora-Link のトンネル。証明・鍵の控え・許可の確かめが通る）**：WireGuard を運ぶ道。ここが難しい（下の表は、`wss://` の道ができる前に比べたもの）。
   - deskmini の VM の `ports` は `172.16.2.1`（ホスト）からしか開かない（vm-admin の ARCHITECTURE 7.5）。本番の VM から ID 鯖の VM の 7443 へは、Floating IP でも内部 IP でも届かない。
   - Funnel は TLS の名前で振り分けるので、WireGuard の TCP は運べない（[Tailscale.md](Tailscale.md) 5 章「Aurora-Link」）。
   - サイドカー（ユーザー空間のネットワーク）の tailscale は、ほかのコンテナに tailnet への道を作らない。aurora-edge には SOCKS などの中継を使う作りが無いので、**サイドカーどうしでは edge から相手の 100.x へつなげない**。
   - Aurora-Link は片方だけがつなぎに行ければよい（`AURORA_PUBLIC_ENDPOINTS` は「NAT の内側なら空」。[AuroraLink.md](AuroraLink.md)）。

| | 案 1：ID 鯖の VM のホストに tailscale（**前の決定。やめた**） | 案 2：両方サイドカー＋edge に SOCKS の中継 | 案 3：deskmini のホストで中継 |
|---|---|---|---|
| 形 | ID 鯖の VM に tailscale を入れ（TUN あり）、専用 tailnet の 1 台（タグ `tag:atomosidea-id`）にする。本番はサイドカー（`tag:atomosidea`）に `--aurora-tcp` を付け、7443 を tailnet の中だけに出す。**ID 鯖の edge が本番の 100.x:7443 へつなぎに行く**（コンテナ → VM のホスト → tailscale0。Docker が送信元を書き換える） | aurora-edge に「サイドカーの SOCKS5 を通ってつなぐ」設定を足し、サイドカーに `TS_SOCKS5_SERVER` を付ける | tars-server に TCP の中継（例 `172.16.2.1:17443 → ID 鯖の 172.16.2.x:7443`）を置き、本番の edge がそこへつなぐ |
| 足すもの | ポリシーに 1 行（`tag:atomosidea-id` → `tag:atomosidea` の `tcp:7443` だけ許す）。ID 鯖の公開はホストの `tailscale funnel` で | aurora-edge のコード（つなぎ方・試験）。新しい PR | ホストの設定（systemd か nftables）。VM からホストへの新しい接続がホストの nftables で通るかの確かめも要る |
| 良いところ | コードを変えない。ID 鯖の VM は ID 鯖だけなので、ホストの tailscale がほかとぶつからない。ID 鯖からは外への 7443 だけ、本番には受け口が増えない | 本番・ID 鯖とも今の道具（`tailscale/setup.sh`・`run.sh`）のまま | Tailscale に頼らない |
| 弱いところ | ID 鯖は `tailscale/setup.sh`・`run.sh` を使わず、コマンドを手で流す（2 章・4 章に書いた数行） | コードと試験が増える | deskmini のホストに ID 鯖の大事な道が乗る。UPS・OpenStack と同じホストの設定を増やす |

**決定（2026-12-25、オーナー）：本番も ID 鯖の `wss://` へつなぎに行く（案 W）。** 前は案 1 にしていたが、手元の作品鯖（NAT の後ろ）を ID 鯖に入れるために
Funnel の https の中の WebSocket（`wss://`）で Aurora-Link をつなぐ道を足したので（[AuroraLink.md](AuroraLink.md) 4.3.1、[AuroraLoginIdServer.md](AuroraLoginIdServer.md) 1.8）、本番も同じ道にそろえる。

- **形**：ID 鯖は `https://atomosidea-id.<tailnet>.ts.net/aurora-link/v1/tunnel` で待つ（nginx が aurora-edge の 7444 へ渡す。`compose.id.yml` のまま）。
  ID 鯖の `AURORA_PUBLIC_ENDPOINTS` に `wss://atomosidea-id.<tailnet>.ts.net/aurora-link/v1/tunnel` を書き、ID 鯖の招待にこれが入る。
  本番は ID 鯖の招待を足すだけで、本番の edge が外向きの 443 で ID 鯖へつなぎに行く（本番 → インターネット → Tailscale の Funnel の中継 → ID 鯖の VM の tailscale → nginx → edge）。
- **使わないもの**：ポリシーの grant（`tag:atomosidea-id` → `tag:atomosidea` の `tcp:7443`）、本番の `--aurora-tcp`（本番のサイドカーの 7443）、本番の `AURORA_PUBLIC_ENDPOINTS` に `tcp://100.x.y.z:7443` を足すこと。
  ID 鯖とつなぐために本番を tailnet に入れることも要らない（本番を Tailscale で出すかは別の話。6.1）。
- **残すもの**：ID 鯖の VM のホストの tailscale（Funnel で https を出すため。tailnet の中の道には使わない）。
- **良いところ**：本番にも ID 鯖にも受け口が増えない（ID 鯖は Funnel の 443 だけ、本番は外向きの 443 だけ）。tailnet の中で鯖から鯖へ届くルールが 1 つも無い。手元の作品鯖と同じ道なので、確かめも 1 つで済む。
- **弱いところ**：本番 ↔ ID 鯖のトンネルが Tailscale の Funnel の中継を通る（Funnel が止まると、新しいログインも止まる。もともと利用者も Funnel で ID 鯖に来るので、止まる範囲は変わらない。ログイン中の人は 7 日の猶予で続く）。
  本番の Atomosidea を `wss://` の入った版（PR #58 のあと）に上げることが要る（4.1 の 9 の前提）。
- 本番の招待には今の `tcp://172.16.2.109:7443` が入っている。ID 鯖の edge もこれへつなぎに行こうとするが、隔離 VM からは届かないので失敗し続けるだけ（害は無い。ログに出る）。気になるなら本番の招待を作り直すときに外してよい。

#### ポリシーは手で書く（見直し 1）

`tailscale/setup.sh` の「鯖どうしを見えなくする」（[Tailscale.md](Tailscale.md) 7 章）は、タグが `tag:atomosidea` 1 つのときを前提にしている。
全部へ届くルールの送り元に「`tagOwners` にあるほかのタグ」を全部入れるので、`tag:atomosidea-id` を足すと次の穴が開く：

- 本番で `setup.sh apply`（既定で見えなくする）を流すと、`tag:atomosidea-id` が送り元に入り、**ID 鯖から tailnet の全部（本番のサイドカーの全部のポート、オーナーの機器）に届く**。
- `mint-key --tag tag:atomosidea-id` を流すと、逆に `tag:atomosidea` が送り元に入り、**本番のサイドカーから ID 鯖の VM の全部のポート（sshd の 22、`.env` の画面の 8999 も）に届く**。本番が乗っ取られると ID 鯖の `.env` を書き換えられる。

そこで、**専用 tailnet のポリシーは全体を手で書き、`setup.sh` には書き換えさせない**：

- 鍵は `tailscale/setup.sh mint-key --tag tag:atomosidea-id --mode funnel --no-isolate --no-policy-edit --expiry 30m --out <鍵のファイル>` か、管理画面（Settings → Keys。タグつき・使い捨て・承認済み・短い期限）で作る。
- 本番の `setup.sh apply` にも `--no-isolate` を付ける（`--no-policy-edit` も付け、足りないものは `POLICY_SNIPPET` を見て手で足す）。
- 目印のタグ `tag:atomosidea-rule` は使わない（ポリシーに置かない）。

専用 tailnet のポリシーの全体の形（HuJSON。管理画面の Access controls に貼り、保存のときの検証で通ることを見る）：

```jsonc
{
  "tagOwners": {
    "tag:atomosidea":    ["autogroup:admin"],   // 本番のサイドカー（本番を Tailscale で出すときだけ。ID 鯖とのつながりには使わない）
    "tag:atomosidea-id": ["autogroup:admin"]    // ID 鯖の VM のホストの tailscale（Funnel のため）
  },
  "grants": [
    // メンバー（オーナーの機器）から全部へ。タグ（鯖）はどちらも送り元に入れない
    {"src": ["autogroup:member"], "dst": ["*"], "ip": ["*"]}
    // 鯖から鯖への grant は置かない（本番 ↔ ID 鯖の Aurora-Link は Funnel の wss:// で、tailnet の中を通らない）
  ],
  "nodeAttrs": [
    {"target": ["tag:atomosidea", "tag:atomosidea-id"], "attr": ["funnel"]}
  ]
  // ssh・dns などの節は、tailnet を作ったときのものをそのまま残す
}
```

- 既定の「全員から全部へ」（`"src": ["*"]`）は消して、上の 1 行目に置き換える。
- ID 鯖（`tag:atomosidea-id`）へ届くルールは、メンバーからのほかに無い（利用者・本番・手元の作品鯖は Funnel で外から 443 に来るだけ）。tailnet の中では、本番から ID 鯖へも、ID 鯖から本番・オーナーの機器へも何も届かない。
- この tailnet にほかの人の鯖を `mint-key` で配るようになったら、このポリシーを見直す（そのときは `setup.sh` の直し（6 章）を先に）。
- **`autogroup:member` の広さ**（2 回目の見直しのあとで 1）：専用 tailnet は GitHub の専用 org で作るので、その org の人が tailnet にログインすると `autogroup:member` になり、ID 鯖の VM の全部のポート（22・8999 も）に届く。
  org の人がオーナーだけなら今のままでよい。人を足すときは、1 行目の送り元を `autogroup:admin` にするか、tailnet の「ユーザーの承認」「機器の承認」を有効にしてから足す。

**届かないことの確かめ**（4.1 の 7 と 9 のあと。期待と違ったら、本番とつなぐのを止めてポリシーを直す。「本番のサイドカー」の行は、本番を同じ tailnet に入れたときだけ）：

| から | へ | 期待 | 見方 |
|---|---|---|---|
| 本番のサイドカー | ID 鯖の 100.x の 22・8999・3001 | 届かない | サイドカーの中で `tailscale nc <ID 鯖の 100.x> 22`（8999・3001 も） |
| ID 鯖の VM | 本番のサイドカーの 100.x の 443 | 届かない | ID 鯖の VM で `nc -vz -w 5 <本番の 100.x> 443` |
| ID 鯖の VM | オーナーの機器（tailnet にあるもの全部） | 届かない | `tailscale ping`・`nc -vz` で 1 台ずつ |
| 本番のサイドカー | オーナーの機器（tailnet にあるもの全部） | 届かない | サイドカーの中で `tailscale nc <機器の 100.x> <ポート>`（ポリシーの形からは届かないが、本番の側からも確かめる） |
| ID 鯖の VM | 本番のサイドカーの 100.x の 7443 | 届かない（grant を置かないので。前の案 1 では届くはずだった） | `nc -vz -w 5 <本番の 100.x> 7443` |
| ID 鯖の VM | 本番の `172.16.2.109:7443`（本番の招待にある接続先） | 届かない | ID 鯖の VM で `nc -vz -w 5 172.16.2.109 7443` |
| 本番の edge | ID 鯖の `wss://atomosidea-id.<tailnet>.ts.net/aurora-link/v1/tunnel` | **届く** | 両方の `/admin/aurora` で相手が「オンライン」。本番の VM で `curl -s -o /dev/null -w '%{http_code}\n' https://atomosidea-id.<tailnet>.ts.net/aurora-link/v1/tunnel` が `400`（Upgrade の無い依頼を edge が断る。`502` なら ID 鯖の edge が止まっている） |

### 1.4 接続元の IP（設計書 1.7 の注意）

Funnel の後ろでは、nginx から見た接続元は全員 tailscaled（ID 鯖ではホストの Docker のゲートウェイ）になり、IP ごとの上限が鯖全体の上限に戻る。
Aurora-Link の `wss://` の道（[AuroraLink.md](AuroraLink.md) 4.3.1）では、鍵を持たない人が匿名で作品鯖・本番の新しい接続（つなぎ直し）を止められることになる（PR #58 の見直し 1）。
Funnel は本物の接続元を `X-Forwarded-For` に入れて渡す（外の報告による。実機で確かめる）。

- **作り（PR #58 で入れた）**：nginx の起動のたびに `frontend/docker-entrypoint.d/45-real-ip.sh` が、`NGINX_REAL_IP_FROM` の IP（1 つずつ、4 つまで。CIDR・`0.0.0.0`・`::` は断る）を
  `set_real_ip_from` に、`NGINX_REAL_IP_HEADER`（既定 `X-Forwarded-For`）を `real_ip_header` に書き、`real_ip_recursive off`（いちばん後ろの 1 つだけを使う）にする。
  値が違えば何も書かない（ヘッダーを信じない側に倒す）。IPv6 は組の数・`::` の回数まで確かめ（`1:::2` のような壊れた形は断る）、書いたあとに `nginx -t` でその部分だけを確かめて、通らなければ消す（nginx の起動は止めない。PR #58 の見直し 2 のあとで 2）。
  読むのは `nginx.id.conf` だけ（作品鯖の `nginx.conf` は変わらない）。`ID_REAL_IP_FROM` が空で WebSocket の道がある（ID 鯖の）ときは、nginx の起動の記録に `real-ip: WARN: NGINX_REAL_IP_FROM ... is empty` を出す（同 5）。
  `compose.id.yml` では `.env` の `ID_REAL_IP_FROM`・`ID_REAL_IP_HEADER` から渡す（空なら今までどおり）。
  edge へ渡す `X-Real-IP` も nginx の接続元（`$remote_addr`）なので、edge の送信元ごとの上限も作品鯖ごとになる。
  nginx の IP ごとの上限（ログイン・登録・トンネルなど）は、IPv4 はアドレスごと、**IPv6 は /64 ごと**に数える（`map $remote_addr $ip_limit_key`。edge の数え方と同じ。アドレスを替えるだけで上限を逃れられないように。同 3）。
  本当の接続元に替えると、ログインの IP ごとの上限は「全員で 20 回/分」から「1 人（1 つの送信元）20 回/分」になる（設計どおり。アカウントごとのロックアウトはある）。
  試験：`frontend/test/nginx-id-test.sh`（決まった入口からだけ使う・いちばん後ろだけ・ほかの入口・CIDR・`0.0.0.0`・空・壊れた IPv6・空のときの WARN・IPv6 を /64 で数える）。
- **VM での値**（3.3）：ID 鯖では frontend の公開を `127.0.0.1:3001` だけにし（`make-compose.py` で決め打ち）、**`atmosidea-network`**（frontend がいる網のうち、internal でない唯一のもの）の
  サブネットを固定する。`127.0.0.1:3001` → docker-proxy の送信元はこのゲートウェイになる見込みなので、`ID_REAL_IP_FROM` はそのゲートウェイの 1 つだけ（例：サブネット `172.31.250.0/24` ならゲートウェイ `172.31.250.1`。見直しのあとで 2）。
  本番（サイドカー）は [Tailscale.md](Tailscale.md) 5 章の「サイドカーの IP を固定して `set_real_ip_from`」と同じ考え（本番の nginx.conf は別の PR）。
  - **手元で `compose.id.yml` を使うとき**：既定の公開 `${ID_HTTP_PUBLISH:-3001}` は全部のアドレスで待ち受け、docker-proxy を通る接続（IPv6 など）もゲートウェイから来る。そのままだと外の人もゲートウェイの IP として来てヘッダーで偽れるので、**`ID_REAL_IP_FROM` を入れるなら `ID_HTTP_PUBLISH=127.0.0.1:3001` にする**（VM では `make-compose.py` が決め打ちするので要らない。同 6）。
  - **同じ送信元で上限を分け合うもの**：本番の edge と、家の中の手元の作品鯖・オーナーのブラウザーは、ID 鯖から見て同じ送信元（家の回線のグローバル IP）になる。同じ送信元の上限（edge の 8 本・5 本/秒、nginx のトンネルの 60 回/分・16 本、ログインの 20 回/分）を分け合う。今の台数なら足りる（同 6）。
- **確かめ（作る段。4.1 の 7）**：
  1. ID 鯖の VM で、nginx のアクセスログの接続元（先頭）を見ながら、スマホのモバイル回線から `https://atomosidea-id.<tailnet>.ts.net/` を開く → 接続元がスマホの IP になる。
  2. スマホ（か tailnet の外の機械）から `curl -H 'X-Forwarded-For: 1.2.3.4' https://atomosidea-id.<tailnet>.ts.net/api/auth/config` → 接続元が `1.2.3.4` にならない（tailscaled が後ろに本物を足し、いちばん後ろだけを使うので）。
     **WebSocket の Upgrade でも同じことを見る**（Upgrade は別の道で中継されることがあるため。PR #58 の見直し 2 のあとで 1）：
     `curl -i -H 'X-Forwarded-For: 1.2.3.4' -H 'Connection: Upgrade' -H 'Upgrade: websocket' -H 'Sec-WebSocket-Version: 13' -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' -H 'Sec-WebSocket-Protocol: aurora-link.v1' https://atomosidea-id.<tailnet>.ts.net/aurora-link/v1/tunnel`
     → nginx のアクセスログの `/aurora-link/v1/tunnel` の行の接続元が `1.2.3.4` にならない（スマホの IP になる。101 のあとは何も送らずに切れてよい）。
     作りは全部「tailscaled が `X-Forwarded-For` のいちばん後ろに本物を足す（か上書きする）」にかかっている。どちらかで `1.2.3.4` になったら `ID_REAL_IP_FROM` を空に戻し、下の「確かめられなかったとき」にする。
     **`ID_REAL_IP_HEADER` を tailscaled が付けないヘッダーに変えると、外の人がそのヘッダーを書いて接続元を偽れるようになる**（入口が必ず付ける・上書きするヘッダーだけを書く）。
  3. VM の中から `curl -H 'X-Forwarded-For: 1.2.3.4' http://127.0.0.1:3001/api/auth/config` → **接続元が `1.2.3.4` になる**（ゲートウェイを信じているので、VM の中の人は偽れる。VM の中にいる人は ID 鯖の全部を触れるので、これは受け入れる）。
     ssh のポート転送（`ssh -L 3001:127.0.0.1:3001`）で画面を開く管理者も、同じゲートウェイから来る（接続元はゲートウェイか、ヘッダーに書いた値になる）。ssh で入れる人は VM の中の人と同じなので、これも受け入れる（同 6）。
  4. `.env` に `ID_REAL_IP_FROM` が入ったまま、ゲートウェイの IP が変わっていないか（`docker network inspect` の Gateway）。nginx のログに `real-ip: trusting ...` が出る。
  5. edge の状態（管理画面の Aurora-Link の詳しい数、`tcp.rejected`・`tcp.rate_limited`）が、作品鯖ごとに別の送信元で数えられている（作品鯖 2 台をつないで、edge のログの接続元が別々）。
- **確かめられなかったとき**（Funnel がヘッダーを付けない・偽れる。**オーナーの決定：5 章の 10**）：`ID_REAL_IP_FROM` は空のままにし、
  ID 鯖の IP ごとの上限（ログイン・登録）を外して本人ごとだけにする（設計書 1.7。コードの小さい PR）。
  Aurora-Link の `wss://` の道は、鍵を持たない相手の「本人」が無いので IP ごとの上限を本人ごとに置き換えられない。そのときは、**匿名でつなぎ直しを止められる危険が残る**ことを受け入れて出すか、
  別の入口（Cloudflare Tunnel の `CF-Connecting-IP` など。`ID_REAL_IP_HEADER` で変えられる）を考えるかをオーナーに聞く
  （今つながっている作品鯖・本番は切れない。ログイン中の人は 7 日の猶予で続く。edge は送信元ごとの上限で古い未認証の接続から追い出すので、枠を埋めるだけでは止められず、回数の枠を使い切り続ける必要がある）。
- **どちらかが済むまで本番に出さない。**

---

## 2. Google ログインの設定

### 2.1 今のコードの作り（合わせるもの）

- `GOOGLE_CLIENT_ID` と `GOOGLE_CLIENT_SECRET` が**両方ある**ときだけ Google の口ができる（`backend/auth/auth-worker/main.go`）。`LOCAL_LOGIN_MODE=admin_only` の鯖（本番）では、あっても作らない。
- 戻り先は `fmt.Sprintf("%s/api/auth/google/callback", appURL)`。**`APP_URL` は末尾の `/` なしで、Google に登録する URL と 1 文字も違わないこと。**
- スコープは `https://www.googleapis.com/auth/userinfo.email` と `https://www.googleapis.com/auth/userinfo.profile`（どちらも Google の「機密でない」スコープ。審査は要らない）。
- 人は Google のユーザー ID（`provider_id`）で探す。Google のユーザー ID は Google のアカウントごとに 1 つで、OAuth のクライアントやプロジェクトが変わっても同じなので、
  **本番から移した Google の人は、新しいプロジェクトのクライアントでもそのまま見つかる**（I5 の写しで 1 人確かめる）。
- 知らない Google の人：`GOOGLE_CREATE_ACCOUNTS=false`（`compose.id.yml` の既定）なら作らずに `/login?error=no_new_accounts` に戻す。移す日の最後に `true` にする。
- ID 鯖では、消した Google の人は同じ Google のアカウントで作り直せる（設計書 11 章の 3-2）。
- state のクッキーは `APP_URL` が https のとき Secure になる（https の名前が先に要る）。

### 2.2 Google Cloud でオーナーがすること

**プロジェクトを 2 つに分ける**（Google の決まりで、公開するクライアントに試しの戻り先を混ぜない）。

| | 本番用 | 試し用 |
|---|---|---|
| プロジェクト | 例 `atomosidea-id` | 例 `atomosidea-id-test` |
| 公開の状態 | **本番環境**（移す日より前に「アプリを公開」） | テスト中のまま（テストユーザーに足した Google のアカウントだけ入れる） |
| 戻り先 | `https://atomosidea-id.<tailnet>.ts.net/api/auth/google/callback` だけ | `http://localhost:3001/api/auth/google/callback`（deskmini の試しの環境・手元。localhost は http でよい） |

手順（Google Cloud コンソール → 「Google Auth Platform」。画面の名前は変わることがある）：

1. **プロジェクトを作る**（組織なしでよい）。課金の設定は要らない。
2. **ブランディング（OAuth 同意画面）**：
   - アプリ名（例「Atomosidea ID」）、ユーザー サポートのメール、デベロッパーの連絡先（どちらもオーナーの連絡先。この文書には書かない）。
   - 対象は「外部」。
   - 承認済みのドメイン：`<tailnet>.ts.net`（受け付けられないときは空のままで、4 の戻り先が登録できればよい）。
   - アプリのホームページ・プライバシーポリシーの URL は任意（出すなら ID 鯖の URL の下に置く。5 章の 7）。
3. **データアクセス（スコープ）**：`.../auth/userinfo.email` と `.../auth/userinfo.profile` だけを足す（コードと同じ。ほかは足さない）。
4. **クライアント**：「OAuth クライアント ID を作成」→ 種類「ウェブ アプリケーション」。
   - 承認済みの JavaScript 生成元：空（サーバーの側の流れなので要らない）。
   - 承認済みのリダイレクト URI：上の表の戻り先（本番用は 1 つだけ）。
   - 出てきたクライアント ID とシークレットは、**チャットやファイルに残さず**、ID 鯖の `.env` に入れる（2.3）。シークレットは作ったときにしか全部を見られないことがある。
5. **対象（公開の状態）**：本番用は ID 鯖で動作を確かめてから「アプリを公開」で本番環境にする（テスト中のままだと、移した Google の人がテストユーザーでない限り入れない）。
   機密でないスコープだけなので審査は要らない。ブランドの確認（ドメインの持ち主の確かめ）は `ts.net` では通らない見込みで、そのときは同意画面にアプリ名・ロゴが出ないことがある（ログインはできる）。
6. シークレットが漏れたら、同じクライアントで新しいシークレットを足し、`.env` を替えてから古いものを消す。

### 2.3 ID 鯖の `.env` に入れるキー（値は書かない）

| キー | 入れるもの | いつ |
|---|---|---|
| `APP_URL` | `https://atomosidea-id.<tailnet>.ts.net`（末尾 `/` なし） | 最初から（Funnel より前でも、この名前にしておく） |
| `GOOGLE_CLIENT_ID` | 本番用のクライアント ID | 2.2 のあと |
| `GOOGLE_CLIENT_SECRET` | 本番用のシークレット | 2.2 のあと |
| `GOOGLE_CREATE_ACCOUNTS` | `false` → 移す日の手順 9 で `true` | 最初から |
| `LOCAL_REGISTRATION_ENABLED` | `false` → 移す日の手順 9 で `true` | 最初から |

本番の `.env` の `GOOGLE_CLIENT_ID`・`GOOGLE_CLIENT_SECRET` は空にする（`admin_only` では入っていても口を作らないが、使わない秘密値を置かない）。
試し用のクライアントは、deskmini の試しの環境の `.env` にだけ入れる。

**確かめ方（人を作らずに）**：`GOOGLE_CREATE_ACCOUNTS=false` のまま、ID 鯖で「Google でログイン」を押し、テスト用の Google のアカウントで進む。
本番用のプロジェクトがまだ「テスト中」なら、そのアカウントを先にテストユーザーに足しておく（足していないと Google の同意画面で止まる。見直しのあとで 6）。
`/login` に「この鯖では今、新しいアカウントを作れません。」が出れば、戻り先・クライアント・シークレットまで全部合っている（`no_new_accounts` は Google から戻って本人を確かめたあとにしか出ない）。
人を作るところまでの確かめは、試し用のプロジェクトと試しの環境で行う（設計書 4.3 の 2。ID 鯖では人を作らない）。

---

## 3. ID 鯖の VM の yaml の案

vms リポジトリ（TARS-WorkStation/vms）と sites-vms の今の形、vm-admin の `tenants.yaml` と ARCHITECTURE（3・9.1・12 章）を読んで合わせた。**どのリポジトリにも、まだ何も作っていない。**

### 3.0 ID 鯖用の新しい隔離テナント（5 章の 9。オーナーの決定）

vm-admin の ARCHITECTURE 12.1 のとおり、Funnel で外に出す VM は共有の private（テナント `vms`）に置かず、隔離テナントに置く。
`vms`（共有の private）でも、ホストの nftables で tars-server（`172.16.2.1`・`10.20.0.0/24`）・自宅の LAN・tailnet への新しい接続は落ちる（br-ex からの新しい接続を `input` と `forward` で落とす。送信元を絞らないので共有の private の VM にも効く）。ほかの VM の 22・`ports` も、セキュリティグループで受信が `172.16.2.1/32` からだけなので届かない。それでも、家の回線のグローバル IP へのヘアピン（`wan_hairpin_guard` が落とすのは隔離 VM の Floating IP だけ）・同じ L2 のほかの VM（ICMP）・インターネット以外への外向きの通信を絞るため、これから誰かが `ports` を広く開けたときの横移動を防ぐため、また ARCHITECTURE 12.1 の決まり（外に公開する VM は隔離テナント）なので、隔離テナントに置く（2 回目の見直し 1）。

**作るもの**（ARCHITECTURE 9.1「リポジトリを増やす」。サーバー側の作業は要らない）：

1. vm-template の「Use this template」で、org の中に **private** のリポジトリを作る（例 `TARS-WorkStation/aurora-id-vms`）。
2. vm-admin の `tenants.yaml` に足す PR（検査が OK ならマージ）：

```yaml
  # Atomosidea の ID 鯖（ログイン専用。Tailscale の Funnel で一般に公開する）。外に公開する VM なので、
  # ほかのテナントの VM から切り離す（専用のネットワーク・ルーター、外はインターネットだけ）。
  # 仕様：TARS8000/Atomosidea の Docs/AuroraLoginIdServerDeploy.md
  aurora-id:
    repo: TARS-WorkStation/aurora-id-vms
    prefix: "aid-"
    isolated:
      cidr: 10.0.40.0/24
    limits:
      instances: 1
      vcpus: 2
      ram_gb: 2
      disk_gb: 20
```

- テナント名 `aurora-id`（英小文字で始まる 2〜20 文字）。`prefix` は `vms`（空）・`sites`（`sites-`）とぶつからない `aid-`（隔離テナントは空にできない）。
- `cidr` は `10.0.0.0/16` の中の `/24` で、共有の `10.0.10.0/24`・`sites` の `10.0.30.0/24` と重ならない `10.0.40.0/24`。**VM があるうちは変えられない**（変えると作り直し）。
- `limits` は ID 鯖 1 台ぶんだけ（ほかの VM を足せないように）。全体の上限（3.1）は別に要る。
- 隔離テナント 1 つでルーター 1・セキュリティグループ 2（`aid-isolated` と VM の `-ports`）・ルール 5 ほどを使う。プロジェクト `vms` の quota（ルーター 10・セキュリティグループ 10・ルール 100）に空きがあるかを、PR の前に `check-admin` で見る（ARCHITECTURE 12.6）。
3. 新しいリポジトリに `vms/atomosidea-id.yaml`（3.2）と `docker/atomosidea-id/`（3.3）の PR → plan → マージで VM ができる。OpenStack の名前は `aid-atomosidea-id`。

**隔離 VM で届くもの・届かないもの**（ARCHITECTURE 12.3〜12.5 の表から。この案で使うものは全部届く）：

| 使うもの | 向き | 隔離 VM で | 理由 |
|---|---|---|---|
| アプリの配置（vm-tofu → VM の 22）・`.env` の画面（8999） | tars-server（`172.16.2.1`）→ VM | ○ | `aid-isolated` の受信の 22 と、`-ports` の 8999 は `172.16.2.1/32` から開く |
| バックアップの引き取り（tars-server → VM の 22） | tars-server → VM | ○ | 同じ（3.4 の 2） |
| 管理者の ssh（Tailscale 経由で tars-server の SNAT） | → VM の 22 | ○ | 同じ |
| VM の中の tailscale（制御サーバー・DERP・直結の UDP） | VM → インターネット | ○ | 送信はインターネットの IPv4 全部（全部のプロトコル）。ICMP は通らないが tailscale は使わない |
| Funnel（利用者 → ID 鯖） | インターネット → Tailscale の中継 → VM の tailscale | ○ | VM から出ていった tailscale の接続の中を通る。受け口を開けない |
| Aurora-Link（本番の edge → ID 鯖の `wss://`。1.3） | インターネット → Tailscale の中継 → VM の tailscale | ○ | Funnel と同じ道（利用者と同じ 443）。受け口を開けない |
| Google（OAuth のトークン・userinfo）・apt・Docker Hub・Go・npm | VM → インターネット | ○ | 送信はインターネットだけ許す |
| DNS | VM → `1.1.1.1`・`8.8.8.8` | ○ | サブネットの DNS がこの 2 つ（インターネット） |
| storage VM・本番の VM（内部 IP・Floating IP） | VM → ほかの VM | × | ルーターが別・`10.0.0.0/8`・`172.16.0.0/12` を除く。**バックアップは tars-server が運ぶ**（3.4） |
| tars-server・自宅の LAN・ほかの tailnet（オーナーの個人の tailnet） | VM → | × | セキュリティグループとホストの nftables（ホストの nftables は共有の private の VM にも効く） |
| 家の回線のグローバル IP（ヘアピン） | VM → | × | `wan_hairpin_guard`（隔離 VM の Floating IP だけ。5 分ごとのタイマーが自動で足す） |
| ping | → VM | × | ICMP を開けない（vm-tofu の準備待ちは SSH なので困らない） |

### 3.1 今の使用量と上限（2026-12-25、`vm-tofu output` と `/etc/tofu-openstack/limits.yaml`）

| | 台数 | vCPU | RAM | ディスク |
|---|---|---|---|---|
| 今（全テナント：atomosidea 4/16/100、eew-bot 4/4/40、flowmon 2/2/20、storage 1/1/20、y-to 4/8/50、sites-int-01・sites-pub-01 2/4/50 ずつ） | 7 | 19 | 39 GB | 330 GB |
| 全体の上限 | 10 | 24 | **40 GB** | 500 GB |
| ID 鯖（案）を足すと | 8 | 21 | **41 GB（超える）** | 350 GB |

- **RAM が 1 GB しか残っていない。** 2 GB の VM を作るには、先にサーバー側の全体の上限を上げる（`/etc/tofu-openstack/limits.yaml` の `total.ram_gb` を 40 → 42 にし、`sudo /usr/local/sbin/openstack-apply-limits`）。
  deskmini は物理メモリ 61 GB（nova の取り置き 4 GB）、今の空きは 36 GB ほどなので、2 GB 増やしても足りる。サーバーの設定の変更なので、オーナーの了承のうえで行う（5 章の 3）。
- 全体の上限はテナントに関係なく全部を数えるので、隔離テナントでも同じく 42 GB に上げる。
- 名前：ファイル名 `atomosidea-id`、OpenStack の名前 `aid-atomosidea-id`。今の VM（atomosidea・eew-bot・flowmon・storage・y-to・sites-*）とぶつからない。
- IP：`fixed_ip` を書かない（`10.0.40.0/24` の中で自動。Floating IP も自動で空いているもの）。決まった IP は apply の結果と `vm-tofu output` で見る。

### 3.2 `aurora-id-vms` の `vms/atomosidea-id.yaml` の中身（案）

```yaml
# atomosidea-id（OpenStack では aid-atomosidea-id。隔離テナント aurora-id）：Atomosidea の ID 鯖（ログイン専用。作品を置かない。TARS8000/Atomosidea の compose.id.yml、Docs/AuroraLoginIdServer.md）。
# アプリは docker/atomosidea-id/（compose.id.yml から make-compose.py で作る compose.yaml）。秘密値は .env の画面（:8999）から上げる。
# 外への公開は VM の中の tailscale（Atomosidea 専用の tailnet、タグ tag:atomosidea-id）の Funnel：https://atomosidea-id.<tailnet>.ts.net/
# 作品鯖（atomosidea・手元の作品鯖）との Aurora-Link も、相手が Funnel の wss://atomosidea-id.<tailnet>.ts.net/aurora-link/v1/tunnel へ
# つなぎに来るので、ports は開けない（.env の画面の 8999 は docker: true で自動で開く）。
# 動くのは auth-db・redis・auth-service・画面（Next.js）・nginx・aurora-edge・aurora-core。動かすだけなら 1 GB ほどだが、
# 配置のたびに Go と Next.js をビルドするので 2 GB＋スワップ 4 GB。ディスクはイメージ・ビルドキャッシュ・auth_db・バックアップで 20 GB。
# user_data を変えると VM が作り直される（データが消える）ので、作ったあとは user_data を変えない（直すときは ssh で）。
# tailscale は user_data で入れない（初回起動の apt のロックとぶつかると黙って失敗しうるため）。tailnet に入れるときに ssh で入れる。
vcpus: 2
ram: "2G"
disk: 20
docker: true
user_data: |
  #cloud-config
  swap:
    filename: /swapfile
    size: 4G
    maxsize: 4G
  runcmd:
    - [install, -d, -o, root, -g, root, -m, "0700", /var/backups/atomosidea-id]
    - [install, -d, -o, ubuntu, -g, ubuntu, -m, "0700", /var/backups/atomosidea-id-pickup]
```

- `docker: true` は新しい VM なのでよい（今ある VM の yaml は変えない。vms の `atomosidea.yaml` にも触らない）。隔離テナントでも `docker: true` と Floating IP は書ける（ただし隔離 VM で `docker: true` が実際に動くのは ID 鯖が初めての見込み。6 章）。
- `ports` を書かないので、外（tars-server 経由の Tailscale）から届くのは SSH と 8999 だけ。サイトは Funnel からだけ届く。
- tailscale は user_data では入れない（見直しのあとで 3）。4.1 の 7 で、ssh で入れて（Tailscale の公式の apt の置き場から `apt-get install tailscale`）そのまま tailnet に入れる。鍵は ssh で 1 回だけ渡す。user_data に鍵を書かない。
- `/var/backups/atomosidea-id-pickup` は、tars-server が `ubuntu` で引き取るための置き場（3.4 の 2）。

### 3.3 同じ PR に入れるもの：`docker/atomosidea-id/`

vm-tofu と app-deploy が読むのは `docker/<VM名>/compose.yaml` だけ。atomosidea と同じ形にする（`docker/atomosidea/README.md`・`make-compose.py` を手本に）。

- Atomosidea のコピー（ID 鯖に要るものだけ）：`compose.id.yml`・`.dockerignore`・`backend/auth`・`backend/aurora-link`・`backend/secret-check`・`backend/db-init`・`frontend`・`backup/`・`backup.sh`・`restore.sh`・`id-migrate.sh`。
  auth-service のビルドはリポジトリの根を材料にする（`backend/auth/auth-worker/Dockerfile` の `COPY . .`）ので、ビルドに要るほかのディレクトリ（go.work で参照するものなど）が欠けていないかを作る段で確かめる。
  1 アプリ 20 MB・2000 ファイルに収まるかを PR の plan で見る（見直しでは head で 337 ファイル・約 4.9 MB）。
- app-deploy は `/opt/apps/<VM名>/` に置いて `docker compose -p <VM名>` で動かす。`<VM名>` はファイル名（`atomosidea-id`。先頭なし）なので、この文書のパスとプロジェクト名のままでよい（2 回目の見直しで確かめた。6.1）。
- `make-compose.py`（ID 鯖用）：`compose.id.yml` → `compose.yaml`。atomosidea と同じく、ビルドを `network: host`、ネットワークを MTU 1400、`docker-gc` を足す。そのうえで：
  - **公開を `.env` に任せない**（見直しのあとで 1）：frontend の公開は `127.0.0.1:3001:80` に決め打ちする（`${ID_HTTP_PUBLISH:-3001}` を置き換える）。aurora-edge の UDP 51820・TCP 7443 の公開は両方外す（相手は nginx の `/aurora-link/v1/tunnel` から `wss://` で来る。edge の 7444 は internal の `aurora-ws` だけ）。
    `.env` に書き忘れても 0.0.0.0 に出ない。vm-tofu の「ports にないポートの公開」の ⚠ も出ない。
  - `atmosidea-network` のサブネットを固定する（1.4 の接続元の IP。どの値にするかは VM の Docker の `default-address-pools` とぶつからないものを作る段で選ぶ）。
- `README.md`：開き方・`.env`・Tailscale・バックアップ（この文書の 2・3.4・4 章を短く）。

**`.env` の注意**：VM では `COMPOSE_FILE` を書かない（app-deploy は `compose.yaml` で動かす。`.env` に `COMPOSE_FILE=compose.id.yml` があると、docker compose が VM 用に直していない元のファイルを読んでしまう）。
`ID_SERVER=true`・`AURORA_UDP_PORT=0`・`AURORA_PUBLIC_ENDPOINTS=wss://atomosidea-id.<tailnet>.ts.net/aurora-link/v1/tunnel` は書く（空にしない。1.3）。`ID_REAL_IP_FROM=<atmosidea-network のゲートウェイ>` も書く（1.4。4.1 の 7 で確かめるまで外に出さない）。念のため `ID_HTTP_PUBLISH=127.0.0.1:3001`・`AURORA_PUBLISH_ADDR=127.0.0.1` も書く（`make-compose.py` が決め打ちするので効かないが、手元の `compose.id.yml` で動かすときの守り）。
秘密値は atomosidea と同じく VM の上で作り（`setup.sh --id` を VM の一時の場所で流して `.env` を作り、`COMPOSE_FILE` の行を消してから `/var/lib/app-env/atomosidea-id.env` に置く）、手元に控えを持たない。控えはバックアップ（`.env` ごと入る）。

### 3.4 毎日のバックアップのやり方

`backup.sh` は ID 鯖では鍵・`.env`・auth_db だけを取る（Auth.md「ID 鯖を起こす」）。暗号化した 1 ファイルを `BACKUP_DIR` に置く。

```mermaid
flowchart LR
    T1["ID 鯖の VM<br/>毎日 03:30 backup.sh<br/>/var/backups/atomosidea-id（7 日ぶん）"]
    H["tars-server<br/>毎日 04:00 引き取る（ssh）"]
    S["storage VM<br/>/srv/storage/atomosidea-id（30 日ぶん）"]
    O["家の NAS か PC<br/>週 1 回（どれかはオーナーがあとで決める）"]
    T1 --> H --> S
    H --> O
```

1. **VM の中**：systemd のタイマー（ssh で 1 回入れる。user_data に入れると、あとで直すたびに VM が作り直されるため）で毎日 `cd /opt/apps/atomosidea-id && ./backup.sh`。
   `.env` に `BACKUP_DIR=/var/backups/atomosidea-id`・`BACKUP_PASSPHRASE_FILE=/root/atomosidea-id-backup.pass`（600。中身はオーナーのパスワード管理にも控える。**VM と一緒に無くすとバックアップが全部開けない**）・`BACKUP_KEEP=7,0,0`（形は「日,週,月」の 3 つの数。`7` だけだと `backup/tool.sh` の prune が止まり、毎日タイマーが失敗になって古いものも消えない。見直し 3）。
   **`7,0,0` にする**（VM の中は 7 日ぶんだけ）。長く残すのは storage VM（30 日）と家の NAS か PC の役目で、20 GB の VM のディスクに週・月のものを溜めない。`7,4,3`（既定）にすると VM の中で最大 14 本になる。どちらでも小さい（鍵・`.env`・auth_db だけ）が、置き場の役目を分ける方が分かりやすい。
2. **引き取り**：tars-server のタイマーで、ID 鯖の VM から新しいファイルを ssh で取り、storage VM の `/srv/storage/atomosidea-id/` に置く（どちらの VM も tars-server からしか入れないので、tars-server が運ぶ）。30 日ぶん残す。
   **権限**（見直しのあとで 4）：`/var/backups/atomosidea-id` は root の 0700 で、tars-server は `ubuntu` で入る。tars-server に VM の sudo を使わせないよう、
   VM のタイマーが `backup.sh` のあとで、その日のファイル（暗号化済み）を `/var/backups/atomosidea-id-pickup/`（`ubuntu` の 0700）に写して `ubuntu` の持ち物にする。
   tars-server はそこから取り、取れたら消す。`ubuntu` に読めるのは暗号化したファイルだけで、合言葉は root の 600 のまま。
3. **家の NAS か PC**：storage VM は deskmini の同じディスクにあるので、deskmini が壊れると一緒に無くなる。週 1 回、家の NAS か PC にも写す（オーナーの答え。どれかはあとで教えてもらう。5 章の 5）。
   その機械が tars-server から取りに来る形（tars-server から外の機械へ書きに行かない）がよい。どの機械かが決まったら、取り方（rsync・scp・NAS の同期の機能）を決める。
4. **確かめ**：最初の 1 回は手で `backup.sh` を流し、管理画面の「バックアップ」の知らせが消えること（通らないと ID 鯖はほかの鯖へのログインを許可できない）。3 か月に 1 回 `restore.sh --check`（`BACKUP_CHECK_DAYS`）。
5. **空の機械に戻す練習**（設計書 2.2。始める前に 1 回、そのあと年 1 回）：deskmini の試しの場所（docker だけ）で `restore.sh` で戻し、`compose.id.yml` で起こしてログインできるかを見る。
   **本物と同じノードの鍵になるので、練習では Tailscale に入れず、aurora-edge を起こさない**（本番とつながると、同じノードが 2 つになる）。本番とつなぐ前に 1 回目を済ませる。
6. **VM を作り直して戻すとき**（設計書 2.2 に足すこと）：tailnet から前のノード `atomosidea-id` を消してから、新しい VM を同じホスト名で入れる（1.2）。tailscaled の状態はバックアップに入らないので、入れ直す。

---

## 4. 出す順番

### 4.1 一覧

「だれ」：**オ**＝オーナーがする（画面での操作・決定）、**C**＝Claude がオーナーの了承のうえでできる（PR・ssh での設定）、**オ＋C**＝両方。

| # | すること | だれ | 確かめ |
|---|---|---|---|
| 0 | 5 章の決めることを決める | オ | — |
| 1 | **専用 tailnet の準備**：GitHub の専用 org で tailnet を作る（試しで済んでいれば使う）、tailnet の DNS の名前を決める、HTTPS を有効にする、API トークンを作る（短い期限） | オ | 管理画面の DNS の画面で HTTPS が有効 |
| 2 | **I6 の作る PR**（Atomosidea）：1.4 の接続元の IP は ID 鯖の分を PR #58 で入れた（`ID_REAL_IP_FROM`）。残りは、必要なら ID 鯖用のバックアップのタイマーの見本 | C | nginx の試験・PR の見直し |
| 3 | **テナントと上限**：サーバーの RAM の上限を 40 → 42 GB（`limits.yaml`・`openstack-apply-limits`）。vm-template から private のリポジトリ `aurora-id-vms` を作り、vm-admin の `tenants.yaml` に隔離テナント `aurora-id` を足す PR（3.0） | オ（了承・リポジトリを作る・vm-admin の PR のマージ）＋C（PR） | vm-admin の検査が OK。`check-admin` に「ネットワーク：隔離 10.0.40.0/24」。quota に空きがある |
| 4 | **VM を作る**：`aurora-id-vms` に `vms/atomosidea-id.yaml`（3.2）と `docker/atomosidea-id/`（3.3）の PR。plan のコメントで「新しく作る 1 台（`aid-atomosidea-id`）」と隔離のネットワーク一式ができることを見てマージ（ほかのテナントの VM には関係しない） | C（PR）・オ（マージ） | apply の結果に IP と .env の画面が出る。最初の配置は `.env` が無くて失敗してよい |
| 5 | **ID 鯖を起こす**：ssh で `.env` を作って置く（3.3）、`docker compose -p atomosidea-id up -d`。管理者を 1 人作り（`ADMIN_REGISTRATION_CODE`）、作り終えたら `ADMIN_REGISTRATION_DISABLED=true` | C（設定）・オ（管理者のパスワードを決める） | VM の中で `curl -s http://127.0.0.1:3001/api/auth/config` の `site_role` が `id` |
| 6 | **バックアップ**：合言葉のファイル、VM のタイマー、tars-server の引き取り、家の NAS か PC への写し。1 回流して `restore.sh --check`。空の機械に戻す練習（3.4 の 5） | オ（合言葉を控える・NAS か PC を決めて用意）＋C | 管理画面のバックアップの知らせが消える。storage VM にファイルがある |
| 7 | **Tailscale・https**：ポリシーを 1.3 の全体の形に手で書き換える（`setup.sh` に書き換えさせない）。`tailscale/setup.sh mint-key --tag tag:atomosidea-id --mode funnel --no-isolate --no-policy-edit --expiry 30m --out <鍵のファイル>`（か管理画面）で使い捨ての鍵を作って VM へ運ぶ。ID 鯖の VM に ssh で tailscale を入れ（公式の apt の置き場）、`sudo tailscale up --auth-key=file:<鍵のファイル> --hostname=atomosidea-id --advertise-tags=tag:atomosidea-id`、`sudo tailscale funnel --bg http://127.0.0.1:3001`。鍵のファイルを消す | オ（ポリシー・鍵）＋C | tailnet の外（スマホのモバイル回線）で `https://atomosidea-id.<tailnet>.ts.net/` が開く。証明書が Let's Encrypt。1.4 の「確かめ」1〜5（接続元がスマホの IP・外からヘッダーで偽れない）。だめなら 1.4 の「確かめられなかったとき」。ID 鯖からオーナーの機器に届かない（1.3 の表）。ポリシーに鯖から鯖への grant が無い |
| 8 | **Google**：試し用のプロジェクトを作り、試しの環境で人を作るところまで確かめる。本番用のプロジェクトを作り（2.2）、ID 鯖の `.env` に入れる（2.3）。`no_new_accounts` まで通ったら「アプリを公開」 | オ（Google の画面）＋C（`.env`・試しの環境） | 2.3 の「確かめ方」 |
| 9 | **本番を準備する**（共通ログインはまだオフ）：本番の Atomosidea を `wss://` の入った版に上げる（vms の PR）。ID 鯖の `AURORA_PUBLIC_ENDPOINTS` が `wss://atomosidea-id.<tailnet>.ts.net/aurora-link/v1/tunnel` か見る（3.3）。ID 鯖と本番を招待でつなぎ（両方から足す。本番の edge が ID 鯖の `wss://` へつなぎに行く）、両方でログイン共有をオン。本番の Tailscale・`--aurora-tcp`・本番の `AURORA_PUBLIC_ENDPOINTS` の変更は**要らない**（1.3）。ID 鯖の名前（`AURORA_NODE_NAME`）を決めておく。**前提は下の「9 の前提」** | オ＋C | 両方の `/admin/aurora` で相手が「オンライン」。本番の edge から ID 鯖の `wss://` へつながっている。1.3 の「届かないことの確かめ」の表が全部期待どおり |
| 10 | **移す前の通し**：deskmini の本番の写しで I5 と同じ通し（`dry-run`・本番どおり・戻す）、本番で `./id-migrate.sh dry-run`、テスト用の一般ユーザーを本番に 1 人作る、利用者へのお知らせ | C（通し）・オ（お知らせ・日を決める） | `dry-run` の人数・表示名が変わる人の一覧をオーナーが見る |
| 11 | **移す日**：本番をメンテナンスにして、[Auth.md](Auth.md) の「ID 鯖へまとめて移す」の「移す日」1〜11 のとおり（バックアップ → export → ID 鯖で import → rewrite → `admin_only` → 試す → メンテナンスを解く → ID 鯖の登録を開ける → 運んだファイルを消す → テスト用の人を消す） | オ（メンテナンスの合言葉・試す）＋C | 下の 4.2 |
| 12 | **あとで**：30 日後に移す日以前の本番のバックアップを消す（Auth.md「古いハッシュの残り」）。年 1 回、ID 鯖を空の機械に戻す練習。月 1 回、証明書の期限を見る | オ＋C | — |

- 4〜8 は本番に触らない。9 からが本番。どこで止めても本番は今のまま動く。
- **9 の前提**（見直し 4）：
  - 本番の VM（`atomosidea`）では Aurora-Link はもう動いている（vms の `docker/atomosidea/README.md`「Aurora-Link（2026-12-16〜）」。`COMPOSE_PROFILES=aurora`、`AURORA_PUBLIC_ENDPOINTS=tcp://172.16.2.109:7443`）。
    なので 9 は「Aurora-Link を出す」ではなく、**ID 鯖の招待を足す**だけ。本番の `AURORA_PUBLIC_ENDPOINTS` は今のままでよい（本番はつなぎに行く側）。
  - 本番の edge は `wss://`（PR #58）と、TLS の確かめに使う CA の束（同じ PR で edge のイメージに入れた）が要る。**本番の `docker/atomosidea/` を PR #58 の入った版に上げる vms の PR が別に要る**。
    本番の VM から外向きの 443（`atomosidea-id.<tailnet>.ts.net`。Tailscale の Funnel の中継の IP）へ出られること（共有の private の VM はインターネットへ出られる。名前が引けることも見る）。
  - 本番のサイドカー（`--aurora-tcp` の `tailscale-aurora`）を `make-compose.py` に入れる vms の PR は、**ID 鯖とつなぐためには要らない**（前の案 1 では要った）。
  - 本番を上げる vms の PR が済み、1.4 の接続元の IP の確かめ（4.1 の 7）が通る（か、確かめられなかったときの扱いをオーナーが決める）まで、9 には進めない。
- 移す日（11）を決めるのは、5・6・7・8 が全部済んで、10 の通しが通ってから（Google が間に合わないうちは決めない。設計書 4.3 の 2）。

### 4.2 確かめ（移したあと）

- tailnet の外から：本番で「ID 鯖でログイン」→ コードが出る → ID 鯖で入って許可 → 本番に入れる（ローカル・2 段階認証・Google の人それぞれ 1 人）。
- 本番の `/admin/aurora` の ID 鯖の指紋と、ID 鯖の画面の指紋が同じ。
- 本番の管理者がローカルで入れる。Google・新規登録は本番に出ない。
- 作品の持ち主・表示名が移す前と同じ（テスト用の人と、`dry-run` で名前が変わると出た人）。
- ID 鯖で新しく登録できる・知らない Google の人を作れる（手順 9 のあと）。
- ID 鯖の auth-service のログの接続元が利用者ごとに違う（1.4）。
- 次の朝、ID 鯖の新しいバックアップが storage VM に届いている。

### 4.3 オーナーがすること・決めることの一覧

| いつ | すること |
|---|---|
| 最初 | 5 章を決める |
| 1 | 専用 tailnet・DNS の名前・HTTPS の有効化・API トークン（あとで消す） |
| 3 | RAM の上限を上げることの了承、リポジトリ `aurora-id-vms` を作る（vm-template から、private）、vm-admin の `tenants.yaml` の PR のマージ |
| 4 | `aurora-id-vms` の VM の PR のマージ |
| 5 | ID 鯖の管理者のパスワード（と 2 段階認証） |
| 6 | バックアップの合言葉を控える、家の NAS か PC のどれにするかを教える・用意する |
| 7 | ポリシーを手で書き換える（1.3 の全体の形）、使い捨ての鍵 |
| 8 | Google Cloud の 2 つのプロジェクト（2.2）、本番用を「アプリを公開」 |
| 9 | 本番を `wss://` の入った版に上げる vms の PR のマージ、招待とログイン共有のオン（本番を Tailscale で出す了承は要らない。1.3） |
| 10・11 | お知らせ・移す日、メンテナンスの合言葉、移す日の「試す」 |

---

## 5. 決めること（それぞれおすすめつき）

**オーナーは 10 個ともおすすめのままで決めた（2026-12-25）。** 9 は見直し（PR #57 の 2）を受けて決め直し、「ID 鯖用の新しい隔離テナントを作る」に決まった。4 は `wss://` の道（PR #58）ができたので決め直し、「本番も ID 鯖の `wss://` へつなぎに行く」に決まった（2026-12-25）。
5 のどの機械かは、オーナーがあとで教える。

| # | 決めること | 案 | おすすめ（決めた形） |
|---|---|---|---|
| 1 | 専用 tailnet の DNS の名前 | 番号のまま（`tailXXXX.ts.net`）／候補から読みやすい名前を選ぶ | **読みやすい名前を選び、最初の証明書の前に決めて変えない**（URL に出るので、利用者が見て Atomosidea のものと分かりやすい方がよい） |
| 2 | ID 鯖のホスト名 | `atomosidea-id`／`id`／`login` | **`atomosidea-id`**（VM の名前と同じで取り違えない） |
| 3 | VM の大きさと上限 | (a) 2 vCPU / 2 GB / 20 GB＋スワップ 4 GB、全体の RAM の上限を 42 GB に上げる／(b) 1 vCPU / 1 GB＋スワップ 4 GB で上限を変えない（RAM が全体でちょうど 40 GB になり、ほかの VM を大きくできなくなる。ビルドが遅い） | **(a)** |
| 4 | 本番 ↔ ID 鯖のトンネルの道（**決め直した**） | 1.3 の案 1／案 2／案 3／案 W（本番も ID 鯖の `wss://` へ） | **案 W（2026-12-25、オーナーの決定）**：本番の edge が ID 鯖の `wss://atomosidea-id.<tailnet>.ts.net/aurora-link/v1/tunnel` へつなぎに行く。ポリシーの grant（`tag:atomosidea-id` → `tag:atomosidea` の `tcp:7443`）と本番の `--aurora-tcp` は使わない。ID 鯖のホストの tailscale は Funnel のために残す。前は案 1 にしていたが、手元の作品鯖のために `wss://` の道を足したので、同じ道にそろえた |
| 5 | バックアップの deskmini の外の置き先 | 家の別の機械（NAS・PC）が週 1 回取りに来る／外のストレージ（暗号化済みのファイルだけ） | **家の別の機械**。**オーナーの答え：家の NAS か PC（どれかはあとで教える）** |
| 6 | Google のプロジェクト | 新しく本番用と試し用の 2 つ／今ある OAuth のクライアントを使い回す | **新しく 2 つ**（本番の公開のクライアントに試しの戻り先を混ぜない。今のクライアントがあれば試し用に回してよい） |
| 7 | Google の同意画面の公開とページ | 本番環境に公開、ホームページ・プライバシーポリシーなし／ID 鯖に短いプライバシーポリシーのページを足してから公開 | **本番環境に公開**。ページはあとでよい（機密でないスコープだけで審査が要らないため）。ブランドの確認をしたくなったら 1.1 の案 B |
| 8 | ID 鯖の名前（`AURORA_NODE_NAME`。本番での「名前@ID鯖」と管理画面に出る） | `Atomosidea ID`（今の既定）／短い `ID` | **`Atomosidea ID`**（`admin_only` の本番では ID 鯖の人に「@」が付かないので、出るのは管理者と同じ名前のときと管理画面だけ） |
| 9 | ID 鯖をどのテナントに置くか（**決め直した**） | (a) 新しい隔離テナント／(b) `sites`（隔離テナント）の枠を広げて置く／(c) `vms` のまま（危険を受け入れる） | **(a) ID 鯖用の新しい隔離テナント（オーナーの決定）**。形は 3.0。`vms`（共有の private）に Funnel で出す VM を置くのは vm-admin の ARCHITECTURE 12.1 と逆になる。`vms`（共有の private）でも、ホストの nftables で tars-server（`172.16.2.1`・`10.20.0.0/24`）・自宅の LAN・tailnet への新しい接続は落ちる（br-ex からの新しい接続を `input` と `forward` で落とす。送信元を絞らないので共有の private の VM にも効く）。ほかの VM の 22・`ports` も、セキュリティグループで受信が `172.16.2.1/32` からだけなので届かない。それでも、家の回線のグローバル IP へのヘアピン（`wan_hairpin_guard` が落とすのは隔離 VM の Floating IP だけ）・同じ L2 のほかの VM（ICMP）・インターネット以外への外向きの通信を絞るため、これから誰かが `ports` を広く開けたときの横移動を防ぐため、また ARCHITECTURE 12.1 の決まり（外に公開する VM は隔離テナント）なので、隔離テナントに置く（2 回目の見直し 1）。(b) は持ち主の違う公開の鯖と 1 つの枠をまとめることになる |
| 10 | Funnel の接続元の IP が確かめられなかったとき | ID 鯖の IP ごとの上限を外して本人ごとだけにする（設計書 1.7）／本番に出すのを待つ | **外して本人ごとだけにする**（コードの小さい PR。確かめが済むまで本番に出さないのは同じ）。Aurora-Link の `wss://` の道は本人ごとに置き換えられないので、そのときの扱いは 1.4 の「確かめられなかったとき」（オーナーに聞く） |

---

## 6. この案で確かめていないこと（作る段・実機で見る）

- Funnel が `X-Forwarded-For` に本物の接続元を入れること、ヘッダーを偽れないこと（1.4）。
- 1.3 の道（案 W）：本番の edge から Funnel の `wss://` を通って ID 鯖の edge へつながること（手元の docker の網と NAT・TLS の入口では確かめた。[AuroraLoginIdServer.md](AuroraLoginIdServer.md) 1.8。本物の Funnel では未確認）。Funnel が WebSocket の Upgrade と長くつながったままの接続を通すこと、10 分より長く切れないこと（切れても edge がつなぎ直す）。
- 1.4 の本当の接続元：本物の Funnel が `X-Forwarded-For` を付けること・外から偽れないこと・`atmosidea-network` のゲートウェイが docker-proxy の送信元になること（1.4 の「確かめ」）。`ID_REAL_IP_FROM` が空のあいだは、nginx から edge に渡る `X-Real-IP` が全員 tailscaled になり、匿名でつなぎ直しを止められる（[AuroraLink.md](AuroraLink.md) 4.3.1）。
- `ts.net` の名前を Google の承認済みのドメインに入れられるか（入れられなくても戻り先は登録できる見込み）。
- `backup.sh`・`restore.sh` が VM の `compose.yaml`（`-p atomosidea-id`）で動くこと（動いている auth-db のラベルから compose のファイルを決めるので、動く見込み）。
- 2 GB＋スワップで、配置のたびのビルドが 10 分の打ち切りに収まるか（収まらなければ atomosidea と同じく ssh で続きから流す）。
- 隔離 VM で `docker: true`（docker-setup.sh・app-deploy・8999 の `.env` の画面）が動くこと。今の隔離 VM（sites-int-01・sites-pub-01）は `docker: false` で、ARCHITECTURE 12.8 の `docker: true` の確かめは plan だけ。ID 鯖が初めてになる見込み（2 回目の見直しのあとで 4）。
- 隔離テナントの quota（3.0）：2 回目の見直しの時点で、プロジェクト `vms` のセキュリティグループは 10 のうち 7（ルーター 2/10、ルール 31/100）。ID 鯖で 2 つ（`aid-isolated` と VM の `-ports`）使って 9/10 になる。足りるが、次に `ports` のある VM か隔離テナントを足すときは quota を上げる（2 回目の見直しのあとで 5）。

### 6.1 あとで（別の PR・決めること）

- **`tailscale/setup.sh` の直し（別の PR）**（見直し 1）：「鯖どうしを見えなくする」で、`tag:atomosidea` で始まるタグ（`tag:atomosidea-id` など）を「ほかのタグ」（全部へ届くルールの送り元に足すもの）から外す。
  直すまでは、専用 tailnet では 1.3 のとおりポリシーを手で書き、`setup.sh apply`・`mint-key` には `--no-isolate --no-policy-edit` を付ける。
- **管理の口を Funnel から外すか**（見直しのあとで 5。まだ決めていない）：Funnel では `/admin`・`/api/aurora/admin/`・`/api/auth/admin/...` もインターネットから届く（管理者のトークンで守られている。本番も同じ作り）。
  ID 鯖はログインのおおもとなので、nginx で Funnel から来た依頼（tailscaled が付ける `Tailscale-Funnel-Request` ヘッダー）の `/admin`・`/api/aurora/admin` を断り、管理は ssh のポート転送（`127.0.0.1:3001`）で開く形を勧める。
  ヘッダーが本当に付くか・偽れないか（外から同じ名前のヘッダーを付けたときに消えるか）を実機で見てから、入れるかを決める（1.4 の確かめと同じときに見る。nginx の小さい PR）。
  `.env` の画面（8999）と aurora-core の口は Funnel には出ない（Funnel は 443 → `127.0.0.1:3001` だけ。nginx は `/internal`・`/api/aurora/peers/` を 404 にしている）。
- **本番を Tailscale で出す案**：本番のサイドカーを vms の `docker/atomosidea/make-compose.py` に入れる別の文書・別の PR。ID 鯖とのつながり（1.3）には要らなくなったので、急がない。出すときも `--aurora-tcp` は付けない。
- **家の NAS か PC**：どれかが決まったら、取り方（3.4 の 3）を決める。
- **確かめたこと（2 回目の見直しのあとで 6・7）**：app-deploy は `docker/<アプリ名>/` のアプリ名（＝ファイル名 `atomosidea-id`）で動き、`/opt/apps/atomosidea-id`・`docker compose -p atomosidea-id`・`/var/lib/app-env/atomosidea-id.env` を使う（先頭なし）。この文書のパスとプロジェクト名のままでよい（OpenStack の名前だけが `aid-atomosidea-id`）。
  隔離 VM の Floating IP は `wan-hairpin-guard-update`（5 分ごとのタイマー）が自動で `isolated_src` に足すので、サーバー側の作業は要らない（作った直後の最大 5 分は足されていないが困らない）。
- vms の README と vm-admin の `tenants.yaml` の説明には、全体のディスクの上限が「300 GB」と古いまま書いてある（`limits.yaml` は 500 GB。この文書の値が正しい）。vms・vm-admin の側で直すもの（見直しのあとで 9）。
