import { useCallback, useEffect, useRef, useState } from 'react';
import { Alert, Box, Button, CircularProgress, Paper, Typography } from '@mui/material';
import { AuroraStartResult, auroraLoginApi, loginErrorText } from '../api/auroraLogin';
import { loggedOutRecently } from '../api/idLoginFlow';

/**
 * 作品鯖のログイン（既定のホーム＝ID 鯖。Docs/AuroraLoginIdServer.md 1.5）。
 * 開いたらそのまま ID 鯖のログイン画面へ移る。間に選ぶ画面やコードの画面は出さない。
 *  - 自分からログアウトした直後は、勝手に移らず「ログイン」のボタンを出す（押すと ID 鯖のログイン画面を必ず出してもらう）。
 *  - ID 鯖に届かないときは、短い文と「もう一度」。
 *  - ID 鯖が古い（飛んで戻る形を知らない）ときは、サーバーがコードの形で答えるので onCode で今の画面に任せる。
 */
const IdRedirectLogin = ({
  home,
  returnTo,
  prompt,
  onCode,
}: {
  home: string;
  returnTo: string;
  /** 'register'：登録の画面から来た */
  prompt?: 'register';
  onCode: (r: AuroraStartResult) => void;
}) => {
  const [waitForClick, setWaitForClick] = useState(() => loggedOutRecently());
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const started = useRef(false);

  const go = useCallback(async () => {
    setError('');
    setBusy(true);
    try {
      const r = await auroraLoginApi.startRedirect({
        home,
        return_to: returnTo,
        prompt: loggedOutRecently() ? 'login' : prompt,
      });
      if (r.mode === 'redirect') {
        // ID 鯖のログイン画面へ（戻るボタンでこの画面に戻らないように置き換える）
        window.location.replace(r.url);
        return;
      }
      setBusy(false);
      onCode(r);
    } catch (err) {
      setBusy(false);
      setError(loginErrorText(err, 'ID 鯖に届きません。少し待ってから、もう一度お試しください。'));
    }
  }, [home, returnTo, prompt, onCode]);

  useEffect(() => {
    if (waitForClick || started.current) return;
    started.current = true;
    go();
  }, [waitForClick, go]);

  if (waitForClick) {
    return (
      <Paper sx={{ p: { xs: 2, sm: 3 }, width: '100%' }}>
        <Typography variant="body1" sx={{ mb: 2 }}>ログアウトしました。</Typography>
        <Button
          fullWidth
          variant="contained"
          size="large"
          onClick={() => {
            setWaitForClick(false);
            started.current = true;
            go();
          }}
        >
          ログイン
        </Button>
      </Paper>
    );
  }

  if (error) {
    return (
      <Paper sx={{ p: { xs: 2, sm: 3 }, width: '100%' }}>
        <Alert severity="warning" sx={{ mb: 2 }}>{error}</Alert>
        <Button fullWidth variant="contained" size="large" onClick={go} disabled={busy}>
          もう一度
        </Button>
      </Paper>
    );
  }

  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'center', gap: 2, mt: 2 }}>
      <CircularProgress />
      <Typography variant="body2" color="text.secondary">ログイン画面へ移ります…</Typography>
    </Box>
  );
};

export default IdRedirectLogin;
