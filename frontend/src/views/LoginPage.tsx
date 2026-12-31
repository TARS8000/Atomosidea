import { useState } from 'react';
import { Link as RouterLink, useLocation, useNavigate, useSearchParams } from 'react-router-dom';
import axios from 'axios';
import { useAuth } from '../context/AuthContext';
import { setMustChangePassword } from '../api/session';
import { AuroraStartResult } from '../api/auroraLogin';
import { AuroraHomePicker, AuroraLoginWait } from '../components/AuroraLoginPanel';
import { SiteContactNote } from '../components/SiteNotice';
import IdRedirectLogin from '../components/IdRedirectLogin';
import { afterLoginPath, returnPathFrom } from '../api/idLoginFlow';
import { isAdminOnly, isIdServer, useAuthConfig } from '../api/authConfig';
import {
  Container,
  Button,
  Typography,
  Box,
  Alert,
  Divider,
  TextField,
  Link,
  CircularProgress,
} from '@mui/material';

// Google ログインのコールバックから ?error=<code> で戻ってきたときの表示文言
const oauthErrorMessages: Record<string, string> = {
  account_disabled: 'このアカウントは削除済みのため、ログインできません。',
  state_mismatch: 'ログイン処理の有効期限が切れたか、不正なリクエストです。もう一度お試しください。',
  code_exchange_failed: 'ログイン処理の有効期限が切れました。もう一度お試しください。',
  // GOOGLE_CREATE_ACCOUNTS=false の鯖で、まだアカウントの無い Google の人（Docs/AuroraLoginIdServer.md 11 章の 2-3）
  no_new_accounts: 'この鯖では今、新しいアカウントを作れません。',
};

interface LoginResponse {
  token?: string;
  must_change_password?: boolean;
  mfa_required?: boolean;
  mfa_token?: string;
  used_recovery_code?: boolean;
}

/** サーバーのエラー文言（日本語）を取り出す。無ければ fallback。 */
const serverError = (err: unknown, fallback: string): string => {
  if (axios.isAxiosError(err)) {
    const data = err.response?.data as { error?: string; code?: string } | undefined;
    // admin_only の作品鯖で、一般の人がパスワードで入ろうとした（Docs/AuroraLoginIdServer.md 1.2）
    if (err.response?.status === 403 && data?.code === 'admin_only' && data.error) return data.error;
    if (err.response?.status === 403) return 'このアカウントは無効化されているため、ログインできません。';
    const msg = data?.error;
    if (msg) return msg;
  }
  return fallback;
};

/**
 * ログイン画面。Google ログインと、ユーザー名とパスワードのログイン（以前にメールアドレスで登録した人はメールアドレスで）。
 * 二段階認証を有効にしているアカウントは、パスワードのあとに認証アプリのコード（または予備コード）を入れる。
 * Google ログイン失敗時に付く ?error=<code> を読み取ってエラーを表示する。
 *
 * admin_only の作品鯖（ID 鯖に任せた鯖。Docs/AuroraLoginIdServer.md 1.2・1.5）では、開いたらそのまま ID 鯖のログイン画面へ移る
 * （ログインすると、この鯖の元のページへ戻ってくる）。パスワードのログインは「管理者の方はこちら」の小さいリンクの先
 * （管理者と救済した人のため。?admin=1 でも開く）。ID 鯖が古い・既定のホームが無いときは、今までのホーム鯖の選びとコード。
 *
 * ID 鯖では、前からのログイン画面のまま（Google を使わない鯖では Google のボタン、登録を閉じているあいだは新規登録を出さない）。
 * 作品鯖から飛んできた人は、ログインできたら /aurora/continue（作品鯖へ戻る）へ進む。
 */
const LoginPage = () => {
  const [searchParams] = useSearchParams();
  const oauthError = searchParams.get('error');
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  // 二段階認証の 2 段目（パスワードが合ったあと）
  const [mfaToken, setMfaToken] = useState('');
  const [mfaCode, setMfaCode] = useState('');
  const [submitting, setSubmitting] = useState(false);
  // 未知のエラーコードは汎用メッセージにする
  const oauthErrorMessage = oauthError
    ? oauthErrorMessages[oauthError] || 'Google ログインに失敗しました。'
    : '';
  const [error, setError] = useState('');
  // ほかの鯖のアカウントで入る（確認コードを出して、ホーム鯖での許可を待っているあいだ）
  const [auroraStart, setAuroraStart] = useState<AuroraStartResult | null>(null);
  const navigate = useNavigate();
  const location = useLocation();
  const { login } = useAuth();
  const config = useAuthConfig();
  const adminOnly = isAdminOnly(config);
  // ID 鯖：ほかの鯖のアカウントで入る欄は出さず、ログインしたらトップ（コードの欄）へ（Docs/AuroraLoginIdServer.md 1.4）
  const idServer = isIdServer(config);
  // admin_only のとき、パスワードの欄を開いたか（?admin=1 でも開く）
  const [showAdminLogin, setShowAdminLogin] = useState(searchParams.get('admin') === '1');

  // Google ログインは、バックエンドの OAuth 開始エンドポイントへページごと遷移して始める。
  const handleGoogleLogin = () => {
    window.location.href = '/api/auth/google/login';
  };

  // トークンを受け取ったら保存して、仮パスワードなら設定画面、そうでなければマイページへ。
  const finishLogin = (data: LoginResponse) => {
    if (!data.token) {
      setError('ログインに失敗しました。');
      return;
    }
    setMustChangePassword(!!data.must_change_password);
    login(data.token);
    // 作品鯖へ戻る途中なら、このログイン画面を履歴に残さない（戻るボタンでログイン済みのままこの画面が出ないように）
    const next = afterLoginPath(idServer ? '/' : '/mypage');
    const replace = next === '/aurora/continue';
    if (data.must_change_password) {
      // 設定の画面で「作品鯖へ戻る」を出す（Docs/AuroraLoginIdServer.md 1.5.1）
      navigate('/settings/security?force=1', { replace });
    } else if (data.used_recovery_code) {
      navigate('/settings/security?recovery=1', { replace });
    } else {
      navigate(next, { replace });
    }
  };

  const handlePasswordSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setSubmitting(true);
    try {
      const response = await axios.post<LoginResponse>('/api/auth/login', { username, password });
      if (response.data.mfa_required && response.data.mfa_token) {
        setMfaToken(response.data.mfa_token);
        setMfaCode('');
        return;
      }
      finishLogin(response.data);
    } catch (err) {
      setError(serverError(err, 'ログインに失敗しました。'));
    } finally {
      setSubmitting(false);
    }
  };

  const handleMfaSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setSubmitting(true);
    try {
      const response = await axios.post<LoginResponse>('/api/auth/login/mfa', { mfa_token: mfaToken, code: mfaCode });
      finishLogin(response.data);
    } catch (err) {
      const msg = serverError(err, 'ログインに失敗しました。');
      setError(msg);
      // 引換券が切れた・使えなくなったときは、パスワードの入力からやり直す
      const retryable = axios.isAxiosError(err) && (err.response?.data as { retryable?: boolean } | undefined)?.retryable;
      if (axios.isAxiosError(err) && (err.response?.status === 401 || err.response?.status === 429) && !retryable) {
        setMfaToken('');
        setPassword('');
      }
    } finally {
      setSubmitting(false);
    }
  };

  if (auroraStart) {
    return (
      <Container maxWidth="xs">
        <Box sx={{ mt: 8, display: 'flex', flexDirection: 'column', alignItems: 'center' }}>
          <Typography variant="h4" component="h1" gutterBottom>
            ログイン
          </Typography>
          <Typography variant="body2" color="text.secondary" sx={{ alignSelf: 'stretch', mb: 2 }}>
            ほかの鯖のアカウントで入ります。
          </Typography>
          <AuroraLoginWait
            start={auroraStart}
            onDone={(data) => finishLogin(data)}
            onBack={() => setAuroraStart(null)}
          />
          <SiteContactNote />
        </Box>
      </Container>
    );
  }

  if (mfaToken) {
    return (
      <Container maxWidth="xs">
        <Box sx={{ mt: 8, display: 'flex', flexDirection: 'column', alignItems: 'center' }}>
          <Typography variant="h4" component="h1" gutterBottom>
            二段階認証
          </Typography>
          <Typography variant="body2" color="text.secondary" sx={{ alignSelf: 'stretch' }}>
            認証アプリに出ている 6 桁の数字を入れてください。スマホが手元にないときは、予備コード（xxxxx-xxxxx）も使えます。
          </Typography>
          <Box component="form" onSubmit={handleMfaSubmit} sx={{ mt: 1, width: '100%' }}>
            <TextField
              margin="normal"
              required
              fullWidth
              id="mfa-code"
              label="6 桁のコード または 予備コード"
              autoComplete="one-time-code"
              inputProps={{ inputMode: 'text', autoCapitalize: 'none', spellCheck: false }}
              autoFocus
              value={mfaCode}
              onChange={(e) => setMfaCode(e.target.value)}
            />
            {error && <Alert severity="error" sx={{ mt: 2, mb: 1 }}>{error}</Alert>}
            <Button type="submit" fullWidth variant="contained" sx={{ mt: 3, mb: 1 }} disabled={submitting}>
              確認してログイン
            </Button>
            <Button fullWidth onClick={() => { setMfaToken(''); setError(''); }}>
              戻る
            </Button>
          </Box>
        </Box>
      </Container>
    );
  }

  const passwordForm = (
        <Box component="form" onSubmit={handlePasswordSubmit} sx={{ mt: 1, width: '100%' }}>
          <TextField
            margin="normal"
            required
            fullWidth
            id="username"
            label="ユーザー名"
            helperText={adminOnly ? undefined : '以前にメールアドレスで登録した人は、メールアドレスを入れてください'}
            name="username"
            autoComplete="username"
            autoCapitalize="none"
            spellCheck={false}
            value={username}
            onChange={(e) => setUsername(e.target.value)}
          />
          <TextField
            margin="normal"
            required
            fullWidth
            name="password"
            label="パスワード"
            type="password"
            id="password"
            autoComplete="current-password"
            value={password}
            onChange={(e) => setPassword(e.target.value)}
          />
          {error && <Alert severity="error" sx={{ mt: 2, mb: 1 }}>{error}</Alert>}
          <Button type="submit" fullWidth variant={adminOnly ? 'outlined' : 'contained'} sx={{ mt: 3, mb: 2 }} disabled={submitting}>
            {adminOnly ? '管理者としてログイン' : 'ログイン'}
          </Button>
          <Typography variant="body2" color="text.secondary">
            {adminOnly
              ? 'この欄は、この鯖の管理者と、管理者から仮のパスワードを受け取った人のためのものです。'
              : 'パスワードを忘れたときは、管理者に連絡してください（仮のパスワードを出してもらえます）。'}
          </Typography>
          {!adminOnly && (!idServer || config?.local_registration) && (
            <Typography variant="body2" sx={{ mt: 2 }}>
              アカウントがない方は <Link component={RouterLink} to="/register">新規登録</Link>
            </Typography>
          )}
        </Box>
  );

  if (!config) {
    // 設定を読むまでは何も出さない（admin_only の鯖で、一瞬だけふつうの欄が出ないように）
    return (
      <Container maxWidth="xs">
        <Box sx={{ mt: 8, display: 'flex', justifyContent: 'center' }}>
          <CircularProgress />
        </Box>
      </Container>
    );
  }

  if (adminOnly && config.default_home && !showAdminLogin) {
    // ID 鯖のログイン画面へそのまま移る（Docs/AuroraLoginIdServer.md 1.5）
    const navState = location.state as { from?: unknown; loggedOut?: unknown } | null;
    const from = navState?.from;
    return (
      <Container maxWidth="xs">
        <Box sx={{ mt: 8, display: 'flex', flexDirection: 'column', alignItems: 'center' }}>
          <Typography variant="h4" component="h1" gutterBottom>
            ログイン
          </Typography>
          {oauthErrorMessage && (
            <Alert severity="error" sx={{ width: '100%', mt: 2 }}>{oauthErrorMessage}</Alert>
          )}
          <IdRedirectLogin
            home={config.default_home}
            returnTo={returnPathFrom(from)}
            arrivedByLogout={navState?.loggedOut === true}
            onCode={setAuroraStart}
          />
          <Link component="button" type="button" variant="body2" color="text.secondary" onClick={() => setShowAdminLogin(true)} sx={{ alignSelf: 'flex-end', mt: 4 }}>
            管理者の方はこちら
          </Link>
          <SiteContactNote />
        </Box>
      </Container>
    );
  }

  if (adminOnly && config.default_home) {
    // 管理者の方はこちら（管理者と、管理者から仮のパスワードを受け取った人）
    return (
      <Container maxWidth="xs">
        <Box sx={{ mt: 8, display: 'flex', flexDirection: 'column', alignItems: 'center' }}>
          <Typography variant="h4" component="h1" gutterBottom>
            管理者のログイン
          </Typography>
          {passwordForm}
          <Link component="button" type="button" variant="body2" onClick={() => setShowAdminLogin(false)} sx={{ alignSelf: 'flex-start', mt: 2 }}>
            ID 鯖のアカウントでログイン
          </Link>
        </Box>
      </Container>
    );
  }

  if (adminOnly) {
    return (
      <Container maxWidth="xs">
        <Box sx={{ mt: 8, display: 'flex', flexDirection: 'column', alignItems: 'center' }}>
          <Typography variant="h4" component="h1" gutterBottom>
            ログイン
          </Typography>
          {oauthErrorMessage && (
            <Alert severity="error" sx={{ width: '100%', mt: 2 }}>{oauthErrorMessage}</Alert>
          )}
          <AuroraHomePicker onStart={setAuroraStart} prominent />
          <Typography variant="body2" color="text.secondary" sx={{ mt: 2, alignSelf: 'stretch' }}>
            ID 鯖のアカウントが無いときは、ID 鯖で登録してください。パスワードを忘れたとき・スマホをなくしたときも、ID 鯖の管理者に連絡してください。
          </Typography>
          <Divider sx={{ width: '100%', mt: 4, mb: 1 }} />
          {showAdminLogin ? (
            passwordForm
          ) : (
            <Link component="button" type="button" variant="body2" color="text.secondary" onClick={() => setShowAdminLogin(true)} sx={{ alignSelf: 'flex-end' }}>
              管理者のログイン
            </Link>
          )}
          <SiteContactNote />
        </Box>
      </Container>
    );
  }

  return (
    <Container maxWidth="xs">
      <Box sx={{ mt: 8, display: 'flex', flexDirection: 'column', alignItems: 'center' }}>
        <Typography variant="h4" component="h1" gutterBottom>
          ログイン
        </Typography>

        {oauthErrorMessage && (
          <Alert severity="error" sx={{ width: '100%', mt: 2 }}>{oauthErrorMessage}</Alert>
        )}

        {/* ID 鯖で Google を使わないときは出さない（押しても入れないので） */}
        {(!idServer || config.google_login) && (
          <>
            <Button
              fullWidth
              variant="outlined"
              onClick={handleGoogleLogin}
              sx={{ mt: 2, mb: 2 }}
            >
              Googleでログイン
            </Button>

            <Divider sx={{ width: '100%', my: 2 }}>または ユーザー名で</Divider>
          </>
        )}

        {passwordForm}

        {!idServer && <AuroraHomePicker onStart={setAuroraStart} />}
        {/* 入れなくなったときの連絡先（この鯖の管理者が設定したとき。Docs/AuroraLoginMove.md 7.2 の 1） */}
        <SiteContactNote />
      </Box>
    </Container>
  );
};

export default LoginPage;
