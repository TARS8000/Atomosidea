import { useCallback, useEffect, useRef, useState } from 'react';
import axios from 'axios';
import {
  Alert,
  AlertTitle,
  Box,
  Button,
  CircularProgress,
  FormControl,
  InputLabel,
  Link,
  List,
  ListItem,
  ListItemText,
  MenuItem,
  Select,
  Stack,
  Typography,
} from '@mui/material';
import ContentCopyIcon from '@mui/icons-material/ContentCopy';
import { copyText } from '../utils/clipboard';
import {
  AuroraMoveIn,
  AuroraMovePeer,
  AuroraMoveStart,
  AuroraMoveStatus,
  auroraLoginApi,
  closingDateText,
  loginErrorText,
  moveTimeText,
} from '../api/auroraLogin';
import { CodeBig, mmss } from './AuroraLoginPanel';
import { invalidateMoveNotices } from './AuroraMoveNotice';

/**
 * セキュリティ設定の「引っ越し」（Docs/AuroraLoginMove.md 4 章）。
 *  - この鯖からの引っ越し（鯖A）：予約中なら決まる時刻と取り消し、決まったあとは引っ越し先
 *  - この鯖への引っ越し（鯖C）：引っ越し元を選んでコードを出し、引っ越し元で許可してもらう。予約・受け取りの状態と、
 *    本人が許可していた鯖とのつながり（4.9 の 2）
 */

const IN_STATE_TEXT: Record<AuroraMoveIn['state'], string> = {
  requested: '引っ越し元の許可を待っています',
  waiting: '予約されました',
  done: '引っ越してきました',
  denied: '引っ越し元で拒否されました',
  expired: '要求の期限が切れました',
  cancelled: '引っ越し元で取り消されました',
  failed: '引っ越し証明を受け取れませんでした',
};

const PeerList = ({ peers }: { peers: AuroraMovePeer[] }) => {
  const list = peers.filter((p) => !p.self);
  if (list.length === 0) return null;
  return (
    <Box>
      <Typography variant="body2" sx={{ mt: 1 }}>
        引っ越す前に許可していた鯖と、この鯖とのつながり：
      </Typography>
      <List dense disablePadding>
        {list.map((p) => (
          <ListItem key={p.node_id_display} disableGutters>
            <ListItemText
              primary={`${p.name || '(名前なし)'}：${p.connected ? 'つながっています ✓' : 'つながっていません'}`}
              secondary={
                <>
                  {!p.connected &&
                    'この鯖とつながるまで、その鯖のアカウントには入れません。その鯖かこの鯖の管理者に、つないでもらうよう頼んでください。'}
                  <Box component="span" sx={{ display: 'block', fontFamily: 'monospace', fontSize: '0.75rem', wordBreak: 'break-all' }}>
                    {p.node_id_display}
                  </Box>
                </>
              }
              primaryTypographyProps={{ color: p.connected ? 'text.primary' : 'warning.main' }}
            />
          </ListItem>
        ))}
      </List>
    </Box>
  );
};

/** コードを出して、引っ越し元の許可を待つ。 */
const MoveWait = ({ start, onEnd }: { start: AuroraMoveStart; onEnd: (msg?: string, ok?: boolean) => void }) => {
  const deadline = useRef(Date.now() + start.expires_in * 1000);
  const [left, setLeft] = useState(start.expires_in);
  const [copied, setCopied] = useState(false);
  const done = useRef(false);

  useEffect(() => {
    let timer = 0;
    const tick = async () => {
      if (done.current) return;
      if (Date.now() >= deadline.current) {
        done.current = true;
        onEnd('確認コードの期限が切れました。もう一度はじめからお試しください。');
        return;
      }
      if (!document.hidden) {
        try {
          const r = await auroraLoginApi.movePoll();
          if (r.state === 'waiting') {
            done.current = true;
            onEnd('引っ越しが予約されました。', true);
          } else if (r.state === 'denied') {
            done.current = true;
            onEnd(`「${start.from_name}」で拒否されました。`);
          } else if (r.state !== 'pending' && r.state !== 'requested') {
            // expired などの終わった状態：待つのをやめて、状態を読み直す（2 回目の見直し S-1）
            done.current = true;
            onEnd('引っ越しの要求が終わりました。状態を確かめてください。');
          }
        } catch (err) {
          const st = axios.isAxiosError(err) ? err.response?.status : undefined;
          if (!(st === 429 || st === 502 || st === 503 || st === undefined)) {
            done.current = true;
            onEnd(loginErrorText(err, '引っ越しの要求が終わりました。'));
          }
        }
      }
      if (!done.current) timer = window.setTimeout(tick, 2000);
    };
    timer = window.setTimeout(tick, 2000);
    const clock = window.setInterval(() => setLeft(Math.max(0, Math.round((deadline.current - Date.now()) / 1000))), 1000);
    return () => {
      window.clearTimeout(timer);
      window.clearInterval(clock);
    };
  }, [start, onEnd]);

  const cancel = async () => {
    done.current = true;
    try {
      await auroraLoginApi.moveInCancel();
      onEnd();
    } catch (err) {
      // 引っ越し元でもう許可されていた（409）・引っ越し元に届かない（502）：理由を出して、状態を読み直す
      onEnd(loginErrorText(err, '取り下げられませんでした。'), false);
    }
  };

  return (
    <Stack spacing={2}>
      <Typography variant="body2">
        「<strong>{start.from_name || '引っ越し元'}</strong>」で、この引っ越しを許可してください。
      </Typography>
      <CodeBig code={start.code} />
      <Button size="small" startIcon={<ContentCopyIcon />} onClick={async () => setCopied(await copyText(start.code))} sx={{ alignSelf: 'center' }}>
        {copied ? 'コピーしました' : 'コードをコピー'}
      </Button>
      <Typography variant="body2" color="text.secondary" textAlign="center">
        残り {mmss(left)}
      </Typography>
      <Box component="ol" sx={{ m: 0, pl: 3, '& li': { mb: 0.5 } }}>
        <li>
          <Typography variant="body2">
            {start.from_url ? (
              <Link href={start.from_url} target="_blank" rel="noopener noreferrer">
                {start.from_name || '引っ越し元'}
              </Link>
            ) : (
              start.from_name || '引っ越し元'
            )}
            を開いて、引っ越すアカウントでログインします。
          </Typography>
        </li>
        <li>
          <Typography variant="body2">「ほかの鯖へのログインを許可」を開き、上のコードを入れます。</Typography>
        </li>
        <li>
          <Typography variant="body2">引っ越し先がこの鯖か確かめ、パスワードを入れ直して「引っ越す」を押します。</Typography>
        </li>
      </Box>
      <Stack direction="row" spacing={1} alignItems="center" justifyContent="center">
        <CircularProgress size={16} />
        <Typography variant="body2" color="text.secondary">
          許可を待っています
        </Typography>
      </Stack>
      <Button onClick={cancel}>やめる</Button>
    </Stack>
  );
};

export const AuroraMoveSection = () => {
  const [st, setSt] = useState<AuroraMoveStatus | null>(null);
  const [error, setError] = useState('');
  const [message, setMessage] = useState<{ ok: boolean; text: string } | null>(null);
  const [from, setFrom] = useState('');
  const [start, setStart] = useState<AuroraMoveStart | null>(null);
  const [busy, setBusy] = useState(false);
  // 「コードを出す」を速く 2 回押しても 1 回だけ（busy は再描画まで変わらない。見直し M-2）
  const starting = useRef(false);

  const load = useCallback(async () => {
    try {
      setSt(await auroraLoginApi.moveStatus());
      setError('');
    } catch (err) {
      setError(loginErrorText(err, '読み込めませんでした。'));
    }
  }, []);
  useEffect(() => {
    load();
  }, [load]);

  const onEnd = useCallback(
    (msg?: string, ok?: boolean) => {
      setStart(null);
      setMessage(msg ? { ok: !!ok, text: msg } : null);
      load();
    },
    [load],
  );

  if (!st) return error ? <Alert severity="error">{error}</Alert> : <CircularProgress size={20} />;
  if (!st.enabled) return null;

  const begin = async () => {
    if (!from || busy || starting.current) return;
    starting.current = true;
    setBusy(true);
    setError('');
    setMessage(null);
    try {
      setStart(await auroraLoginApi.moveStart(from));
    } catch (err) {
      setError(loginErrorText(err, '始められませんでした。'));
    } finally {
      starting.current = false;
      setBusy(false);
    }
  };

  // 読み込み直したあとの、許可を待っている要求を取り下げる（コードはサーバーに残していないので出せない。見直し L-4）
  const cancelIn = async () => {
    setBusy(true);
    setError('');
    try {
      await auroraLoginApi.moveInCancel();
      setMessage({ ok: true, text: '引っ越しの要求を取り下げました。' });
    } catch (err) {
      setError(loginErrorText(err, '取り下げられませんでした。'));
    } finally {
      setBusy(false);
      load();
    }
  };

  const cancelOut = async () => {
    setBusy(true);
    setError('');
    try {
      await auroraLoginApi.moveOutCancel();
      invalidateMoveNotices();
      setMessage({ ok: true, text: '引っ越しの予約を取り消しました。心当たりがなければ、パスワードを変えてください。' });
      load();
    } catch (err) {
      setError(loginErrorText(err, '取り消せませんでした。'));
    } finally {
      setBusy(false);
    }
  };

  const days = Math.round(st.delay_hours / 24);
  const out = st.out;
  const inn = st.in;

  return (
    <Box>
      <Typography variant="h6" gutterBottom>
        引っ越し
      </Typography>

      {/* この鯖が閉じる予定（Docs/AuroraLoginMove.md 6.4 の 2）：許可している鯖の数と、引っ越しが済んだか */}
      {st.closing && (
        <Alert severity={st.closing.move_state === 'done' || st.closing.grants === 0 ? 'info' : 'warning'} sx={{ mb: 2 }}>
          <AlertTitle sx={{ mb: 0.5 }}>この鯖は {closingDateText(st.closing.at)} に閉じます</AlertTitle>
          {st.closing.grants > 0 ? (
            <>あなたは、このアカウントで {st.closing.grants} 個の鯖へのログインを許可しています（上の「ほかの鯖へのログイン」）。</>
          ) : (
            <>あなたは、いまどの鯖へのログインも許可していません。</>
          )}
          {st.closing.move_state === 'done' && <>引っ越しは済んでいます。</>}
          {st.closing.move_state === 'waiting' && <>引っ越しを予約しています（閉じる日より前に決まります）。</>}
          {st.closing.move_state === 'none' && st.closing.grants > 0 && (
            <>
              {'まだ引っ越していません。閉じたあとは、それらの鯖にこのアカウントで入れなくなります。' +
                'ほかの鯖にもアカウントがあるなら、その鯖（引っ越し先）のセキュリティ設定の「引っ越し」で、この鯖を引っ越し元に選んでコードを出し、この鯖で許可してください。'}
              {st.closing.moves_closed && '（閉じる日が近いので、この鯖はもう新しい引っ越しの予約を受けていません。この鯖の管理者に相談してください。）'}
            </>
          )}
        </Alert>
      )}

      {out?.state === 'waiting' && (
        <Alert severity="error" sx={{ mb: 2 }}>
          <AlertTitle>「{out.to_name || 'ほかの鯖'}」への引っ越しを予約しています</AlertTitle>
          {out.effective_at && <>{moveTimeText(out.effective_at)} に決まります。</>}
          {out.acked === false && <>引っ越し先がまだ予約を受け取っていません（受け取らないまま決まる時刻になると、取り消されます）。</>}
          決まると、ほかの鯖にはこの鯖のアカウントでは入れなくなり、「{out.to_name || 'ほかの鯖'}」のアカウントで入るようになります。
          心当たりがなければ取り消して、パスワードを変えてください。
          <Box sx={{ fontFamily: 'monospace', fontSize: '0.75rem', wordBreak: 'break-all', mt: 0.5 }}>{out.to_node_id_display}</Box>
          <Button color="error" variant="contained" size="small" onClick={cancelOut} disabled={busy} sx={{ mt: 1 }}>
            予約を取り消す
          </Button>
        </Alert>
      )}
      {out?.state === 'done' && (
        <Alert severity="info" sx={{ mb: 2 }}>
          このアカウントは「{out.to_name || 'ほかの鯖'}」へ引っ越しました
          {out.done_at ? `（${moveTimeText(out.done_at)}）` : ''}。この鯖にはそのまま入れますが、ほかの鯖へのログインの許可はできません。
        </Alert>
      )}

      {inn && (
        <Box sx={{ mb: 2 }}>
          <Alert
            severity={inn.state === 'done' ? 'success' : inn.state === 'waiting' || inn.state === 'requested' ? 'info' : 'warning'}
          >
            「{inn.from_name || '引っ越し元'}」から：{IN_STATE_TEXT[inn.state] ?? inn.state}
            {inn.state === 'waiting' && inn.effective_at && <>。{moveTimeText(inn.effective_at)} に決まります（取り消しは引っ越し元で）</>}
            {inn.state === 'done' && inn.done_at && <>（{moveTimeText(inn.done_at)}）。ほかの鯖には、この鯖をホーム鯖に選んで入ってください</>}
            {inn.state === 'failed' && <>。引っ越し元に長く届かなかったため、あきらめました</>}
          </Alert>
          {inn.state === 'requested' && !start && (
            <Button size="small" onClick={cancelIn} disabled={busy} sx={{ mt: 1 }}>
              要求をやめる
            </Button>
          )}
          {(inn.state === 'waiting' || inn.state === 'done') && <PeerList peers={inn.peers} />}
        </Box>
      )}

      {start ? (
        <MoveWait start={start} onEnd={onEnd} />
      ) : st.can_start ? (
        <Stack spacing={1.5}>
          <Typography variant="body2" color="text.secondary">
            ほかの鯖のアカウントから、この鯖のアカウントへ引っ越してきます。引っ越すと、つながっている鯖には、これまでのアカウント
            （作品・チームはそのまま）にこの鯖のアカウントで入れるようになります。決まるのは、引っ越し元で許可してから {days} 日後です。
            引っ越し元の作品は引っ越し元に残ります。1 つのアカウントが受けられる引っ越しは 1 回だけです。
          </Typography>
          {st.unavailable ? (
            <Alert severity="warning">Aurora-Link に届かないため、いまは始められません。</Alert>
          ) : st.sources.length === 0 ? (
            <Typography variant="body2" color="text.secondary">
              引っ越し元にできる鯖がありません（この鯖とログイン共有をしていて、引っ越しに対応している鯖だけ選べます）。
            </Typography>
          ) : (
            <Stack direction={{ xs: 'column', sm: 'row' }} spacing={1} alignItems={{ sm: 'center' }}>
              <FormControl size="small" sx={{ minWidth: 220, flex: 1 }}>
                <InputLabel id="move-from-label">引っ越し元の鯖</InputLabel>
                <Select labelId="move-from-label" label="引っ越し元の鯖" value={from} onChange={(e) => setFrom(e.target.value)}>
                  {st.sources.map((s) => (
                    <MenuItem key={s.node_id} value={s.node_id}>
                      {s.name || s.node_id_display}
                      {!s.online && '（オフライン）'}
                    </MenuItem>
                  ))}
                </Select>
              </FormControl>
              <Button variant="contained" onClick={begin} disabled={!from || busy}>
                {busy ? <CircularProgress size={20} color="inherit" /> : 'コードを出す'}
              </Button>
            </Stack>
          )}
        </Stack>
      ) : (
        !out &&
        !inn &&
        st.start_problem && (
          <Typography variant="body2" color="text.secondary">
            {st.start_problem}
          </Typography>
        )
      )}
      {error && (
        <Alert severity="error" sx={{ mt: 1 }}>
          {error}
        </Alert>
      )}
      {message && (
        <Alert severity={message.ok ? 'success' : 'warning'} sx={{ mt: 1 }}>
          {message.text}
        </Alert>
      )}
    </Box>
  );
};
