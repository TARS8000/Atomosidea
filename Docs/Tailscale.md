# Tailscale で外へ出す（tailscale/setup.sh・tailscale/run.sh）

Atomosidea を Tailscale で外へ出すためのスクリプトです。管理画面（login.tailscale.com）でのクリックは、
**最初に秘密値を 1 つ作るときだけ**にし、あとは CLI と Tailscale API でやります。
あとで GUI から呼べるように、対話はせず、結果は標準出力に `KEY=VALUE`（`--json` なら JSON 1 つ）、人向けの文は標準エラーに出します。

- 既定は **Funnel**（インターネットに公開）。`--mode serve` で **tailnet の中だけ**にもできる。
  - **Funnel を本番で使う前に、接続元 IP の扱いを直す別の PR が要ります**（5 章「接続元 IP」。今のままだとログインの上限が全員で 1 つ）。
- 出すのは frontend（nginx、コンテナの中の :80）だけ。URL は `https://<ホスト名>.<tailnet>.ts.net/`（443。証明書は Tailscale が用意する）。
- ホストの tailscale には触れない。compose に **tailscale のサイドカー**を足し、サイドカーが tailnet の 1 台になる。
- tailnet の持ち主が **鍵を 1 本作って渡せば**、ほかの人の鯖も、Tailscale のアカウントも API トークンも無しで参加・公開できる（7 章）。

## 1. 方式：ホストに tailscale を入れるか、compose にサイドカーを足すか

**サイドカーを選びました。**

| | サイドカー（選んだ方） | ホストに tailscale |
|---|---|---|
| ホストへの影響 | 無い。コンテナとボリュームだけ。ホストにもう tailscale がある鯖（deskmini など）でもぶつからない | ホストの tailscale の設定（serve・funnel・タグ・ログイン）を書き換える。ホストを別の用途で tailnet に入れているとぶつかる |
| 入れ方 | Docker だけ（README の前提と同じ）。Mac / Linux / Docker Desktop で同じ | OS ごとに入れ方・権限（root）が違う |
| 起動・停止 | compose と一緒。`restart: unless-stopped` | 別に systemd などで管理 |
| 守り | read_only・ケーパビリティなし・ユーザー空間のネットワーク（TUN 不要）。サイドカーの隣にいるのは frontend だけ（専用のネットワーク `tailscale-net`、internal。外へ出るのはサイドカーだけの `tailscale-egress` から）。tailnet から届くのは serve.json で出したポートだけ | ホストの全部のポートが tailnet から見える（ACL 次第） |
| 鍵 | ボリューム `tailscale_state` | ホストの `/var/lib/tailscale` |
| 弱いところ | tailnet にもう 1 台増える。ユーザー空間のネットワークなので UDP は出せない | — |

## 2. 管理画面を使わずにできること・できないこと

| すること | どうやる | 管理画面 |
|---|---|---|
| ノードの参加 | API で**使い捨て・承認済み・タグつき・1 時間で失効**の auth key を作り、サイドカーが 1 回だけ使う（`TS_AUTHKEY=file:` で読む。参加したら空にする） | 不要 |
| タグ `tag:atomosidea` の持ち主（tagOwners） | API でポリシーに足す（`POST /tailnet/-/acl`、`If-Match` で他の書き換えと競合しない） | 不要 |
| Funnel の nodeAttr（funnel） | 同じくポリシーに `{"target":["tag:atomosidea"],"attr":["funnel"]}` を足す（funnel モードのとき） | 不要 |
| MagicDNS | `POST /tailnet/-/dns/preferences {"magicDNS":true}` | 不要 |
| HTTPS 証明書 | `PATCH /tailnet/-/settings {"httpsEnabled":true}`（スコープ `networking_settings`） | **tailnet で初めて有効にするときは断られることがある**（下） |
| 公開・tailnet だけ・やめる | サイドカーの `serve.json` を書き換える（すぐ反映） | 不要 |
| 鯖どうしを見えなくする | ポリシーの許可のルールの src `"*"` を `autogroup:member` とほかのタグに置き換える（7 章） | 不要 |
| ほかの人の鯖に渡す鍵 | `setup.sh mint-key`：`POST /tailnet/-/keys`（タグつき・承認済み・使い捨て・期限つき） | 不要 |
| tailnet から外す | `--delete-device` なら `DELETE /device/{id}`（参加したときに覚えた ID のものだけ。タグつきのノードは `tailscale logout` に失敗することがあるので、こちらを使う）。無ければログアウトだけ。配った鯖は `setup.sh remove-device --node-id` | 不要 |
| **API の秘密値そのものを作る** | API では作れない（作るのに秘密値が要る） | **1 回だけ要る** |

**API でできないこと（と、いちばん小さい代わり）**

1. **最初の秘密値**：API アクセストークンか OAuth クライアントは、管理画面でしか作れません。1 回だけ作ります（3 章）。
   秘密値なしで済ませたいなら `--interactive`：サイドカーがログインの URL（`AUTH_URL`）を出すので、それを開いてログインするだけ
   （このときは秘密値を渡しても全部無視し、API は一度も呼びません）
   （ノードはその人のものになる。tailnet の既定のポリシーに Funnel の nodeAttr（`autogroup:member`）があれば Funnel も使える）。
2. **HTTPS 証明書を tailnet で初めて有効にする**：証明書の公開台帳（CT ログ）にマシン名と tailnet 名が載ることへの同意が要り、
   API の `httpsEnabled` は、人が一度も有効にしていない tailnet では断られることがあります（Terraform の provider でも同じ報告あり）。
   そのときスクリプトは `EXIT_CODE=5`・`NEXT_ACTION=enable_https_in_admin_console`・`NEXT_ACTION_URL=https://login.tailscale.com/admin/dns`
   を出して止まります。**その画面の「Enable HTTPS」を一度だけ押し、同じコマンドをもう一度**流してください。2 回目からは要りません。
   （有効かどうかは、参加したノードの `tailscale status --json` の `CertDomains` で確かめるので、API の応答に頼らない。）
3. **ポリシーのコメント**：API の JSON で書き戻すので、HuJSON のコメントは消えます。書き換える前に
   `tailscale/state/backups/policy-<日時>.hujson` に控えます。**控えが取れなかったら書き換えません**（`EXIT_CODE=1`）。
   書き戻しは必ず `If-Match`（読んだときの ETag）つきで、ほかの人の書き換えと競合したら（412）上書きせずに止まります。
   API が ETag を返さなかったときも書かずに、`POLICY_IF_MATCH=missing` と `POLICY_SNIPPET` を出して止まります。
   消したくない・GitOps でポリシーを管理しているなら
   `--no-policy-edit`：足りないものだけを `POLICY_SNIPPET`（足すもの）と `POLICY_CHANGE`（変えるもの）に出して止まる（それを自分のポリシーに入れる）。
   書き換えを断られた（403 など）ときも同じく `POLICY_SNIPPET`・`POLICY_CHANGE` と `EXIT_CODE=5` で止まります。

## 3. オーナーが用意するもの（1 回だけ）

どちらか 1 つ。**A を勧めます**（タグがまだ無い tailnet でも最初から全部できる）。

**A. API アクセストークン**（`tskey-api-…`）
- 管理画面 → Settings → Keys →「Generate access token」。期限は短くてよい（1 日〜。準備のときしか使わない）。
- 準備（`setup.sh`）にしか使いません。参加したあとはノードの鍵がボリュームにあるので、`run.sh` には要りません。終わったら消してよい。

**B. OAuth クライアント**（期限なし。何台も準備する・作り直しを自動にするとき）
- 管理画面 → Settings → Trust credentials → Credential → OAuth。
- スコープ：`policy_file`（書き）、`dns`（書き）、`networking_settings`（書き）、`auth_keys`（書き、タグ `tag:atomosidea`）、
  消すのにも使うなら `devices:core`（書き）。
- `auth_keys` に付けるタグは、**先にポリシーに無いと選べません**。初めての tailnet では A で 1 回準備してから B を作るか、
  ポリシーに `"tagOwners": {"tag:atomosidea": ["autogroup:admin"]}` を足してから作ります。

秘密値は**ファイル（権限 600）**か**環境変数**で渡します。引数に秘密値そのものは書けません（`ps` に見えるため。ファイルの場所を書く）。
権限が緩いファイル（644 など）は断ります。`-` で標準入力からも読めます。秘密値はログ・画面・`tailscale/state/` に残しません
（使い捨ての auth key だけは参加の間だけ `tailscale/state/authkey` に置き、参加したら空にします。`tailscale/state/` は 700。
ファイル自体は、ケーパビリティなしのサイドカーの root が読めるよう 644）。

```sh
umask 077; cat > ~/ts-api-token   # 貼り付けて Enter、Ctrl+D
tailscale/setup.sh --api-token-file ~/ts-api-token
# か：TS_API_TOKEN=... / TS_OAUTH_CLIENT_ID=... TS_OAUTH_CLIENT_SECRET=... / TS_AUTHKEY=...
```

## 4. 使い方

```sh
# 準備（何度流してもよい。足りないものだけ足す）
tailscale/setup.sh --api-token-file ~/ts-api-token            # Funnel（既定）
tailscale/setup.sh --api-token-file ~/ts-api-token --mode serve # tailnet の中だけ

# 起動と公開（Atomosidea の docker compose up -d とサイドカーをまとめて）
tailscale/run.sh            # 前回の mode で（run.sh --mode で選んだものも覚える）
tailscale/run.sh --build    # コードを変えたあと
tailscale/run.sh --mode serve

tailscale/setup.sh status            # 状態
tailscale/setup.sh unexpose          # 公開をやめる（本体・サイドカーは動いたまま。--down でサイドカーも止める）
tailscale/setup.sh cleanup --yes     # サイドカー・ノードの鍵・状態を消し、APP_URL を戻す（--delete-device で tailnet からも消す）
```

- **広げるのは確かめてから、狭めるのはすぐ**：`setup.sh` は公開を広げません。初めてなら公開しないまま（`PUBLIC=off`）で終わり、
  公開は `run.sh` が本体の起動を確かめてから始めます。funnel → serve、`--no-aurora-tcp` のような**狭める変更は、確かめを待たずに最初に効かせます**
  （途中で止まってもインターネットに出たまま残らない）。止まったときも結果の `PUBLIC` が今の範囲です。
- 起動と公開はふつう `run.sh` から。本体を素の `docker compose up -d`（backup.sh・restore.sh などが流す）で作り直しても、
  frontend は `docker-compose.yml` で `tailscale-net` に入っているので、サイドカーから届きます。サイドカーを本体のネットワーク（`atmosidea-network`）に
  入れないのは、インターネットからの入口であるサイドカーの隣に置くものを frontend だけにするためです。
- 参加したあとで**ホスト名・タグを変える**ときは `--rejoin` が要ります（無いと `EXIT_CODE=2`）。`--rejoin` は API があれば今のノードを
  tailnet から消してから参加し直し、無ければログアウトしてから参加し直します（ログアウトに失敗したら止まる。前のノードが残らないように）。
- `cleanup` は、tailnet のノードを消すのに API が要ります（`--delete-device` と秘密値）。秘密値が足りなければ**何も消さずに** `EXIT_CODE=4`。
  消すのは、参加したときに `config.env` に覚えた `NODE_ID` の機器だけです（ホスト名やタグでは探さない。同じ tailnet のほかの Atomosidea の鯖も
  同じホスト名・タグのことがあるため）。ID を覚えていない古い状態なら、覚えた DNS 名と完全に一致する 1 台だけを消し、2 台以上当たれば消さずに止まります。
  `--delete-device` 無しでログアウトもできなかったとき（タグつきのノードなど）は `DEVICE_LEFT_IN_TAILNET=1` と `NODE_ID` を出すので、
  API の秘密値を持つ人が `setup.sh remove-device --node-id <ID> --yes` で消してください。
  `APP_URL` は、setup・run が書いた値のままのときだけ戻します（人が書き換えていたら触らず、警告だけ）。
  ネットワーク（`tailscale-egress` など）は compose のものなので、cleanup では消さず、`docker compose down` まで残ります（害は無い）。
- `.env` を書き換えるときは、先に `tailscale/state/env.bak`（600）へ控え、書き換えが済んだら控えを消します（失敗したときだけ残り、cleanup が知らせます）。

`--dry-run` は何も変えず（API も docker も呼ばず）、することを標準エラーに出します。`--help` で全部のオプション。

**結果の例**（`--json` なら同じものを JSON 1 つで）：

```
MODE=funnel
DNS_NAME=atomosidea-web.tail1234.ts.net
URL=https://atomosidea-web.tail1234.ts.net/
APP_URL=https://atomosidea-web.tail1234.ts.net
HTTPS=ok
FUNNEL_ATTR=yes
PUBLIC=funnel
RESULT=ok
EXIT_CODE=0
```

**終了コード**：`0` 成功、`1` そのほかの失敗、`2` 引数の誤り、`3` 前提が足りない（docker・jq・curl・.env が無い、`run.sh` の前に `setup.sh` がまだ）、
`4` 秘密値が無い・権限が緩い・Tailscale に断られた、`5` **人の操作が 1 回要る**（`NEXT_ACTION` と `NEXT_ACTION_URL`・`AUTH_URL`・`POLICY_SNIPPET` を見る）、
`6` 時間切れ（`--timeout`、既定 180 秒）。

要るもの：Docker（Compose v2）、`jq`。API を使うなら `curl`。Docker に権限が無いなら `DOCKER="sudo docker" tailscale/run.sh`。

### 作るもの・変えるもの

- `tailscale/compose.tailscale.yml`（サイドカー。`docker-compose.yml` に重ねる）。サイドカーの起動は `run.sh` を使ってください
  （ホスト名・タグなどの値を環境変数で渡すため。`COMPOSE_FILE` に足しても値が渡りません）。
- `docker-compose.yml`：frontend を `tailscale-net`（名前は固定しない、**internal**）にも入れる。Tailscale を使わない鯖では frontend しかいない空のネットワークです
  （この変更のあと最初の `docker compose up -d` で frontend が作り直されます）。internal なので、frontend の既定の経路（外への出口）は
  今までどおり `atmosidea-network` のまま変わりません（internal でないネットワークが 2 つあると、Docker がネットワークの名前の順で出口を選ぶことがあるため）。
  サイドカーが外（Tailscale の制御サーバー・DERP）へ出るのは、サイドカーだけがいる `tailscale-egress`（`compose.tailscale.yml`、名前は固定しない）。
- `tailscale/state/`（`.gitignore` 済み、700）：`serve.json`（公開のしかた）、`authkey`（参加の間だけ。644、ディレクトリが 700）、`config.env`（選んだ mode・ホスト名・タグ・前の APP_URL・参加したノードの ID と DNS 名）、`backups/`（ポリシーの控え）。
- `.env` の **`APP_URL` だけ**を `https://<DNS 名>` に書き換える（前の値は `config.env` の `PREV_APP_URL`。`cleanup` で戻す。`--no-env` で書き換えない）。
  ほかのキー・秘密値には触れず、ファイルの持ち主・権限もそのまま。
- tailnet：ポリシー（tagOwners・nodeAttrs・鯖どうしを見えなくする変更）、MagicDNS、HTTPS 証明書。`cleanup` でも**ポリシーに足したものは残します**（ほかで使っているかもしれないので）。

## 5. Atomosidea の中への影響

- **APP_URL**：Cookie の `Secure`、CORS（APP_URL のオリジンだけ）、Google ログインのコールバック（`<APP_URL>/api/auth/google/callback`）、
  OGP、Aurora-Link の `AURORA_MAIN_ORIGIN`、共通ログインの `home_url`（相手の鯖に「鯖A を開く」として出る URL）の元。
  setup・run が `https://<DNS 名>` に合わせるので、これらは https の名前で揃う（compose が値の変わったコンテナを作り直す）。
  - APP_URL は 1 つだけなので、**切り替えると前の URL（例 `http://172-16-2-109.sslip.io:3001`）からはログイン・API が使えなくなる**（CORS で断る）。
    ログインもし直しになる（Cookie はオリジンごと）。
  - Google ログインを使っているなら、Google Cloud のコンソールで承認済みのリダイレクト URI に
    `https://<DNS 名>/api/auth/google/callback` を足す（Tailscale ではなく Google 側の作業）。
  - 共通ログイン：相手の鯖は鍵を取りに来たときに新しい `home_url` を受け取る。Aurora-Link のトンネルは APP_URL と関係ないので切れない。
- **ゲーム・静的サイト**（`<10 文字の ID>.<APP_URL のホスト>`）：`*.ts.net` のワイルドカードは無いので、**Tailscale の名前では届かない**。
  公開するなら、ワイルドカードの DNS を持てる自分のドメイン（Cloudflare など）を前に置く。動画・プロフィール・画面は届く。
  - このため、ホスト名はちょうど 10 文字の英数字だけの名前（例 `atomosidea`）にできない（nginx が利用者のサイトの振り分けに取る）。既定は `atomosidea-web`。
- **接続元 IP**：nginx からは全員がサイドカーの IP に見える（今の deskmini 経由と同じ）。**IP ごとの上限（ログイン・登録など）は
  サイト全体の上限として働く**ので、1 人が上限まで失敗すると、ほかの人もしばらくログインできなくなる。
  1 人ずつに分けるには、nginx でサイドカーの IP だけを `set_real_ip_from` にして `X-Forwarded-For` を信じる必要があるが、
  serve・Funnel がこのヘッダーを付けるかを実機で確かめられていないので、この PR ではしない（確かめずに信じると、ヘッダーを偽って上限を逃れられる）。
  **Funnel（インターネットに公開）を本番で使う前に、この扱いを直す別の PR を入れてください。** 中身は、サイドカーの IP を固定し、
  nginx でその IP だけを `set_real_ip_from` にして `X-Forwarded-For` の最後の 1 つだけを使う（`real_ip_recursive off`）こと。
  tailnet 1 つと curl 1 回で、serve・Funnel がヘッダーをどう付けるかを確かめてから入れます。
- **Funnel の制限**：ポートは 443・8443・10000 だけ（ここでは 443）。帯域は Tailscale 側で絞られることがある（大きな動画のアップロードは遅いことがある）。

### Aurora-Link

- 鯖どうしのトンネルは WireGuard（UDP 51820 か TCP 7443）。**そのままでは Funnel で運べません**（Funnel は TLS の SNI で振り分けるので、
  WireGuard の TCP は通らない。UDP は serve にも無い）。インターネットの相手とは今までどおり `AURORA_PUBLIC_ENDPOINTS` とポートの公開でつなぐ。
- **Funnel の https の中の WebSocket（`wss://`）なら運べます**（[AuroraLink.md](AuroraLink.md) 4.3.1）。ID 鯖の compose はこの形で、
  `https://<名前>.<tailnet>.ts.net/aurora-link/v1/tunnel` を nginx が aurora-edge へ渡す。NAT の後ろの作品鯖も外向きの 443 だけでつなげる。
  作品鯖の compose（`docker-compose.yml`）では待ち受けていない（つなぎに行くことはできる）。
  **本番と ID 鯖も、本番が ID 鯖の `wss://` へつなぎに行く形にした**（2026-12-25 のオーナーの決定。[AuroraLoginIdServerDeploy.md](AuroraLoginIdServerDeploy.md) 1.3）。
  ID 鯖のための tailnet の中の grant や、本番の `--aurora-tcp` は使わない。ID 鯖のホストの tailscale は Funnel のためだけに置く。
- **同じ tailnet（か、このノードを共有した tailnet）の相手**には、`--aurora-tcp` で TCP 7443 を tailnet の中だけに出せる
  （サイドカーと aurora-edge だけの internal のネットワーク `tailscale-aurora` で `7443 → aurora-edge:7443`）。`tailscale-aurora` の宣言と aurora-edge の参加は
  `docker-compose.yml` にあるので、素の `docker compose up -d` でも aurora-edge は作り直されず、トンネルは切れません（この版のあと最初の起動で 1 回だけ作り直される）。
  Tailscale を使わない鯖でも、aurora を使うなら、aurora-edge だけがいる internal な bridge が 1 つ増えます（既定の経路・公開しているポートは変わらない）。結果の `AURORA_PUBLIC_ENDPOINT_SUGGESTION=tcp://100.x.y.z:7443` を
  `.env` の `AURORA_PUBLIC_ENDPOINTS` に足す（自動では書かない）。この経路では相手が全部サイドカーの IP に見える（edge の接続元ごとの上限も同じ）。
  サイドカーを `aurora-edge-net`（ポートを公開する、internal でない）には入れません。入れると、サイドカーの外への出口が `tailscale-egress` と
  `aurora-edge-net` のどちらになるかが Docker 次第になり、NAT をサブネットごとに足すホストで外へ出られなくなることがあるためです。
  サイドカーの隣には frontend のほかに aurora-edge の全部のポートがあります（tailnet に出すのは serve.json の 7443 だけ）。
  - 鯖どうしを見えなくするルール（7 章）を入れた tailnet では、`tag:atomosidea` の鯖から別の `tag:atomosidea` の鯖の 7443 へは届きません。
    この経路を使えるのは、タグの無い（メンバーの）機器から鯖への向きだけです。
- `AURORA_APPS_ORIGIN` は今までどおり別のドメインが要る（ts.net はワイルドカードが無いので使えない）。

### コンテナから外へ出られないホスト

サイドカーは Tailscale の制御サーバー・DERP へ外向きにつなぐ（受け口のポートを開ける必要は無い）。Docker の `daemon.json` で
`"iptables": false` にしているホスト（OpenStack と同居する deskmini など）では、Docker が新しいネットワークに NAT（MASQUERADE）を
付けないので、コンテナのパケットが送信元のプライベート IP のまま出ていき、返ってこない。サイドカーはログインの URL も出せず、
`EXIT_CODE=6`（時間切れ）になる。

直し方（ホストの設定なので、ホストの持ち主が判断する）：`tailscale-egress` のサブネットを決め、そこだけ外向きの NAT を足す。

```yaml
# override（--compose-file で重ねる）
networks:
  tailscale-egress:
    ipam:
      config:
        - subnet: 10.250.99.0/24
```

```sh
# そのサブネットから外（例 wlp3s0）へ出るものだけ NAT する。戻すときは -A を -D にして同じ行
sudo iptables -t nat -A POSTROUTING -s 10.250.99.0/24 -o wlp3s0 -j MASQUERADE
```

ホストの設定を変えたくないなら、サイドカーだけ `network_mode: host` にする override を重ね、frontend を `127.0.0.1:<ポート>` に出して、
`ATOMOSIDEA_TS_PROXY_TARGET=http://127.0.0.1:<ポート>` を付けて setup.sh・run.sh を流す（serve.json の送り先と、届くかの確かめに使う）。
このときサイドカーの `TS_TAILSCALED_EXTRA_ARGS=--port=0`（ホストの tailscaled の UDP 41641 とぶつけない）、`TS_LOCAL_ADDR_PORT` は空いているポートにし、
`hostname:` は外す（host ネットワークでは付けられない）。tailscaled はユーザー空間なので、ホストの経路・DNS・ほかの tailscale には触れない。
サイドカーは `tailscale-net`・`tailscale-egress` に入っているので、override では **`networks: !reset []`**（Compose 2.24 以上）で消す
（`network_mode` と `networks` は一緒に使えない）。host ネットワークでは `aurora-edge` の名前が引けないので、この形と `--aurora-tcp` は一緒に使えない。

```yaml
# 例：tailscale/state/host.override.yml（--compose-file で重ねる。最後に重なるので、ほかの override より後で効く）
services:
  tailscale:
    network_mode: host
    networks: !reset []
    hostname: !reset null
    environment:
      TS_TAILSCALED_EXTRA_ARGS: --port=0
      TS_LOCAL_ADDR_PORT: 127.0.0.1:9102
    healthcheck:
      test: ["CMD", "wget", "-q", "-O", "/dev/null", "http://127.0.0.1:9102/healthz"]
```

ずっと使うなら、ホストの起動スクリプト（deskmini なら `/usr/local/sbin/tars-net.sh` のような所）に同じ 1 行を入れる。

## 6. 実機で試す手順（オーナーの了承のうえで）

本番・atmtest・テスト環境を変えないよう、**使い捨ての VM か、まだ本番でない鯖**で試します。

1. `./setup.sh --no-start`（`.env` が無ければ）。`sudo apt install jq curl`。
2. 3 章の A でトークンを作り、`~/ts-api-token`（600）に置く。
3. `tailscale/setup.sh --api-token-file ~/ts-api-token --json`
   - `EXIT_CODE=5`・`NEXT_ACTION=enable_https_in_admin_console` なら、その URL で「Enable HTTPS」を押してもう一度。
4. `tailscale/run.sh --build --json` → `URL` を tailnet の外（スマホのモバイル回線など）で開く。初回は DNS・証明書に数分かかることがある。
5. `tailscale/setup.sh status`、`tailscale/run.sh --mode serve`（tailnet の外から届かなくなる）、`tailscale/setup.sh unexpose`。
6. 片付け：`tailscale/setup.sh cleanup --yes --delete-device --api-token-file ~/ts-api-token` のあと `docker compose up -d`（APP_URL を戻したものを反映）。
   トークンは管理画面で消す。

同じホストで別の compose（試しの環境）を動かすときは、ネットワーク名が固定なので、名前を変える override を
`--compose-file` で必ず重ねる（付け忘れると、動いている環境の DB に繋がる）。
サイドカーの `container_name`（`atmosidea-tailscale`）と `tailscale/state/` は 1 つのチェックアウトで 1 つなので、
2 つ目の環境は別のチェックアウトで流し、override で `container_name` も変えてください。

## 7. 鍵を渡して配る（ほかの人の鯖を、自分の tailnet で公開させる）

tailnet の持ち主（**配る人**）が鍵を 1 本作って渡せば、**受け取った人**は Tailscale のアカウントも API トークンも無しで、
自分の鯖を `https://<名前>.<配る人の tailnet>.ts.net/` で公開できます。受け取った人の側は API を一度も呼びません。

### 配る人

```sh
umask 077; cat > ~/ts-api-token    # 3 章の A（スコープは auth_keys・policy_file・dns・networking_settings）
tailscale/setup.sh mint-key --api-token-file ~/ts-api-token --out ~/handoff/alice.key --hostname alice-web
#   --expiry 24h（既定。30m・7d など、5 分〜90 日）、--mode serve（tailnet の中だけで公開させるなら）
```

- 鍵は**タグ `tag:atomosidea` つき・承認済み・使い捨て・期限つき**。`--out` のファイル（600、上書きしない）にだけ書き、画面・標準出力には出しません。
- 受け取った人への手順を `--out` のファイル名 + `.txt` に書きます（鍵は入っていない）。鍵のファイルと一緒に、安全な方法で渡してください。
- 作る前に、ポリシー（タグの持ち主、Funnel の nodeAttr、鯖どうしを見えなくする変更）・MagicDNS・HTTPS を確かめ、足りなければ足します（控えと If-Match は apply と同じ）。
  HTTPS が有効にできなければ鍵を作らずに `EXIT_CODE=5`。API で設定を見られない（OAuth で `networking_settings` のスコープが無いなど、HTTP 401・403）ときは `EXIT_CODE=4`。
  管理画面で有効なのを確かめたなら `--skip-https-check` で飛ばせます（受け取った人の setup が証明書を確かめます）。
- **鯖どうしが見えなくなっていると確かめられない tailnet には鍵を作りません**：`ISOLATION` が `ok`・`updated` でない（`unknown`・`partial`）なら `EXIT_CODE=5`
  （`NEXT_ACTION=review_policy_then_accept_risk`）。判断できなかったものを `ISOLATION_UNKNOWN`（例 `grants[1]: 100.64.0.0/10`）・`ISOLATION_TAG_RULES` に出します。
  オーナーがそのルールを確かめ、受け取った人の鯖から届いてもよいと判断したときだけ、`--accept-policy-risk` を付けて進めます（結果に `POLICY_RISK_ACCEPTED=1`）。
  見えなくする仕組みそのものを使わないなら `--no-isolate`（`ISOLATION=skipped`）。
  止まったときも、タグの持ち主・Funnel の nodeAttr はポリシーに書いたあとのことがあります（結果の `POLICY=updated` で分かる）。
- 結果：`KEY_FILE`・`KEY_ID`・`KEY_EXPIRES`・`HANDOFF_FILE`。使われなかった鍵は期限で無効になります。
- 配った鯖をやめるとき（受け取った人から `NODE_ID` を聞いたら）：`tailscale/setup.sh remove-device --node-id <ID> --yes --api-token-file ~/ts-api-token`。
  先に機器を見て、`tag:atomosidea`（`--tag` で変える）が無ければ消しません（打ち間違いで自分の PC などを消さないため。本当に消すなら `--force`）。
  結果に `DEVICE_NAME`・`DEVICE_TAGS` を出します。もう無ければ `DEVICE_NOT_FOUND`。

### 受け取った人

```sh
umask 077; cat > ~/atomosidea-ts-authkey    # 受け取った鍵を貼り付けて Enter、Ctrl+D
tailscale/setup.sh --authkey-file ~/atomosidea-ts-authkey --hostname alice-web
tailscale/run.sh
rm ~/atomosidea-ts-authkey                  # 参加したら要らない（もう使えない）
```

- `--hostname` が URL の先頭になります（英小文字・数字・-。ちょうど 10 文字の英数字だけの名前と `g-`・`s-` で始まる名前は不可）。
  **同じ名前の機器がもう tailnet にあると、Tailscale が `-1` などを付けた別の名前にします**（結果に `NAME_TAKEN=1`・`REQUESTED_HOSTNAME`）。
  ほかの人の鯖を消したり乗っ取ったりはしません。名前を変えたいなら、`cleanup --yes` で抜け（`NODE_ID` を配る人に伝えて消してもらう）、
  新しい鍵をもらって `--hostname 別の名前` で setup し直します（API が無いと `--rejoin` はタグつきのノードのログアウトに失敗して止まることがある）。
- 鍵のタグがノードに付くので、`--tag` は要りません。`--mode serve` の鍵なら setup・run にも `--mode serve` を付けます。
- やめるとき：`tailscale/setup.sh cleanup --yes`。タグつきのノードはログアウトに失敗することがあり、そのときは `DEVICE_LEFT_IN_TAILNET=1` と
  `NODE_ID` が出るので、配る人に伝えて消してもらいます。

### 鯖どうしを見えなくする（ポリシーの変更）

配る人の tailnet に、ほかの人の鯖が入ります。鯖が乗っ取られても、配る人の機器やほかの鯖に届かないよう、
apply・mint-key は既定でポリシーをこう変えます（`--no-isolate` で変えない）：

方針は「**人が書いたルールには触れない。判断できなければ止める**」です。

- 書き換えるのは次の 2 つだけです。
  1. Tailscale の既定の「全員から全部へ」のルール（`grants` の `{"src":["*"],"dst":["*"],"ip":["*"]}`、
     `acls` の `{"action":"accept","src":["*"],"dst":["*:*"]}`。**完全に一致するものだけ**）を、
     送り元が `autogroup:member`（tailnet のメンバーの機器）・目印のタグ `tag:atomosidea-rule`・`tagOwners` にあるほかのタグのルールに置き換える。行き先はそのまま。
  2. 目印 `tag:atomosidea-rule` が送り元にあるルール（この仕組みが足したもの）に、あとで `tagOwners` に足したタグ（例 `tag:nas`）を足す。
     目印のタグは `tagOwners` にだけ置き、どの機器にも付けません（ルールの見分けにだけ使う）。
- これで **`tag:atomosidea` の機器から出る通信は、どのルールにも当たらなくなります**（鯖どうし、鯖から配る人の PC など、どちらも届かない）。
  返りの通信は届くので、配る人（メンバー）から鯖への serve・管理はこれまでどおり。Funnel はインターネットからの入口なので、ルールに関係なく公開されます。
- **何が変わるか**：既定の「全員から全部へ」が「メンバーの機器とほかのタグの機器から全部へ」になります。
  届かなくなるのは、`src "*"` に頼っていたもののうち、メンバーでもほかのタグでもないものです：`tag:atomosidea` の機器（ねらいどおり）、
  ほかの tailnet から共有で入っている人、subnet router の先の LAN の機器（site-to-site でつないだ先から来る通信）、外部のユーザーなど。
  必要なら、その人・機器を送り元に足したルールを自分で書いてください。
- **判断できないもの（`ISOLATION=unknown`。何も変えず、mint-key は止まる）**：人が書いた許可のルールの送り元に、次のどれかでないものが 1 つでもあるとき。
  `autogroup:member`、`group:…`、ユーザー（`…@…`）、`tag:…`。つまり、`"*"`（既定のルールと完全に一致しないもの）、IP・CIDR（`100.64.0.0/10` など。
  タグの機器の IP も入りうる）、`hosts` で付けた名前、`ipset:…`、`autogroup:member` 以外の `autogroup:…`（`autogroup:tagged`・`autogroup:danger-all` など）、
  古い書き方の `users`（`ports` と組）。ポリシーに `acls`・`grants` がどちらも無いときも `unknown`。判断できなかったものは `ISOLATION_UNKNOWN` に出します。
- `tagOwners` で、`tag:atomosidea` がほかのタグの持ち主になっている（持ち主の持ち主…もたどる）、持ち主に `autogroup:tagged` がある、
  持ち主の形が違う、のどれかでも `unknown`。鯖が `--advertise-tags` でそのタグを自分に付け直すと、全部に届く送り元に入れるおそれがあるため。
- 人が書いたルールの送り元に `tag:atomosidea` があれば `ISOLATION=partial`（`ISOLATION_TAG_RULES`）。これも触らず、mint-key は止まる。
- 人が書いた狭いルール（例 `{"src":["autogroup:member","tag:trusted"],"dst":["*:*"]}`）には、あとで足したタグも足しません。
- 気をつけること：
  - 目印のタグ `tag:atomosidea-rule` を自分のルールに使わない（この仕組みのルールと見なされ、タグが足される）。
  - あとで `tagOwners` からタグを消すときは、目印つきのルールの送り元からも消す（残っていると Tailscale がポリシーの保存を断る。この仕組みは消えたタグを取り除かない）。
  - 配るタグは 1 つにする（`--tag` で 2 つ目のタグを使うと、1 つ目のときに置き換えたルールの送り元に 2 つ目が入っていて、2 つ目の mint-key は partial で止まる）。
- 書き換えの前に HuJSON を `tailscale/state/backups/` に控え、`If-Match` で書きます。戻すときはその控えを管理画面の Access controls に貼ります。

**見えなくしても、受け取った人に見えるもの・できること**

- 鯖（タグの機器）にも、そこへ届くメンバーの機器はピアとして配られます。サイドカーの `tailscale status` で、配る人の機器の名前・OS・
  Tailscale の IP、ログイン名が見えることがあります（どこまで見えるかは実機で確かめる。下の「マージ後に実機で確かめること」）。
- 受け取った人は、配る人の tailnet の名前（`*.tailXXXX.ts.net`）の下に、Funnel で好きな中身を出せます。悪用されたときは配る人の tailnet の名前で出るので、
  信頼できる人にだけ配り、やめるときは `remove-device` で消してください。
- Aurora-Link の `--aurora-tcp` で鯖どうしを tailnet でつなぐ使い方は、タグからタグへの通信なので届きません（5 章「Aurora-Link」）。

## 8. マージ後に実機で確かめること

使い捨ての tailnet で、一度だけ見ます（コードと偽の docker・curl では決められないもの）。

1. **ポリシーの変更**：既定のポリシー（`grants` の `src: ["*"]`）に apply をかける。
   - API が受け付けるか。
   - メンバーの機器どうし、メンバーからタグへの serve、Funnel（tailnet の外から）が、これまでどおり届くか。
   - サイドカー（`tag:atomosidea`）から、メンバーの機器・ほかの `tag:atomosidea` に届かないか（サイドカーの中で `tailscale ping`・`tailscale nc`）。
   - Tailscale SSH がメンバーから使えるか。
2. **`acls`・`grants` が無いポリシー**の意味（全部許すか、全部断るか）。今は `ISOLATION=unknown` として mint-key が鍵を作らない。
3. **古い書き方（`users`・`ports`）のポリシー**を、API が JSON でどう返すか（`src` に直して返すか、そのままか）。どちらでも直す作りにしてある。
4. **受け取った人に見えるもの**：配った鍵で入ったサイドカーで、`tailscale status --json` の Peer・User に、配る人の機器・ログイン名がどこまで出るか。
5. **サイドカー・frontend の既定の経路**：`--aurora-tcp` のときも、サイドカーの外への出口が `tailscale-egress` か（`tailscale-aurora`・`tailscale-net` は internal）。
   B（host ネットワーク）の override が `networks: !reset []` で通るか。
   **frontend の既定の経路**：変更のあと `docker exec atmosidea-frontend ip route`。既定のゲートウェイが `atmosidea-network` のままか
   （`tailscale-net` は internal にしたので変わらないはず）。
6. **アドレスの枠**：`docker network ls | wc -l` と `daemon.json` の `default-address-pools`。本番・atmtest などのプロジェクトごとに
   `tailscale-net`（全員）と `tailscale-egress`（Tailscale を使う鯖だけ）が増えても、枠が残るか（足りないと `docker compose up -d` が
   「non-overlapping IPv4 address pool」で失敗する）。
7. **mint-key の HTTPS の確かめ**：API トークンと、スコープを絞った OAuth クライアントの両方で、HTTPS が有効な tailnet で止まらないか
   （止まるなら `--skip-https-check`）。
8. **同じ名前の 2 台目**：`NAME_TAKEN=1` と `-1` の名前になるか。`remove-device --node-id`（stable な nodeId）で消せるか。
9. **タグつきの auth key での参加**：`--tag` なしで参加したノードに、鍵のタグが付くか。Funnel の nodeAttr が効くか。
10. **目印のタグ**：どの機器にも付いていない `tag:atomosidea-rule` を送り元に置いたルールを、API が受け付けるか。
11. **前の版の `tailscale-net`**：internal でない `tailscale-net` を作った環境（ff14fcf を流した環境）では、compose がネットワークの設定の違いで止まることがある。
    そのときは `docker compose down`（か、frontend を止めてから `docker network rm <プロジェクト>_tailscale-net`）のあと `docker compose up -d`。
12. **タグの付け直し**：タグつきのノードが、自分のタグが持ち主になっているタグを、`--advertise-tags` で自分に付け直せるか（`tagOwners` を `unknown` にしている理由）。
13. **aurora-edge の作り直し**：aurora を使う鯖（atmtest・本番）で、この版のあと最初の `docker compose up -d` で aurora-edge が 1 回だけ作り直され、
    そのあと素の compose と `run.sh --aurora-tcp` を行き来しても作り直されないか（`docker inspect` の作られた時刻）。
