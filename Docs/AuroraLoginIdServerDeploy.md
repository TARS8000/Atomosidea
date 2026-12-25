# ID 鯖を出す案（I6：公開の名前・https・Google・VM・出す順番）

> **2026-12-25：案（文書だけ）。** 設定・VM・Google・Tailscale にはまだ何も手を付けていない。
> 設計は [AuroraLoginIdServer.md](AuroraLoginIdServer.md)（6.1 の I6）。移す日の手順は [Auth.md](Auth.md) の「ID 鯖へまとめて移す」。
> 前提（オーナーの決定）：ID 鯖は別の小さい VM 1 台＋毎日のバックアップ。Google ログインは ID 鯖だけ。ID 鯖を作ってから本番に出す。
> Atomosidea の Tailscale 公開は、GitHub の専用 org で作る**専用の tailnet**（個人の tailnet ではない。試しは API トークン方式）。
>
> 決めることは 5 章にまとめた（それぞれおすすめつき）。

## 0. 要点

| | おすすめ |
|---|---|
| 公開の名前 | 専用 tailnet の Funnel：`https://atomosidea-id.<tailnet>.ts.net/`（1 章の案 A） |
| 証明書 | tailscaled が Let's Encrypt で自動で取り、自動で更新する。オーナーの手は「tailnet で HTTPS を有効にする」の 1 回だけ |
| 本番から ID 鯖へのつながり | Aurora-Link のトンネルを専用 tailnet の中に通す。ID 鯖の VM にはホストに tailscale を入れ、ID 鯖の edge が本番のサイドカーの 7443 へつなぎに行く（1.3 の案 1） |
| Google の戻り先 | `https://atomosidea-id.<tailnet>.ts.net/api/auth/google/callback`（`APP_URL` ＋ `/api/auth/google/callback`。コードがこの形で作る） |
| VM | `vms/atomosidea-id.yaml`：2 vCPU / 2 GB / 20 GB ＋スワップ 4 GB、`docker: true`、`ports` なし。**全体の RAM の上限（40 GB）を今 39 GB 使っているので、先にサーバー側の上限を 42 GB に上げる**（3 章） |
| バックアップ | VM の中で毎日 `backup.sh` → tars-server が引き取って storage VM へ。deskmini とは別の機械にも週 1 回（置き先はオーナーが決める） |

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
2. **本番 ↔ ID 鯖（Aurora-Link のトンネル。証明・鍵の控え・許可の確かめが通る）**：WireGuard を TCP 7443 で運ぶ。ここが難しい。
   - deskmini の VM の `ports` は `172.16.2.1`（ホスト）からしか開かない（vm-admin の ARCHITECTURE 7.5）。本番の VM から ID 鯖の VM の 7443 へは、Floating IP でも内部 IP でも届かない。
   - Funnel は TLS の名前で振り分けるので、WireGuard の TCP は運べない（[Tailscale.md](Tailscale.md) 5 章「Aurora-Link」）。
   - サイドカー（ユーザー空間のネットワーク）の tailscale は、ほかのコンテナに tailnet への道を作らない。aurora-edge には SOCKS などの中継を使う作りが無いので、**サイドカーどうしでは edge から相手の 100.x へつなげない**。
   - Aurora-Link は片方だけがつなぎに行ければよい（`AURORA_PUBLIC_ENDPOINTS` は「NAT の内側なら空」。[AuroraLink.md](AuroraLink.md)）。

| | **案 1：ID 鯖の VM のホストに tailscale（おすすめ）** | 案 2：両方サイドカー＋edge に SOCKS の中継 | 案 3：deskmini のホストで中継 |
|---|---|---|---|
| 形 | ID 鯖の VM に tailscale を入れ（TUN あり）、専用 tailnet の 1 台（タグ `tag:atomosidea-id`）にする。本番はサイドカー（`tag:atomosidea`）に `--aurora-tcp` を付け、7443 を tailnet の中だけに出す。**ID 鯖の edge が本番の 100.x:7443 へつなぎに行く**（コンテナ → VM のホスト → tailscale0。Docker が送信元を書き換える） | aurora-edge に「サイドカーの SOCKS5 を通ってつなぐ」設定を足し、サイドカーに `TS_SOCKS5_SERVER` を付ける | tars-server に TCP の中継（例 `172.16.2.1:17443 → ID 鯖の 172.16.2.x:7443`）を置き、本番の edge がそこへつなぐ |
| 足すもの | ポリシーに 1 行（`tag:atomosidea-id` → `tag:atomosidea` の `tcp:7443` だけ許す）。ID 鯖の公開はホストの `tailscale funnel` で | aurora-edge のコード（つなぎ方・試験）。新しい PR | ホストの設定（systemd か nftables）。VM からホストへの新しい接続がホストの nftables で通るかの確かめも要る |
| 良いところ | コードを変えない。ID 鯖の VM は ID 鯖だけなので、ホストの tailscale がほかとぶつからない。ID 鯖からは外への 7443 だけ、本番には受け口が増えない | 本番・ID 鯖とも今の道具（`tailscale/setup.sh`・`run.sh`）のまま | Tailscale に頼らない |
| 弱いところ | ID 鯖は `tailscale/setup.sh`・`run.sh` を使わず、コマンドを手で流す（2 章・4 章に書いた数行） | コードと試験が増える | deskmini のホストに ID 鯖の大事な道が乗る。UPS・OpenStack と同じホストの設定を増やす |

**案 1 にする。** ID 鯖の `AURORA_PUBLIC_ENDPOINTS` は空（つなぎに来てもらわない）、本番の `AURORA_PUBLIC_ENDPOINTS` に `run.sh --aurora-tcp` が出す `tcp://100.x.y.z:7443` を足す。
本番の Tailscale の出し方（サイドカー）は [Tailscale.md](Tailscale.md) のまま変えない。

ポリシーに足すもの（専用 tailnet。`tailscale/setup.sh` の「鯖どうしを見えなくする」ルールに加えて）：

```json
"tagOwners": { "tag:atomosidea-id": ["autogroup:admin"] },
"nodeAttrs": [ { "target": ["tag:atomosidea-id"], "attr": ["funnel"] } ],
"grants": [ { "src": ["tag:atomosidea-id"], "dst": ["tag:atomosidea"], "ip": ["tcp:7443"] } ]
```

ID 鯖（`tag:atomosidea-id`）へ届くルールは足さない（Funnel で外から 443 に来るものだけ）。ID 鯖からも 7443 のほかへは届かない。

### 1.4 接続元の IP（設計書 1.7 の注意）

Funnel の後ろでは、nginx から見た接続元は全員 tailscaled（ID 鯖ではホストの Docker のゲートウェイ）になり、IP ごとの上限が鯖全体の上限に戻る。
Funnel は本物の接続元を `X-Forwarded-For` に入れて渡す（外の報告による。実機で確かめる）。

- **作る段の小さい PR が要る**（I6 の作るもの）：`nginx.id.conf` で、tailscaled から来る経路の IP だけを `set_real_ip_from` にし、
  `real_ip_header X-Forwarded-For`・`real_ip_recursive off`（いちばん後ろの 1 つだけを使う）にする。
  ID 鯖では frontend の公開を `127.0.0.1:3001` だけにし（`.env` の `ID_HTTP_PUBLISH=127.0.0.1:3001`）、ゲートウェイの IP が決まるように frontend のネットワークのサブネットを固定する。
  本番（サイドカー）は [Tailscale.md](Tailscale.md) 5 章の「サイドカーの IP を固定して `set_real_ip_from`」と同じ PR でよい。
- 確かめ：スマホのモバイル回線から開き、auth-service のログの接続元がスマホの IP になること。ヘッダーに `X-Forwarded-For: 1.2.3.4` を付けても、それが使われないこと。
- 確かめられなかったら（Funnel がヘッダーを付けない・偽れる）：設計書 1.7 のとおり、ID 鯖の IP ごとの上限を外して本人ごとだけにする（これもコードの PR）。**どちらかが済むまで本番に出さない。**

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
`/login` に「この鯖では今、新しいアカウントを作れません。」が出れば、戻り先・クライアント・シークレットまで全部合っている（`no_new_accounts` は Google から戻って本人を確かめたあとにしか出ない）。
人を作るところまでの確かめは、試し用のプロジェクトと試しの環境で行う（設計書 4.3 の 2。ID 鯖では人を作らない）。

---

## 3. ID 鯖の VM の yaml の案

vms リポジトリ（TARS-WorkStation/vms）の今の形を読んで合わせた。**vms リポジトリにはまだ何も作っていない。**

### 3.1 今の使用量と上限（2026-12-25、`vm-tofu output` と `/etc/tofu-openstack/limits.yaml`）

| | 台数 | vCPU | RAM | ディスク |
|---|---|---|---|---|
| 今（全テナント：atomosidea 4/16/100、eew-bot 4/4/40、flowmon 2/2/20、storage 1/1/20、y-to 4/8/50、sites-int-01・sites-pub-01 2/4/50 ずつ） | 7 | 19 | 39 GB | 330 GB |
| 全体の上限 | 10 | 24 | **40 GB** | 500 GB |
| ID 鯖（案）を足すと | 8 | 21 | **41 GB（超える）** | 350 GB |

- **RAM が 1 GB しか残っていない。** 2 GB の VM を作るには、先にサーバー側の全体の上限を上げる（`/etc/tofu-openstack/limits.yaml` の `total.ram_gb` を 40 → 42 にし、`sudo /usr/local/sbin/openstack-apply-limits`）。
  deskmini は物理メモリ 61 GB（nova の取り置き 4 GB）、今の空きは 36 GB ほどなので、2 GB 増やしても足りる。サーバーの設定の変更なので、オーナーの了承のうえで行う（5 章の 3）。
- 名前：`atomosidea-id`。今の VM（atomosidea・eew-bot・flowmon・storage・y-to・sites-*）とぶつからない。テナント `vms` は先頭が空なので、OpenStack の名前も `atomosidea-id`。
- IP：`fixed_ip` を書かない（内部 IP も Floating IP も自動で空いているものになる。flowmon が `10.0.10.50` を固定で使っている）。決まった IP は apply の結果と `vm-tofu output` で見る。

### 3.2 `vms/atomosidea-id.yaml` の中身（案）

```yaml
# atomosidea-id：Atomosidea の ID 鯖（ログイン専用。作品を置かない。TARS8000/Atomosidea の compose.id.yml、Docs/AuroraLoginIdServer.md）。
# アプリは docker/atomosidea-id/（compose.id.yml から make-compose.py で作る compose.yaml）。秘密値は .env の画面（:8999）から上げる。
# 外への公開は VM の中の tailscale（Atomosidea 専用の tailnet、タグ tag:atomosidea-id）の Funnel：https://atomosidea-id.<tailnet>.ts.net/
# 作品鯖（atomosidea）との Aurora-Link も、この VM から tailnet の中の atomosidea の 7443 へつなぎに行くので、ports は開けない
# （.env の画面の 8999 は docker: true で自動で開く）。
# 動くのは auth-db・redis・auth-service・画面（Next.js）・nginx・aurora-edge・aurora-core。動かすだけなら 1 GB ほどだが、
# 配置のたびに Go と Next.js をビルドするので 2 GB＋スワップ 4 GB。ディスクはイメージ・ビルドキャッシュ・auth_db・バックアップで 20 GB。
# user_data を変えると VM が作り直される（データが消える）ので、作ったあとは user_data を変えない（直すときは ssh で）。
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
    - [sh, -c, "curl -fsSL https://pkgs.tailscale.com/stable/ubuntu/noble.noarmor.gpg -o /usr/share/keyrings/tailscale-archive-keyring.gpg"]
    - [sh, -c, "curl -fsSL https://pkgs.tailscale.com/stable/ubuntu/noble.tailscale-keyring.list -o /etc/apt/sources.list.d/tailscale.list"]
    - [sh, -c, "apt-get update && apt-get install -y tailscale"]
    - [install, -d, -o, root, -g, root, -m, "0700", /var/backups/atomosidea-id]
```

- `docker: true` は新しい VM なのでよい（今ある VM の yaml は変えない。`atomosidea.yaml` にも触らない）。
- `ports` を書かないので、外（tars-server 経由の Tailscale）から届くのは SSH と 8999 だけ。サイトは Funnel からだけ届く。
- tailscale は入れるだけで、tailnet に入れるのは 4 章の手順（鍵は ssh で 1 回だけ渡す。user_data に鍵を書かない）。

### 3.3 同じ vms の PR に入れるもの：`docker/atomosidea-id/`

vm-tofu と app-deploy が読むのは `docker/<VM名>/compose.yaml` だけ。atomosidea と同じ形にする（`docker/atomosidea/README.md`・`make-compose.py` を手本に）。

- Atomosidea のコピー（ID 鯖に要るものだけ）：`compose.id.yml`・`.dockerignore`・`backend/auth`・`backend/aurora-link`・`backend/secret-check`・`backend/db-init`・`frontend`・`backup/`・`backup.sh`・`restore.sh`・`id-migrate.sh`。
  auth-service のビルドはリポジトリの根を材料にする（`backend/auth/auth-worker/Dockerfile` の `COPY . .`）ので、ビルドに要るほかのディレクトリ（go.work で参照するものなど）が欠けていないかを作る段で確かめる。
  1 アプリ 20 MB・2000 ファイルに収まるかを PR の plan で見る。
- `make-compose.py`（ID 鯖用）：`compose.id.yml` → `compose.yaml`。atomosidea と同じく、ビルドを `network: host`、ネットワークを MTU 1400、UDP 51820 の公開を外す、`docker-gc` を足す。
  frontend のネットワークのサブネットを固定する（1.4 の接続元の IP）。
- `README.md`：開き方・`.env`・Tailscale・バックアップ（この文書の 2・3.4・4 章を短く）。

**`.env` の注意**：VM では `COMPOSE_FILE` を書かない（app-deploy は `compose.yaml` で動かす。`.env` に `COMPOSE_FILE=compose.id.yml` があると、docker compose が VM 用に直していない元のファイルを読んでしまう）。
`ID_SERVER=true`・`ID_HTTP_PUBLISH=127.0.0.1:3001`・`AURORA_PUBLISH_ADDR=127.0.0.1`・`AURORA_UDP_PORT=0`・`AURORA_PUBLIC_ENDPOINTS=`（空）は書く。
秘密値は atomosidea と同じく VM の上で作り（`setup.sh --id` を VM の一時の場所で流して `.env` を作り、`COMPOSE_FILE` の行を消してから `/var/lib/app-env/atomosidea-id.env` に置く）、手元に控えを持たない。控えはバックアップ（`.env` ごと入る）。

### 3.4 毎日のバックアップのやり方

`backup.sh` は ID 鯖では鍵・`.env`・auth_db だけを取る（Auth.md「ID 鯖を起こす」）。暗号化した 1 ファイルを `BACKUP_DIR` に置く。

```mermaid
flowchart LR
    T1["ID 鯖の VM<br/>毎日 03:30 backup.sh<br/>/var/backups/atomosidea-id（7 日ぶん）"]
    H["tars-server<br/>毎日 04:00 引き取る（ssh）"]
    S["storage VM<br/>/srv/storage/atomosidea-id（30 日ぶん）"]
    O["deskmini と別の機械<br/>週 1 回（置き先はオーナーが決める）"]
    T1 --> H --> S
    H --> O
```

1. **VM の中**：systemd のタイマー（ssh で 1 回入れる。user_data に入れると、あとで直すたびに VM が作り直されるため）で毎日 `cd /opt/apps/atomosidea-id && ./backup.sh`。
   `.env` に `BACKUP_DIR=/var/backups/atomosidea-id`・`BACKUP_PASSPHRASE_FILE=/root/atomosidea-id-backup.pass`（600。中身はオーナーのパスワード管理にも控える。**VM と一緒に無くすとバックアップが全部開けない**）・`BACKUP_KEEP=7`。
2. **引き取り**：tars-server のタイマーで、ID 鯖の VM から新しいファイルを ssh で取り、storage VM の `/srv/storage/atomosidea-id/` に置く（どちらの VM も tars-server からしか入れないので、tars-server が運ぶ）。30 日ぶん残す。
3. **別の機械**：storage VM は deskmini の同じディスクにあるので、deskmini が壊れると一緒に無くなる。週 1 回、deskmini と別の機械にも写す（5 章の 5）。ファイルは暗号化してあるので、置き先は外のストレージでもよい。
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
| 2 | **I6 の作る PR**（Atomosidea）：1.4 の接続元の IP（ID 鯖・本番）。必要なら ID 鯖用のバックアップのタイマーの見本 | C | nginx の試験・PR の見直し |
| 3 | **サーバーの RAM の上限**を 40 → 42 GB（`limits.yaml`・`openstack-apply-limits`） | オ（了承）＋C | `vm-tofu` の plan で上限の NG が出ない |
| 4 | **VM を作る**：vms に `vms/atomosidea-id.yaml`（3.2）と `docker/atomosidea-id/`（3.3）の PR。plan のコメントで「新しく作る 1 台」「ほかの VM に変更なし」を見てマージ | C（PR）・オ（マージ） | apply の結果に IP と .env の画面が出る。最初の配置は `.env` が無くて失敗してよい |
| 5 | **ID 鯖を起こす**：ssh で `.env` を作って置く（3.3）、`docker compose -p atomosidea-id up -d`。管理者を 1 人作り（`ADMIN_REGISTRATION_CODE`）、作り終えたら `ADMIN_REGISTRATION_DISABLED=true` | C（設定）・オ（管理者のパスワードを決める） | VM の中で `curl -s http://127.0.0.1:3001/api/auth/config` の `site_role` が `id` |
| 6 | **バックアップ**：合言葉のファイル、VM のタイマー、tars-server の引き取り、別の機械への写し。1 回流して `restore.sh --check`。空の機械に戻す練習（3.4 の 5） | オ（合言葉を控える・別の機械を用意）＋C | 管理画面のバックアップの知らせが消える。storage VM にファイルがある |
| 7 | **Tailscale・https**：ポリシーに 1.3 の 3 つを足す。`tailscale/setup.sh mint-key --tag tag:atomosidea-id --mode funnel --expiry 30m --out <鍵のファイル>` で使い捨ての鍵を作って VM へ運び、ID 鯖の VM で `sudo tailscale up --auth-key=file:<鍵のファイル> --hostname=atomosidea-id --advertise-tags=tag:atomosidea-id`、`sudo tailscale funnel --bg http://127.0.0.1:3001` | オ（ポリシー・鍵）＋C | tailnet の外（スマホのモバイル回線）で `https://atomosidea-id.<tailnet>.ts.net/` が開く。証明書が Let's Encrypt。接続元の IP がスマホの IP（1.4） |
| 8 | **Google**：試し用のプロジェクトを作り、試しの環境で人を作るところまで確かめる。本番用のプロジェクトを作り（2.2）、ID 鯖の `.env` に入れる（2.3）。`no_new_accounts` まで通ったら「アプリを公開」 | オ（Google の画面）＋C（`.env`・試しの環境） | 2.3 の「確かめ方」 |
| 9 | **本番を準備する**（共通ログインはまだオフ）：本番に Aurora-Link を出す、本番の Tailscale（サイドカー、`--aurora-tcp`）、本番の `AURORA_PUBLIC_ENDPOINTS` に 100.x:7443 を足す。ID 鯖と本番を招待でつなぎ（両方から足す）、両方でログイン共有をオン。ID 鯖の名前（`AURORA_NODE_NAME`）を決めておく | オ＋C | 両方の `/admin/aurora` で相手が「オンライン」。ID 鯖の edge から本番へつながっている |
| 10 | **移す前の通し**：deskmini の本番の写しで I5 と同じ通し（`dry-run`・本番どおり・戻す）、本番で `./id-migrate.sh dry-run`、テスト用の一般ユーザーを本番に 1 人作る、利用者へのお知らせ | C（通し）・オ（お知らせ・日を決める） | `dry-run` の人数・表示名が変わる人の一覧をオーナーが見る |
| 11 | **移す日**：本番をメンテナンスにして、[Auth.md](Auth.md) の「ID 鯖へまとめて移す」の「移す日」1〜11 のとおり（バックアップ → export → ID 鯖で import → rewrite → `admin_only` → 試す → メンテナンスを解く → ID 鯖の登録を開ける → 運んだファイルを消す → テスト用の人を消す） | オ（メンテナンスの合言葉・試す）＋C | 下の 4.2 |
| 12 | **あとで**：30 日後に移す日以前の本番のバックアップを消す（Auth.md「古いハッシュの残り」）。年 1 回、ID 鯖を空の機械に戻す練習。月 1 回、証明書の期限を見る | オ＋C | — |

- 4〜8 は本番に触らない。9 からが本番。どこで止めても本番は今のまま動く。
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
| 3 | RAM の上限を上げることの了承 |
| 4 | vms の PR のマージ |
| 5 | ID 鯖の管理者のパスワード（と 2 段階認証） |
| 6 | バックアップの合言葉を控える、別の機械（置き先）を用意する |
| 7 | ポリシーの変更（1.3）、使い捨ての鍵 |
| 8 | Google Cloud の 2 つのプロジェクト（2.2）、本番用を「アプリを公開」 |
| 9 | 本番に Aurora-Link と Tailscale を出すことの了承、招待とログイン共有のオン、ID 鯖の名前 |
| 10・11 | お知らせ・移す日、メンテナンスの合言葉、移す日の「試す」 |

---

## 5. 決めること（それぞれおすすめつき）

| # | 決めること | 案 | おすすめ |
|---|---|---|---|
| 1 | 専用 tailnet の DNS の名前 | 番号のまま（`tailXXXX.ts.net`）／候補から読みやすい名前を選ぶ | **読みやすい名前を選び、最初の証明書の前に決めて変えない**（URL に出るので、利用者が見て Atomosidea のものと分かりやすい方がよい） |
| 2 | ID 鯖のホスト名 | `atomosidea-id`／`id`／`login` | **`atomosidea-id`**（VM の名前と同じで取り違えない） |
| 3 | VM の大きさと上限 | (a) 2 vCPU / 2 GB / 20 GB＋スワップ 4 GB、全体の RAM の上限を 42 GB に上げる／(b) 1 vCPU / 1 GB＋スワップ 4 GB で上限を変えない（RAM が全体でちょうど 40 GB になり、ほかの VM を大きくできなくなる。ビルドが遅い） | **(a)** |
| 4 | 本番 ↔ ID 鯖のトンネルの道 | 1.3 の案 1／案 2／案 3 | **案 1**（ID 鯖の VM のホストに tailscale。コードを変えない） |
| 5 | バックアップの deskmini の外の置き先 | 家の別の機械（NAS・PC）が週 1 回取りに来る／外のストレージ（暗号化済みのファイルだけ） | **家の別の機械**（どれにするかはオーナーが決める。無ければ外のストレージ） |
| 6 | Google のプロジェクト | 新しく本番用と試し用の 2 つ／今ある OAuth のクライアントを使い回す | **新しく 2 つ**（本番の公開のクライアントに試しの戻り先を混ぜない。今のクライアントがあれば試し用に回してよい） |
| 7 | Google の同意画面の公開とページ | 本番環境に公開、ホームページ・プライバシーポリシーなし／ID 鯖に短いプライバシーポリシーのページを足してから公開 | **本番環境に公開**。ページはあとでよい（機密でないスコープだけで審査が要らないため）。ブランドの確認をしたくなったら 1.1 の案 B |
| 8 | ID 鯖の名前（`AURORA_NODE_NAME`。本番での「名前@ID鯖」と管理画面に出る） | `Atomosidea ID`（今の既定）／短い `ID` | **`Atomosidea ID`**（`admin_only` の本番では ID 鯖の人に「@」が付かないので、出るのは管理者と同じ名前のときと管理画面だけ） |
| 9 | ID 鯖をどのテナントに置くか | `vms`（本番と同じ。共有の private）／隔離テナント（新しいリポジトリ・vm-admin の変更） | **`vms`**（オーナーの決定どおり。受け口は今も `172.16.2.1` からだけ。Funnel で出す本番と一緒に、隔離テナントへ移すかはあとで考える） |
| 10 | Funnel の接続元の IP が確かめられなかったとき | ID 鯖の IP ごとの上限を外して本人ごとだけにする（設計書 1.7）／本番に出すのを待つ | **外して本人ごとだけにする**（コードの小さい PR。確かめが済むまで本番に出さないのは同じ） |

---

## 6. この案で確かめていないこと（作る段・実機で見る）

- Funnel が `X-Forwarded-For` に本物の接続元を入れること、ヘッダーを偽れないこと（1.4）。
- 案 1 の道：ID 鯖の edge（コンテナ）から VM のホストの tailscale を通って本番のサイドカーの 7443 へつながること。片方だけがつなぎに行く形で、トンネル・証明・確かめが全部通ること。
- `ts.net` の名前を Google の承認済みのドメインに入れられるか（入れられなくても戻り先は登録できる見込み）。
- `backup.sh`・`restore.sh` が VM の `compose.yaml`（`-p atomosidea-id`）で動くこと（動いている auth-db のラベルから compose のファイルを決めるので、動く見込み）。
- 2 GB＋スワップで、配置のたびのビルドが 10 分の打ち切りに収まるか（収まらなければ atomosidea と同じく ssh で続きから流す）。
- `docker/atomosidea-id/` が vms の 1 アプリ 20 MB・2000 ファイルに収まるか。
