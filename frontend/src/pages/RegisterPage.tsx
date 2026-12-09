import { useEffect, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import axios from 'axios';
import { useAuth } from '../context/AuthContext';
import {
  Container,
  Button,
  Typography,
  Box,
  Alert,
  Divider,
  Accordion,
  AccordionSummary,
  AccordionDetails,
  TextField
} from '@mui/material';
import ExpandMoreIcon from '@mui/icons-material/ExpandMore';

interface AuthConfig {
  local_registration: boolean;
  google_login: boolean;
}

const serverError = (err: unknown): string => {
  if (axios.isAxiosError(err) && err.response) {
    return (err.response.data as { error?: string })?.error || '登録に失敗しました。';
  }
  return '不明なエラーが発生しました。';
};

/**
 * 新規登録画面。Google での登録と、メールアドレスとパスワードでの登録（サーバーで有効なときだけ表示）。
 * 管理者コードを持つ人は、下の欄から管理者アカウントを作れる。
 * 登録できたら、そのままログインした状態になる。
 */
const RegisterPage = () => {
  const [config, setConfig] = useState<AuthConfig | null>(null);
  const [username, setUsername] = useState('');
  const [email, setEmail] = useState('');
  const [password, setPassword] = useState('');
  const [passwordConfirm, setPasswordConfirm] = useState('');
  const [error, setError] = useState('');
  const [submitting, setSubmitting] = useState(false);

  const [adminCode, setAdminCode] = useState('');
  const [adminEmail, setAdminEmail] = useState('');
  const [adminPassword, setAdminPassword] = useState('');
  const [adminError, setAdminError] = useState('');

  const navigate = useNavigate();
  const { login } = useAuth();

  useEffect(() => {
    axios
      .get<AuthConfig>('/api/auth/config')
      .then((res) => setConfig(res.data))
      .catch(() => setConfig({ local_registration: false, google_login: true }));
  }, []);

  // Google での登録はログインと同じ OAuth 開始エンドポイントへ遷移する（初回ログイン時にアカウントが作られる）。
  const handleGoogleLogin = () => {
    window.location.href = '/api/auth/google/login';
  };

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    if (password !== passwordConfirm) {
      setError('確認用のパスワードが一致しません。');
      return;
    }
    setSubmitting(true);
    try {
      const res = await axios.post<{ token: string }>('/api/auth/register', { username, email, password });
      login(res.data.token);
      navigate('/mypage');
    } catch (err) {
      setError(serverError(err));
    } finally {
      setSubmitting(false);
    }
  };

  // 管理者コード付きで管理者アカウントを登録する。管理者コードが一致しない場合などはサーバーのエラーメッセージを表示する。
  const handleAdminSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setAdminError('');
    try {
      const res = await axios.post<{ token: string }>('/api/auth/register', {
        email: adminEmail,
        password: adminPassword,
        adminCode,
      });
      login(res.data.token);
      navigate('/mypage');
    } catch (err) {
      setAdminError(serverError(err));
    }
  };

  return (
    <Container maxWidth="xs">
      <Box sx={{ mt: 8, display: 'flex', flexDirection: 'column', alignItems: 'center' }}>
        <Typography variant="h4" component="h1" gutterBottom>
          新規登録
        </Typography>

        <Button
          fullWidth
          variant="outlined"
          onClick={handleGoogleLogin}
          sx={{ mt: 2, mb: 2 }}
        >
          Googleで登録
        </Button>

        {config?.local_registration && (
          <>
            <Divider sx={{ width: '100%', my: 2 }}>または メールアドレスで</Divider>
            <Box component="form" onSubmit={handleSubmit} sx={{ width: '100%' }}>
              <TextField
                margin="normal"
                required
                fullWidth
                id="username"
                label="ユーザー名（30 文字まで、あとで変えられます）"
                autoComplete="nickname"
                inputProps={{ maxLength: 30 }}
                value={username}
                onChange={(e) => setUsername(e.target.value)}
              />
              <TextField
                margin="normal"
                required
                fullWidth
                id="email"
                label="メールアドレス"
                type="email"
                autoComplete="email"
                value={email}
                onChange={(e) => setEmail(e.target.value)}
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
                試験運用中のため、確認メールは送りません。パスワードを忘れたときは管理者に連絡してください。
              </Typography>
              {error && <Alert severity="error" sx={{ mt: 2, mb: 1 }}>{error}</Alert>}
              <Button type="submit" fullWidth variant="contained" sx={{ mt: 3, mb: 2 }} disabled={submitting}>
                登録する
              </Button>
            </Box>
          </>
        )}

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
                id="admin-email"
                label="メールアドレス"
                type="email"
                autoComplete="email"
                value={adminEmail}
                onChange={(e) => setAdminEmail(e.target.value)}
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
              <Button type="submit" fullWidth variant="contained" sx={{ mt: 3, mb: 2 }}>
                管理者登録
              </Button>
            </Box>
          </AccordionDetails>
        </Accordion>
      </Box>
    </Container>
  );
};

export default RegisterPage;
