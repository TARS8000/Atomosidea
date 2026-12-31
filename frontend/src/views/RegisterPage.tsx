import { useState } from 'react';
import { Link as RouterLink, useNavigate } from 'react-router-dom';
import axios from 'axios';
import { useAuth } from '../context/AuthContext';
import { isAdminOnly, isIdServer, useAuthConfig } from '../api/authConfig';
import { afterLoginPath } from '../api/idLoginFlow';
import IdRedirectLogin from '../components/IdRedirectLogin';
import { AuroraLoginWait } from '../components/AuroraLoginPanel';
import { AuroraStartResult } from '../api/auroraLogin';
import {
  Container,
  Button,
  Typography,
  Box,
  Alert,
  Divider,
  Link,
  Accordion,
  AccordionSummary,
  AccordionDetails,
  TextField
} from '@mui/material';
import ExpandMoreIcon from '@mui/icons-material/ExpandMore';


const serverError = (err: unknown): string => {
  if (axios.isAxiosError(err) && err.response) {
    return (err.response.data as { error?: string })?.error || '登録に失敗しました。';
  }
  return '不明なエラーが発生しました。';
};

/**
 * 新規登録画面。Google での登録と、ユーザー名とパスワードでの登録（サーバーで有効なときだけ表示）。
 * メールアドレスは使わない。ユーザー名はログインに使う名前（半角英数字と _、あとで変えられない）で、
 * 画面に出す名前（表示名）は別に決められる（省略したらユーザー名。プロフィールであとから変えられる）。
 * 管理者コードを持つ人は、下の欄から管理者アカウントを作れる（ADMIN_REGISTRATION_DISABLED の鯖では出さない）。
 * 登録できたら、そのままログインした状態になる。
 */
const RegisterPage = () => {
  const config = useAuthConfig();
  // admin_only の作品鯖（Docs/AuroraLoginIdServer.md 1.2）：一般の登録と Google は出さず、ID 鯖で登録するよう案内する
  const adminOnly = isAdminOnly(config);
  const idServer = isIdServer(config);
  // ID 鯖が古いとき（コードの形に落ちたとき）の待ちの画面
  const [auroraStart, setAuroraStart] = useState<AuroraStartResult | null>(null);
  const [username, setUsername] = useState('');
  const [displayName, setDisplayName] = useState('');
  const [password, setPassword] = useState('');
  const [passwordConfirm, setPasswordConfirm] = useState('');
  const [error, setError] = useState('');
  const [submitting, setSubmitting] = useState(false);

  const [adminCode, setAdminCode] = useState('');
  const [adminUsername, setAdminUsername] = useState('');
  const [adminPassword, setAdminPassword] = useState('');
  const [adminError, setAdminError] = useState('');
  const [adminSubmitting, setAdminSubmitting] = useState(false);

  const navigate = useNavigate();
  const { login } = useAuth();

  // Google での登録はログインと同じ OAuth 開始エンドポイントへ遷移する（初回ログイン時にアカウントが作られる）。
  const handleGoogleLogin = () => {
    window.location.href = '/api/auth/google/login';
  };

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (submitting) return;
    setError('');
    if (password !== passwordConfirm) {
      setError('確認用のパスワードが一致しません。');
      return;
    }
    setSubmitting(true);
    try {
      const res = await axios.post<{ token: string }>('/api/auth/register', {
        username,
        password,
        display_name: displayName,
      });
      login(res.data.token);
      // 作品鯖から飛んできた人は、作品鯖へ戻る（Docs/AuroraLoginIdServer.md 1.5）
      const next = afterLoginPath(idServer ? '/' : '/mypage');
      navigate(next, { replace: next === '/aurora/continue' });
    } catch (err) {
      setError(serverError(err));
    } finally {
      setSubmitting(false);
    }
  };

  // 管理者コード付きで管理者アカウントを登録する。管理者コードが一致しない場合などはサーバーのエラーメッセージを表示する。
  const handleAdminSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (adminSubmitting) return;
    setAdminError('');
    setAdminSubmitting(true);
    try {
      const res = await axios.post<{ token: string }>('/api/auth/register', {
        username: adminUsername,
        password: adminPassword,
        adminCode,
      });
      login(res.data.token);
      navigate('/mypage');
    } catch (err) {
      setAdminError(serverError(err));
    } finally {
      setAdminSubmitting(false);
    }
  };

  // ID 鯖に任せた作品鯖：ID 鯖の登録の画面へ移る（登録を閉じていればログイン画面。戻るとログイン済み。Docs/AuroraLoginIdServer.md 1.5）
  if (adminOnly && config?.default_home) {
    return (
      <Container maxWidth="xs">
        <Box sx={{ mt: 8, display: 'flex', flexDirection: 'column', alignItems: 'center' }}>
          <Typography variant="h4" component="h1" gutterBottom>
            新規登録
          </Typography>
          {auroraStart ? (
            <AuroraLoginWait start={auroraStart} onDone={(d) => { login(d.token); navigate('/'); }} onBack={() => setAuroraStart(null)} />
          ) : (
            <IdRedirectLogin home={config.default_home} returnTo="/" prompt="register" onCode={setAuroraStart} />
          )}
        </Box>
      </Container>
    );
  }

  return (
    <Container maxWidth="xs">
      <Box sx={{ mt: 8, display: 'flex', flexDirection: 'column', alignItems: 'center' }}>
        <Typography variant="h4" component="h1" gutterBottom>
          新規登録
        </Typography>

        {adminOnly ? (
          <Alert severity="info" sx={{ width: '100%', mt: 2 }}>
            この鯖では登録を受け付けていません。ID 鯖でアカウントを作り、
            <Link component={RouterLink} to="/login">ログイン画面</Link>の「ID 鯖でログイン」から入ってください。
          </Alert>
        ) : (idServer && !config?.google_login) ? null : (
          <Button
            fullWidth
            variant="outlined"
            onClick={handleGoogleLogin}
            sx={{ mt: 2, mb: 2 }}
          >
            Googleで登録
          </Button>
        )}

        {!adminOnly && config?.local_registration && (
          <>
            {!(idServer && !config?.google_login) && <Divider sx={{ width: '100%', my: 2 }}>または ユーザー名で</Divider>}
            <Box component="form" onSubmit={handleSubmit} sx={{ width: '100%' }}>
              <TextField
                margin="normal"
                required
                fullWidth
                id="username"
                label="ユーザー名（ログイン用）"
                helperText="半角の英字・数字・_ で 3〜20 文字。あとで変えられません"
                autoComplete="username"
                inputProps={{ maxLength: 20, autoCapitalize: 'none', spellCheck: false }}
                value={username}
                onChange={(e) => setUsername(e.target.value)}
              />
              <TextField
                margin="normal"
                fullWidth
                id="display-name"
                label="表示名（任意）"
                helperText="ほかの人に見える名前。日本語も使えます。省略したらユーザー名になり、あとで変えられます"
                autoComplete="nickname"
                inputProps={{ maxLength: 30 }}
                value={displayName}
                onChange={(e) => setDisplayName(e.target.value)}
              />
              <TextField
                margin="normal"
                required
                fullWidth
                id="password"
                label="パスワード（8 文字以上）"
                type="password"
                autoComplete="new-password"
                inputProps={{ minLength: 8 }}
                value={password}
                onChange={(e) => setPassword(e.target.value)}
              />
              <TextField
                margin="normal"
                required
                fullWidth
                id="password-confirm"
                label="パスワード（確認）"
                type="password"
                autoComplete="new-password"
                value={passwordConfirm}
                onChange={(e) => setPasswordConfirm(e.target.value)}
              />
              <Typography variant="body2" color="text.secondary" sx={{ mt: 1 }}>
                メールアドレスは使いません。パスワードを忘れたときは管理者に連絡してください（本人確認のうえ仮パスワードを出します）。
              </Typography>
              {error && <Alert severity="error" sx={{ mt: 2, mb: 1 }}>{error}</Alert>}
              <Button type="submit" fullWidth variant="contained" sx={{ mt: 3, mb: 2 }} disabled={submitting}>
                登録する
              </Button>
            </Box>
          </>
        )}

        {config?.admin_registration !== false && (
        <Accordion sx={{ width: '100%', mt: 2 }}>
          <AccordionSummary
            expandIcon={<ExpandMoreIcon />}
            aria-controls="admin-register-content"
            id="admin-register-header"
          >
            <Typography>管理者として登録</Typography>
          </AccordionSummary>
          <AccordionDetails>
            <Box component="form" onSubmit={handleAdminSubmit} sx={{ mt: 1 }}>
              <TextField
                margin="normal"
                required
                fullWidth
                id="admin-username"
                label="ユーザー名（ログイン用）"
                helperText="半角の英字・数字・_ で 3〜20 文字"
                autoComplete="username"
                inputProps={{ maxLength: 20, autoCapitalize: 'none', spellCheck: false }}
                value={adminUsername}
                onChange={(e) => setAdminUsername(e.target.value)}
              />
              <TextField
                margin="normal"
                required
                fullWidth
                id="admin-password"
                label="パスワード（8 文字以上）"
                type="password"
                autoComplete="new-password"
                inputProps={{ minLength: 8 }}
                value={adminPassword}
                onChange={(e) => setAdminPassword(e.target.value)}
              />
              {/* 管理者コード。バックエンドの設定値と照合され、一致しなければ登録は拒否される */}
              <TextField
                margin="normal"
                required
                fullWidth
                id="adminCode"
                label="管理者コード"
                type="password"
                value={adminCode}
                onChange={(e) => setAdminCode(e.target.value)}
              />
              {adminError && <Alert severity="error" sx={{ mt: 2, mb: 1 }}>{adminError}</Alert>}
              <Button type="submit" fullWidth variant="contained" sx={{ mt: 3, mb: 2 }} disabled={adminSubmitting}>
                管理者登録
              </Button>
            </Box>
          </AccordionDetails>
        </Accordion>
        )}
      </Box>
    </Container>
  );
};

export default RegisterPage;
