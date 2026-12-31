import { useEffect, useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { Alert, Box, Button, CircularProgress, Container, Paper, Typography } from '@mui/material';
import { auroraLoginApi, loginErrorText } from '../api/auroraLogin';
import { clearLoggedOut, resetAutoStarts, returnPathFrom } from '../api/idLoginFlow';
import { setMustChangePassword } from '../api/session';
import { useAuth } from '../context/AuthContext';

const RETURN_RE = /^[A-Za-z0-9_-]{43}$/;
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

/**
 * 作品鯖：ID 鯖でログインして戻ってきたところ（/aurora/login-return#r=...。Docs/AuroraLoginIdServer.md 1.5）。
 * 戻りの値を URL から消してからサーバーに渡し、ログインできたら元のページへ。ログインを始めたブラウザー（Cookie）でないと入れない。
 */
const AuroraLoginReturnPage = () => {
  const navigate = useNavigate();
  const { login } = useAuth();
  const [error, setError] = useState('');
  const once = useRef(false);

  useEffect(() => {
    if (once.current) return;
    once.current = true;
    const r = new URLSearchParams(window.location.hash.replace(/^#/, '')).get('r') || '';
    // 値を URL・履歴に残さない
    window.history.replaceState(window.history.state, '', window.location.pathname);
    if (!RETURN_RE.test(r)) {
      setError('ログインの続きの値が見つかりません。もう一度ログインしてください。');
      return;
    }
    (async () => {
      try {
        // ID 鯖が許可を書き終える前に着いたときは、少し待って聞き直す
        for (let i = 0; i < 5; i++) {
          const res = await auroraLoginApi.finish(r);
          if (res.state === 'done') {
            clearLoggedOut();
            resetAutoStarts();
            setMustChangePassword(!!res.must_change_password);
            login(res.token);
            navigate(returnPathFrom(res.return_to), { replace: true });
            return;
          }
          await sleep(1200);
        }
        setError('ID 鯖からの返事が来ませんでした。もう一度ログインしてください。');
      } catch (err) {
        setError(loginErrorText(err, 'ログインできませんでした。もう一度ログインしてください。'));
      }
    })();
  }, [login, navigate]);

  return (
    <Container maxWidth="xs">
      <Box sx={{ mt: 8, display: 'flex', flexDirection: 'column', alignItems: 'center' }}>
        <Typography variant="h4" component="h1" gutterBottom>
          ログイン
        </Typography>
        {error ? (
          <Paper sx={{ p: { xs: 2, sm: 3 }, width: '100%' }}>
            <Alert severity="warning" sx={{ mb: 2 }}>{error}</Alert>
            <Button fullWidth variant="contained" size="large" onClick={() => navigate('/login', { replace: true })}>
              もう一度
            </Button>
          </Paper>
        ) : (
          <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'center', gap: 2, mt: 2 }}>
            <CircularProgress />
            <Typography variant="body2" color="text.secondary">ログインしています…</Typography>
          </Box>
        )}
      </Box>
    </Container>
  );
};

export default AuroraLoginReturnPage;
