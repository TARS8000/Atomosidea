# ログインの仕組み（auth-service）

Atomosidea の自前のログイン（ユーザー名＋パスワード）、ログイン状態（セッション）、二段階認証、管理者の仮パスワードをまとめる。
メールアドレスは集めないし、使わない（2026-12 より前の古いアカウントだけは例外。下の「ユーザー名（ログイン ID）と表示名」）。
実装は `backend/auth/auth-worker/`（`account.go`・`session.go`・`mfa.go`・`totp.go`・`main.go`）。各ファイルの先頭のコメントにも設計を書いてある。
画面は `frontend/src/views/LoginPage.tsx`・`RegisterPage.tsx`・`SecuritySettingsPage.tsx`（`/settings/security`）、トークンの更新は `frontend/src/api/session.ts` と `context/AuthContext.tsx`。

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

1. `POST /api/auth/login` でユーザー名とパスワードを送る（`{"username", "password"}`。古い画面のため `"email"` のキーでも受け付ける）。
2. 二段階認証が無ければ、セッションを作って `{token, must_change_password}` を返す（Cookie も付く）。
3. 二段階認証があれば `{mfa_required: true, mfa_token}` を返す。`mfa_token` は 5 分・5 回まで使える引換券。
   `POST /api/auth/login/mfa` に 6 桁のコードか予備コードを付けて送ると、2 と同じ形で返る。
   間違いの 401 には `retryable` が付く（`true` ならもう一度コードを入れられる、`false` ならパスワードからやり直し）。
4. `must_change_password` が true（管理者が出した仮パスワードのまま）なら、画面は `/settings/security?force=1` に移り、パスワードの変更を求める。

- 入れた名前は前後の空白を取って小文字にしてから探す（大文字・小文字は区別しない）。
- ログインでは、登録のときのユーザー名の規則は当てない。古いアカウント（メールアドレスで登録した人）も入れるよう、NUL と壊れた UTF-8 だけを断る。古いアカウントの人は、ユーザー名の欄にメールアドレスを入れる。
- 72 バイトより長いパスワードは、bcrypt が後ろを見ないので、違うものとして断る。
- Redis に届かず失敗の回数を確かめられないときは、ログインを受け付けない（503）。

Google ログインは今までどおり。`/login/success?code=...` のコード（60 秒・1 回限り）を `POST /api/auth/oauth/exchange` で交換したときに、セッションを作って Cookie を付ける。

### 登録

- `POST /api/auth/register` に `{"username", "password", "display_name"?, "adminCode"?}` を送る。メールアドレスは聞かない。
- 一般ユーザーのユーザー名での登録は `LOCAL_REGISTRATION_ENABLED=true` のときだけ受け付ける（既定は false）。画面は `GET /api/auth/config` を見て、登録の欄を出すか決める。
- 管理者コード（`ADMIN_REGISTRATION_CODE`）を付けた登録は、`LOCAL_REGISTRATION_ENABLED` に関係なく管理者アカウントになる（今までどおり）。
- アカウントをあとから管理者にする API は無い（`UPDATE ... SET is_admin` はコードのどこにも無い）。将来作るときは、救済したアカウント（`auth_aurora_rescues` に行がある）と、ほかの鯖のアカウント（`provider = 'aurora'`）を断ること（[AuroraLoginMove.md](AuroraLoginMove.md) 7.5）。
- 回数の上限：接続元 IP ごとに 1 時間 `REGISTER_LIMIT_PER_HOUR` 回（既定 10）、サイト全体で 1 時間 `REGISTER_GLOBAL_LIMIT_PER_HOUR` 回（既定 50）。超えたら 429。
  - 数えるのは形の正しい申し込みだけ（壊れたリクエストで、ほかの人の枠を使い切られないように）。
  - 管理者コードの照合は数えたあとにするので、管理者コードの総当たりも同じ上限で止まる。
  - Redis に届かず数えられないときは受け付けない（503）。
  - Tailscale のあいだは全員が同じ IP に見えるので、IP ごとの上限もサイト全体の上限として働く。
- 登録できたら、そのままログインした状態になる（セッションを作って `{token}` を返す）。
- ユーザー名の規則は下の「ユーザー名（ログイン ID）と表示名」。同じユーザー名がもうあれば 409「このユーザー名はもう使われています。別の名前にしてください。」。
- パスワードは 8 文字以上・72 バイトまで。ユーザー名と同じもの（大文字・小文字の違いだけのものも）は使えない。

### ユーザー名（ログイン ID）と表示名

ローカルのアカウントには、名前が 2 つある。

| | ユーザー名（ログイン ID） | 表示名 |
|---|---|---|
| 使い道 | ログインに使う。ほかの人には見せない | 画面に出す名前 |
| 文字 | 半角の英字・数字・`_` だけ。3〜20 文字 | 30 文字まで。日本語も使える |
| 大文字・小文字 | 区別しない（小文字にそろえて保存する） | そのまま |
| あとで変えられるか | 変えられない | プロフィールの画面で変えられる（変わるのは profile-service のほう。auth-db の `users.username` と JWT の `username` は登録のときのまま） |
| 置き場所 | auth-db の `users.email` の列（下の注意） | auth-db の `users.username` と、profile-service のプロフィールの名前 |

- 表示名は登録のときに `display_name` で決める（任意）。省略したらユーザー名と同じになる。制御文字・書式文字（ゼロ幅スペース、向きを変える U+202E、BOM など）・行区切り・私用領域の文字は使えない。
- 次のユーザー名は、運営や管理者になりすませないよう、管理者コードを付けた登録でしか使えない（`account.go` の `reservedLoginIDs`）。

  `admin`、`administrator`、`root`、`system`、`support`、`staff`、`official`、`moderator`、`operator`、`owner`、`atomosidea`、`security`、`help`、`info`、`api`、`null`、`undefined`、`anonymous`、`guest`

- 見た目の似た文字（キリル文字の а など）や見えない文字でのなりすましは、使える文字を半角の英数字と `_` に絞ることで防ぐ。運営らしい名前は上の予約名で防ぐ。

#### ユーザー名を `users.email` の列に入れている理由（わざとそうしている）

- `users` は DB のスーパーユーザーの持ち物で、アプリのロールからは ALTER できない。ユーザー名の列を足せないので、メールアドレスを入れなくなった `email` の列を使っている。
- 入れるのは `provider='local'` の行だけ。Google のアカウントの行の `email` は、今までどおり Google のメールアドレス。
- 今ある `UNIQUE(provider, email)` が、そのままユーザー名の重複を防ぐ。登録は `ON CONFLICT DO NOTHING` で入れ、入らなければ 409 を返す。
- ユーザー名には `@` が入らないので、古いアカウントのメールアドレスとはぶつからない。
- **このコードを直す人へ：`provider='local'` の行の `email` は「メールアドレス」ではなく「ログイン ID」。** 新しいアカウントではメールアドレスではないので、メールを送る・アドレスとして形を確かめる・画面に「メールアドレス」として出す、といった使い方をしない。`GET /api/auth/me` はこの列を `login_id` として返し、`@` を含むときだけ `email` にも入れる。
- 削除したアカウントの名前の扱い：Google のアカウントは削除しても行が残る（`status = 'deleted_data'`）。ローカルのアカウントは `DELETE /api/auth/me` で行ごと消えるが、そのユーザー名は `auth_retired_login_ids` に控える（`account.go` の `deleteLocalUser`）ので、**あとから別の人が同じ名前で登録することはできない**（なりすまし防止。登録は 409 になる）。以前のメールアドレスのアカウントは、メールアドレスを残さないよう控えない（"@" を含む名前は新しく登録できないので問題ない）。控えた名前を解放したいときは、DB で `DELETE FROM auth_retired_login_ids WHERE login_id = '<名前>'` を流す。

#### 古いアカウント（2026-12 より前にメールアドレスで登録した人）

- `users.email` の列にメールアドレスが入ったまま。ログインの画面で、ユーザー名の欄にそのメールアドレスを入れてログインする。
- ログインは登録の規則を当てないので、そのまま入れる。仮パスワードの発行も、そのメールアドレスで相手を指定する。
- ユーザー名に変える手順は無い（ユーザー名は変えられないため）。

### 二段階認証（TOTP）

- ユーザー名とパスワードのアカウント（古いメールアドレスのアカウントも）だけが使える。Google でログインする人は Google の二段階認証を使う。
- 認証アプリに出るアカウント名は `Atomosidea:<ログイン ID>`（ユーザー名。古いアカウントはメールアドレス）。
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
同じ理由で、ユーザー名は `users.email` の列に入れている（`provider='local'` の行の `email` はログイン ID。上の「ユーザー名を `users.email` の列に入れている理由」）。

| テーブル | 内容 |
|---|---|
| `auth_sessions` | セッション。更新用トークンのハッシュ（今と 1 つ前）、最後に出したアクセストークンの `jti`、期限、User-Agent。切れたものは 1 時間ごとに消す |
| `auth_mfa` | 二段階認証の鍵（暗号化したもの）と、最後に使った 30 秒の枠 |
| `auth_recovery_codes` | 予備コードの HMAC と使った日時 |
| `auth_password_state` | 仮パスワードのままか（`must_change`）と、変えた日時 |
| `auth_retired_login_ids` | 削除したローカルのアカウントのユーザー名（同じ名前で登録させない） |
| `site_backups` | バックアップを取った・戻せるか確かめた記録（`kind` が `backup`・`check`、ノード ID、ログインの鍵の指紋、範囲、大きさ、コミット、ファイル名）。`backup.sh`・`restore.sh --check` が書き、auth-service は読むだけ（下の「バックアップ」） |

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
| GET | `/config` | — | — | `{"local_registration", "google_login", "mfa_available", ...}`（`local_registration` は `LOCAL_LOGIN_MODE=admin_only` なら常に false） |
| POST | `/register` | —（管理者は管理者コード） | `{"username", "password", "display_name"?, "adminCode"?}`（`username` はログイン用。`display_name` は省略するとユーザー名） | 201 `{"token", "must_change_password", "userID"}` + Cookie / 400（ユーザー名・パスワード・表示名の規則に合わない、予約名）/ 403（登録を受け付けていない・コード違い）/ 409（そのユーザー名はもう使われている）/ 429 / 503 |
| POST | `/login` | — | `{"username", "password"}`（古いアカウントは `username` にメールアドレス。`"email"` のキーでも受け付ける） | 200 `{"token", "must_change_password"}` + Cookie、または 200 `{"mfa_required": true, "mfa_token"}` / 401 / 403（無効なアカウント）/ 429（ロック中）/ 503 |
| POST | `/login/mfa` | — | `{"mfa_token", "code"}` | 200 `{"token", "must_change_password", "used_recovery_code"}` + Cookie / 401 `{"error", "retryable"}` / 429 |
| POST | `/refresh` | Cookie | — | 200 `{"token", "must_change_password"}` + 新しい Cookie / 401（ログインし直し）/ 409（同じセッションの更新が同時に来た。少し待って送り直す） |
| POST | `/logout` | Cookie（あれば JWT も） | — | 200。Cookie のセッションを消し、JWT が正しければその `jti` もブロックリストへ。トークンが切れていてもできる |
| POST | `/oauth/exchange` | — | `{"code"}` | 200 `{"token", "must_change_password"}` + Cookie / 400 / 401 |
| GET | `/google/login`、`/google/callback` | — | — | 今までどおり（Google の認証情報があるときだけ） |
| GET | `/me` | JWT | — | `{"id", "email", "login_id", "username", "provider", "isAdmin", "status"}`。`login_id` はローカルのアカウントのログイン ID（Google は `""`）。`email` は Google のアカウントと古いアカウントだけ本物のアドレスで、新しいローカルのアカウントは `""`。`username` は表示名（auth-db のもの）。`aurora_move` は引っ越しの帯の知らせ（`moving_out`・`home_moving`・`relinked`。[AuroraLoginMove.md](AuroraLoginMove.md) 4.5・4.8） |
| DELETE | `/me` | JWT | — | 今までどおり。セッション・二段階認証・予備コード・パスワードの状態の行も消す |
| POST | `/password` | JWT | `{"current_password", "new_password"}` | 200 `{"message", "revoked_sessions"}` / 400（今のパスワードが違う、など）/ 409（同時に変えられた）/ 429 |
| GET | `/mfa` | JWT | — | `{"available", "enabled", "recovery_codes_left", "provider", "login_id", "must_change_password"}`（`login_id` は画面がパスワード管理アプリに渡すため。以前の `email` は無くなった） |
| POST | `/mfa/setup` | JWT | — | `{"secret", "otpauth_uri", "expires_in"}`（まだ有効にしない）/ 409（もう有効）/ 503（鍵が未設定） |
| POST | `/mfa/enable` | JWT | `{"password", "code"}` | `{"enabled": true, "recovery_codes": [...], "revoked_sessions"}`（予備コードはこの 1 回しか見せない。ほかの端末はログアウト） |
| POST | `/mfa/disable` | JWT | `{"password", "code"}` | `{"enabled": false}` / 400（パスワードかコードが違う） |
| POST | `/mfa/recovery-codes` | JWT | `{"password", "code"}` | `{"recovery_codes": [...]}`（前の予備コードは使えなくなる）/ 400 |
| GET | `/sessions` | JWT | — | `{"sessions": [{"id", "created_at", "last_used_at", "user_agent", "current"}]}` |
| DELETE | `/sessions/:id` | JWT | — | `{"revoked"}` / 404 |
| POST | `/sessions/revoke-others` | JWT | — | `{"revoked"}`（`sid` の無い古いトークンから呼ぶと全部消える） |
| POST | `/admin/temp-password` | JWT（管理者。DB の `is_admin` で確かめる） | `{"username", "reset_mfa", "admin_password", "admin_code"?}`（`username` は相手のユーザー名。古いアカウントはメールアドレス。`"email"` のキーでも受け付ける） | `{"temp_password", "mfa_reset"}` / 400（相手の名前が空・管理者本人の確認に失敗・相手が削除済み）/ 403（管理者でない・相手が管理者・Google の管理者で再ログインが要る）/ 404（そのユーザー名のローカルのアカウントが無い） |

| GET | `/admin/backup` | JWT（管理者） | — | `{"home", "node_id", "kid", "last_at", "last_scope", "last_bytes", "last_file", "last_node_id_ok", "last_kid_ok", "current_ok", "last_check_at", "warn", "notices": [{"code", "level", "days"}], "warn_days", "alert_days", "check_days", "blocks_approve"}`。`warn` は `""`・`warn`（黄）・`alert`（赤）。`code` は `none`・`key_changed`・`old`・`no_check`（[AuroraLoginMove.md](AuroraLoginMove.md) 3.6） |
| POST | `/admin/aurora/accounts/:id/rescue` | JWT（管理者） | `{"login_id", "note", "confirm_name", "admin_password", "admin_code"?}` | `{"temp_password", "login_id", "username", "warning"?}` / 400（ユーザー名の形・もう使われている・メモが空・表示名の打ち込みが違う・管理者本人の確認に失敗）/ 403（管理者でない・条件を満たさない：ホーム鯖に 7 日届いていない、でない・管理者・止めている・引っ越した人で、引っ越し先がログイン共有の相手にいる）/ 404 / 409（同時に替えた）。ほかの鯖のアカウントを、この鯖のふつうのアカウントに切り替える（救済。[AuroraLoginMove.md](AuroraLoginMove.md) 7 章）。`users` は ALTER せず UPDATE する。`is_admin` は触らない |
| GET | `/aurora/move` | JWT | — | 引っ越しの状態（[AuroraLoginMove.md](AuroraLoginMove.md) 4 章）：`{"enabled", "delay_hours", "sources", "unavailable"?, "out"?, "in"?, "can_start", "start_problem"?}`。`out` はこの鯖からの引っ越し（`waiting`・`done`）、`in` はこの鯖への引っ越し（`requested`・`waiting`・`done`・`denied`・`expired`・`cancelled`・`failed`。許可していた鯖とのつながり `peers`） |
| POST | `/aurora/move/start` | JWT | `{"from"}`（引っ越し元のノード ID） | `{"code", "expires_in", "from_name", "from_node_id_display", "from_url"?}` / 403（管理者・ほかの鯖のアカウント・もう受けた・予約中・相手が引っ越しに対応していない）/ 409 / 429 / 502 |
| POST | `/aurora/move/poll` | JWT | — | `{"state"}`（`pending`・`denied`・`waiting`＝予約された）/ 410（期限切れ・要求が無い） |
| POST | `/aurora/move/in/cancel` | JWT | — | 204。許可を待っている要求を取り下げる / 409（予約のあとは引っ越し元で取り消す） |
| POST | `/aurora/move/out/cancel` | JWT | — | 204。この鯖からの予約中の引っ越しを取り消す（確かめ直しは要らない）/ 404 |
| POST | `/aurora/relinked/seen` | JWT | — | 204。付け替えの知らせを閉じた |
| GET | `/admin/aurora/moves` | JWT（管理者） | — | `{"moves": [{"id", "user_id", "username", "to_name", "to_node_id_display", "requested_at", "effective_at", "state", "cancelled_at", "cancelled_by", "done_at", "fetched_at"}], "delay_hours"}`（この鯖からの引っ越し。予約中が先、新しい順 200 件） |
| POST | `/admin/aurora/moves/:id/cancel` | JWT（管理者） | — | 204。本人から連絡を受けて予約を取り消す / 404（もう決まった・取り消した） |

- `/admin/temp-password` は、乗っ取られた管理者のログインで使われないよう、管理者本人を確かめ直す。
  ユーザー名で登録した管理者は自分のパスワード（`admin_password`）、二段階認証があれば 6 桁のコードか予備コード（`admin_code`）も要る。
  Google の管理者は、その端末で 10 分以内にログインし直していること（でなければ 403 `reauth_required`）。
- 管理者のアカウントには仮パスワードを出せない（管理者どうしで乗っ取りが広がらないように）。管理者は下の「管理者自身が忘れたとき」のとおり DB で直す。

nginx は `/api/auth/login`・`/login/mfa`・`/register`・`/oauth/exchange` を、回数の厳しい location（IP ごとに 20/分）に入れている（[DoS.md](DoS.md)）。

## 環境変数

`.env` に書く。書かなければ `docker-compose.yml` の既定値。auth-service の `environment:` で渡している。

| 変数 | 既定 | 内容 |
|---|---|---|
| `LOCAL_REGISTRATION_ENABLED` | `false` | `true` で一般ユーザーのユーザー名での登録を受け付ける（`LOCAL_LOGIN_MODE=admin_only` なら無視して断る） |
| `LOCAL_LOGIN_MODE` | `all` | `admin_only` で、パスワードで入れるのを管理者と救済した人だけにする（作品鯖を ID 鯖に任せるとき。下の「作品鯖を ID 鯖に任せる」）。知らない値は `admin_only` として扱う |
| `ADMIN_REGISTRATION_DISABLED` | `false` | `true` で管理者コードの登録も断る（管理者を作り終えた鯖）。このとき `ADMIN_REGISTRATION_CODE` は空でもよい（`secret-check` が通す） |
| `AURORA_LOGIN_DEFAULT_HOME` | 空 | ID 鯖のノード ID。ログイン画面で最初から選び、この鯖の人には共通ログインの数の上限（`AURORA_LOGIN_MAX_NEW_PER_DAY`・`AURORA_LOGIN_MAX_ACCOUNTS`・`AURORA_LOGIN_START_PER_HOME`）を掛けない。`AURORA_LOGIN_MAX_ACCOUNTS` の全体の数にも、この鯖の人を数えない（[AuroraLoginIdServer.md](AuroraLoginIdServer.md) 1.7） |
| `AURORA_WATCH_NET_URLS` | 空（既定の 4 つ） | 作品鯖。救済の見張りで、Aurora-Link の相手が 1 つ以下（ID 鯖だけ・止めた・消して 0）でその相手と握手できないとき、この鯖がインターネットに届くかを確かめる先（https の URL をカンマ区切り。どれか 1 つに届けばよい。3 分に 1 回まで。利用者の情報は載せない）。**外の、運営の違う先を書く**（中の鯖・自分の鯖を書くと、回線が切れても届いている扱いになる。ループバック・私用の IP・点の無い名前・`.local` など・クエリ付きは捨てる）。`HTTPS_PROXY` があればプロキシを通る。`off` で使わない（相手が 1 つでも、その相手と握手できなければ見張れていない扱い）。[AuroraLoginMove.md](AuroraLoginMove.md) 7.1 |
| `ID_SERVER` | `false` | `true` で ID 鯖（作品を置かない、ログイン専用の鯖）として動く。app-db・profile・team・MinIO に触らず、`/config` の `site_role` が `id` になる（下の「ID 鯖を起こす」）。`COMPOSE_FILE=compose.id.yml` と一緒に使う |
| `GOOGLE_CREATE_ACCOUNTS` | `true` | `false` で、知らない Google の人を新しく作らない（`/login?error=no_new_accounts` に戻す）。ID 鯖は移し終わるまで `false` |
| `AURORA_LOGIN_CODE_FAILS_PER_IP` | `20` | ID 鯖だけ。共通ログインのコードの間違いを接続元 IP ごとに 1 時間この回数で止める（ID 鯖は鯖全体の数で全員を止めない。[AuroraLoginIdServer.md](AuroraLoginIdServer.md) 1.7） |
| `AURORA_LOGIN_CODE_FAILS_ALERT` | `200` | ID 鯖だけ。鯖全体のコードの間違いが 1 時間にこの数に届いたら WARN と記録（`code_fail_alert`）を出す。止めはしない |
| `MAINTENANCE_MODE` | `false` | frontend（nginx）。`true` で画面・API を全部 503 にする（ID 鯖へまとめて移す日。下の「ID 鯖へまとめて移す」）。`docker compose up -d frontend` で入れる・解く。作品鯖だけ（ID 鯖の nginx `nginx.id.conf` と `compose.id.yml` には無い。ID 鯖は移し終わるまで登録を止めておく） |
| `MAINTENANCE_BYPASS_TOKEN` | 空 | frontend。メンテナンス中にオーナーだけ通す合言葉（32〜128 文字の英数字と `-` `_`。どの長さでも nginx は起動する。試験：`sudo sh frontend/test/nginx-maintenance-test.sh`）。`<APP_URL>/__maintenance/<合言葉>` を 1 回開くとクッキー（HttpOnly・SameSite=Strict・1 日）が付いて通れる。空・形が違うとだれも通れない。クッキーで通ったオーナーは `/admin/aurora` も使える（aurora-core は管理者の確かめを auth-service へ直接聞く。`AURORA_ADMIN_CHECK_URL`） |
| `REGISTER_LIMIT_PER_HOUR` | `10` | IP ごとの 1 時間あたりの登録数 |
| `REGISTER_GLOBAL_LIMIT_PER_HOUR` | `50` | サイト全体の 1 時間あたりの登録数 |
| `MFA_ENCRYPTION_KEY` | 空 | 二段階認証の鍵の暗号化と予備コードの HMAC に使う鍵。32 文字以上のランダムな値。空なら二段階認証は使えない。**替えると今の二段階認証の設定と予備コードが全部使えなくなる** |
| `ACCESS_TOKEN_TTL_MINUTES` | `15` | アクセストークンの寿命（分。最大 1440） |
| `REFRESH_TOKEN_TTL_DAYS` | `30` | 更新用 Cookie の寿命（最後に使ってからの日数） |
| `SESSION_MAX_DAYS` | `90` | ログインしてからの最長日数（使い続けていても切れる） |
| `LOGIN_MAX_FAILURES` / `LOGIN_LOCKOUT_MINUTES` | `10` / `15` | ログイン（2 段目・今のパスワードの確認を含む）の失敗がこの回数続いたら、その分だけロック |
| `BACKUP_WARN_DAYS` / `BACKUP_ALERT_DAYS` | `2` / `7` | 最後のバックアップからこの日数で、管理画面の知らせを黄・赤にする |
| `BACKUP_CHECK_DAYS` | `90` | 戻せるかの確かめ（`restore.sh --check`）がこの日数無ければ、黄の知らせ |

`MFA_ENCRYPTION_KEY` は `secret-check` も見る。入れるなら 32 文字未満だと何も起動しない。`setup.sh` / `setup.bat` は、ほかの秘密値と同じくランダムな値を入れる（空なら、既存の `.env` でも埋める）。

## 運用

### 切り替えるとき（デプロイ）

古い 7 日のトークン（`sid` 無し）は、セッションを消しても止まらない。このリリースを入れるときに `JWT_SECRET` を替えて、全員にログインし直してもらうのがよい（README の「秘密値を替える」）。替えなければ、古いトークンは出してから 7 日で切れる。

### ユーザー名での登録を始める・止める

1. `.env` に `LOCAL_REGISTRATION_ENABLED=true` を書く（止めるなら `false`）。
2. `docker compose up -d`（変わった auth-service だけ作り直される）。
3. 起動ログに `INFO: local (username + password) registration is enabled for everyone.` が出る。新規登録の画面にユーザー名の欄が出る。

止めても、もう作ったアカウントはそのまま使える。サイト全体の上限に届くと、auth-service のログに `WARN: site-wide registration limit reached` が出る。

### 作品鯖を ID 鯖に任せる（`LOCAL_LOGIN_MODE=admin_only`）

設計は [AuroraLoginIdServer.md](AuroraLoginIdServer.md) 1.2・1.5。一般の人は ID 鯖のアカウントで「ID 鯖でログイン」から入り、この鯖ではパスワードを持たない。

1. ID 鯖と招待でつなぎ（招待は両方の管理画面から、相手の招待コードを足す。片方だけだと「オンラインでない」のまま）、両方の管理画面で相手の「ログイン共有」をオンにする。
2. `.env` に `AURORA_LOGIN_ENABLED=true`・`LOCAL_LOGIN_MODE=admin_only`・`AURORA_LOGIN_DEFAULT_HOME=<ID 鯖のノード ID>` を書き、`docker compose up -d`。
3. 起動ログに `INFO: LOCAL_LOGIN_MODE=admin_only: ...` が出る。このとき、一般のローカル・Google の人のセッションを全部消す（出してあるアクセストークンもブロックリストへ）。
4. ログイン画面は「ID 鯖でログイン」が大きく出て、パスワードの欄は「管理者のログイン」の小さいリンクの先になる。Google・新規登録は出ない。

- 断る口：`/login`（2 段階認証のある人は 2 段目のあとで）・`/login/mfa`・`/refresh`・`/register`（管理者コードの付いたものだけ通す）・`/oauth/exchange`。Google の口は作らない。断るときは 403 `{"code": "admin_only"}`（`/refresh` は 401）。
- 「管理者のログイン」でユーザー名かパスワードが違うときは、401 の文で「ID 鯖でログイン」へ案内する（ID 鯖へ移した人が前のユーザー名とパスワードを入れたとき用）。
  どのユーザー名でも同じ文にして、そのユーザー名があるか・移した人のものかは漏らさない。`/config` の `local_registration` は false で返す。
- 通すのは管理者と、救済した人（`auth_aurora_accounts.home_state = 'rescued'`）。救済した人の仮パスワードの出し直しは `/admin/temp-password`。
- **ID 鯖が落ちたとき**：ログイン中の人は最長 7 日使い続けられる。ID 鯖を戻せないときの最後の手は救済（[AuroraLoginIdServer.md](AuroraLoginIdServer.md) 2.1）。
  相手が ID 鯖だけ（または ID 鯖を止めた・消して相手が無い）なら、この鯖がインターネットに届いていれば見張りは続き（管理画面に「見張り：インターネット」）、ID 鯖に最後に届いてから 7 日で救済できる
  （最後に届いた時刻・止めた・消した時刻などのいちばん遅いものから数える。作品鯖の回線やインターネットの確かめが 5 分より長く止まったら、戻った時刻から数え直す）。ほかの相手もつないでいる（まだつながっていない招待も数える）なら、どれかの相手と握手できていることが要る。
- **ID 鯖とのつながりは止めない**（止める・消す・ログイン共有を切る・Aurora-Link 全体を止める・孤立する・まとめて止めると、一般の人が全員その場で切れる（開いたままの画面も長くて 15 分）。管理画面は打ち込みの確かめを出す）。
- **管理者は共通ログインの対象外**。オーナー（管理者）自身がほかの作品鯖を一般の人として使うときは、ID 鯖に一般のアカウントを別に作る（[AuroraLoginIdServer.md](AuroraLoginIdServer.md) 11 章の L-3）。
- 管理者を作り終えたら `ADMIN_REGISTRATION_DISABLED=true` にすると、管理者コードの登録も止まる（コードを長い値に替えて渡さない運用でもよい）。

### ID 鯖を起こす（`ID_SERVER=true`）

設計は [AuroraLoginIdServer.md](AuroraLoginIdServer.md) 1.3・1.4。作品を置かず、アカウント・パスワード・2 段階認証と、ほかの鯖へのログインの許可だけを持つ鯖。

1. 新しい場所で `./setup.sh --id`（Windows は `setup.bat --id`）。`.env` に `ID_SERVER=true`・`COMPOSE_FILE=compose.id.yml` が入り、
   新しく作るときは `AURORA_LOGIN_ENABLED=true`・`LOCAL_REGISTRATION_ENABLED=false`・`GOOGLE_CREATE_ACCOUNTS=false`（移し終わるまで一般の人を作らない）も入る。
   以後の `docker compose up -d`・`ps`・`logs` と `backup.sh`・`restore.sh` は `compose.id.yml` を使う。
2. 動くのは auth-db・redis・auth-service・frontend-web・frontend（nginx は `frontend/nginx.id.conf`）・aurora-edge・aurora-core（と、起動のたびに終わる secret-check・db-role-init）。
   secret-check は作品の秘密値（SFSP・MinIO）を求めず、共通ログインの鍵（`AURORA_LINK_KEY`・`AURORA_AUTH_KEY`・`AURORA_LOGIN_SIGNING_KEY`）と `MFA_ENCRYPTION_KEY` を必ず求める。
   db-role-init は auth-db のロールだけ合わせる。
3. 設定の確かめ：`docker compose -f compose.id.yml config --quiet`（`.env` が要る）。`config --format json` の `depends_on` に作品の部品（app-db・profile-service・minio）が無いこと。
   `compose.id.yml` は `docker-compose.yml` を `extends` しない（extends は元のファイル全体の `${VAR:?}` を読み、作品の秘密値が無いと止まり、`depends_on` も外せないため）。
   `docker-compose.yml` の auth-service・frontend・aurora-* の守りや値を変えたら、`compose.id.yml` も合わせる。
4. 作品鯖とつなぐ：招待でつなぎ（招待は両方の管理画面から足す。片方だけだと「オンラインでない」のまま）、両方の管理画面で相手の「ログイン共有」をオンにする。作品鯖の側は上の「作品鯖を ID 鯖に任せる」。

- 画面：作品・プロフィール・チーム・マイページ・紹介の画面とメニューは出さない（ルートごと外し、トップへ移す）。
  ログインしたあとのトップは「コードを入れる」「作品鯖（ログイン共有がオンの相手と開くリンク。`GET /api/auth/aurora/sites`）」「許可した鯖」の 3 つ。
  作品の一覧の API（`/api/videos` など 6 つ）は nginx が空の `[]` を返し、ほかの作品の API は 404。
  Aurora-Link の作品の口（ほかの鯖の作品 `/api/aurora/peers/...` と、全部の鯖をまとめる一覧 `/api/aurora/videos`・`games`・`static-sites`・`music`・`teams`）も 404 にして core へ通さない
  （まとめる一覧は、ログインしていない依頼でも core が作品鯖を全部回るため）。試験：`sudo sh frontend/test/nginx-id-test.sh`。
- **アカウントを消したとき**：ID 鯖には作品が無いので、作品の後始末はしない。作品鯖に置いたその人の作品は作品鯖に残り、
  作品鯖の「許可の確かめで `gone`」の扱いに任せる（作品鯖のそのアカウントには入れなくなる）。削除の画面にもそう出す（11 章の L-1-5）。
  Google のアカウントは、ID 鯖では同じ Google のアカウントで作り直せる（新しいアカウント・新しい UUID。消した前のアカウントや作品鯖の前のアカウントにはつながらない。11 章の 3-2）。作品鯖は今のまま作り直せない。
- 表示名：ID 鯖には profile-service が無いので、表示名は auth の `users.username`。セキュリティ設定の「表示名」（`PUT /api/auth/display-name`）で変え、作品鯖には次の許可の確かめ（約 15 分）で届く（[AuroraLoginIdServer.md](AuroraLoginIdServer.md) 1.6）。
- コードの間違いの上限：本人ごと（15 分 `AURORA_LOGIN_CODE_FAILS_PER_USER` 回）と接続元 IP ごと（1 時間 `AURORA_LOGIN_CODE_FAILS_PER_IP` 回）。鯖全体では止めず、`AURORA_LOGIN_CODE_FAILS_ALERT` 回で知らせる。
- バックアップ：`backup.sh` は ID 鯖では作品の DB と `backend/storage_data` を探さない（`--all` でも鍵・`.env`・auth_db だけ）。Aurora-Link は必須なので、鍵（`identity.json`）が無ければ置かない。

### ID 鯖へまとめて移す（今あるアカウントを ID 鯖へ）

設計は [AuroraLoginIdServer.md](AuroraLoginIdServer.md) 4.3。本番の一般ユーザー（ローカル・Google。`active`・`pending`）を、
同じ `users.id`・同じユーザー名・パスワード・2 段階認証のまま ID 鯖に写し、本番の行を「ID 鯖にひもづいたアカウント」に書き換える。
作品の持ち主（`users.id`）は変わらない。管理者と、ほかの鯖のアカウントは運ばない。道具はリポジトリの `id-migrate.sh`（動いている auth-service の中で動く）。

| コマンド | どこで | すること |
|---|---|---|
| `./id-migrate.sh dry-run` | 本番 | 運ぶ人数（provider・status ごと）、2 段階認証・仮パスワードの人数、表示名が変わる人・auth の名前になる人（プロフィールの名前が無い人と、`@` などを消すと残らない人）・`user_<UUID の末尾 8 文字>` になる人・管理者と同じ名前の人（本番で「@ID鯖」を付けたまま）の一覧。何も書かない |
| `./id-migrate.sh export FILE` | 本番 | 書き出す（暗号化した 1 ファイル。`openssl enc -aes-256-cbc -pbkdf2 -iter 600000 -md sha256` と同じ形）。知らない `status`・救済した人・ローカルの人に残った `auth_aurora_account_homes` の行（`auth_aurora_accounts` を手で消したときの残り）があれば止める（`dry-run` も）。消した Google の人（`deleted_data`）は運ばない（ID 鯖では同じ Google のアカウントで作り直せる。設計書 11 章の 3-2） |
| `./id-migrate.sh import FILE` | ID 鯖 | 一般ユーザーが 0 人（消した Google の人の `deleted_data` の行は数えない）を確かめ、1 つのトランザクションで入れる。ぶつかったら全部戻す。2 段階認証の秘密は ID 鯖の `MFA_ENCRYPTION_KEY` で閉じ直す（予備コードは運ばない）。最後に ID 鯖のノード ID を出す |
| `./id-migrate.sh rewrite FILE --id-node NODE_ID` | 本番 | 1 つのトランザクションで書き換える（`provider = 'aurora'`・`status = 'active'`・初めてのログインで作る行と同じ形）。本番の 2 段階認証・予備コード・仮パスワードの行を消し、移したユーザー名を予約し、ログインを全部切る。書き出したあとに増えた人・救済した人・ローカルの人に残った `auth_aurora_account_homes` の行（戻したバックアップに入っていたものなど）があれば、何も変えずにわかる文で止める。もう書き換え終わっていれば、プロフィールの名前だけ書き直す |
| `./id-migrate.sh unimport FILE` | ID 鯖 | 取り込みを取り消す（本番を戻したとき。ID 鯖が登録を受け付けていたり、ほかの一般ユーザーがいたりすれば止まる） |

合言葉は `--pass PASSFILE`（1 行目。12 文字以上。`backup.sh` の合言葉とは別のもの。例：`openssl rand -base64 24 > ~/id-migrate.pass && chmod 600 ~/id-migrate.pass`）。
運ぶファイルにはパスワードのハッシュと 2 段階認証の秘密が入る。終わったら、本番・ID 鯖・途中の置き場のすべてで `shred -u` で消す。

**前もってすること**（移す日より前）

1. ID 鯖を起こし（上の「ID 鯖を起こす」）、`./backup.sh` を 1 回通す（通らないと許可を出せない）。公開の https の名前・証明書と Google の OAuth（リダイレクト先に ID 鯖の URL）を用意し、Google のログインを試しの環境で確かめる。**間に合わないうちは移す日を決めない。**
   移し終わるまで ID 鯖で一般の人を作らない（`LOCAL_REGISTRATION_ENABLED=false`・`GOOGLE_CREATE_ACCOUNTS=false`）。ID 鯖で Google を試したなら、そのアカウントを消す（消した Google の人は `deleted_data` で残るが、取り込みは数えない。Google の ID とメールは外すので、同じ Google のアカウントで作り直せる）。
2. 本番に Aurora-Link を出し（共通ログインはまだオフ）、ID 鯖と招待でつなぎ（招待は両方から足す）、両方でログイン共有をオンにする。ID 鯖に名前を付ける（本番での表示「名前@ID鯖」に使う）。
3. 本番の写しの試しの環境で、`dry-run`・本番どおりの通し・下の「戻すとき」を 1 回ずつ試す。
4. 本番で `./id-migrate.sh dry-run` を流し、表示名が変わる人を見ておく。
5. 利用者にお知らせ（止める時間・移したあとは「ID 鯖でログイン」・2 段階認証の予備コードを作り直す）。
6. 本番にテスト用の一般ユーザーを 1 人作る（本番の登録を止めているなら、`LOCAL_REGISTRATION_ENABLED=true` で作って `false` に戻す。管理者コードで作ると管理者になるので使わない）。

**移す日**（戻せるのはメンテナンスを解くまで）

1. 本番の `.env` に `MAINTENANCE_MODE=true` と `MAINTENANCE_BYPASS_TOKEN=<openssl rand -hex 24 の値>` を書き、`docker compose up -d frontend`。
   画面・API が 503 になる。オーナーはブラウザで `<APP_URL>/__maintenance/<合言葉>` を 1 回開く（クッキーが付き、オーナーのブラウザだけ通る）。
   接続元の IP で見分けないのは、Tailscale のサイドカー・cloudflared の後ろでは利用者も同じ IP に見えるため（11 章の 3-3）。
   合言葉は 32〜128 文字のどの長さでもよい（`openssl rand -hex 24` は 48 文字）。改行など、英数字と `-` `_` のほかの字が 1 つでも入ると、だれも通さない（nginx は起動する）。クッキーで通ったオーナーは、メンテナンス中も `/admin/aurora` を使える。
2. 本番：`./backup.sh --all`（戻すための最後の点。このファイル名を控える）。
3. 本番：`./id-migrate.sh export /安全な場所/migrate.enc --pass ~/id-migrate.pass`。
4. ファイルを ID 鯖へ運び（Tailscale の中の scp など）、ID 鯖：`./id-migrate.sh import migrate.enc --pass ~/id-migrate.pass`。最後に出るノード ID を控える。
5. 本番：`./id-migrate.sh rewrite migrate.enc --id-node <ID 鯖のノード ID> --pass ~/id-migrate.pass`。
   **「書き換えました」が出たのを確かめてから次へ**（エラーで止まったら、書き換えは全部戻っている。直して同じコマンドを流し直す。止まったまま手順 6 の admin_only に進まない）。
   「プロフィールの名前を書けなかった人」が出たら、もう一度同じコマンドを流す（ログイン・許可の確かめのたびにも書き直される）。
6. 本番の `.env` に `AURORA_LOGIN_ENABLED=true`・`LOCAL_LOGIN_MODE=admin_only`・`AURORA_LOGIN_DEFAULT_HOME=<ID 鯖のノード ID>`（と 1.7 の上限）を書き、`docker compose up -d`。
7. 試す（オーナーのブラウザから）：テスト用の人で「ID 鯖でログイン」から入る（ここで ID 鯖の鍵が自動で控えられる → 本番の `/admin/aurora` の指紋を ID 鯖の画面の指紋と見比べる。
   メンテナンス中でも、合言葉のクッキーを持つオーナーのブラウザで管理者として入れば開ける）。
   管理者がローカルで入れる・テスト用の人の作品の持ち主が同じ・表示名がプロフィールの名前のまま、を見る。
8. メンテナンスを解く：`MAINTENANCE_MODE=false`、`MAINTENANCE_BYPASS_TOKEN` を消して `docker compose up -d frontend`。**ここが戻せる最後。**
9. ID 鯖の `.env` を `LOCAL_REGISTRATION_ENABLED=true`・`GOOGLE_CREATE_ACCOUNTS=true` にして `docker compose up -d`（登録を受け始める）。
10. 運んだファイルを両方の機械（と途中の置き場）で `shred -u` で消す。
11. テスト用の人を消す（11 章の 3-4）：ID 鯖ではその人で入ってアカウントを削除し、本番では管理画面（`/admin/aurora`）でそのアカウントを消す。

**戻すとき**（メンテナンスを解く前だけ。解いたあとは ID 鯖でパスワードの変更・2 段階認証・登録が始まるので、戻さずに前へ直す）

1. 本番（`MAINTENANCE_MODE=true` のまま）：`./restore.sh --accounts-only <手順 2 のバックアップ> --confirm-node <本番のノード ID の先頭 8 文字>`。
   auth-service と profile-service を止め（もう止まっていても、案内には両方出す）、auth_db と profile_db だけを戻す（まとめて移す道具は profile_db の表示名も書き換えるので、両方を戻す）。
   作品の DB（app_db・team_db）・保存場所・`.env`・鍵は戻さない。メンテナンス中は書き込みを止めているので、作品は移す前と同じ。
   守り：`.env` が `MAINTENANCE_MODE=true` でなければ止まる。`--all` のバックアップ（profile_db 入り）で、この鯖の今の鍵（ノード ID とログインの鍵）と同じものだけを受け付ける。
2. 本番の `.env` を戻す（`LOCAL_LOGIN_MODE=all`・`AURORA_LOGIN_ENABLED=false`・`AURORA_LOGIN_DEFAULT_HOME` を消す）、`docker compose up -d auth-service profile-service`。
3. ID 鯖：`./id-migrate.sh unimport migrate.enc --pass ~/id-migrate.pass`（運んだ人の行を消す）。
   守り：ID 鯖が登録を受け付けている（`LOCAL_REGISTRATION_ENABLED=true`、または `GOOGLE_CREATE_ACCOUNTS` が `false` でない）か、運んだ人のほかに一般ユーザーがいれば止まる（手順 9 のあと＝使われ始めた ID 鯖の全員を消さないように）。
4. メンテナンスを解く。

**古いハッシュの残り**（移す日の 30 日後）

本番の毎日のバックアップ（移す日のものも）には、全員のパスワードのハッシュと 2 段階認証の秘密が残る。前へ直すのに要るかもしれない 30 日を過ぎたら、
移す日以前の本番のバックアップを日付で消す（`BACKUP_KEEP` を待つと月のものが 3 か月残る）。名前は `atomosidea-<鯖の印 8 文字>-<YYYYMMDD>-<時刻>-<範囲>.tar.enc`：

```sh
# 置き場所で（NAS なら NAS の上か、つないだ先で）。<印> は本番のノード ID の先頭 8 文字、<日付> は移した日（YYYYMMDD）
ls atomosidea-<印>-*.tar.enc | awk -F- '$3 <= "<日付>"'            # 消すものを見る
ls atomosidea-<印>-*.tar.enc | awk -F- '$3 <= "<日付>"' | xargs -r shred -u
```

置き場所を別の機械（NAS など）にしているなら、そちらでも同じように消す（同期の先・ごみ箱・スナップショットにも残っていないか見る）。

### 今ある環境に `MFA_ENCRYPTION_KEY` を入れる

1. ランダムな値を作る：`openssl rand -hex 32`（64 文字）。
2. `.env` に `MFA_ENCRYPTION_KEY=<その値>` を書く。**入れたら `./backup.sh` でバックアップを取り直す**（`.env` ごと入る。無くすと下の「鍵を無くしたとき」になる）。
3. `docker compose up -d`（`secret-check` と auth-service が作り直される）。
4. auth-service の起動ログに `WARNING: MFA_ENCRYPTION_KEY is not set` が出ていないことを確かめる。

一度入れたら替えない。替えると、二段階認証を有効にしている人は 6 桁のコードでも予備コードでもログインできなくなる。

### バックアップ（鍵・`.env`・auth_db）

`.env`（`JWT_SECRET`・`MFA_ENCRYPTION_KEY`・`AURORA_LOGIN_SIGNING_KEY` など）と auth_db を無くすと、二段階認証が全部使えなくなり、
共通ログインではほかの鯖にいるこの鯖の利用者が全員入れなくなる。毎日 `./backup.sh`（Windows は `backup.bat`）で取る。
置き場所・合言葉・毎日動かす方法・戻し方は README の「バックアップと戻し方」、設計は [AuroraLoginMove.md](AuroraLoginMove.md) 3 章。

- 取るたびに `site_backups` に 1 行書く。管理画面（`/admin/aurora`）と、管理者が開くどの画面でも、無い・古い・鍵が変わった・戻せるか確かめていない、を知らせる。
- 共通ログインのホーム鯖では、**今の鍵（ノード ID と `AURORA_LOGIN_SIGNING_KEY` の指紋）の入ったバックアップが 1 つも無いと、
  ほかの鯖へのログインを許可できない**（`approve/lookup`・`approve` が 403 `{"code": "backup_required"}`）。古いだけなら知らせだけ。
  もう許可した人の確かめは止めない。管理者が自分で行を書けば通ってしまうが、それは管理者の責任とする（忘れないための仕組み）。
- 戻すときは `setup.sh` を流さない（`.env` を作り直すと鍵が全部変わる）。`restore.sh` が `.env` を戻す。

### 「パスワードを忘れた」と言われたとき

**管理者が仮パスワードを出すのが、ただ 1 つの戻し方。** メールアドレスを持っていないので、メールでの再設定はできないし、本人が自分で戻す手段も無い。登録の画面にも「忘れたときは管理者に連絡してください」と出している。

1. 本人であることを、サイトの外の方法（顔を知っている・Discord など）で確かめる。
2. 管理者でログインし、`/settings/security` の「仮パスワードの発行（管理者）」にその人のユーザー名（古いアカウントはメールアドレス）と、自分（管理者）のパスワード（二段階認証があれば自分のコードも）を入れて出す。
   Google でログインしている管理者は、いったんログアウトしてログインし直してから 10 分以内に行う。
3. 出た仮パスワード（14 文字）を本人に直接渡す。画面にはこの 1 回しか出ない。
4. その人のログインは全部切れ、ログイン失敗のロックも消える。本人が仮パスワードでログインすると、パスワードの変更を求められる。

Google でログインする人のパスワードは Google 側の話なので、ここでは扱えない。

### 「スマホをなくした」と言われたとき

- 予備コードを持っていれば、本人がログインの 2 段目に予備コードを入れて入れる。入ったら `/settings/security` で二段階認証を外すか、予備コードを作り直す。
- 予備コードも無ければ、上と同じく本人を確かめてから、「二段階認証も外す」に印を付けて仮パスワードを出す（API なら `"reset_mfa": true`）。本人はログインしてパスワードを替え、必要なら二段階認証を設定し直す。

### 管理者自身が忘れたとき・スマホをなくしたとき

管理者のアカウントには仮パスワードを出せないので、DB で直す。
`<管理者のログイン ID>` には管理者のユーザー名（古いアカウントならメールアドレス）を小文字で入れる。ローカルの行では `email` の列がログイン ID だから（上の「ユーザー名を `users.email` の列に入れている理由」）。

```sh
# 1. 新しいパスワードの bcrypt ハッシュを作る（入力したパスワードは表示されない。出力の "x:" より後ろがハッシュ）
docker run --rm -it httpd:2.4-alpine htpasswd -nBC 10 x
# 2. auth-db に入る（<POSTGRES_USER> は .env の POSTGRES_USER）
docker exec -it atmosidea-auth-db psql -U <POSTGRES_USER> -d auth_db
```

```sql
-- パスワードを替え、次のログインで変更を求め、ログインを全部切る（<...> を埋める）
UPDATE users SET password_hash = '<ハッシュ>' WHERE email = '<管理者のログイン ID>' AND provider = 'local';
INSERT INTO auth_password_state (user_id, must_change) SELECT id, TRUE FROM users WHERE email = '<管理者のログイン ID>' AND provider = 'local'
  ON CONFLICT (user_id) DO UPDATE SET must_change = TRUE, changed_at = now();
DELETE FROM auth_sessions WHERE user_id = (SELECT id FROM users WHERE email = '<管理者のログイン ID>' AND provider = 'local');
-- スマホをなくしたなら、二段階認証も外す
DELETE FROM auth_mfa WHERE user_id = (SELECT id FROM users WHERE email = '<管理者のログイン ID>' AND provider = 'local');
DELETE FROM auth_recovery_codes WHERE user_id = (SELECT id FROM users WHERE email = '<管理者のログイン ID>' AND provider = 'local');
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

- **登録で本人を確かめていない。** だれでもユーザー名とパスワードだけでアカウントを作れる。作って `NEW_ACCOUNT_DAYS` 日未満のアカウントのアップロード制限（[DoS.md](DoS.md)）と、登録の回数の上限で抑えている。
- **パスワードを忘れたら、管理者の仮パスワードでしか戻せない。** メールアドレスを持っていないため。管理者は本人をサイトの外の方法で確かめてから出す。
- **ユーザー名が使われているかは、登録の 409 で分かる。** 登録の回数の上限で、大量に調べられないようにしている。ユーザー名はほかの人に見せないが、秘密ではない前提で扱う。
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
- メールは集めないし、送らない。登録の確認やパスワードの再設定をメールでする仕組みも無い。

## これからやること

- **Aurora-Link の共通ログイン**：つながった鯖の一般ユーザーが、ホーム鯖で承認してこの鯖に入る（`provider = 'aurora'` のアカウント）。設計と仮の実装は [AuroraLogin.md](AuroraLogin.md)（既定はオフ）。
- **パスキー（WebAuthn）**：https のドメインが要る。Cloudflare を前に置いて（[DoS.md](DoS.md) の「Cloudflare を前に置くとき」）https になってから入れる。
- **Cloudflare にしたら**：
  - `frontend/nginx.conf` で、cloudflared（固定 IP にする）からのリクエストに限って `CF-Connecting-IP` を接続元として使う。プライベート IP をまとめて書くと、だれでもヘッダーで IP を偽れるので、cloudflared の IP だけを書く。
    ```nginx
    real_ip_header CF-Connecting-IP;
    set_real_ip_from <cloudflared の IP>;
    ```
  - IP ごとの登録の上限（`REGISTER_LIMIT_PER_HOUR`）が 1 人ずつの値として働くようになるので見直す。
  - Cookie に `Secure` が付くことを確かめる。
