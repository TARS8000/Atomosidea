# ログインの仕組み（auth-service）

Atomosidea の自前のログイン（メールアドレス＋パスワード）、ログイン状態（セッション）、二段階認証、管理者の仮パスワードをまとめる。
実装は `backend/auth/auth-worker/`（`account.go`・`session.go`・`mfa.go`・`totp.go`・`main.go`）。各ファイルの先頭のコメントにも設計を書いてある。
画面は `frontend/src/pages/LoginPage.tsx`・`RegisterPage.tsx`・`SecuritySettingsPage.tsx`（`/settings/security`）、トークンの更新は `frontend/src/api/session.ts` と `context/AuthContext.tsx`。

## 全体の形

| 種類 | 置き場所 | 寿命 | 中身 |
|---|---|---|---|
| アクセストークン（JWT） | ブラウザの `localStorage['token']` | 15 分（`ACCESS_TOKEN_TTL_MINUTES`） | HS256。`sub` などのユーザー ID、`username`、`isAdmin`、`acctCreated`、`iat`、`exp`、`jti`、`sid`（セッション ID） |
| 更新用トークン | HttpOnly Cookie `atm_refresh`（`Path=/api/auth`、`SameSite=Strict`。`APP_URL` が https なら `Secure`） | 最後に使ってから 30 日（`REFRESH_TOKEN_TTL_DAYS`）。ログインから 90 日（`SESSION_MAX_DAYS`）で必ず切れる | `<セッション ID>.<乱数>`。DB には乱数の SHA-256 だけを置く |

- 各サービスは今までどおり JWT だけを見る（署名・`exp`・`jti`・Redis の `blocklist:<jti>`）。セッションの表（`auth_sessions`）を見るのは auth-service だけ。
- auth-service の `authMiddleware` は、加えて次を確かめる：`Authorization` は `Bearer ` で始まること、`exp` があること、`sid` があるなら文字列で、そのセッションがあって期限内であること。
- 2026-12 より前に出した 7 日のトークン（`sid` が無い）は、期限まで今までどおり使える。セッションの一覧には出ず、セッションを消しても止まらない（下の「分かっている制限」）。

### トークンの更新（`POST /api/auth/refresh`）

画面はアクセストークンが切れる少し前（有効期間の 1/4、最大 120 秒前）に、Cookie だけを付けて呼ぶ。更新のたびに更新用トークンを作り直す（ローテーション）。

| 届いた Cookie | 扱い |
|---|---|
| 今のトークン | 作り直して 200 |
| 1 つ前のトークン（作り直してから 60 秒以内） | もう一度作り直して 200。応答を受け取れなかった・タブ 2 つが同時に送った、とみなす |
| 1 つ前のトークン（60 秒より後） | 本物が 2 か所で使われている＝盗まれたとみなし、セッションを消して 401（そのセッションで出したアクセストークンも全部止める） |
| それ以外（でたらめ・もっと古い） | 401 だけ。セッションは消さない（セッション ID は JWT に入っていて秘密ではないので、消すと他人を好きにログアウトさせられる） |
| 同じセッションの更新が同時に来た | 後のほうは行ロックを待たずに 409。画面は少し待って送り直す |

- セッションを消すと、そのセッションで出したまだ有効なアクセストークンの `jti` を全部ブロックリストに入れる（`sess_jti:<セッション ID>` に控えてある）。ほかのサービスでもすぐ使えなくなる。
- 画面の動き（`api/session.ts`・`AuthContext.tsx`）：
  - 端末の時計がずれていても早すぎ・遅すぎにならないよう、JWT の `iat`（サーバーの時刻）との差を `localStorage['tokenClockSkewMs']` に覚えておく。
  - トークンを付けるのは、このサイトの `/api/...` へのリクエストだけ。作り直せず切れているトークンは付けない。
  - API が 401 を返したら、一度だけ作り直して送り直す。作り直せなければ「ログインの有効期限が切れました」のお知らせ（Snackbar）を出して `/login` へ。
  - 別のタブでログアウト・ログインしたら、`storage` イベントでこのタブも合わせる。

### ログインの流れ

1. `POST /api/auth/login` でメールアドレスとパスワードを送る。
2. 二段階認証が無ければ、セッションを作って `{token, must_change_password}` を返す（Cookie も付く）。
3. 二段階認証があれば `{mfa_required: true, mfa_token}` を返す。`mfa_token` は 5 分・5 回まで使える引換券。
   `POST /api/auth/login/mfa` に 6 桁のコードか予備コードを付けて送ると、2 と同じ形で返る。
   間違いの 401 には `retryable` が付く（`true` ならもう一度コードを入れられる、`false` ならパスワードからやり直し）。
4. `must_change_password` が true（管理者が出した仮パスワードのまま）なら、画面は `/settings/security?force=1` に移り、パスワードの変更を求める。

- ログインのメールアドレスは、登録の規則を厳しくする前のアカウントも入れるよう、NUL と壊れた UTF-8 だけを断る。
- 72 バイトより長いパスワードは、bcrypt が後ろを見ないので、違うものとして断る。
- Redis に届かず失敗の回数を確かめられないときは、ログインを受け付けない（503）。

Google ログインは今までどおり。`/login/success?code=...` のコード（60 秒・1 回限り）を `POST /api/auth/oauth/exchange` で交換したときに、セッションを作って Cookie を付ける。

### 登録

- 一般ユーザーのメール登録は `LOCAL_REGISTRATION_ENABLED=true` のときだけ受け付ける（既定は false）。画面は `GET /api/auth/config` を見て、登録の欄を出すか決める。
- 確認メールは送らない。メールアドレスの持ち主かどうかは確かめていない。
- 管理者コード（`ADMIN_REGISTRATION_CODE`）を付けた登録は、`LOCAL_REGISTRATION_ENABLED` に関係なく管理者アカウントになる（今までどおり）。
- 回数の上限：接続元 IP ごとに 1 時間 `REGISTER_LIMIT_PER_HOUR` 回（既定 10）、サイト全体で 1 時間 `REGISTER_GLOBAL_LIMIT_PER_HOUR` 回（既定 50）。超えたら 429。
  - 数えるのは形の正しい申し込みだけ（壊れたリクエストで、ほかの人の枠を使い切られないように）。
  - 管理者コードの照合は数えたあとにするので、管理者コードの総当たりも同じ上限で止まる。
  - Redis に届かず数えられないときは受け付けない（503）。
  - Tailscale のあいだは全員が同じ IP に見えるので、IP ごとの上限もサイト全体の上限として働く。
- 登録できたら、そのままログインした状態になる（セッションを作って `{token}` を返す）。
- メールアドレスは半角の英数字と記号だけ。ドメインは英小文字・数字・`-` の区切りを確かめる。見た目の似た文字（キリル文字の а など）や見えない文字のアドレスは断る。
- パスワードは 8 文字以上・72 バイトまで。メールアドレスと同じものは使えない。
- ユーザー名は 30 文字まで（管理者は省略するとメールアドレスの `@` より前）。制御文字・書式文字（ゼロ幅スペース、向きを変える U+202E、BOM など）・行区切り・私用領域の文字は使えない。

### 二段階認証（TOTP）

- メールアドレスとパスワードのアカウントだけが使える。Google でログインする人は Google の二段階認証を使う。
- 認証アプリ（Google Authenticator など）の 6 桁のコード。SHA-1・6 桁・30 秒。前後 30 秒のずれまで通す。同じ 30 秒の枠のコードは 2 回使えない。全角の数字やハイフンで入れても通る。
- 鍵は DB に AES-256-GCM で暗号化して置く。暗号化の鍵は `MFA_ENCRYPTION_KEY` から作る。追加データにユーザー ID を入れるので、暗号文を別のユーザーの行に写しても復号できない。
- 予備コードは 10 個（`xxxxx-xxxxx`。1 回ずつ使える）。DB には `MFA_ENCRYPTION_KEY` から作った鍵の HMAC-SHA256 だけを置く（DB だけが漏れても割り出せない）。
- **`MFA_ENCRYPTION_KEY` を替える・無くすと、6 桁のコードも予備コードも使えなくなる。**
- `MFA_ENCRYPTION_KEY` が空（または 32 文字未満）なら二段階認証は使えない。起動ログに `WARNING: MFA_ENCRYPTION_KEY is not set` が出る。
- 有効にすると、今の端末以外のセッションを全部消す（有効にする前に乗っ取られていたかもしれないため）。
- 外す・予備コードを作り直すには、パスワードと 6 桁のコード（または予備コード）が要る。
- コードの間違いは、ログインの失敗と同じく数える（`LOGIN_MAX_FAILURES` 回で `LOGIN_LOCKOUT_MINUTES` 分ロック）。

### パスワードの変更・ログイン中の端末

- `/settings/security`（プロフィール編集の下のボタンから開く）で、パスワードの変更・二段階認証・ログイン中の端末の一覧ができる。
- パスワードを変えると、今の端末以外のセッションを全部消す。同時に 2 回変えようとしたら、後のほうは 409。
- 今のパスワードや、確認し直しのときのコードが違うと 400 を返す（401 にすると、画面が「ログインが切れた」とみなして送り直してしまうため）。
- 端末の一覧から 1 つずつ、または「この端末以外」をまとめてログアウトさせられる。
- 管理者には、同じ画面に「仮パスワードの発行（管理者）」の欄がある。

### テーブル（auth-db）

auth-worker が起動のたびに `CREATE TABLE IF NOT EXISTS` で作る（`init.sql` には無い）。`users` は DB のスーパーユーザーの持ち物でアプリのロールからは ALTER できないので、列を足さずに `user_id` で結ぶ別のテーブルにしている。外部キーも張れないので、アカウント削除のときに auth-worker が行を消す。

| テーブル | 内容 |
|---|---|
| `auth_sessions` | セッション。更新用トークンのハッシュ（今と 1 つ前）、最後に出したアクセストークンの `jti`、期限、User-Agent。切れたものは 1 時間ごとに消す |
| `auth_mfa` | 二段階認証の鍵（暗号化したもの）と、最後に使った 30 秒の枠 |
| `auth_recovery_codes` | 予備コードの HMAC と使った日時 |
| `auth_password_state` | 仮パスワードのままか（`must_change`）と、変えた日時 |

### Redis のキー

Redis への接続・読み書きのタイムアウトは 2 秒。

| キー | 内容 |
|---|---|
| `blocklist:<jti>` | 使えなくしたアクセストークン（期限まで） |
| `sess_jti:<セッション ID>` | そのセッションで出したアクセストークンの `jti` の控え（セッションを消すときに全部ブロックリストへ） |
| `login_fail:<ハッシュ>` | アカウントごとのログイン失敗の数（ロック） |
| `register_rate:all`、`register_rate:<ハッシュ>` | サイト全体の登録の数、IP ごとの登録の数（1 時間） |
| `mfa_setup:<ユーザー ID>` | 有効にする前の二段階認証の鍵（10 分） |
| `mfa_challenge:<ハッシュ>` | ログインの 2 段目の引換券（5 分）と、その試行回数（`:tries`） |
| `oauth_code:<code>` | Google ログインのワンタイムコード（60 秒） |

## エンドポイント（`/api/auth`）

「認証」が JWT のものは `Authorization: Bearer <token>` が要る。Cookie は `atm_refresh`。リクエストの本文は 64KiB まで。

| メソッド | パス | 認証 | リクエスト | レスポンス |
|---|---|---|---|---|
| GET | `/config` | — | — | `{"local_registration", "google_login", "mfa_available"}` |
| POST | `/register` | —（管理者は管理者コード） | `{"email", "password", "username", "adminCode"?}` | 201 `{"token", "must_change_password", "userID"}` + Cookie / 400 / 403（登録を受け付けていない・コード違い）/ 409 / 429 / 503 |
| POST | `/login` | — | `{"email", "password"}` | 200 `{"token", "must_change_password"}` + Cookie、または 200 `{"mfa_required": true, "mfa_token"}` / 401 / 403（無効なアカウント）/ 429（ロック中）/ 503 |
| POST | `/login/mfa` | — | `{"mfa_token", "code"}` | 200 `{"token", "must_change_password", "used_recovery_code"}` + Cookie / 401 `{"error", "retryable"}` / 429 |
| POST | `/refresh` | Cookie | — | 200 `{"token", "must_change_password"}` + 新しい Cookie / 401（ログインし直し）/ 409（同じセッションの更新が同時に来た。少し待って送り直す） |
| POST | `/logout` | Cookie（あれば JWT も） | — | 200。Cookie のセッションを消し、JWT が正しければその `jti` もブロックリストへ。トークンが切れていてもできる |
| POST | `/oauth/exchange` | — | `{"code"}` | 200 `{"token", "must_change_password"}` + Cookie / 400 / 401 |
| GET | `/google/login`、`/google/callback` | — | — | 今までどおり（Google の認証情報があるときだけ） |
| GET | `/me` | JWT | — | 今までどおり |
| DELETE | `/me` | JWT | — | 今までどおり。セッション・二段階認証・予備コード・パスワードの状態の行も消す |
| POST | `/password` | JWT | `{"current_password", "new_password"}` | 200 `{"message", "revoked_sessions"}` / 400（今のパスワードが違う、など）/ 409（同時に変えられた）/ 429 |
| GET | `/mfa` | JWT | — | `{"available", "enabled", "recovery_codes_left", "provider", "email", "must_change_password"}` |
| POST | `/mfa/setup` | JWT | — | `{"secret", "otpauth_uri", "expires_in"}`（まだ有効にしない）/ 409（もう有効）/ 503（鍵が未設定） |
| POST | `/mfa/enable` | JWT | `{"password", "code"}` | `{"enabled": true, "recovery_codes": [...], "revoked_sessions"}`（予備コードはこの 1 回しか見せない。ほかの端末はログアウト） |
| POST | `/mfa/disable` | JWT | `{"password", "code"}` | `{"enabled": false}` / 400（パスワードかコードが違う） |
| POST | `/mfa/recovery-codes` | JWT | `{"password", "code"}` | `{"recovery_codes": [...]}`（前の予備コードは使えなくなる）/ 400 |
| GET | `/sessions` | JWT | — | `{"sessions": [{"id", "created_at", "last_used_at", "user_agent", "current"}]}` |
| DELETE | `/sessions/:id` | JWT | — | `{"revoked"}` / 404 |
| POST | `/sessions/revoke-others` | JWT | — | `{"revoked"}`（`sid` の無い古いトークンから呼ぶと全部消える） |
| POST | `/admin/temp-password` | JWT（管理者。DB の `is_admin` で確かめる） | `{"email", "reset_mfa", "admin_password", "admin_code"?}` | `{"temp_password", "mfa_reset"}` / 400（管理者本人の確認に失敗）/ 403（管理者でない・相手が管理者・Google の管理者で再ログインが要る）/ 404（そのメールのアカウントが無い） |

- `/admin/temp-password` は、乗っ取られた管理者のログインで使われないよう、管理者本人を確かめ直す。
  メール登録の管理者は自分のパスワード（`admin_password`）、二段階認証があれば 6 桁のコードか予備コード（`admin_code`）も要る。
  Google の管理者は、その端末で 10 分以内にログインし直していること（でなければ 403 `reauth_required`）。
- 管理者のアカウントには仮パスワードを出せない（管理者どうしで乗っ取りが広がらないように）。管理者は下の「管理者自身が忘れたとき」のとおり DB で直す。

nginx は `/api/auth/login`・`/login/mfa`・`/register`・`/oauth/exchange` を、回数の厳しい location（IP ごとに 20/分）に入れている（[DoS.md](DoS.md)）。

## 環境変数

`.env` に書く。書かなければ `docker-compose.yml` の既定値。auth-service の `environment:` で渡している。

| 変数 | 既定 | 内容 |
|---|---|---|
| `LOCAL_REGISTRATION_ENABLED` | `false` | `true` で一般ユーザーのメール登録を受け付ける |
| `REGISTER_LIMIT_PER_HOUR` | `10` | IP ごとの 1 時間あたりの登録数 |
| `REGISTER_GLOBAL_LIMIT_PER_HOUR` | `50` | サイト全体の 1 時間あたりの登録数 |
| `MFA_ENCRYPTION_KEY` | 空 | 二段階認証の鍵の暗号化と予備コードの HMAC に使う鍵。32 文字以上のランダムな値。空なら二段階認証は使えない。**替えると今の二段階認証の設定と予備コードが全部使えなくなる** |
| `ACCESS_TOKEN_TTL_MINUTES` | `15` | アクセストークンの寿命（分。最大 1440） |
| `REFRESH_TOKEN_TTL_DAYS` | `30` | 更新用 Cookie の寿命（最後に使ってからの日数） |
| `SESSION_MAX_DAYS` | `90` | ログインしてからの最長日数（使い続けていても切れる） |
| `LOGIN_MAX_FAILURES` / `LOGIN_LOCKOUT_MINUTES` | `10` / `15` | ログイン（2 段目・今のパスワードの確認を含む）の失敗がこの回数続いたら、その分だけロック |

`MFA_ENCRYPTION_KEY` は `secret-check` も見る。入れるなら 32 文字未満だと何も起動しない。`setup.bat` と README の `.env` を作るコマンドは、ほかの秘密値と同じくランダムな値を入れる。

## 運用

### 切り替えるとき（デプロイ）

古い 7 日のトークン（`sid` 無し）は、セッションを消しても止まらない。このリリースを入れるときに `JWT_SECRET` を替えて、全員にログインし直してもらうのがよい（README の「秘密値を替える」）。替えなければ、古いトークンは出してから 7 日で切れる。

### メール登録を始める・止める

1. `.env` に `LOCAL_REGISTRATION_ENABLED=true` を書く（止めるなら `false`）。
2. `docker compose up -d`（変わった auth-service だけ作り直される）。
3. 起動ログに `INFO: local (email + password) registration is enabled for everyone.` が出る。新規登録の画面にメールアドレスの欄が出る。

止めても、もう作ったアカウントはそのまま使える。サイト全体の上限に届くと、auth-service のログに `WARN: site-wide registration limit reached` が出る。

### 今ある環境に `MFA_ENCRYPTION_KEY` を入れる

1. ランダムな値を作る：`openssl rand -hex 32`（64 文字）。
2. `.env` に `MFA_ENCRYPTION_KEY=<その値>` を書く。**`.env` のバックアップにも入れておく**（無くすと下の「鍵を無くしたとき」になる）。
3. `docker compose up -d`（`secret-check` と auth-service が作り直される）。
4. auth-service の起動ログに `WARNING: MFA_ENCRYPTION_KEY is not set` が出ていないことを確かめる。

一度入れたら替えない。替えると、二段階認証を有効にしている人は 6 桁のコードでも予備コードでもログインできなくなる。

### 「パスワードを忘れた」と言われたとき

メールでの再設定は無い。管理者が仮パスワードを出す。

1. 本人であることを、メール以外の方法（顔を知っている・Discord など）で確かめる。
2. 管理者でログインし、`/settings/security` の「仮パスワードの発行（管理者）」にその人のメールアドレスと、自分（管理者）のパスワード（二段階認証があれば自分のコードも）を入れて出す。
   Google でログインしている管理者は、いったんログアウトしてログインし直してから 10 分以内に行う。
3. 出た仮パスワード（14 文字）を本人に直接渡す。画面にはこの 1 回しか出ない。
4. その人のログインは全部切れ、ログイン失敗のロックも消える。本人が仮パスワードでログインすると、パスワードの変更を求められる。

Google でログインする人のパスワードは Google 側の話なので、ここでは扱えない。

### 「スマホをなくした」と言われたとき

- 予備コードを持っていれば、本人がログインの 2 段目に予備コードを入れて入れる。入ったら `/settings/security` で二段階認証を外すか、予備コードを作り直す。
- 予備コードも無ければ、上と同じく本人を確かめてから、「二段階認証も外す」に印を付けて仮パスワードを出す（API なら `"reset_mfa": true`）。本人はログインしてパスワードを替え、必要なら二段階認証を設定し直す。

### 管理者自身が忘れたとき・スマホをなくしたとき

管理者のアカウントには仮パスワードを出せないので、DB で直す。

```sh
# 1. 新しいパスワードの bcrypt ハッシュを作る（入力したパスワードは表示されない。出力の "x:" より後ろがハッシュ）
docker run --rm -it httpd:2.4-alpine htpasswd -nBC 10 x
# 2. auth-db に入る（<POSTGRES_USER> は .env の POSTGRES_USER）
docker exec -it atmosidea-auth-db psql -U <POSTGRES_USER> -d auth_db
```

```sql
-- パスワードを替え、次のログインで変更を求め、ログインを全部切る（<...> を埋める）
UPDATE users SET password_hash = '<ハッシュ>' WHERE email = '<管理者のメール>' AND provider = 'local';
INSERT INTO auth_password_state (user_id, must_change) SELECT id, TRUE FROM users WHERE email = '<管理者のメール>' AND provider = 'local'
  ON CONFLICT (user_id) DO UPDATE SET must_change = TRUE, changed_at = now();
DELETE FROM auth_sessions WHERE user_id = (SELECT id FROM users WHERE email = '<管理者のメール>' AND provider = 'local');
-- スマホをなくしたなら、二段階認証も外す
DELETE FROM auth_mfa WHERE user_id = (SELECT id FROM users WHERE email = '<管理者のメール>' AND provider = 'local');
DELETE FROM auth_recovery_codes WHERE user_id = (SELECT id FROM users WHERE email = '<管理者のメール>' AND provider = 'local');
```

`htpasswd` のハッシュ（`$2y$`）は Go の bcrypt でも読める。DB で消したセッションのアクセストークンはブロックリストに入らないので、最長 15 分残る。

### `MFA_ENCRYPTION_KEY` を無くしたとき・替えてしまったとき

DB の二段階認証の鍵も予備コードも確かめられなくなる。二段階認証を有効にしている人はログインできない（2 段目が失敗する）。
二段階認証を有効にしている管理者は、本人の確認し直しができないので仮パスワードも出せない。

1. 新しい鍵を入れて `docker compose up -d`。
2. 全員の二段階認証を外す（全員が設定し直しになる）。

```sh
docker exec atmosidea-auth-db psql -U <POSTGRES_USER> -d auth_db -c "DELETE FROM auth_mfa; DELETE FROM auth_recovery_codes;"
```

3. 二段階認証を使っていた人に、設定し直してもらう。

人数が少なければ、先に管理者自身の行だけを SQL で消し、ほかの人には「二段階認証も外す」を付けた仮パスワードを出してもよい。

### 全員をログアウトさせる

- セッションだけなら：`DELETE FROM auth_sessions;`（SQL で消すとブロックリストには入らないので、アクセストークンは最長 15 分残る）。
- すぐに全部を切るなら `JWT_SECRET` を替える（README の「秘密値を替える」）。古い 7 日のトークンもこれで止まる。

## セキュリティの注意と、分かっている制限

- **メールアドレスを確かめていない。** 他人のメールアドレスでも登録できる（その人は同じアドレスで登録できなくなる）。作って `NEW_ACCOUNT_DAYS` 日未満のアカウントのアップロード制限（[DoS.md](DoS.md)）と、登録の回数の上限で抑えている。
- **Tailscale のあいだは IP で人を区別できない。** deskmini が送信元を書き換えるので全員が `172.16.2.1` に見え、IP ごとの登録の上限はサイト全体の上限になる（だれかが 10 回登録すると、1 時間ほかの人も登録できない）。
  nginx は `CF-Connecting-IP` を信じない設定なので、このヘッダーで IP を偽ることはできない。Cloudflare を前に置いたら、下の「これからやること」のとおり有効にする。
- **古い 7 日のトークン（`sid` 無し）は止められない。** セッションを消しても、パスワードを変えても、期限まで使える（ログアウトしたときのブロックリストだけが効く）。デプロイのときに `JWT_SECRET` を替えるのがよい。
- **ログアウトのときに Redis に届かないと、ブロックリストに入らない。** セッションは消えるので更新はできないが、そのアクセストークンはほかのサービスで期限（最長 15 分）まで通る。
- **仮パスワードの「変更を求める」は画面だけ。** API は仮パスワードのままでも使える。仮パスワードは管理者から本人に直接渡すこと。
- **`DELETE /api/auth/me`（アカウント削除）は確認し直しが無い。** ログイン中のトークンだけで消せる（前からの動き）。
- **JWT の `sid` を見るのは auth-service だけ。** ほかのサービスはブロックリストだけを見るので、セッションを消したときはそのセッションのトークンを全部ブロックリストに入れている。`sid` は JWT を開けば読めるが、Cookie の乱数が無ければ何もできない。
- **http のあいだは Cookie に `Secure` が付かない。** `APP_URL` が https になれば付く。Tailscale の中なら通信は暗号化されている。
- **ユーザーのサイト（サブドメイン）は同じサイト扱い。** `SameSite=Strict` でも、`<id>.<ドメイン>` のページから `/api/auth/refresh`・`/logout` を送らせることはできる（Cookie とトークンは読めないので、できるのはログアウトさせる程度）。
- Redis に届かないときは、登録とログインを受け付けない（503）。総当たりや大量登録を止められないため。
- 二段階認証の鍵は 1 つ（`MFA_ENCRYPTION_KEY`）だけで、鍵を替える手順（作り直し）は無い。
- パスワードの照合は bcrypt。アカウントが無いときもダミーのハッシュと照合して、かかる時間を揃えている。
- メールの送信はしない。自宅の回線は外向きの 25 番ポートが塞がれているため。

## これからやること

- **メールの送信**：無料の中継サービス（SMTP リレー）を使って、登録の確認とパスワードの再設定をメールでできるようにする。そうなったら管理者の仮パスワードは予備の手段にする。
- **パスキー（WebAuthn）**：https のドメインが要る。Cloudflare を前に置いて（[DoS.md](DoS.md) の「Cloudflare を前に置くとき」）https になってから入れる。
- **Cloudflare にしたら**：
  - `frontend/nginx.conf` で、cloudflared（固定 IP にする）からのリクエストに限って `CF-Connecting-IP` を接続元として使う。プライベート IP をまとめて書くと、だれでもヘッダーで IP を偽れるので、cloudflared の IP だけを書く。
    ```nginx
    real_ip_header CF-Connecting-IP;
    set_real_ip_from <cloudflared の IP>;
    ```
  - IP ごとの登録の上限（`REGISTER_LIMIT_PER_HOUR`）が 1 人ずつの値として働くようになるので見直す。
  - Cookie に `Secure` が付くことを確かめる。
