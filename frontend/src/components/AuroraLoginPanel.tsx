import { useCallback, useEffect, useRef, useState } from 'react';
import axios from 'axios';
import {
  Alert,
  Box,
  Button,
  CircularProgress,
  Divider,
  FormControl,
  InputLabel,
  Link,
  MenuItem,
  Select,
  Stack,
  Typography,
} from '@mui/material';
import ContentCopyIcon from '@mui/icons-material/ContentCopy';
import { copyText } from '../utils/clipboard';
import { AuroraHome, AuroraStartResult, auroraLoginApi, loginErrorText } from '../api/auroraLogin';

/**
 * ログイン画面の「ほかの鯖のアカウントで」（共通ログイン。Docs/AuroraLogin.md 8.1）。
 * ホーム鯖を選ぶ欄だけを出し、始めたら onStart で待ちの画面（AuroraLoginWait）に切り替える。
 * ログイン共有をしている鯖が無ければ何も出さない。
 */
export const AuroraHomePicker = ({ onStart }: { onStart: (r: AuroraStartResult) => void }) => {
  const [homes, setHomes] = useState<AuroraHome[] | null>(null);
  const [home, setHome] = useState('');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    let alive = true;
    auroraLoginApi
      .homes()
      .then((r) => {
        if (!alive) return;
        const list = r.enabled ? r.homes : [];
        setHomes(list);
        if (list.length === 1) setHome(list[0].node_id);
      })
      .catch(() => alive && setHomes([]));
    return () => {
      alive = false;
    };
  }, []);

  if (!homes || homes.length === 0) return null;

  const start = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!home || busy) return;
    setError('');
    setBusy(true);
    try {
      onStart(await auroraLoginApi.start(home));
    } catch (err) {
      setError(loginErrorText(err, 'ログインを始められませんでした。'));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Box component="form" onSubmit={start} sx={{ width: '100%' }}>
      <Divider sx={{ width: '100%', mt: 3, mb: 2 }}>または ほかの鯖のアカウントで</Divider>
      <Typography variant="body2" color="text.secondary" sx={{ mb: 1.5 }}>
        この鯖とつながっている鯖のアカウントを持っているなら、その鯖（ホーム鯖）で許可して入れます。パスワードはこの鯖に送りません。
      </Typography>
      <FormControl fullWidth size="small">
        <InputLabel id="aurora-home-label">ホーム鯖</InputLabel>
        <Select labelId="aurora-home-label" label="ホーム鯖" value={home} onChange={(e) => setHome(e.target.value)}>
          {homes.map((h) => (
            <MenuItem key={h.node_id} value={h.node_id} disabled={!h.online}>
              <Stack sx={{ minWidth: 0 }}>
                <Typography variant="body2" noWrap>
                  {h.name || '(名前なし)'}
                  {!h.online && (
                    <Typography component="span" variant="caption" color="text.secondary">
                      {'　'}いまは届きません
                    </Typography>
                  )}
                </Typography>
                <Typography variant="caption" color="text.secondary" sx={{ fontFamily: 'monospace' }} noWrap>
                  {h.node_id_display}
                </Typography>
              </Stack>
            </MenuItem>
          ))}
        </Select>
      </FormControl>
      {error && <Alert severity="error" sx={{ mt: 2 }}>{error}</Alert>}
      <Button type="submit" fullWidth variant="outlined" sx={{ mt: 2 }} disabled={!home || busy}>
        {busy ? <CircularProgress size={22} /> : 'ホーム鯖で許可してログイン'}
      </Button>
    </Box>
  );
};

/** 確認コードを 4 文字ずつ大きく（読み上げ・書き写し用）。 */
export const CodeBig = ({ code }: { code: string }) => (
  <Box
    aria-label={`確認コード ${code.split('').join(' ')}`}
    sx={{
      fontFamily: 'monospace',
      fontSize: { xs: '2rem', sm: '2.4rem' },
      fontWeight: 700,
      letterSpacing: '0.12em',
      textAlign: 'center',
      py: 2,
      bgcolor: 'grey.100',
      borderRadius: 1,
      userSelect: 'all',
    }}
  >
    {code}
  </Box>
);

export const mmss = (sec: number) => `${Math.floor(sec / 60)}:${String(sec % 60).padStart(2, '0')}`;

/**
 * 確認コードを出して、ホーム鯖での許可を待つ（2 秒ごとに poll）。許可されたら onDone でログインを終える。
 */
export const AuroraLoginWait = ({
  start,
  onDone,
  onBack,
}: {
  start: AuroraStartResult;
  onDone: (data: { token: string; must_change_password: boolean }) => void;
  onBack: () => void;
}) => {
  const [left, setLeft] = useState(start.expires_in);
  const [state, setState] = useState<'waiting' | 'denied' | 'expired' | 'error'>('waiting');
  const [error, setError] = useState('');
  const deadline = useRef(Date.now() + start.expires_in * 1000);
  const done = useRef(false);

  const poll = useCallback(async () => {
    try {
      const r = await auroraLoginApi.poll();
      if (r.state === 'done') {
        done.current = true;
        onDone(r);
      } else if (r.state === 'denied') {
        done.current = true;
        setState('denied');
      }
    } catch (err) {
      const st = axios.isAxiosError(err) ? err.response?.status : undefined;
      if (st === 429 || st === 502 || st === 503 || st === undefined) return; // 次でまた聞く
      done.current = true;
      if (st === 410) {
        setState('expired');
      } else {
        setState('error');
        setError(loginErrorText(err, 'ログインできませんでした。'));
      }
    }
  }, [onDone]);

  useEffect(() => {
    let timer = 0;
    const tick = async () => {
      if (done.current) return;
      const remain = Math.max(0, Math.round((deadline.current - Date.now()) / 1000));
      setLeft(remain);
      if (remain <= 0) {
        done.current = true;
        setState('expired');
        return;
      }
      if (!document.hidden) await poll();
      if (!done.current) timer = window.setTimeout(tick, 2000);
    };
    timer = window.setTimeout(tick, 2000);
    const clock = window.setInterval(() => setLeft(Math.max(0, Math.round((deadline.current - Date.now()) / 1000))), 1000);
    return () => {
      window.clearTimeout(timer);
      window.clearInterval(clock);
    };
  }, [poll]);

  const back = async () => {
    if (!done.current) {
      done.current = true;
      auroraLoginApi.cancel().catch(() => undefined);
    }
    onBack();
  };

  const [copied, setCopied] = useState(false);
  const copy = async () => {
    setCopied(await copyText(start.code));
  };

  const homeName = start.home_name || 'ホーム鯖';

  if (state !== 'waiting') {
    return (
      <Stack spacing={2} sx={{ width: '100%' }}>
        {state === 'denied' && <Alert severity="info">「{homeName}」で拒否されました。</Alert>}
        {state === 'expired' && <Alert severity="warning">確認コードの期限が切れました。もう一度はじめからお試しください。</Alert>}
        {state === 'error' && <Alert severity="error">{error}</Alert>}
        <Button variant="contained" onClick={onBack}>
          ログイン画面に戻る
        </Button>
      </Stack>
    );
  }

  return (
    <Stack spacing={2.5} sx={{ width: '100%' }}>
      <Typography variant="body1">
        「<strong>{homeName}</strong>」で、このログインを許可してください。
      </Typography>
      <CodeBig code={start.code} />
      <Button size="small" startIcon={<ContentCopyIcon />} onClick={copy} sx={{ alignSelf: 'center' }}>
        {copied ? 'コピーしました' : 'コードをコピー'}
      </Button>
      <Typography variant="body2" color="text.secondary" textAlign="center">
        残り {mmss(left)}
      </Typography>
      <Box component="ol" sx={{ m: 0, pl: 3, '& li': { mb: 1 } }}>
        <li>
          <Typography variant="body2">
            {start.home_url ? (
              <>
                <Link href={start.home_url} target="_blank" rel="noopener noreferrer">
                  {homeName}
                </Link>
                （{start.home_url}）
              </>
            ) : (
              homeName
            )}
            を開いて、いつものアカウントでログインします。
          </Typography>
        </li>
        <li>
          <Typography variant="body2">右上のメニューの「ほかの鯖へのログインを許可」を開き、上のコードを入れます。</Typography>
        </li>
        <li>
          <Typography variant="body2">出てきた鯖の名前が、いま開いているこの鯖か確かめてから「許可する」を押します。</Typography>
        </li>
      </Box>
      <Stack direction="row" spacing={1} alignItems="center" justifyContent="center">
        <CircularProgress size={16} />
        <Typography variant="body2" color="text.secondary">
          許可を待っています（この画面は開いたままにしてください）
        </Typography>
      </Stack>
      <Alert severity="info" variant="outlined">
        このコードを、ほかの人に教えないでください。自分でこの画面を開いていないのにコードを聞かれたら、許可しないでください。
      </Alert>
      <Button onClick={back}>やめる</Button>
    </Stack>
  );
};
