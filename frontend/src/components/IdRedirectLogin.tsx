import { useCallback, useEffect, useRef, useState } from 'react';
import axios from 'axios';
import { Alert, Box, Button, CircularProgress, Paper, Typography } from '@mui/material';
import { AuroraStartResult, auroraLoginApi, loginErrorText } from '../api/auroraLogin';
import { allowAutoStart, loggedOutRecently } from '../api/idLoginFlow';

/**
 * 作品鯖のログイン（既定のホーム＝ID 鯖。Docs/AuroraLoginIdServer.md 1.5）。
 * 開いたらそのまま ID 鯖のログイン画面へ移る。間に選ぶ画面やコードの画面は出さない。
 *  - 自分からログアウトした直後は、ID 鯖でログイン済みでも黙って入らず、ID 鯖のログイン画面を必ず出してもらう（prompt=login）。
 *    ログアウトの流れでこの画面へ自動で来たとき（arrivedByLogout）は、勝手に移らず「ログイン」のボタンを出す。
 *  - ID 鯖に届かないときは、短い文と「もう一度」。
 *  - ID 鯖が古い（飛んで戻る形を知らない）ときは、サーバーがコードの形で答えるので onCode で今の画面に任せる。
 */
const IdRedirectLogin = ({
  home,
  returnTo,
  prompt,
  arrivedByLogout,
  onCode,
}: {
  home: string;
  returnTo: string;
  /** 'register'：登録の画面から来た */
  prompt?: 'register';
  /** ログアウトの流れで自動でこの画面へ来た（人が「ログイン」を押して来たのではない） */
  arrivedByLogout?: boolean;
  onCode: (r: AuroraStartResult) => void;
}) => {
  const [waitForClick, setWaitForClick] = useState(() => !!arrivedByLogout);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const started = useRef(false);
  // この画面を離れたあと（ログアウトの途中でほかへ移ったなど）は、ID 鯖へ移らない
  const alive = useRef(true);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);

  const go = useCallback(async () => {
    setError('');
    setBusy(true);
    try {
      const r = await auroraLoginApi.startRedirect({
        home,
        return_to: returnTo,
        // 登録の画面から来たら登録を出す（ログアウトの直後でも。ID 鯖がログイン中ならそこでいったんログアウトする）
        prompt: prompt === 'register' ? 'register' : loggedOutRecently() ? 'login' : undefined,
      });
      if (!alive.current) return;
      if (r.mode === 'redirect') {
        // ID 鯖のログイン画面へ（戻るボタンでこの画面に戻らないように置き換える）
        window.location.replace(r.url);
        return;
      }
      setBusy(false);
      onCode(r);
    } catch (err) {
      if (!alive.current) return;
      setBusy(false);
      // 届かない（502・503）ときは、選んでいない「その鯖」ではなく ID 鯖と書く
      const status = axios.isAxiosError(err) ? err.response?.status : undefined;
      setError(
        status === 502 || status === 503
          ? 'ID 鯖に届きません。少し待ってから、もう一度お試しください。'
          : loginErrorText(err, 'ID 鯖に届きません。少し待ってから、もう一度お試しください。'),
      );
    }
  }, [home, returnTo, prompt, onCode]);

  useEffect(() => {
    if (waitForClick || started.current) return;
    started.current = true;
    // 戻った作品鯖がすぐまたこの画面へ送る、をくり返さない（60 秒に 3 回まで。そのあとは押してもらう）
    if (!allowAutoStart()) {
      setError('うまくログインできませんでした。少し待ってから、もう一度お試しください。');
      return;
    }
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
