import { useEffect, useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { Alert, Box, Button, CircularProgress, Container, Paper, Typography } from '@mui/material';
import axios from 'axios';
import { auroraLoginApi, loginErrorText } from '../api/auroraLogin';
import { clearPendingContinue, pendingContinue, takeContinueFromHash, updatePendingContinue } from '../api/idLoginFlow';
import { fetchAuthConfig } from '../api/authConfig';
import { useAuth } from '../context/AuthContext';

/**
 * ID 鯖：作品鯖の「ログイン」から飛んできたところ（/aurora/continue#h=...。Docs/AuroraLoginIdServer.md 1.5）。
 *  - ログインしていなければ、前からのログイン画面へ（登録の画面から来て登録を開けていれば登録の画面へ）。ログインできたらここへ戻る。
 *  - ログインしていれば、画面を挟まずに作品鯖へ戻す（許可は自動。ログイン共有をオンにした相手だけ）。
 *  - 作品鯖で自分からログアウトした直後（p=login）は、黙って入らず、いったんログアウトしてログイン画面を出す。
 */
const AuroraContinuePage = () => {
  const navigate = useNavigate();
  const { isAuthenticated, logout } = useAuth();
  const [error, setError] = useState('');
  const [backUrl, setBackUrl] = useState('');
  const [adminRefused, setAdminRefused] = useState(false);
  const running = useRef(false);

  useEffect(() => {
    if (running.current) return;
    running.current = true;
    takeContinueFromHash();
    const p = pendingContinue();
    if (!p) {
      setError('作品鯖からのログインの期限が切れました。作品鯖で、もう一度「ログイン」を押してください。');
      return;
    }
    (async () => {
      if (p.p === 'login' && isAuthenticated) {
        // ログイン画面を必ず出す（ID 鯖でもいったんログアウトする。ログインできたらここへ戻る）
        updatePendingContinue({ p: '' });
        await logout();
        return;
      }
      if (!isAuthenticated) {
        let toRegister = false;
        if (p.p === 'register') {
          try {
            toRegister = !!(await fetchAuthConfig()).local_registration;
          } catch {
            toRegister = false;
          }
        }
        updatePendingContinue({ p: '' });
        navigate(toRegister ? '/register' : '/login', { replace: true });
        return;
      }
      try {
        const r = await auroraLoginApi.continueTo(p.h);
        clearPendingContinue();
        // 作品鯖へ（戻り先は ID 鯖がトンネルで確かめた作品鯖の URL だけ）
        window.location.replace(r.return_url);
      } catch (err) {
        const data = axios.isAxiosError(err) ? (err.response?.data as { back_url?: string; admin?: boolean } | undefined) : undefined;
        if (data?.admin) {
          // 管理者のアカウントでは入れない。ふつうのアカウントで入り直せるように、行きの値は残す
          setAdminRefused(true);
        } else {
          clearPendingContinue();
        }
        if (data?.back_url && /^https?:\/\//.test(data.back_url)) setBackUrl(data.back_url);
        setError(loginErrorText(err, '作品鯖へ戻れませんでした。作品鯖で、もう一度「ログイン」を押してください。'));
      }
    })();
  }, [isAuthenticated, logout, navigate]);

  return (
    <Container maxWidth="xs">
      <Box sx={{ mt: 8, display: 'flex', flexDirection: 'column', alignItems: 'center' }}>
        <Typography variant="h4" component="h1" gutterBottom>
          ログイン
        </Typography>
        {error ? (
          <Paper sx={{ p: { xs: 2, sm: 3 }, width: '100%' }}>
            <Alert severity="warning" sx={{ mb: 2 }}>{error}</Alert>
            {adminRefused && (
              <Button fullWidth variant="contained" size="large" sx={{ mb: 1 }} onClick={() => logout()}>
                別のアカウントでログイン
              </Button>
            )}
            {backUrl && (
              <Button fullWidth variant={adminRefused ? 'outlined' : 'contained'} size="large" href={backUrl} rel="noopener noreferrer">
                作品鯖へ戻る
              </Button>
            )}
            {!backUrl && !adminRefused && (
              <Button fullWidth variant="outlined" size="large" onClick={() => navigate('/', { replace: true })}>
                ID 鯖のトップへ
              </Button>
            )}
          </Paper>
        ) : (
          <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'center', gap: 2, mt: 2 }}>
            <CircularProgress />
            <Typography variant="body2" color="text.secondary">作品鯖へ戻っています…</Typography>
          </Box>
        )}
      </Box>
    </Container>
  );
};

export default AuroraContinuePage;
