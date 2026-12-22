import { useState } from 'react';
import { Link as RouterLink, useNavigate, useSearchParams } from 'react-router-dom';
import axios from 'axios';
import { useAuth } from '../context/AuthContext';
import { setMustChangePassword } from '../api/session';
import { AuroraStartResult } from '../api/auroraLogin';
import { AuroraHomePicker, AuroraLoginWait } from '../components/AuroraLoginPanel';
import { SiteContactNote } from '../components/SiteNotice';
import {
  Container,
  Button,
  Typography,
  Box,
  Alert,
  Divider,
  TextField,
  Link,
} from '@mui/material';

// Google ログインのコールバックから ?error=<code> で戻ってきたときの表示文言
const oauthErrorMessages: Record<string, string> = {
  account_disabled: 'このアカウントは削除済みのため、ログインできません。',
  state_mismatch: 'ログイン処理の有効期限が切れたか、不正なリクエストです。もう一度お試しください。',
  code_exchange_failed: 'ログイン処理の有効期限が切れました。もう一度お試しください。',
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
    if (err.response?.status === 403) return 'このアカウントは無効化されているため、ログインできません。';
    const msg = (err.response?.data as { error?: string } | undefined)?.error;
    if (msg) return msg;
  }
  return fallback;
};

/**
 * ログイン画面。Google ログインと、ユーザー名とパスワードのログイン（以前にメールアドレスで登録した人はメールアドレスで）。
 * 二段階認証を有効にしているアカウントは、パスワードのあとに認証アプリのコード（または予備コード）を入れる。
 * Google ログイン失敗時に付く ?error=<code> を読み取ってエラーを表示する。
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
  const { login } = useAuth();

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
    if (data.must_change_password) {
      navigate('/settings/security?force=1');
    } else if (data.used_recovery_code) {
      navigate('/settings/security?recovery=1');
    } else {
      navigate('/mypage');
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

  return (
    <Container maxWidth="xs">
      <Box sx={{ mt: 8, display: 'flex', flexDirection: 'column', alignItems: 'center' }}>
        <Typography variant="h4" component="h1" gutterBottom>
          ログイン
        </Typography>

        {oauthErrorMessage && (
          <Alert severity="error" sx={{ width: '100%', mt: 2 }}>{oauthErrorMessage}</Alert>
        )}

        <Button
          fullWidth
          variant="outlined"
          onClick={handleGoogleLogin}
          sx={{ mt: 2, mb: 2 }}
        >
          Googleでログイン
        </Button>

        <Divider sx={{ width: '100%', my: 2 }}>または ユーザー名で</Divider>

        <Box component="form" onSubmit={handlePasswordSubmit} sx={{ mt: 1, width: '100%' }}>
          <TextField
            margin="normal"
            required
            fullWidth
            id="username"
            label="ユーザー名"
            helperText="以前にメールアドレスで登録した人は、メールアドレスを入れてください"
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
          <Button type="submit" fullWidth variant="contained" sx={{ mt: 3, mb: 2 }} disabled={submitting}>
            ログイン
          </Button>
          <Typography variant="body2" color="text.secondary">
            パスワードを忘れたときは、管理者に連絡してください（仮のパスワードを出してもらえます）。
          </Typography>
          <Typography variant="body2" sx={{ mt: 2 }}>
            アカウントがない方は <Link component={RouterLink} to="/register">新規登録</Link>
          </Typography>
        </Box>

        <AuroraHomePicker onStart={setAuroraStart} />
        {/* 入れなくなったときの連絡先（この鯖の管理者が設定したとき。Docs/AuroraLoginMove.md 7.2 の 1） */}
        <SiteContactNote />
      </Box>
    </Container>
  );
};

export default LoginPage;
