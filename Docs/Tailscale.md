# Tailscale で外へ出す（tailscale/setup.sh・tailscale/run.sh）

Atomosidea を Tailscale で外へ出すためのスクリプトです。管理画面（login.tailscale.com）でのクリックは、
**最初に秘密値を 1 つ作るときだけ**にし、あとは CLI と Tailscale API でやります。
あとで GUI から呼べるように、対話はせず、結果は標準出力に `KEY=VALUE`（`--json` なら JSON 1 つ）、人向けの文は標準エラーに出します。

- 既定は **Funnel**（インターネットに公開）。`--mode serve` で **tailnet の中だけ**にもできる。
- 出すのは frontend（nginx、コンテナの中の :80）だけ。URL は `https://<ホスト名>.<tailnet>.ts.net/`（443。証明書は Tailscale が用意する）。
- ホストの tailscale には触れない。compose に **tailscale のサイドカー**を足し、サイドカーが tailnet の 1 台になる。

## 1. 方式：ホストに tailscale を入れるか、compose にサイドカーを足すか

**サイドカーを選びました。**

| | サイドカー（選んだ方） | ホストに tailscale |
|---|---|---|
| ホストへの影響 | 無い。コンテナとボリュームだけ。ホストにもう tailscale がある鯖（deskmini など）でもぶつからない | ホストの tailscale の設定（serve・funnel・タグ・ログイン）を書き換える。ホストを別の用途で tailnet に入れているとぶつかる |
| 入れ方 | Docker だけ（README の前提と同じ）。Mac / Linux / Docker Desktop で同じ | OS ごとに入れ方・権限（root）が違う |
| 起動・停止 | compose と一緒。`restart: unless-stopped` | 別に systemd などで管理 |
| 守り | read_only・ケーパビリティなし・ユーザー空間のネットワーク（TUN 不要）。届くのは frontend だけ（専用のネットワーク `tailscale-net`） | ホストの全部のポートが tailnet から見える（ACL 次第） |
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
| tailnet から外す | `--delete-device` なら `DELETE /device/{id}`（タグつきのノードは `tailscale logout` に失敗することがあるので、こちらを使う）。無ければログアウトだけ | 不要 |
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
   `--no-policy-edit`：足りないものだけを `POLICY_SNIPPET` に出して止まる（それを自分のポリシーに足す）。
   書き換えを断られた（403 など）ときも同じく `POLICY_SNIPPET` と `EXIT_CODE=5` で止まります。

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

- `setup.sh` は**公開を広げません**。初めてなら公開しないまま（`PUBLIC=off`）で終わり、公開は `run.sh` が本体の起動を確かめてから始めます。
  もう公開しているときに `setup.sh --mode …` を流すと、その mode に切り替えます。
- 起動と公開は **`run.sh` から**。ふだんの `docker compose up -d` だけだと、サイドカーの送り先（`frontend`）が別のネットワークにいて 502 になります
  （`status` が `NEXT_ACTION=run` を出します）。サイドカーを本体のネットワークに入れないのは、tailnet から届くのを frontend だけにするためです。
- 参加したあとで**ホスト名・タグを変える**ときは `--rejoin` が要ります（無いと `EXIT_CODE=2`）。`--rejoin` は API があれば今のノードを
  tailnet から消してから参加し直し、無ければログアウトしてから参加し直します（ログアウトに失敗したら止まる。前のノードが残らないように）。
- `cleanup` は、tailnet のノードを消すのに API が要ります（`--delete-device` と秘密値）。秘密値が足りなければ**何も消さずに** `EXIT_CODE=4`。
  `--delete-device` 無しでログアウトもできなかったとき（タグつきのノードなど）は `DEVICE_LEFT_IN_TAILNET=1` を出すので、管理画面か API で消してください。
  `APP_URL` は、setup・run が書いた値のままのときだけ戻します（人が書き換えていたら触らず、警告だけ）。`.env` を書き換える前の控えは `tailscale/state/env.bak`（600）。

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

- `tailscale/compose.tailscale.yml`（サイドカーと `tailscale-net`。`docker-compose.yml` に重ねる）。起動は `run.sh` を使ってください
  （ホスト名・タグなどの値を環境変数で渡すため。`COMPOSE_FILE` に足しても値が渡らず、override なしの `docker compose up -d` を流すと frontend が `tailscale-net` から外れて 502 になります）。
- `tailscale/state/`（`.gitignore` 済み、700）：`serve.json`（公開のしかた）、`authkey`（参加の間だけ。644、ディレクトリが 700）、`config.env`（選んだ mode・ホスト名・タグ・前の APP_URL）、`backups/`（ポリシーの控え）。
- `.env` の **`APP_URL` だけ**を `https://<DNS 名>` に書き換える（前の値は `config.env` の `PREV_APP_URL`。`cleanup` で戻す。`--no-env` で書き換えない）。
  ほかのキー・秘密値には触れず、ファイルの持ち主・権限もそのまま。
- tailnet：ポリシー（tagOwners・nodeAttrs）、MagicDNS、HTTPS 証明書。`cleanup` でも**ポリシーに足したものは残します**（ほかで使っているかもしれないので）。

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
  serve・Funnel がこのヘッダーを付けるかを実機で確かめられていないので、この PR ではしない（確かめずに信じると、ヘッダーを偽って上限を逃れられる）。別の PR で。
- **Funnel の制限**：ポートは 443・8443・10000 だけ（ここでは 443）。帯域は Tailscale 側で絞られることがある（大きな動画のアップロードは遅いことがある）。

### Aurora-Link

- 鯖どうしのトンネルは WireGuard（UDP 51820 か TCP 7443）。**Funnel では運べません**（Funnel は TLS の SNI で振り分けるので、
  WireGuard の TCP は通らない。UDP は serve にも無い）。インターネットの相手とは今までどおり `AURORA_PUBLIC_ENDPOINTS` とポートの公開でつなぐ。
- **同じ tailnet（か、このノードを共有した tailnet）の相手**には、`--aurora-tcp` で TCP 7443 を tailnet の中だけに出せる
  （サイドカーが `aurora-edge-net` に入り、`7443 → aurora-edge:7443`）。結果の `AURORA_PUBLIC_ENDPOINT_SUGGESTION=tcp://100.x.y.z:7443` を
  `.env` の `AURORA_PUBLIC_ENDPOINTS` に足す（自動では書かない）。この経路では相手が全部サイドカーの IP に見える（edge の接続元ごとの上限も同じ）。
  このときサイドカーは `aurora-edge-net` にも入るので、tailnet からは frontend のほかに aurora-edge の 7443 も届きます（それ以外のポートは serve.json で出さない）。
- `AURORA_APPS_ORIGIN` は今までどおり別のドメインが要る（ts.net はワイルドカードが無いので使えない）。

### コンテナから外へ出られないホスト

サイドカーは Tailscale の制御サーバー・DERP へ外向きにつなぐ（受け口のポートを開ける必要は無い）。Docker の `daemon.json` で
`"iptables": false` にしているホスト（OpenStack と同居する deskmini など）では、Docker が新しいネットワークに NAT（MASQUERADE）を
付けないので、コンテナのパケットが送信元のプライベート IP のまま出ていき、返ってこない。サイドカーはログインの URL も出せず、
`EXIT_CODE=6`（時間切れ）になる。

直し方（ホストの設定なので、ホストの持ち主が判断する）：`tailscale-net` のサブネットを決め、そこだけ外向きの NAT を足す。

```yaml
# override（--compose-file で重ねる）
networks:
  tailscale-net:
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
