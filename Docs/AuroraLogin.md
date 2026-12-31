# Aurora-Link の共通ログイン（ホーム鯖で承認する方式）

> **仮の実装があります（2026-12-20、ブランチ `TARS8000/aurora-login`）。** オーナーの指示「とりあえず仮で google を使わず、この方式で」で、
> 「7. 決めたこと」は全部推奨案にし、9 章の段階 1〜4 を作りました。入れなかったものは「11. 入れなかったもの」。
> この文書は実装に合わせて書き直してあります（設計のときから変えたところは「10. 調べて・作って分かったこと」）。
> コード：`backend/auth/auth-worker/aurora*.go`（auth-service）・`backend/aurora-link/internal/{protocol,edge,core}/login*.go`・
> `frontend/src/{api/auroraLogin.ts,components/AuroraLoginPanel.tsx,views/AuroraLoginApprovePage.tsx}`。

---

## 0. 概要（平易な言葉で）

**何ができるようになるか**

- Aurora-Link でつながっている鯖どうしなら、自分の鯖（ホーム鯖）のアカウントで、ほかの鯖にもログインできます。
- 鯖B のログイン画面の下の「ほかの鯖のアカウントで」の欄で、自分のホーム鯖（鯖A）を選んで押すと、8 文字のコードが出ます。
- 鯖A にいつもどおりログインして（2 段階認証も鯖A で）、「ほかの鯖へのログインを許可」の画面にそのコードを入れます。
  「鯖B にログインしようとしています。許可しますか？」と出るので、鯖の名前を確かめて許可します。
- 鯖B の画面は自動でログインした状態になります。鯖B には「taro@鯖A」という名前のアカウントができ、次からも同じアカウントに入ります。

**守られること**

- パスワードは鯖A の外に出ません。鯖B はパスワードもそのハッシュも受け取りません。
- 鯖A が出す「この人は鯖A の taro です」という証明は、鯖B あて・2 分だけ・1 回だけ使えるものです。
- 管理者のアカウントは使えません。鯖B で作るアカウントは、何があっても一般ユーザーです。
- 両方の鯖の管理者が、相手ごとに「ログイン共有」をオンにしたときだけ動きます（既定はオフ）。招待コードで手動でつないだ鯖だけが対象です。
- 鯖A でアカウントを消した・許可を取り消したら、鯖B のログインは 15 分ほど（長くて約 16 分）で切れます。

**できないこと**

- 管理者アカウントでほかの鯖に入ること。
- パスワードを鯖B に入れて入ること（わざとできないようにしています）。
- プロフィールや作品を鯖A と鯖B で同期すること。鯖B で投稿したものは鯖B のアカウントの持ち物です。
- 自動公開モードでつながった鯖とのログイン共有。

**今までと変わる前提**：[AuroraLink.md](AuroraLink.md) は「相手の鯖の利用者のアカウントは、この鯖には無い」という前提で作っています（4.15）。
この機能をオンにすると、**相手の鯖の利用者のアカウントが、この鯖にもできる**ようになります。
鯖どうしのやり取りも「公開されているものを読むだけ」ではなくなり、ログインのための依頼が加わります（2 章）。

---

## 1. 方式（オーナーの案③を細かくしたもの）

オーナーの決めた形：ホーム鯖で承認する。パスワード・ハッシュを配る方式、相手の鯖にパスワードを入れる方式は採らない。管理者は対象外。

指示の形から、安全のために 2 か所を変えた（理由つき）。

| 指示の形 | この設計 | 理由 |
|---|---|---|
| 鯖B で `taro@鯖A` と入力する | 鯖B では**ホーム鯖だけ**を一覧から選ぶ。ユーザー名は入れない | ① 鯖B から鯖A へユーザー名を送らないので、鯖A に「taro はいるか」を調べさせない。② 鯖A は、利用者がまだ何もしていないうちに「承認しますか」を出さないので、承認の押しすぎ（知らない要求が何度も届き、うっかり押す）が起きない。③ 一覧から選ぶので、似た名前の鯖への打ち間違いが無い。だれのアカウントかは、鯖A に誰がログインしてコードを入れたかで決まる |
| 鯖A の承認画面に、鯖B のコードが出て、本人が同じか見比べる | 本人が鯖A の画面に**コードを打ち込む**。鯖A はそのコードの要求を出した鯖の名前とノード ID を出し、許可・拒否を選ばせる | 見比べる形だと、鯖A は要求を先に本人へ見せる必要があり（上の ②）、本人がよく見ずに押せる。打ち込む形なら、本人の手元に無いコードの要求は表に出ない。どの鯖の要求かは、鯖A が自分の相手の一覧から出す（要求の中の文字は使わない）ので、別の鯖のコードを入れさせる詐欺にも気づける |

そのほかは指示のとおり：鯖B はトンネルで鯖A に要求を送る／本人は鯖A にふつうにログインする（2 段階認証も鯖A）／鯖A は署名した証明を鯖B に渡す（宛先は鯖B、期限は短く、1 回だけ）／鯖B はひもづいた一般アカウントを作るか前のものを使い、鯖B のログイン（JWT と `atm_refresh`）を出す。

---

## 2. 安全性の考え方の変化

### 2.1 何が変わるか

| | 今（[AuroraLink.md](AuroraLink.md)） | この機能を入れたあと |
|---|---|---|
| 相手から来る依頼 | 読むだけ（GET）と心拍（`POST /aurora/v1/signals`） | ＋ログインの要求（`POST /aurora/v1/login/requests`）と、その結果・許可の状態を読む GET |
| 相手に渡すもの | ログインしていない人に見えるものだけ | ＋本人が許可したときだけ、その人の「鯖A でのユーザー ID（UUID）・表示名・管理者でないこと」を、許可した鯖あてに |
| 相手の利用者のアカウント | この鯖には無い | 相手の利用者が自分で入ったときだけ、この鯖に一般アカウントができる |
| ログインを出す部品 | auth-service だけ | 変わらない（auth-service だけ）。aurora-edge・aurora-core はログインを出せない |

### 2.2 どの部品が何を持つか

**原則（変えない）**：aurora-core は DB・JWT の鍵・利用者の秘密を持たない。aurora-edge も持たない。
ユーザーがだれかを決め、証明に署名し、ログインを出すのは、**鯖ごとの auth-service だけ**にする。
edge・core はトンネルと中継だけをする（今の「edge が相手を確かめ、core が中身を用意する」と同じ分け方）。

```
[鯖A（ホーム）]                                                 [鯖B（入りたい鯖）]
 auth-service ─(aurora-auth 網)─ aurora-core ─ aurora-edge ═══トンネル(mTLS)═══ aurora-edge ─ aurora-core ─(aurora-auth 網)─ auth-service
   │ ログインの署名鍵                      │ 相手ごとの「ログイン共有」の印                                                     │ 相手のログインの鍵の控え
   │ 許可（grant）の表                     │ 相手の確認（ノード ID・mTLS）                                                      │ ひもづいたアカウント・セッション
   └ auth-db                              └ 中継の鍵だけ（core）                                                                └ auth-db
```

| 部品 | 新しく持つもの | 持たないもの |
|---|---|---|
| auth-service | ログインの署名鍵（Ed25519、`AURORA_LOGIN_SIGNING_KEY`）、相手のログインの鍵の控え、許可・ひもづき・記録の表、中継の鍵 `AURORA_AUTH_KEY` | ノードの鍵 |
| aurora-core | `AURORA_AUTH_KEY`（auth-service との中継の鍵）だけ | DB・JWT の鍵・署名鍵（今と同じ） |
| aurora-edge | 相手ごとの「ログイン共有」の印（`state.json`）、相手の印（心拍） | 署名鍵・利用者の情報 |

**auth-service と core のつなぎ方（新しいネットワーク）**：今、core は `aurora-internal`（edge と）と `aurora-site`（frontend と）にしか
いないので auth-service に届かない。`aurora-auth`（`internal: true`、auth-service と core だけ）を足す。

- auth-service は、この網からだけ使う**別の待ち受け**（`AURORA_LOGIN_LISTEN`、既定 `:8090`）を開く。公開の `/api/auth`（:8080）とは別のルーター。
  依頼は `X-Aurora-Auth-Key`（SHA-256 どうしを定数時間で比べる）と `X-Aurora-Peer`（ノード ID の形）を確かめる。接続元は網で絞る
  （`aurora-auth` には core しかいない）。
- core は auth-service のための待ち受け（`AURORA_AUTH_LISTEN`、既定 `:8083`）を開く。同じ鍵を確かめる。
- `AURORA_AUTH_KEY` は `AURORA_LINK_KEY` と別の値（edge は持たない）。edge が乗っ取られても auth-service に依頼できない。
- core が乗っ取られた場合にできるのは、この中継の API を呼ぶことだけ。証明は鯖A の auth-service の署名が要り、鯖B の
  ログインは要求を始めたブラウザーの Cookie（2.4）が要るので、core だけではだれのログインも作れない。
  - 注意：同じ網から auth-service のふつうの口（`:8080`、`/api/auth/...`）にも届く。nginx の回数の上限は通らないが、
    パスワードの総当たりはアカウントごとの締め出し（`LOGIN_MAX_FAILURES`）で止まり、ブラウザーの外からできることはふつうの利用者と同じ。

ほかの案と比べたこと：

| 案 | 採らない理由 |
|---|---|
| auth-service を `aurora-internal` に入れ、edge と直接話す | edge は外とつながる部品で、DB を持つ auth-service に届かせたくない（今の「edge は Atomosidea のどのサービスにも直接届かない」を守る） |
| core が nginx 経由で `/api/auth/...` の隠しパスを呼ぶ | 公開の入口に鯖どうし用の口ができる。nginx の設定の誤りがそのまま穴になる |
| ログイン専用の新しいサービスを作る | 結局 auth-db とJWT の鍵が要り、auth-service と同じ守りがもう 1 つ要る。小さな鯖には重い |

### 2.3 署名の鍵：ノードの鍵を使うか、専用の鍵か

**推奨：ログイン専用の Ed25519 鍵を auth-service が持つ**（ノードの身元の鍵は使わない）。

| | ノードの鍵（edge の `identity.json`） | ログイン専用の鍵（auth-service） |
|---|---|---|
| 鍵の置き場所 | edge（外とつながる部品） | auth-service（DB と同じ側） |
| edge が乗っ取られたら | 鯖A のだれにでもなりすました証明を作れる | 作れない（鍵は auth-service にある。下の控えで、鍵のすり替えにも気づく） |
| 署名の依頼 | auth-service → core → edge に「署名して」と頼む口が要る（何にでも署名する口になりやすい） | 要らない |
| 相手への知らせ方 | ノード ID だけで済む | 鍵の公開部分を相手に控えさせる（下） |

- 署名の対象は `aurora-link/login/v1\n` ＋ 本体（招待の `aurora-link/invite/v1\n`・カードの `aurora-link/card/v1\n` と同じ作り。文脈が違うので、
  証明を招待・カードとして読ませることはできず、その逆もできない）。
- 鍵の控え（ピン留め）：鯖B の auth-service は、ログイン共有をオンにした相手の鍵の公開部分を、最初に使うときに鯖A から
  トンネルで読み（`GET /aurora/v1/login/key`）、`auth_aurora_peer_keys` に控える。**それからは控えた鍵でしか確かめない。**
  鍵が変わっていたら、ログインを止めて記録し、鯖B の管理画面に「鯖A のログインの鍵が変わりました」と出す。
  鯖B の管理者が「新しい鍵を認める」を押すまで、鯖A からのログインはできない（6.7）。
- 鍵の指紋（公開部分の SHA-256 の先頭 8 バイトの 16 進 16 文字を 4 文字ずつ）を、両方の管理画面に出す（「この鯖のログインの鍵」と「相手のログインの鍵」）。オンにするときに電話などで見比べると、
  最初の控えのときのすり替え（鯖B の edge か鯖A の edge が乗っ取られていた場合）にも気づける（任意。7 章）。
- 鍵は `.env` の `AURORA_LOGIN_SIGNING_KEY`（16 進 64 文字の種）。`setup.sh` / `setup.bat`（`setup/setup-env.sh`）が作り、`secret-check` が形
  （16 進 64 文字・ほかの秘密値と違う値）を確かめる。
  空ならこの鯖は「ホーム鯖」になれない（ほかの鯖に入ることを許可できない）。替えると相手の鯖で 6.7 の手順が要る。

### 2.4 ブラウザーとの結びつけ

- 鯖B は要求を始めたブラウザーに、HttpOnly の Cookie `atm_aurora_login`（`Path=/api/auth/aurora`、`SameSite=Strict`、10 分、
  `APP_URL` が https なら `Secure`）で乱数を渡す。DB・Redis にはその SHA-256 だけを置く。
- 鯖B がログインを出すのは、この Cookie を持つブラウザーだけ。コードを盗み見た人が別のブラウザーで待っていても、ログインは受け取れない。

---

## 3. 流れ

### 3.1 シーケンス

```mermaid
sequenceDiagram
    autonumber
    actor U as 本人（ブラウザー）
    participant BA as 鯖B auth-service
    participant BX as 鯖B core・edge
    participant AX as 鯖A edge・core
    participant AA as 鯖A auth-service

    U->>BA: POST /api/auth/aurora/start {home: 鯖A のノード ID}
    BA->>BX: 鯖A は今ログイン共有できるか（edge の印・自動の相手でない・鍵の控え）
    BA->>BA: rid・コード・Cookie の乱数を作る（Redis に 10 分）
    BA->>BX: POST login/requests {rid, code_hash, exp}
    BX->>AX: トンネル（mTLS。相手＝鯖B を edge が確かめる）
    AX->>AA: 中継（X-Aurora-Peer: 鯖B）
    AA-->>BA: 201（コードを鯖B の要求として 10 分覚える）
    BA-->>U: 200 {code: "KDPF-7QXM", home の名前・URL} ＋ Cookie atm_aurora_login

    Note over U,AA: 本人は鯖A をふつうに開いてログインする（2 段階認証も鯖A）
    U->>AA: POST /api/auth/aurora/approve/lookup {code}（鯖A の JWT）
    AA-->>U: {request: 鯖B の名前・ノード ID・何分前}（鯖A の相手の一覧から出す）
    U->>AA: POST /api/auth/aurora/approve {code, decision: "allow"}（必要ならパスワードを入れ直す）
    AA->>AA: 管理者でない・active を DB で確かめる → 許可（grant）を作る → 証明に署名して要求に付ける

    loop 2 秒ごと（最長 10 分）
        U->>BA: POST /api/auth/aurora/poll（Cookie）
        BA->>BX: GET login/requests/{rid}（同じ rid は 2 秒に 1 回まで）
        BX->>AX: トンネル
        AX->>AA: 中継
        AA-->>BA: {state: "pending"} か {state: "approved", assertion}（渡したら消す）
    end
    BA->>BA: 証明を確かめる（控えた鍵・iss・aud・rid・期限・jti・adm=false）
    BA->>BA: ひもづいたアカウントを探すか作る（is_admin は必ず FALSE）・セッションを作る
    BA-->>U: 200 {token} ＋ Cookie atm_refresh（atm_aurora_login は消す）

    Note over BA,AA: ログインのあと：鯖B は更新（POST /api/auth/refresh）のたびに許可がまだ有効か鯖A に聞く（5 章）
```

鯖A が要求を受けた時点では、だれのログインかは決まっていない。決まるのは、鯖A にログインした本人がコードを入れて許可したとき。

### 3.2 画面用の新しい API（`/api/auth/aurora/...`、auth-service）

nginx は `/api/auth/aurora/(start|approve|approve/lookup)` を、ログインと同じ回数の厳しい location（IP ごとに 20/分）に入れる。
`poll` は 2 秒ごとに来る（10 分で 300 回）ので入れない（ふつうの `/api/auth` の枠。auth-service が要求ごとに 1 秒 1 回に抑える）。

| 鯖 | メソッドとパス | 認証 | リクエスト → レスポンス |
|---|---|---|---|
| B | GET `/api/auth/aurora/homes` | — | `{"enabled": bool, "homes": [{"node_id", "node_id_display", "name", "online"}], "unavailable"?: true}`。ログイン共有が両方オン（edge の `allow_login`・`remote_login`）・招待の相手・未隔離・鍵が変わっていない・管理者が止めていない相手だけ。edge に届かなければ空と `unavailable` |
| B | POST `/api/auth/aurora/start` | — | `{"home": "<ノード ID>"}` → 200 `{"code": "XXXX-XXXX", "expires_in": 600, "home_name", "home_node_id_display", "home_url"?}` ＋ Cookie / 400 / 403（その鯖とは共有していない・鍵が変わった）/ 404（この鯖で機能がオフ）/ 429（4.4）/ 502（鯖A に届かない）/ 503（Redis） |
| B | POST `/api/auth/aurora/poll` | Cookie `atm_aurora_login` | → 200 `{"state": "pending"}` / 200 `{"state": "done", "token", "must_change_password": false}` ＋ Cookie `atm_refresh` / 200 `{"state": "denied"}` / 410（期限切れ・Cookie が無い・違う・もう使った）/ 403（共有をやめた・証明を確かめられない・この鯖ではそのアカウントを止めている・消した・アカウントの上限）/ 429（1 秒 1 回を超えた）。鯖A に届かないあいだは `pending` のまま |
| B | POST `/api/auth/aurora/cancel` | Cookie | 204。鯖A の要求も消しに行く（届かなくても期限で消える） |
| A | POST `/api/auth/aurora/approve/lookup` | JWT | `{"code"}` → 200 `{"node_id", "node_id_display", "name", "requested_at", "already_granted": bool, "reauth_required": bool}` / 400（形）/ 404（無い・期限切れ。数える）/ 403（管理者は `"admin": true` 付き・止めたアカウント・ほかの鯖のアカウントで入っている・この鯖はホームになれない・その鯖との共有をやめた）/ 409（もう決めた）/ 429（間違いが多い）/ 502（edge に届かない） |
| A | POST `/api/auth/aurora/approve` | JWT | `{"code", "decision": "allow"\|"deny", "password"?, "mfa_code"?}` → 200 `{"state": "approved"\|"denied", "name"?}` / 400（パスワード・コードが違う。`mfa_required`）/ 403（`reauth_required`：Google のアカウントでログインから 10 分を過ぎた・管理者など lookup と同じ）/ 404 / 409 / 429 |
| A | GET `/api/auth/aurora/grants` | JWT | `{"enabled": bool, "grants": [{"id", "node_id", "node_id_display", "name", "created_at", "last_used_at"}]}`（取り消したものは出さない。時刻は Unix 秒） |
| A | PUT `/api/auth/display-name` | JWT | ID 鯖だけ（ほかは 403）。`{"name"}`（`usernameProblem` を通す・`@` を断る・30 文字）→ `{"name"}`。`users.username` を書く。作品鯖には次の許可の確かめで届く（[AuroraLoginIdServer.md](AuroraLoginIdServer.md) 1.6） |
| B | GET `/api/auth/admins` | — | `{"ids": [...]}`。管理者（有効なもの）の users.id。画面が名前の横に「管理者」の札を出す（1.6 の D-2） |
| A | GET `/api/auth/aurora/sites` | JWT | ID 鯖だけ（ほかは `{"enabled": false, "sites": []}`）。`{"enabled": true, "sites": [{"node_id", "node_id_display", "name", "online", "url", "local"}], "unavailable"?: true}`。ID 鯖のトップの作品鯖の一覧（[AuroraLoginIdServer.md](AuroraLoginIdServer.md) 1.4）。相手は `/homes` と同じ決まり。`url` は相手の `login/key` の `web_origin`（10 分覚える。聞けなければ空）。`web_origin` が手元の網の中でしか開けない形（localhost・プライベート・CGNAT の IP、点のない名前、`.local` など）なら `url` は空で `local: true`（1.8） |
| A | DELETE `/api/auth/aurora/grants/:id` | JWT | 204。鯖B のセッションは次の確かめ（最長 約 16 分）で切れる |
| A | POST `/api/auth/aurora/continue` | JWT | ID 鯖のログイン画面へ飛んで戻る形（[AuroraLoginIdServer.md](AuroraLoginIdServer.md) 1.5.1）。ID 鯖（`ID_SERVER=true`）だけ。`{"h"}` → 200 `{"return_url", "name"}` / 400 / 403（ID 鯖でない・管理者は `"admin": true`・仮パスワードのままは `"must_change_password": true`・共有していない・止めたアカウントなど。`back_url` 付きのことがある）。`{"h", "check": true}` は許可を書かず 200 `{"live": true}` / 404 だけを答える/ 404（期限切れ・使った）/ 409 / 502（相手の画面の URL が分からない） |
| B | POST `/api/auth/aurora/finish` | Cookie `atm_aurora_login` | 同じく。`{"r"}` → 200 `{"state": "done", "token", "return_to"}` ＋ Cookie `atm_refresh` / 200 `{"state": "pending"}` / 400 / 403（`r` が証明の `ret` と合わない・共有していない）/ 410 / 502 / 503（作品鯖の Redis に届かない。Cookie は消さない） |
| B | `/api/auth/admin/aurora/...` | JWT（管理者。DB の `is_admin` で確かめる） | 3.5 |
| 両方 | GET `/api/auth/config` | — | `"aurora_login": {"enabled", "home"}` を足した |
| 両方 | GET `/api/auth/me` | JWT | `"home": {"node_id", "node_id_display", "name"}`（ほかの鯖のアカウントだけ。ほかは `null`）と `"aurora_can_approve": bool`（ホーム鯖になれる・管理者でない・ほかの鯖のアカウントでない）を足した。`provider = 'aurora'` なら `email`・`login_id` は空 |

- `home_url` は鯖A の auth-service が `GET /aurora/v1/login/key` の応答に載せる、鯖A の画面のオリジン（鯖A の `APP_URL`。`http(s)://host[:port]` の形だけ。違えば出さない）。
  鯖B の画面は「鯖A を開く」のリンク（`rel="noopener noreferrer"`）と、その URL を文字でも出す。
- `approve` は JWT の `isAdmin` ではなく DB の `is_admin`・`status` で確かめる。管理者なら 403（画面にもメニューを出さない）。
- 確かめ直し（推奨。7 章）：このセッションのログイン（`auth_sessions.created_at`）から 10 分（`AURORA_LOGIN_REAUTH_MINUTES`）を
  過ぎていたら、パスワード（2 段階認証があればそのコードか予備コード）を求める。今の `reauthenticate`（`/admin/temp-password` と同じ）を使うので、
  Google のアカウントはログインし直しを求め、パスワードの間違いはログインの失敗と同じく数える（`LOGIN_MAX_FAILURES`）。
- `deny` は確かめ直しなしでできる。

### 3.3 鯖どうしの新しい API（トンネルの中、edge が答える）

[AuroraLink.md](AuroraLink.md) 4.4 の表に足す。どれも「その相手のログイン共有がこちらでオン」「相手が招待の相手（`origin` が空）」
「有効・未隔離」が要る（違えば 403、点数なし）。本文は 4 KiB まで（超えたら 413 ＋ `KindOversizeReq`）。

| メソッドとパス | 本文 → 応答 | 回数（相手ごと。4.4 の 1 秒 50 回とは別に） |
|---|---|---|
| `GET /aurora/v1/login/key` | → `{"kid", "pub", "web_origin"?}`（`pub` は標準 base64 の Ed25519 公開鍵、`kid` はその指紋、`web_origin` は鯖A の `APP_URL`） | 1 秒 1 回・最大 10 回 |
| `POST /aurora/v1/login/requests` | `{"v":1, "rid", "code_hash", "exp"}` → 201 / 409（同じ `code_hash` がある：鯖B は作り直す）/ 429（その相手の待ちが 50 件）| 1 秒 1 回・最大 10 回 |
| `GET /aurora/v1/login/requests/{rid}` | → `{"state":"pending"}` / `{"state":"approved","assertion"}`（渡したら要求を消す）/ `{"state":"denied"}` / 404 | 1 秒 5 回・最大 20 回 |
| `DELETE /aurora/v1/login/requests/{rid}` | → 204 / 404 | 上と同じ枠 |
| `GET /aurora/v1/login/grants/{gid}` | → `{"active": bool, "reason"?: "revoked"\|"gone"\|"admin"\|"disabled", "name"?: "<今の表示名>"}` / 404（`name` は有効な許可にだけ、`login_name` を名乗った相手にだけ。200 バイトまで・制御文字なし。4.3） | 1 秒 5 回・最大 50 回 |
| `DELETE /aurora/v1/login/sessions` | 本文なし → 204（送り手を家にする人のこちらのセッションを消した。5.1） | 1 秒 1 回・最大 5 回 |

- 形：`rid`・`gid` は UUID（小文字）。`code_hash` は 16 進 64 文字。`exp` は今から 15 分以内（edge の決まり。先なら 400）で、
  鯖A の auth-service はさらに自分の `AURORA_LOGIN_CODE_TTL_MINUTES`（既定 10 分）までに縮める。
  形の違いは 400 ＋ `KindBadSignal`（20 点）。知らない項目は 400。GET・DELETE に本文があれば 400 ＋ `KindOversizeReq`。
- `{rid}`・`{gid}` は、それを作った（宛てた）相手からの依頼でなければ 404（ほかの鯖の要求・許可は、ある事も分からない）。
- 鯖A の edge は依頼を core の export（`/export/v1/login/...`）に、core は auth-service の `:8090`（`/aurora/v1/peer/login/...`）に中継する
  （`X-Aurora-Peer` に mTLS で確かめた相手のノード ID）。auth-service は `X-Aurora-Peer` を信じる（core と edge の中継の鍵で守る）。
- edge は受けた依頼を出来事に `login: <メソッド> <種類>`（0 点の info）として残す。共有していない相手の依頼は 403 で、点数にしない。
- 応答の検査（鯖B の edge）：JSON の形・大きさ（4 KiB）・`state` の値。違えば `KindInvalidResponse`。`assertion` の中身は edge では見ない
  （auth-service が確かめる。edge が隔離の点数にするのは形の誤りだけ）。
- 4.7 の内部 API に、core 用の中継を足す：`GET /internal/v1/login/peers`（この鯖がログイン共有をオンにしている相手と、相手の印
  `remote_login`。救済の条件のために、隔離中の相手 `quarantined`（`by` は `auto` か `admin`）と、この鯖の孤立 `isolated`、どれかの相手と 5 分以内に握手できたか `net_ok`、相手の数 `peer_count`（まだつながっていない招待も数える。1 つ以下のときは、auth-service がインターネットに届くかで見張る。[AuroraLoginMove.md](AuroraLoginMove.md) 7.1）も返す。
  Docs/AuroraLoginMove.md 7.1）、`POST|GET|DELETE /internal/v1/login/{node}/requests[/{rid}]`、`GET /internal/v1/login/{node}/grants/{gid}`、
  `GET /internal/v1/login/{node}/key`。これら以外の `login` の形はトリップワイヤーの `core_violation` に数える。
  core は auth-service 用に同じ形を `:8083` の `/auth/v1/login/...` で受け、`X-Aurora-Auth-Key` を確かめて edge に送る。
- 鯖B の edge が中継の結果として返すもの：相手の答え（形を確かめたもの）、`403 not_shared`（こちらがオフ・自動の相手）、
  `403 remote_off`（相手が hello・心拍で `login` を名乗っていない＝相手がオフ・共通ログインを知らない古い版）、
  `503 peer_unknown`（起動の直後などで、相手からまだ hello・心拍を聞いていない。届かないと同じに扱う）、`404 unknown_peer`、
  `503 isolated`・`503 disabled`、`502 peer_unreachable`・`502 bad_response`（形の誤り。相手の点数に `KindInvalidResponse`）・`502 peer_error`、
  `503 busy`（相手の 503）。
- hello と心拍に `"login": bool`（この鯖がその相手とのログイン共有をオンにしているか）を足す。受けた側は `remote_login` として覚え、
  画面に「相手もオン」と出す。守り（だれを入れるか）はそれぞれの鯖が自分の印で決めるが、**ログインの依頼は `login` を名乗った相手にだけ送る**。
  共通ログインを知らない古い版の相手は `/aurora/v1/login/...` を知らないパスとして点数にするため。
  古い版の相手は hello・心拍の知らない項目 `login` を読み飛ばすので、混ざってもほかの動きは変わらない。

### 3.4 送るデータの中身

**ログインの要求**（鯖B → 鯖A）：

```json
{ "v": 1, "rid": "<鯖B が作った UUID>", "code_hash": "<SHA-256(\"aurora-login-code\\n\" + 整えたコード) の 16 進>", "exp": 1798000000 }
```

- コードは 8 文字（`ABCDEFGHJKLMNPQRSTUVWXYZ23456789` の 32 文字。I・O・0・1 を除く＝孤立化の解除コードと同じ考え）。約 40 ビット。
  画面では `XXXX-XXXX`。入れるときは大文字・小文字・`-`・空白・全角を問わない（整えてから比べる）。
- コードそのものは送らない（記録やログに残さない）。
- ハッシュに鯖B のノード ID は入れない（設計のときは入れる案だった）。本人が鯖A の画面にコードを打った時点では、鯖A はどの鯖の要求か
  知らず、コードだけから要求を引くため。同じコードが 2 つの要求にぶつかったら、鯖A は後のほうに 409 を返し、鯖B はコードを作り直す（2 回まで）。
- 鯖A は `code_hash` → `{peer, rid}` と要求そのもの（`aurora_login_a:req:<peer>:<rid>`）を Redis に期限 ＋ 1 分覚える。期限を過ぎた要求は
  引けない（404）。

**証明（assertion）**（鯖A → 鯖B）：`auroralogin1.` ＋ base64url(JSON) ＋ `.` ＋ base64url(Ed25519 署名)。2 KiB まで。

```json
{
  "v": 1,
  "typ": "aurora-login",
  "iss": "<鯖A のノード ID>",
  "aud": "<鯖B のノード ID>",
  "kid": "<鯖A のログインの鍵の指紋>",
  "rid": "<要求の UUID>",
  "gid": "<許可の UUID>",
  "sub": "<鯖A の users.id>",
  "name": "<鯖A での表示名（30 文字まで）>",
  "adm": false,
  "iat": 1798000000,
  "exp": 1798000120,
  "jti": "<UUID>"
}
```

- `ret`（任意）：ID 鯖のログイン画面へ飛んで戻る形のときだけ、ID 鯖がブラウザーに持たせた戻りの値の SHA-256（[AuroraLoginIdServer.md](AuroraLoginIdServer.md) 1.5.1）。
  鯖B はその形の要求には `ret` が合う証明だけを、コードの形の要求には `ret` の無い証明だけを受ける。
- 入れないもの：ログイン ID（ユーザー名。ほかの人に見せない決まり）、メールアドレス、`acctCreated`、2 段階認証の有無、IP。
- 期限は 120 秒（`AURORA_LOGIN_ASSERTION_TTL_SECONDS`、300 秒まで）。鯖B は ±60 秒の時計のずれを許し、`iat` から `exp` が 5 分を超える証明は断る。

**鯖B が確かめること（全部通らなければ断って記録）**：
1. 署名が控えた鍵で正しい（`kid` が控えと違えば 6.7）。
2. `iss` ＝ 要求を送った相手 ＝ 中継の `X-Aurora-Peer`。`aud` ＝ 自分のノード ID。
3. `rid` ＝ Cookie にひもづいた待ちの要求。`exp` 内。`jti` が初めて（Redis `aurora_login_jti:<jti>` を `SET NX`、期限 ＋ 5 分）。
4. `adm` が `false`（項目が無い・`true` なら断り、`assertion_admin` を記録。4 章）。
5. `sub`・`gid`・`jti` が UUID。知らない項目・後ろのごみがあれば断る。`name` は制御文字・書式文字（文字の向きを変えるものなど）・私用領域を
   落として 30 文字で切る（空なら `user`）。
6. 管理者がそのホーム鯖からのログインを止めていない。ひもづいたアカウントが止められて・消されていない。

### 3.5 管理者向けの API（鯖B、auth-service）

| メソッドとパス | 内容 |
|---|---|
| GET `/api/auth/admin/aurora/info` | この鯖の設定（`enabled`・`home`・日数と上限）と、この鯖のログインの鍵の指紋（`kid`・`kid_display`） |
| GET `/api/auth/admin/aurora/accounts?home=` | ひもづいたアカウントの一覧（表示名・ホーム鯖・作った日・最後のログイン・`status`・`home_state`。500 件まで）と、止めているホーム鯖（`blocked_homes`）。引っ越した人（`home_state = 'moved'`）には引っ越し先 `moved_to` |
| POST `/api/auth/admin/aurora/accounts/:id/suspend`・`/resume` | 止める（`users.status = 'suspended'`。セッションを全部消す）・戻す。ひもづいたアカウント（`provider = 'aurora'`）だけ |
| DELETE `/api/auth/admin/aurora/accounts/:id` | 消す（本人の削除と同じ `deleteUserAccount`。作品も消える。行は `deleted_data` で残り、同じ人は入り直せない）。画面は `DELETE` と打たせる |
| POST `/api/auth/admin/aurora/homes/:node/block`・`/unblock` | そのホーム鯖からのログインをまとめて止める（`auth_aurora_home_blocks`。そのホーム鯖のセッションを全部消す）・戻す |
| GET `/api/auth/admin/aurora/keys` | 相手ごとの控えた鍵の指紋と、変わった鍵（`pending_kid`）があればその指紋 |
| POST `/api/auth/admin/aurora/keys/:node/accept` | `{"kid"}`（画面で見た新しい指紋）→ 変わった鍵を認める。そのあいだにまた変わっていれば 409。画面はノード ID の先頭を打たせる |
| GET `/api/auth/admin/aurora/audit?limit=` | 記録（6.8）。新しい順、既定 100・最大 200 件 |
| GET `/api/auth/admin/aurora/moves`・POST `/api/auth/admin/aurora/moves/:id/cancel` | この鯖からの引っ越しの一覧と、予約の取り消し（[AuroraLoginMove.md](AuroraLoginMove.md) 4.5） |
| POST `/api/auth/admin/aurora/accounts/:id/undo-relink` | `{admin_password, admin_code}` → いちばん新しい付け替えを戻す（[AuroraLoginMove.md](AuroraLoginMove.md) 6.5・4.11）。その `mid` はもう使わない。選ぶ画面での付け替えなら、そのとき止めたアカウントも戻す。戻すものが無ければ 404、そのあとに付け替えがある・元の印がほかのアカウントにある・救済したなどは 409 |
| POST `/api/auth/admin/aurora/accounts/:id/rechoose` | `{admin_password, admin_code}` → 本人が選んだ結果（4.9 の 4）を取り消して、選ぶ前に戻す（`mid` は使えるまま）。次にホーム鯖から入ると、また選ぶ画面 |
| GET・PUT・DELETE `/api/auth/admin/aurora/closing` | 閉鎖の予告（[AuroraLoginMove.md](AuroraLoginMove.md) 6.4・6.7）。GET は予告・数（`moves_done`・`moves_waiting`・`moves_unfetched`・`granted_not_moved`）・入れられるいちばん近い日。PUT は `{date: "YYYY-MM-DD", message, confirm: "閉じる"}`（7 日より近い日は 400）。DELETE は取り下げ |
| PUT `/api/auth/admin/site/contact` | `{contact}`（500 字まで）→ 入れなくなったときの連絡先（ログインの画面に出す。空なら出さない） |
| GET `/api/auth/site-notice` | ログイン不要。`{closing?: {at, message}, contact}`（閉鎖の予告の帯と、ログインの画面の連絡先） |

相手ごとの「ログイン共有」のオン・オフは edge の設定なので、今の core の管理 API（`PATCH /api/aurora/admin/peers/{node}` → edge の
`PATCH /internal/v1/peers/{node}`）に `allow_login` を足す。自動の相手に `true` を送ると 400 `login sharing requires an invited peer`。

---

## 4. データ

### 4.1 鯖B：ひもづいたアカウントの表し方

`users` は ALTER できない（[Auth.md](Auth.md)）ので、今の列のまま入れる。**コードで確かめた結果、ALTER も制約の変更も要らない。**

| 列 | 入れる値 | 確かめたこと |
|---|---|---|
| `id` | 新しい UUID（鯖B のユーザー ID。作品・チームの持ち主はこれを指す） | |
| `provider` | `'aurora'` | `VARCHAR(50)`。ログイン（`provider = 'local'`）・Google（`provider = 'google'`）の検索に当たらない |
| `provider_id` | `'<鯖A のノード ID>:<鯖A の users.id>'`（32 ＋ 1 ＋ 36 ＝ 69 文字） | `UNIQUE(provider, provider_id)` で、同じ人の二重作成を防げる |
| `email` | `provider_id` と同じ値 | **`email` は `NOT NULL`**（調査メモに無かった）。`UNIQUE(provider, email)` も同じ値で満たす。`@` を含まないので、古いメールのアカウントとも見分けられる |
| `username` | 表示名 `'<鯖A での表示名>@<鯖A の名前>'`（4.3） | |
| `password_hash` | `NULL` | パスワードの変更（`provider != 'local'` なら断る）・ログインに使われない |
| `is_admin` | **必ず `FALSE`**（INSERT で書き、UPDATE しない） | |
| `status` | `'active'`。止めたら `'suspended'` | `isLoginAllowedStatus` は `active`・`pending` 以外を断るので、`suspended` は今のコードのままログイン・`authMiddleware` で断られる |
| `google_name` | `NULL` | |

**このコードを直す人へ：`provider = 'aurora'` の行の `email` は「メールアドレス」でも「ログイン ID」でもなく、ホーム鯖でのユーザーを指す印。**
直すところ（実装のときに必ず見る）：
- `GET /api/auth/me`（`main.go`）：`provider != 'local'` なら `email` をメールアドレスとして返していたので、`aurora` は `email: ""`・`login_id: ""` にして、
  `home: {"node_id", "node_id_display", "name"}` を足した。
- アカウント削除（`main.go` の `deleteUserAccount`。本人の削除と管理者の削除の両方が使う）：`aurora` は Google と同じく行を残して
  `status = 'deleted_data'`・`username = NULL`。`provider_id` と `auth_aurora_accounts` が残るので、同じ人が鯖A から入り直しても
  新しいアカウントはできず、断られる（7 章の 11）。
- 二段階認証（`mfa.go`）・パスワードの変更（`account.go`）は `provider != 'local'` で断る今の形のまま。画面は「鯖A で設定してください」と出す。
- 仮パスワード（`/admin/temp-password`）は `provider = 'local'` だけを探すので当たらない（今のまま）。

**新しい表（auth-worker が `CREATE TABLE IF NOT EXISTS` で作る。外部キーは張れないので削除のときに消す）**

鯖B 側：

| テーブル | 列 | 内容 |
|---|---|---|
| `auth_aurora_accounts` | `user_id UUID PK`、`home_node_id`、`home_user_id UUID`、`home_name`（作ったときの鯖A の名前）、`created_at`、`last_login_at`、`home_state`（`ok`・`revoked`・`gone`）、`suspended_reason`、`UNIQUE(home_node_id, home_user_id)` | ひもづき。`users` の `provider_id` と同じことを、検索しやすい形でも持つ |
| `auth_aurora_sessions` | `session_id UUID PK`、`user_id`、`home_node_id`、`grant_id UUID`、`last_check_ok_at`、`last_check_at` | このログインで作ったセッション（`auth_sessions` の行に足す情報）。更新のときの確かめに使う |
| `auth_aurora_peer_keys` | `node_id PK`、`kid`、`pub BYTEA`、`pinned_at`、`pending_kid`、`pending_pub`、`pending_seen_at` | 相手のログインの鍵の控えと、変わった鍵（認めるまで使わない） |
| `auth_aurora_home_blocks` | `node_id PK`、`blocked_at` | 管理者が「まとめて止めた」ホーム鯖（3.5） |

鯖A 側：

| テーブル | 列 | 内容 |
|---|---|---|
| `auth_aurora_grants` | `id UUID PK`、`user_id`、`peer_node_id`、`created_at`、`last_used_at`、`revoked_at`、`revoked_reason`、`UNIQUE(user_id, peer_node_id)` | 「この人は鯖B へのログインを許可した」。同じ鯖への 2 回目の許可は同じ行を使い（取り消してあれば新しい `id` で作り直す） |

鯖A のアカウントを消したときは、`auth_aurora_grants` の行を消さずに `revoked_at`（理由 `deleted`）を入れる（鯖B に「無効」と答え続けるため）。

両方：

| テーブル | 内容 |
|---|---|
| `auth_aurora_audit` | `id BIGSERIAL`、`at`、`kind`、`peer_node_id`、`user_id`（あれば）、`detail`（短い英語。コード・証明・Cookie は書かない）。90 日で消す（1 時間ごとの掃除。`auth_sessions` の無くなった `auth_aurora_sessions` の行も消す） |

**Redis のキー**（[Auth.md](Auth.md) の表に足す）：

| キー | 鯖 | 内容 |
|---|---|---|
| `aurora_login_b:<rid>` | B | 待ちの要求（相手・相手の名前・Cookie の乱数のハッシュ・状態。10 分） |
| `aurora_login_b_poll:<rid>`・`aurora_login_b_poll_rl:<rid>` | B | 鯖A に聞いた（2 秒に 1 回まで）・ブラウザーが聞いた（1 秒に 1 回まで） |
| `aurora_login_b_pending:<peer>` | B | 相手ごとの待ちの要求（ソート済み集合。期限で数えなくなる） |
| `aurora_login_a:code:<code_hash>`・`aurora_login_a:req:<peer>:<rid>` | A | 受けた要求（期限 ＋ 1 分）と、許可したあとの証明（渡したら消す） |
| `aurora_login_a:pending:<peer>`・`aurora_login_a:pending_all` | A | 待ちの要求の数（相手ごと・全体） |
| `aurora_login_jti:<jti>` | B | 使った証明（期限 ＋ 5 分） |
| `aurora_grant_ok:<gid>` | B | 鯖A が「有効」と答えた許可（60 秒。`AURORA_LOGIN_GRANT_CACHE_SECONDS`） |
| `aurora_code_fail:<user_id>`・`aurora_code_fail:all` | A | コードの間違いの数（4.4） |
| `aurora_start_rate:<IP のハッシュ>`・`aurora_start_rate:<peer>`・`aurora_new_acct:<peer>:<日付>` | B | 要求の回数・新しいアカウントの数 |

### 4.2 JWT

鯖B がこのアカウントに出す JWT は今の形（`sub` など・`username`・`isAdmin`・`acctCreated`・`sid`）に、`"home": "<鯖A のノード ID>"` を足す。

- `isAdmin` は **必ず `false`**（DB の値も見ない。発行する関数を分ける：`generateAuroraJWT` は `isAdmin` を引数に取らない）。
- `acctCreated` は**鯖B でアカウントを作った時刻**（4.5）。
- 各サービスは今までどおり。`home` を見るのは profile-service（表示名を変えさせない、4.3）と画面だけ。

### 4.3 表示名と、もともといる人とのぶつかり

- 表示名は `<鯖A での表示名>@<鯖A の名前>`。区切りの `@` が 1 つだけになるよう、どちらの側からも `@`・全角の `＠` を消す。鯖A での表示名は 30 文字、鯖A の名前は 20 文字（`@` を除く）で切るので、全体で 51 文字まで
  （`users.username` は 255。profile-service の名前に長さの上限は無い）。鯖A の名前は鯖B の edge の相手の一覧の名前（相手の鯖が名乗り、
  鯖B の管理者が変えられるもの）を使い、証明の中の文字は使わない（edge の一覧が読めないときはホームの行に控えた名前）。
- **`@鯖A` を付けないのは**、鯖B が `LOCAL_LOGIN_MODE=admin_only` で、その人の表示のホームが `AURORA_LOGIN_DEFAULT_HOME`（ID 鯖）のときだけ
  （[AuroraLoginIdServer.md](AuroraLoginIdServer.md) 1.6）。付けない名前も `@`・`＠` は消す。
  ただし鯖B の管理者の表示名（profile_db の名前と auth の名前。空白・全角半角・大文字小文字をそろえて比べる）と同じなら付けたままにする。
  管理者の名前を読めないときも付けたまま。管理者の名前の横には画面で「管理者」の札を出す（`GET /api/auth/admins`）。
- **名前は合わせ続ける**（ID 鯖で追加。作ったときのまま変えない、をやめた）：ログインのたびに証明の `name` で、許可の確かめ（約 15 分ごと）のたびに応答の `name` で合わせる。
  - 許可の確かめの `name` は、hello・心拍で `login_name` を名乗った相手にだけ送る（edge が落とす。古い版は知らない項目を誤りにするため）。
  - ホームでの名前はホームの行（`auth_aurora_account_homes.home_display_name`）に控える。`name` の無い古いホームでも、既定のホーム・`LOCAL_LOGIN_MODE`・
    鯖A の名前を替えたときに、次の確かめで付ける／付けないを作り直す。表示のホームでないホームの名前では替えない。
  - 名前が変わったら auth の `users.username` と profile_db（内部 API）を書き換える。profile_db に書けた名前は `auth_aurora_accounts.profile_name` に控え、書けるまで毎回やり直す。記録 `name_synced`。
- ログイン ID（`users.email` の `local` の行）は使わないので、**ログイン ID のぶつかり・予約名・消した ID の予約とは関係しない。**
  ひもづきは `provider_id`（ノード ID ＋ UUID）で決まり、鯖B のローカルの `taro` と鯖A の `taro` は別のアカウント。
- 表示名は今、一意ではない。鯖B の人が自分の表示名を `taro@鯖A` に変えて、なりすますことはできる。そこで（推奨。7 章）：
  - profile-service は、`home` の無い（ふつうの）アカウントが表示名を `@`（全角の `＠` も）を含む名前に**変える**ことを断る（400。今ある名前は
    そのまま使える）。auth-service の登録（`usernameProblem`）も同じ。
  - ひもづいたアカウントの表示名は鯖B では変えさせない（`home` がある JWT から名前を変えると 403。自己紹介は変えられる）。
    プロフィールの編集画面は名前の欄を押せなくし、理由を出す。名前はホーム鯖で変える（ID 鯖は `PUT /api/auth/display-name`）。
  - 名前の横の「鯖A」の札（作品・チームの投稿者を含む）は段階 5 で、今回は作っていない（11 章）。

### 4.4 回数の上限（総当たり・大量送信）

| どこ | 上限 | 超えたら |
|---|---|---|
| 鯖B `start` | 接続元 IP ごとに 10 分 10 回（`AURORA_LOGIN_START_PER_IP`）、相手（ホーム鯖）ごとに 1 時間 120 回（`AURORA_LOGIN_START_PER_HOME`）、待ちの要求は相手ごとに 50（`AURORA_LOGIN_PENDING_PER_PEER`）。nginx の IP ごと 20/分も掛かる | 429 |
| 鯖B `poll` | 要求ごとに 1 秒 1 回。鯖A へは要求ごとに 2 秒 1 回（そのあいだは `pending` を返す） | 429 `{"state":"pending"}` |
| 鯖A が受ける要求 | 相手ごとに 1 秒 1 回・最大 10 回（edge）、待ちは相手ごとに 50、全体で 500（auth-service の `AURORA_LOGIN_PENDING_PER_PEER`・`AURORA_LOGIN_PENDING_TOTAL`） | edge は 429 ＋ `KindRateLimited`（2 点・1 分 1 回）。auth-service は 429（点数なし）と記録 |
| 鯖A のコード入力 | 本人ごとに 15 分 5 回まで間違えられる（超えたら最初の間違いから 15 分止める。`AURORA_LOGIN_CODE_FAILS_PER_USER`）。鯖全体で 1 時間 50 回の間違い（超えたら最初の間違いから 1 時間、全員のコードの入力を止め、WARN のログと記録。`AURORA_LOGIN_CODE_FAILS_PER_SITE`） | 429 |
| 鯖B の新しいアカウント | ホーム鯖ごとに 1 日 20 個・合計 1000 個（`AURORA_LOGIN_MAX_NEW_PER_DAY`・`AURORA_LOGIN_MAX_ACCOUNTS`） | 403（「この鯖では今、新しいアカウントを作れません」）と記録 |

コードの当たる見込み：待ちの要求は鯖A 全体で最大 500、コードは約 40 ビット（1.1 兆通り）。鯖全体の 1 時間 50 回の間違いでは、
1 時間に当たる見込みは 500 × 50 ÷ 1.1 兆 ≈ 2300 万分の 1。当てても入れるのは「自分のアカウントで、他人のブラウザーを鯖B に
ログインさせる」ことだけ（6.3）。

Tailscale・NAT の内側のように、みんなが同じ IP に見える鯖では、`start` の接続元ごとの上限（10 分 10 回）がその場所全体の上限になる
（今の登録の上限と同じ考え）。混むときは `AURORA_LOGIN_START_PER_IP` を上げる。

### 4.5 新しいアカウントのアップロード制限

鯖B でアカウントを作った時刻を `acctCreated` にし、鯖B の `NEW_ACCOUNT_DAYS`（既定 7 日）の制限をそのまま掛ける（推奨。7 章）。
鯖A での古さは鯖B では確かめられない（鯖A が書く値を信じることになる）ので使わない。

---

## 5. ログインのあと（取り消し・ホーム鯖が落ちたとき）

- 鯖B の `POST /api/auth/refresh` は、`auth_aurora_sessions` にあるセッションなら、作り直す前に鯖A に
  `GET /aurora/v1/login/grants/{gid}` を聞く（同じ許可は 60 秒覚える）。ネットワーク越しなので、セッションの行のロックを取る前に聞き、
  更新用 Cookie の値を確かめてから結果を使う（値の合わない依頼では消さない）。
  - `active: true` → 作り直す。`last_check_ok_at` を更新。
  - `active: false`（取り消し・アカウントが消えた・管理者になった・止まった）と 404（その許可が無い）→ **同じ許可（`grant_id`）で入った**
    セッションを消し（`jti` をブロックリストへ）401。取り消してから出し直すと許可の ID が替わるので、古い端末が「許可が無い」と言われても、
    出し直したあとの新しいログインは切らない。`home_state` は、鯖A でアカウントが消えた（`gone`）・管理者になった／止まった（`revoked`）ときだけ
    書き換え、許可ひとつの取り消しでは変えない。
  - `users.provider` が `aurora` なのに `auth_aurora_sessions` に行が無いセッションは、ふつうのセッションとして作り直さず、消して 401（閉じる側に倒す）。
  - こちらの edge が「ログイン共有がオフ・相手が自動（403）・相手が `login` を名乗っていない（403 `remote_off`）・この鯖で相手を消した
    （404 `unknown_peer`。鯖A の「その許可は無い」とは分けて扱い、同じ許可のほかのセッションも `home_state` も変えない）・隔離中（503 `isolated`）」で断った、相手が 403（相手がオフ）
    → このセッションを消す（つながりを外した・オフにしたとき。7 章の 6）。アカウントと作品は残る。
  - 鯖B の管理者がそのホーム鯖を「まとめて止めた」・この鯖の `AURORA_LOGIN_ENABLED` を false にした → 消す。
  - 届かない（502・503 の `busy`・`disabled`・`peer_unknown`・時間切れ）→ 作り直す（ホーム鯖が落ちても使える）。ただし `last_check_ok_at` から 7 日
    （`AURORA_LOGIN_OFFLINE_GRACE_DAYS`）を過ぎたら消す。
  - JWT は `generateAuroraJWT` で作り直す（`isAdmin` は `false`、`home` 付き）。
- **切れるまでの時間**：アクセストークンは 15 分で切れ、次の更新で確かめるので、鯖A が届くあいだは**最長約 15 分**（＋確かめの覚え 60 秒）。
  更新で切ったときは、そのセッションで出したアクセストークンもブロックリストに入れるので、その時点ですぐ使えなくなる。
  鯖A が届かないあいだは最長 7 日（上）。もっと速くする案は段階 6（心拍で取り消しを知らせる。9 章）。
  ただし、鯖A・鯖B のどちらかが相手を隔離・停止・削除したときは、その場で切る（5.1）。
- 鯖A が許可を無効にするとき：本人の取り消し、アカウント削除、パスワードの変更・仮パスワード・2 段階認証を有効にしたとき・
  「この端末以外をすべてログアウトさせる」（今「ほかの端末をログアウトさせる」場面。ほかの鯖も同じく切る）、管理者になったとき、
  `status` が `active` でなくなったとき（後の 2 つは、許可の行はそのままで、確かめのたびに今の状態を見て `admin`・`disabled` と答える）。
- このログインのセッションの最長：最後に使ってから 30 日（今と同じ）、ログインから 30 日（`AURORA_LOGIN_SESSION_MAX_DAYS`。今の 90 日より短く。7 章）。

### 5.1 鯖どうしのつながりを切るとき（隔離・停止・削除）

オーナーの決定（2026-12-20）：鯖A が鯖B を隔離・停止・削除したら、鯖B にいる鯖A の人のログインは**すぐ切る**（「届かない」として 7 日続けない）。
逆向き（鯖B が自分で鯖A を隔離・停止・削除した）も同じ。

- **鯖A が切る側**：鯖A の edge は、トンネルから外す**前に**、鯖B に `DELETE /aurora/v1/login/sessions`（本文なし）を送る（3.3）。
  - 送るのは、hello・心拍で `login` を名乗った相手だけ（3.3 の古い版の決まりと同じ。名乗らない相手には、こちらの人のログインがそもそも無い）。
  - 届かなければ少し送り直す（3 回まで。1 秒・2 秒あけ、1 回 3 秒まで）。それでも届かなければ、edge の出来事に `login_end_failed` を残し
    （管理画面の「出来事の記録」に出る）、鯖B 側のその人たちは今までどおり「届かない」の扱い（7 日）になる。
  - 管理者の停止（`enabled: false`）・削除は、送り終わってから（最長 約 12 秒）外す。管理画面の操作が少し待つことがある。
    こちらの切断（下の「自分で切る側」）は 1 回 3 秒まで。合わせて最長 約 15 秒で、core の管理の待ち（20 秒）に収まる。
    管理画面の依頼が途中で切れても（画面を閉じた）、知らせと切断は最後まで続ける。
  - **Aurora-Link 全体をオフ**（設定の `enabled: false`）も停止と同じ：外す前に、login を名乗った相手全員へ送り（並べて送る）、
    外したあと、ログイン共有がオンだった相手全員について、こちらの人のセッションを消す。孤立化しているあいだのオフでは何もしない（もう切ってある）。
  - 自動の隔離（点数・ほかの鯖からの知らせ）も同じ道を通す。トンネルから外す理由が何であれ、外せば鯖B からは鯖A に確かめられなくなるので、
    先に知らせて切ってもらう。ただし、次の 2 つは送らない：相手が自分で孤立化を知らせてきたとき（相手はもう依頼を受けない）、
    `identity_mismatch`（トンネルの相手と鍵が食い違う＝相手が本物か分からない）。
- **鯖B が受ける側**：鯖B の edge は、ほかのログインの依頼と同じく mTLS で確かめた相手として受け（「こちらでログイン共有がオン」「有効・未隔離」が要る）、
  core の export を通して auth-service に `DELETE /aurora/v1/peer/login/sessions`（`X-Aurora-Peer` = 送り手）で渡す。
  auth-service は、**ホーム鯖が送り手のアカウントのセッションだけ**を消す（`auth_aurora_sessions.home_node_id = X-Aurora-Peer`。
  アクセストークンもブロックリストへ。今の取り消しと同じ）。アカウントと作品は残す。記録に `home_ended_sessions`（何件）を書く。
  `X-Aurora-Peer` は edge が mTLS で確かめたノード ID なので、鯖A は鯖A を家にする人のログインしか切れない。
- **鯖B が自分で切る側**：鯖B の edge が鯖A を隔離・停止・削除したとき（鯖B で鯖A のログイン共有がオンだったなら）、
  自分の core の export に同じ `DELETE login/sessions`（`X-Aurora-Peer` = 鯖A）を送り、鯖A の人のセッションをその場で消す。
  ログイン共有をオフにしたとき（`allow_login: false`）も同じく、その場で消す。
  鯖B で共通ログインそのものがオフ（`AURORA_LOGIN_ENABLED=false`。core に auth-service の鍵が無く 503 `login_unavailable`）なら、
  鯖B にはほかの鯖の人がいないので何もしない（`login_end_failed` にしない）。鍵があってオフのときは auth-service が受けて消す（0 件でもよい）。
- **孤立化**：孤立化した鯖は相手へは送れない（トンネルを外す）が、ログイン共有がオンだった相手全員について、
  こちらにいる相手の人のセッションを**その場で消す**（ホーム鯖に確かめられなくなるため）。
- **コンテナが止まった・落ちた**（edge・core・auth-service）：知らせは送れない。相手の側では「届かない」の扱い（7 日）になる。
- 切れたあと：鯖B の人の画面は、アクセストークンの残り（最長 15 分。今の決まり）のあと、更新が 401 になってログアウトする。
  隔離を解いて（または足し直して）ログイン共有をオンに戻せば、また入れる（アカウントはそのまま）。

---

## 6. 攻撃とその対策

### 6.1 承認のなりすまし（フィッシング）

**起こりうること**：攻撃者が鯖B で「ほかの鯖のアカウントで入る」を始めてコードを得て、本人に「本人確認のためにこのコードを鯖A に入れて」と
送る。本人が入れて許可すると、攻撃者のブラウザーが鯖B に本人として入る（コードで認可する方式にいつもある弱さ）。

対策：
- 鯖A の確かめの画面は、**鯖A 自身の相手の一覧から**要求した鯖の名前・ノード ID の先頭を大きく出す（要求の中の文字は使わない）。
- 画面の文：「**あなたが今、自分で鯖B にログインしようとしているときだけ許可してください。** ほかの人に頼まれたコードなら、拒否してください。」
  要求が来た時刻（「2 分前」）も出す。
- 鯖B の画面の文：「このコードを人に教えないでください。鯖A の運営もコードを聞くことはありません。」
- 被害の上限：入れるのは鯖B の一般アカウントだけ（管理者は対象外）。鯖A の「ログインを許可した鯖」の一覧から取り消せば、最長 15 分で切れる。
- 確かめ直し（3.2）：長く開いたままの鯖A の画面（共用の PC など）だけでは許可できない。
- 残る弱さ：本人がだまされて自分で許可すると止められない。5 章の取り消しと 6.8 の記録で後から気づけるようにする。

### 6.2 承認の押しすぎ

起きない作りにした（1 章）。鯖A は本人がコードを入れるまで何も見せない。知らない鯖が要求を何度送っても、本人には届かない。

### 6.3 確認コードの総当たり

- 鯖A の中の悪い利用者がコードを当てても、できるのは「**自分の**アカウントで、他人のブラウザーを鯖B にログインさせる」こと（相手は気づかずに
  攻撃者のアカウントで投稿してしまう、というログイン CSRF の形）。4.4 の上限で、当たる見込みはごく小さい。
- 鯖B の画面は、ログインのあとヘッダー・マイページに `<表示名>@<鯖A>` の名前を出す（ちがう名前なら気づける）。
  「鯖A の <表示名> としてログインしました」という専用の知らせは作っていない（11 章）。

### 6.4 証明の使い回し・横取り

| 守り | どう守るか |
|---|---|
| 宛先の固定 | `aud` が自分のノード ID でなければ断る。鯖C あての証明を鯖B に持ち込んでも通らない |
| 出どころの固定 | `iss` ＝ 中継の相手（mTLS で確かめた鯖）＝ 要求を送った鯖。控えた鍵で署名を確かめる |
| 期限 | 120 秒（±60 秒）。要求そのものも 10 分 |
| 1 回だけ | 鯖A は渡したら要求を消す。鯖B は `jti` を `SET NX` で覚える。`rid` の待ちも消す |
| ブラウザーの固定 | 証明はブラウザーを通らない（鯖A → トンネル → 鯖B の auth-service）。鯖B は `atm_aurora_login` を持つブラウザーにだけログインを出す |
| 途中の部品 | edge・core は署名鍵を持たないので、中身を変えると署名が通らない |

### 6.5 悪い鯖から

- **悪い鯖B**（ログインを受ける側）：鯖A に要求を出せるのは、本人がその鯖で始めたときだけで、だれのコードかも知らない。ユーザー名の有無も
  調べられない。受け取れる証明は自分あてのものだけ（ほかの鯖では使えない）。中身は鯖A の UUID と表示名だけ。
  悪い鯖B がほかの鯖C の画面のコードを見せて、本人に鯖A で入れさせる手は、鯖A の画面が「鯖C」と出すので気づける（6.1）。
- **悪い鯖A**（ホーム）：鯖A のアカウントならだれにでもなりすませる（ホーム鯖を信じる方式なので防げない）。被害は鯖B の `*@鯖A` の一般
  アカウントだけで、管理者にはなれない（4.2・下）。鯖B の新しいアカウントの上限（4.4）で、大量のアカウントも作らせない。
  鯖B の管理者は、その鯖のログイン共有を切る・アカウントをまとめて止める（3.5）。
- **自動公開モードの鯖**：ログイン共有を使えない（edge が断る。招待の相手にした「残す」（`origin` を `invite` にする）のあとなら、
  管理者がオンにできる）。

### 6.6 ログイン要求の大量送信

4.4 の回数と待ちの数の上限。形の誤りは `KindBadSignal`（20 点）で、続けば今の仕組みで自動の隔離に届く。
回数の超過そのものは `rate_limited`（2 点、1 分 1 回）で隔離しない（正しい鯖を混雑で隔離しない、今と同じ考え）。

### 6.7 鍵が変わったとき・つなぎ直したとき

| 場面 | 扱い |
|---|---|
| 鯖A のログインの鍵が変わった（`AURORA_LOGIN_SIGNING_KEY` を替えた） | 鯖B は控えと違う鍵の証明を断り、`key_changed` を記録。管理画面に新旧の指紋を出し、管理者が認めるまで鯖A からの新しいログインはできない。すでにログインしている人は、許可の確かめ（5 章）は鍵を使わないので続く |
| 鯖A のノード ID が変わった（`aurora_edge_data` を消した） | 別の鯖として扱う。`provider_id` が違うので、前のアカウントには入れない（新しいアカウントができる）。防ぐには、鯖A が毎日 `backup.sh` で鍵を取っておき、無くしたら `restore.sh` で同じノード ID に戻す（[AuroraLoginMove.md](AuroraLoginMove.md) 3 章。ホーム鯖は、今の鍵のバックアップが無いと許可できない）。戻せないときの救済は同じ文書の 7 章 |
| 相手を消して、招待で足し直した（同じノード ID） | 鍵の控えとアカウントは残る。ログイン共有はオフに戻る（edge の相手の行が新しいため）。オンにし直せば、前のアカウントにそのまま入れる |
| 隔離した・された・停止した・消した | すぐ切る（5.1）。外す側の edge が、外す前に相手へ `DELETE login/sessions` を送り、相手は送り手を家にする人のセッションを消す。自分で外した側も、相手を家にする人のセッションをその場で消す。相手に届かなかったときだけ「届かない」の扱い（7 日）になり、外した側の出来事に `login_end_failed` が残る |
| 自分の鯖が孤立化した | 孤立化は今の決まりで相手全員に「孤立化する」と知らせ、受けた相手はこちらを隔離する。そのとき相手は、こちらを家にする人のログインをその場で切る（5.1 の「自分で切る側」）。知らせが届かなかった相手では「届かない」と同じで、7 日まで続く。孤立化した鯖の側にいる、ほかの鯖の人は、その場で切る（5.1 の「孤立化」） |

### 6.8 記録（監査ログ）

`auth_aurora_audit` に書く種類：

| 鯖 | 種類 |
|---|---|
| B | `request_started`・`request_failed`（届かない・断られた）・`request_denied`・`assertion_rejected`（理由：署名・iss・aud・rid・期限・jti）・`assertion_admin`・`key_pinned`・`key_changed`・`key_accepted`・`account_created`・`login`・`login_refused`（止めた・消したアカウント）・`session_revoked`（理由）・`account_suspended`・`account_resumed`・`account_deleted`・`home_blocked`・`home_unblocked`・`new_account_limit`・`home_ended_sessions`（ホーム鯖からの知らせ、またはこちらで相手を外した。消した件数。5.1） |
| A | `request_received`・`request_limited`・`code_failed`（1 回ごと。本人の ID だけ）・`code_lockout_site`・`approved`（許可の ID）・`denied`・`grant_revoked`（理由）。許可の確かめ（`grants/{gid}`）は書かない（多いので） |
| 引っ越し（[AuroraLoginMove.md](AuroraLoginMove.md) 4.5） | 鯖A：`move_requested`・`move_cancelled`（だれが）・`move_done`。鯖C：`move_started`・`move_scheduled`・`move_received`・`move_failed`。鯖B：`relinked`（前と後のホーム鯖）・`move_rejected`（理由）・`choice_offered`・`account_chosen`・`superseded`・`relink_undone`・`choice_reset`（4.11）。閉鎖の予告（6.7）：`site_closing_set`・`site_closing_withdrawn`・`site_contact_set` |

- コード・証明・Cookie の値は書かない。IP は書かない（今の auth-service と同じく IP は回数の上限のハッシュにだけ使う）。
- edge の出来事（[AuroraLink.md](AuroraLink.md) 4.5）には、相手からのログインの依頼を `login: <メソッド> <種類>` の 0 点の info で残す
  （形の誤り・回数の超過は今の種類と点数）。相手を外すときの知らせ（5.1）は、送れたら `login_end`（info）、届かなければ `login_end_failed` を残す。
- 管理画面の「ほかの鯖のアカウント（共通ログイン）」の「記録」で新しい順に 100 件（鯖A・鯖B どちらの出来事も、その鯖の記録に出る）。

---

## 7. 決めたこと（全部推奨案）

オーナーの指示（2026-12-20「とりあえず仮で google を使わず、さっきまで話してた方式で」）で、13 項目とも推奨案で作った。
日数・分・数は環境変数で変えられる（`.env.example` の Aurora-Link の節と、4.4・5 章）。

| # | 項目 | 決めた形（推奨案） | 理由 | ほかの案 |
|---|---|---|---|---|
| 1 | 相手の鯖 | **招待コードで手動でつないだ鯖だけ。** 両方の管理者が相手ごとの「ログイン共有」をオンにしたときだけ有効、既定はオフ。さらに auth-service の `AURORA_LOGIN_ENABLED=true` が要る | 自動公開の鯖は、だれが運営しているか分からない。ホーム鯖を信じる方式なので、信じる鯖は人が選ぶ | 片方向ずつ選べる（「この鯖に入れる」「この鯖の人を出す」）2 つのスイッチ。柔らかいが分かりにくいので、まず 1 つ |
| 2 | ホーム鯖が落ちているとき | **ログイン中の人は使い続けられる。新しいログインはできない。** ただし最後に確かめられてから 7 日で切る | 鯖A の再起動・回線の不調で鯖B の人が全員切れると困る。7 日は「鯖A で消した人がいつまでも残る」の上限 | 届かなければすぐ切る（安全だが不便）／期限まで（最長 30 日） |
| 3 | 鯖A で止めた・消したとき | **鯖B は更新のたび（約 15 分ごと）に鯖A に聞き、無効なら切る。最長約 15 分** | 仕組みが今の更新に乗るだけで小さい。15 分はアクセストークンの寿命と同じ | 心拍で取り消しを知らせる（1 分以内。段階 6 で足せる）|
| 4 | 鯖B で投稿したもの | **鯖B のひもづいたアカウントの持ち物として鯖B に残す。プロフィールは同期しない** | 作品・チームの持ち主は鯖B の `users.id` を指す今の作りのまま使える。同期は鯖どうしの書き込みが要り、守る範囲が広がる | 表示名だけ、ログインのたびに鯖A の名前に合わせる（下の 9 で選べる） |
| 5 | 鯖B の管理者ができること | **一覧・止める・戻す・消す・相手ごとにまとめて止める、変わった鍵を認める。** 管理者にはできない（仕組みとして無い） | 鯖B の中の荒らしに、鯖B の管理者がすぐ手を打てるように | 消すのは本人だけ（管理者は止めるだけ） |
| 6 | つながりを外した・ログイン共有をオフにしたとき | **新しいログインはすぐ止まり、入っている人もその場で切る（5.1。隔離・停止・削除は相手にも知らせる。オーナーの決定 2026-12-20）。アカウントと作品は残す**（オンに戻せば入れる）。消したいときは 5 の操作で消す | 作品を急に消すと戻せない。残しても入れないので害は無い | 外したら作品ごと消す |
| 7 | 新しいアカウントのアップロード制限 | **鯖B でアカウントを作った日から、鯖B の `NEW_ACCOUNT_DAYS` をそのまま掛ける** | 鯖A の古さは鯖B では確かめられない。悪い鯖A が古い日付を書いて制限を逃れられないように | 鯖A の作った日を信じる／ひもづいたアカウントは別の日数 |
| 8 | 本人向けの画面 | **鯖A の `/settings/security` に「ほかの鯖へのログイン」（許可した鯖の一覧・最後に使った日・取り消し）を出す** | だまされて許可したときに自分で気づいて止められる唯一の場所 | 出さない（取り消しは管理者に頼む） |
| 9 | 表示名 | **`<鯖A での表示名>@<鯖A の名前>` で作り、鯖B では変えさせない。ふつうのアカウントは `@` を含む表示名に変えられないようにし、名前の横に札を出す**（札は段階 5 で、今回は作っていない） | 鯖B のもともとの人が `taro@鯖A` を名乗れないように | ログインのたびに鯖A の表示名に合わせる |
| 10 | 鯖A での確かめ直し | **ログインから 10 分を過ぎていたら、許可の前にパスワード（と 2 段階認証）を入れ直す** | 開いたままの画面・盗まれたトークンだけで、ほかの鯖へ広げさせない | いつも入れ直す／入れ直さない |
| 11 | 鯖B で本人がアカウントを消したあと | **Google のアカウントと同じく行を残し、同じ人は入り直せない**（鯖B の管理者が戻せる） | 今の削除の作りのまま。消した直後に同じ人が別の顔で戻るのを防ぐ | 入り直したら新しいアカウントを作る |
| 12 | このログインのセッションの最長 | **ログインから 30 日**（ふつうは 90 日） | ホーム鯖が落ちている・取り消しが届かない場合の上限を短くする | 90 日（ふつうと同じ） |
| 13 | 鍵の指紋の見比べ | **管理画面に指紋を出し、オンにするときに見比べることを勧める（必須にはしない）** | ノード ID の見比べ（招待）と同じ考え。必須にすると手間が増える | 必須（指紋を打ち込むまでオンにできない） |

---

## 8. 画面

新しい画面は、サイトのほかの画面とテーマを合わせる（MUI の `theme.ts`：明るい灰色の背景 `#f4f6f8`、白いヘッダーと紙（`Paper`）、青のアクセント、
今の共通の部品：`Header`・`ConfirmDialog`（`typeWord`）・Snackbar）。カードを並べた寄せ集めにはせず、今の画面と同じく「1 枚の紙に区切り線で
節を並べる」形にする。文字は短く、スマホでも 1 列で読める形にする。

### 8.1 鯖B のログイン画面（`LoginPage.tsx`・`components/AuroraLoginPanel.tsx`）

```
┌──────────────── ログイン ────────────────┐
│ [ Google でログイン ]（あるときだけ）      │
│ ─────── または ユーザー名で ───────        │
│ ユーザー名 [            ]                 │
│ パスワード [            ]                 │
│ [ ログイン ]                              │
│ ──── または ほかの鯖のアカウントで ────    │  ← homes が 1 つ以上あるときだけ
│ （説明 1 行）                              │
│ ホーム鯖 [ 相手の鯖 P1 ▼ ]                │  ← 名前とノード ID。届かない鯖は選べない
│ [ ホーム鯖で許可してログイン ]             │
└──────────────────────────────────────────┘
```

押すと、同じページがコードを出す形に替わる（新しいページにはしない。二段階認証の 2 段目と同じ作り）：

```
「相手の鯖 P1」で、このログインを許可してください。
         KDPF-7QXM          （大きく。[コードをコピー]）
              残り 9:12
1. 相手の鯖 P1（http://…）を開いて、いつものアカウントでログインします。   ← home_url があればリンク
2. 右上のメニューの「ほかの鯖へのログインを許可」を開き、上のコードを入れます。
3. 出てきた鯖の名前が、いま開いているこの鯖か確かめてから「許可する」を押します。
（くるくる）許可を待っています（この画面は開いたままにしてください）
ⓘ このコードを、ほかの人に教えないでください。…
[ やめる ]
```

- 2 秒ごとに `poll`（見えていないタブでは聞かない）。許可されたら、ふつうのログインと同じくトークンを受け取ってマイページへ。
- 拒否・期限切れ・断られたときは、その文と「ログイン画面に戻る」。

### 8.2 鯖A の承認画面（`/aurora/login-approve`、`AuroraLoginApprovePage.tsx`）

- ヘッダーのメニューに「ほかの鯖へのログインを許可」を足した（`/me` の `aurora_can_approve` が真のときだけ：ホーム鯖になれる鯖の、
  管理者でない、この鯖のアカウント）。ログインしていなければ `/login` へ送る。管理者・ほかの鯖のアカウントで開くと、使えない理由だけを出す。
- 1 枚の紙の中で、コードの入力 → 確かめ → 結果、と替わる。

```
ほかの鯖へのログインを許可
┌─────────────────────────────────┐
│ ほかの鯖のログイン画面に出ている 8 文字のコード │
│ [ XXXX-XXXX ]（打つと 4 文字で区切る）       │
│ [ 次へ ]                                   │
│ ───────────────────────                   │
│ （この画面の説明 1 行）                      │
└─────────────────────────────────┘
          ↓（コードが合ったら）
│ ログインしようとしている鯖                    │
│ Atomosidea-dev（大きく）                     │
│ 52nv-qyeg-…（ノード ID）                     │
│ 2 分前に始まったログインです                   │
│ ⚠ あなたが今、自分でこの鯖にログインしようとして │
│   いるときだけ許可してください。…              │
│ （パスワード・6 桁のコードの欄：確かめ直しが要るとき）│
│ [ 拒否 ]                     [ 許可する ]   │
```

許可したら「許可しました。「鯖B」の画面に戻ってください」と、セキュリティ設定で取り消せることを出す。

### 8.3 管理画面（`/admin/aurora`、`AuroraAdminPage.tsx`）

- 相手の表に「ログイン共有」のスイッチを足した（つなぐ／見る／見せると同じく、押したら `ConfirmDialog` で何が起こるかを出してから替える）。
  - オンにする：「相手の鯖の利用者が、相手の鯖で許可して、この鯖にアカウントを作って入れるようになります（この鯖の利用者も相手の鯖に入れます）。
    管理者のアカウントはどちらの鯖でも使えません。相手の管理者もオンにしたときだけ動きます。… 鍵の指紋を、相手の管理者と見比べておくと安心です。」
  - オフにする：「相手の鯖のアカウントで入っている人は、15 分ほどで切れます。アカウントと作品は残ります（オンに戻すと、また入れます）。」
  - 自動の相手はスイッチを押せない（押せない理由を出す：「残す」で招待の相手にすると使える）。
  - 相手の欄に「相手はこの鯖とログインを共有している／いない」（`remote_login`。こちらだけオンなら注意の色）。
- 新しい節「ほかの鯖のアカウント（共通ログイン）」（1 枚の紙に区切り線で 4 つ）：
  1. この鯖の設定：共通ログインを使うか、この鯖のログインの鍵の指紋（`AURORA_LOGIN_SIGNING_KEY` が無ければ「設定されていません」）、日数と上限。
  2. アカウント：ホーム鯖ごとの人数と「まとめて止める／戻す」、一覧（表示名・ホーム鯖・作った日・最後のログイン・状態）と「止める／戻す・消す」。
     消すは `typeWord`（`DELETE`）、まとめて止めるはノード ID の先頭を打たせる。
  3. 相手のログインの鍵：相手ごとの指紋。変わった鍵があれば警告と「新しい鍵を認める」（新旧の指紋を出し、ノード ID の先頭を打たせる）。
  4. 記録：6.8 の新しい順 100 件（時刻・種類・相手・人・内容）。

### 8.4 本人の一覧（鯖A の `/settings/security`、`SecuritySettingsPage.tsx`）

「ログイン中の端末」の下に「ほかの鯖へのログイン」（`aurora_can_approve` のときだけ）：

```
Atomosidea-dev                                     [ 取り消す ]
許可した日 2026/12/20 / 最後に使った日 2026/12/20 / 52nv-qyeg-…
```

取り消すと「その鯖のログインは 15 分ほどで切れます」と出す。

鯖B でひもづいたアカウントの `/settings/security` は、パスワード・2 段階認証の欄の代わりに
「このアカウントは「鯖A」のアカウントで入っています。パスワードと二段階認証は、その鯖で変えてください。」と出す（ログイン中の端末の一覧は出す）。
プロフィールの編集では表示名の欄を押せなくし、アカウント削除のダイアログは「この鯖でのアカウントを消す。ホーム鯖のアカウントは消えない。
入り直せない」と出す。

---

## 9. 実装の段取りと試し方

### 9.1 段階

| 段階 | やること | 状態 |
|---|---|---|
| 0 | オーナーが 7 章を選ぶ。この文書を選んだ形に直す | 済み（全部推奨案） |
| 1 | **edge・core の下回り**：`protocol` の login のパス・JSON・上限、edge の相手向け API（3.3）と中継、相手ごとの `allow_login`（自動の相手は 400）、hello・心拍の `login`、内部 API の中継とトリップワイヤーの決まり。core の `AURORA_AUTH_LISTEN` と auth-service への中継、`aurora-auth` 網、`AURORA_AUTH_KEY`（`secret-check`・`setup`） | 済み。Go の単体試験（`internal/{protocol,edge,core}/login_test.go`） |
| 2 | **auth-service の鯖A 側**：署名の鍵、`:8090` の待ち受け、要求の受け付け・コードの入力・許可・証明の署名・許可の確かめ、`auth_aurora_grants`・記録、取り消しの場面、回数の上限 | 済み。単体試験（`aurora_test.go`） |
| 3 | **auth-service の鯖B 側**：`homes`・`start`・`poll`・`cancel`、鍵の控え、証明の確かめ、アカウントの作成、`generateAuroraJWT`、更新のときの確かめ、`/me`・削除、管理者の API、profile-service の表示名の決まり | 済み。単体試験と 2 台での試験（9.2） |
| 4 | **画面**：8 章の 4 か所、`api/auroraLogin.ts`、メニュー | 済み。`tsc`・lint と 2 台での画面の確かめ |
| 5 | 投稿者の札（作品・チームの画面で `home` のある人に「鯖A」の札）、[AuroraLink.md](AuroraLink.md)・[Auth.md](Auth.md)・README の表への書き足し | 入れていない（11 章）。両文書からはこの文書へリンクしてある |
| 6（任意） | 心拍で取り消しを知らせて 1 分以内に切る（7 章の 3） | 入れていない（11 章） |

段階 1〜4 は 1 つの PR にまとめた（仮の実装のため）。スイッチは既定オフ（`AURORA_LOGIN_ENABLED=false`、相手ごとの `allow_login` も false）なので、
入れただけでは今の動きは変わらない。

**自動の試験（安全に関わるところ）**

| 何を | どこ |
|---|---|
| 署名と確かめ（別の文脈・書き換え・別の鍵・知らない項目・後ろのごみ） | `aurora_test.go` の `TestAssertionSignAndVerify`・`TestAssertionTamperAndFormat` |
| 期限（切れた・未来・長すぎる） | `TestAssertionExpiry` |
| 宛先（`aud`・`iss`・`rid`。ほかの鯖は同じ `rid` を読めない） | `TestAssertionSignAndVerify`・`TestRequestOneTimeAndAudience` |
| 1 回だけ（鯖A は証明を 1 回だけ渡す・鯖B は同じ `jti` を断る・同じコードは別の要求に使えない） | `TestRequestOneTimeAndAudience`（Redis を使う。`AURORA_TEST_REDIS` があるとき） |
| 管理者の除外（署名で `adm=false`・`adm` が無い／true の証明を断る・管理者には出さない・JWT の `isAdmin=false`） | `TestAssertionAdminExcluded` |
| 回数の上限（待ちの数・コードの間違い 本人ごと／鯖全体・start の IP ごと／ホーム鯖ごと） | `TestRateLimits`（Redis） |
| 鯖どうし用の待ち受けの鍵 | `TestPeerListenerAuth` |
| つながりを切るとき（5.1）：login を名乗った相手にだけ送る・外す前に送る・送り直しと `login_end_failed`・受けたら送り手のノード ID で core に渡す・core から送らせない・画面の依頼が切れても続ける・共通ログインがオフなら失敗にしない・孤立化でこちらを切る・全体オフで停止と同じ | `backend/aurora-link/internal/edge/loginend_test.go` |
| つながりを切るとき（5.1）：送り手を家にする人のセッションだけを消す・鍵の違う依頼は断る・アカウントは残す | `aurora_db_test.go` の `TestHomeEndSessions` |
| 取り消し → 出し直し → 古い端末の更新で、新しいログインが残る（切るのは同じ許可のセッションだけ） | `aurora_db_test.go` の `TestRegrantKeepsNewSession`（PostgreSQL を使う。`AURORA_TEST_PG` があるとき） |
| edge・core の中継の条件（オフ・自動の相手・隔離・形の誤りの点数・トリップワイヤー） | `backend/aurora-link/internal/{protocol,edge,core}/login_test.go` |

Redis を使う試験の流し方（例）：`docker run -d --network host redis:7 redis-server --port 16379` を立て、
`AURORA_TEST_REDIS=127.0.0.1:16379 go test ./...`（`backend/auth/auth-worker`）。

### 9.2 2 台での試し方（2026-12-20 に deskmini で行ったこと）

- 鯖：開発環境 `:3002`（Atomosidea-dev）と P1（`:3003`。それまでの P1 は画面の無い edge・core だけだったので、同じノードのデータ
  （ノード ID・鍵）のまま Atomosidea 一式にした）。それまで自動の相手どうしだったので、両方で「残す」をしてから、ログイン共有をオンにした。
- API の通し試験（deskmini の `/home/orca/atomosidea-aurora/t/al_flow.py`）で確かめたこと：
  1. 自動の相手にはオンにできない（400）。両方オンで `homes` に出る。片方だけオフなら出ず、`start` は 403。
  2. P1 の一般ユーザーで dev に入る・dev の一般ユーザーで P1 に入る（コード → 許可 → `poll` でログイン）。JWT は `isAdmin=false`・`home` 付き、
     `/me` は `provider=aurora`。同じ人の 2 回目は同じアカウント。
  3. 管理者はコードを入れられない・許可できない（どちらの鯖でも 403）。
  4. 同じ Cookie での 2 回目の `poll` は 410、同じコードでの 2 回目の許可は 404。拒否すると `denied` が届く。
  5. 違うコード 5 回のあと 6 回目は 429、そのあいだは正しいコードも 429。期限（10 分）を過ぎたコードは 404、`poll` は 410。
  6. P1 で許可を取り消すと、dev のそのログインは次の更新で 401、アクセストークンもすぐ使えなくなる。
  7. dev でログイン共有をオフにすると、入っている人も次の更新で 401。オンに戻すと入れる。
  8. ほかの鯖のアカウントは表示名を変えられない（403）、ふつうのアカウントは「@」の入った名前に変えられない（400）。
  9. `start` を続けて押すと、接続元ごとの上限（10 分 10 回）で 429。
- 画面：Playwright で、ログイン画面（選ぶ・コード）・承認画面・管理画面・本人の一覧を 1280 px と 390 px で撮って確かめた。

まだ試していないこと：鍵を替えたとき（6.7）の画面での通し、ホーム鯖が 7 日届かないとき、自動公開の 3 台目、パスワードの変更での取り消し
（単体の動きは同じ `revokeAuroraGrants`）。

---

## 10. 調べて・作って分かったこと（調査メモ・設計のときとの違い）

- `users.email` は `NOT NULL`。`provider = 'aurora'` の行にも値が要るので、`provider_id` と同じ値を入れる（4.1）。
- 「停止中のユーザー」という状態は今は無い。`users.status` の値は `active`・`pending`・`deleted_data` だけで、管理者がアカウントを止める機能も無い。
  `isLoginAllowedStatus` は `active`・`pending` 以外を断るので、鯖B で止めるときは `suspended` を入れれば今のコードのまま断られる。
  鯖A が証明を出すのは `active` だけにする（`pending` は古い版の行のための値なので含めない）。
- 管理者かどうかを、多くのサービスは JWT の `isAdmin` で見ている（auth-service の管理者の操作だけが DB の `is_admin` を見る）。
  そのため鯖B は、このアカウントの JWT の `isAdmin` を必ず `false` にする（DB の値も読まない）ことが大事（4.2）。
- 表示名は profile-service が持ち、本人が自由に変えられる（`@` も使える）。なりすましを防ぐには profile-service にも手を入れる（4.3）。
- aurora-core は今、auth-service に届かない（`aurora-internal`・`aurora-site` だけ）。中継のために新しい網が要る（2.2）。
- 文書の図は ASCII だけで mermaid はまだ使っていない。シーケンスは GitHub で読めるよう mermaid にした。
- （作って分かったこと）コードのハッシュに鯖B のノード ID を入れられない。本人が鯖A にコードを打った時点では、どの鯖の要求か分からないため（3.4）。
- （作って分かったこと）`poll` を nginx のログインの厳しい枠（20/分）に入れると、2 秒ごとの `poll` が 40 秒で止まる。`start`・`approve` だけを入れた（3.2）。
- （作って分かったこと）更新（`refresh`）での確かめは鯖A へのネットワーク越しの依頼なので、セッションの行をロックする前に聞く（5 章）。
- （作って分かったこと）相手のオン・オフ（`remote_login`）は心拍で届くので、相手が切り替えてから最大 30 秒ほど、こちらの `homes` は前のまま。
  その間に `start` しても相手の edge が 403 で断るので、守りには影響しない。
- （見直しで分かったこと）古い版の相手（共通ログインを知らない）にログインの依頼を送ると、相手の edge が知らないパスとしてこちらの点数にする。
  鯖B の edge は、`login` を名乗った相手にだけ送るようにした（3.3）。
- （作って分かったこと）管理者がアカウントを止める機能・「まとめて止める」の表（`auth_aurora_home_blocks`）は設計の表に無かったので足した。

---

## 11. 入れなかったもの

今回の仮の実装に入れていないもの（必要になったら別の PR で）：

> ホーム鯖が無くなったときの設計（バックアップ・引っ越し・管理者による救済）は [AuroraLoginMove.md](AuroraLoginMove.md)。

- ホーム鯖の引っ越し（ホーム鯖を替えても前のアカウントを使い続ける）。
- 回復キー（ホーム鯖が無くなっても、ほかの鯖のアカウントに入れるようにする鍵）。
- ~~鯖が無くなったときの救済~~ → 作った（[AuroraLoginMove.md](AuroraLoginMove.md) 7 章）。ホーム鯖に 7 日届かなければ、鯖B の管理者が本人を確かめて、
  そのアカウントを鯖B のふつうのアカウント（ユーザー名とパスワード）に切り替えられる。
- 段階 5：作品・チームの投稿者の名前の横の「鯖A」の札。[AuroraLink.md](AuroraLink.md)・[Auth.md](Auth.md)・README の表への細かい書き足し
  （両文書からこの文書へのリンクはある）。
- 段階 6：心拍で本人の取り消しを知らせて 1 分以内に切る。今は最長 約 16 分（つながりを切るときは 5.1 でその場で切る）。
- ログインのあとの「鯖A の <表示名> としてログインしました」という専用の知らせ（6.3。ヘッダーの名前で分かる）。
- ログインしていない人が承認画面を開いたとき、ログインのあとに承認画面へ戻す（今はマイページに行くので、メニューから開き直す）。
- Google のアカウントでの確かめ直し（ログインから 10 分を過ぎたら、ログインし直しを求めるだけ）。

### 11.1 わかっていて、あとで直すもの（見直しで見つかったもの）

- コードの間違いの鯖全体の上限（1 時間 50 回、`AURORA_LOGIN_CODE_FAILS_PER_SITE`）は、アカウントを数個作れば埋められ、
  鯖A の全員の許可を 1 時間止められる。本人ごとの上限との組み合わせや、記録からの判断を、あとで考える。
- 鯖B の `start` はログインしていない人でも呼べるので、ホーム鯖ごとの待ちの上限（50、`AURORA_LOGIN_PENDING_PER_PEER`）を埋めて、
  そのホーム鯖からのログインを（待ちの要求が切れるまで）止められる。
- 鯖B は `start` のたびに相手のログインの鍵を取りに行く。相手の edge の上限（相手ごとに 1 秒 1 回・最大 10 回）にすぐ当たるので、
  控えた鍵があれば取りに行かないようにする。
- 自動の隔離で相手に知らせるあいだ（5.1）、トンネルを残しておくのは「その相手を外す（kick）をまだ呼ばない」ことに頼っている。
  待ちが最長 約 12 秒になったので、そのあいだにほかの道（別の隔離・設定の変更など）が kick を呼ぶと相手が先に外れ、知らせは届かない
  （`login_end_failed` が残り、相手の側は 7 日の扱い）。
