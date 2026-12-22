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
  TextField,
  Typography,
} from '@mui/material';
import ContentCopyIcon from '@mui/icons-material/ContentCopy';
import { copyText } from '../utils/clipboard';
import {
  AuroraHomeLeaveCheck,
  AuroraHomeLink,
  AuroraHomeLinkStatus,
  AuroraMovePeer,
  AuroraMoveStart,
  auroraLoginApi,
  loginErrorText,
  moveTimeText,
} from '../api/auroraLogin';
import { ConfirmDialog } from './ConfirmDialog';
import { useAuth } from '../context/AuthContext';
import { CodeBig, mmss } from './AuroraLoginPanel';
import { invalidateMoveNotices } from './AuroraMoveNotice';

/**
 * セキュリティ設定の「ホーム」（Docs/AuroraLoginMultiHome.md 3.7）。
 *  - 組に入っていない：この鯖を、ほかの鯖のアカウントのもう 1 つのホームにする（今のホームを選ぶ → 確かめ直し → コード）
 *  - 予約中：相手・決まる日時・取り消し
 *  - 組のあと：ホームの 2 つと、相手の鯖で許可している鯖とのつながり。[この鯖をホームから外す]（5.1）・相手に 30 日届かなければ [組を終える]（6.2）
 *  - 組が終わったあと：外した・相手が外した・終えた。前の組のころ相手で許可していた鯖に入り直すよう勧める
 * 鯖A（許可した側）と鯖C（始めた側）のどちらでも同じ形で出す。
 */

const DAY = 24 * 60 * 60;

const LAST_TEXT: Record<string, string> = {
  cancelled: '取り消されました',
  failed: '相手の鯖に長く届かなかったため、組を作れませんでした',
  denied: '相手の鯖で拒否されました',
  expired: '要求の期限が切れました',
};

const CANCELLED_BY_TEXT: Record<string, string> = {
  self: 'あなたが取り消しました',
  peer: '相手の鯖で取り消されました',
  admin: 'この鯖の管理者が取り消しました',
  password: 'パスワードを変えたので取り消しました',
  temp_password: '仮パスワードが出されたので取り消しました',
  mfa: '二段階認証を有効にしたので取り消しました',
  logout_others: 'ほかの端末をログアウトさせたので取り消しました',
  system: '相手が予約を受け取らなかったか、条件を満たさなくなったので取り消しました',
};

const PeerList = ({ peers, peerName }: { peers: AuroraMovePeer[]; peerName: string }) => {
  const list = peers.filter((p) => !p.self);
  if (list.length === 0) return null;
  return (
    <Box>
      <Typography variant="body2" sx={{ mt: 1 }}>
        「{peerName}」で許可している鯖と、この鯖とのつながり：
      </Typography>
      <List dense disablePadding>
        {list.map((p) => (
          <ListItem key={p.node_id_display} disableGutters>
            <ListItemText
              primary={`${p.name || '(名前なし)'}：${p.connected ? 'つながっています ✓' : 'つながっていません'}`}
              secondary={
                <>
                  {!p.connected &&
                    `この鯖からその鯖に入るには、この鯖かその鯖の管理者につないでもらってください（「${peerName}」からは今までどおり入れます）。`}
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

/** コードを出して、今のホームの許可を待つ。 */
const HomeWait = ({ start, onEnd }: { start: AuroraMoveStart; onEnd: (msg?: string, ok?: boolean) => void }) => {
  const deadline = useRef(Date.now() + start.expires_in * 1000);
  const [left, setLeft] = useState(start.expires_in);
  const [copied, setCopied] = useState(false);
  const done = useRef(false);
  const name = start.from_name || '今のホーム';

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
          const r = await auroraLoginApi.homeLinkPoll();
          if (r.state === 'waiting') {
            done.current = true;
            onEnd('ホームを増やす予約ができました。', true);
          } else if (r.state === 'denied') {
            done.current = true;
            onEnd(`「${name}」で拒否されました。`);
          } else if (r.state !== 'pending' && r.state !== 'requested') {
            done.current = true;
            onEnd('要求が終わりました。状態を確かめてください。');
          }
        } catch (err) {
          const st = axios.isAxiosError(err) ? err.response?.status : undefined;
          if (!(st === 429 || st === 502 || st === 503 || st === undefined)) {
            done.current = true;
            onEnd(loginErrorText(err, '要求が終わりました。'));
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
  }, [start, onEnd, name]);

  const cancel = async () => {
    done.current = true;
    try {
      await auroraLoginApi.homeLinkCancel();
      onEnd();
    } catch (err) {
      onEnd(loginErrorText(err, '取り下げられませんでした。'), false);
    }
  };

  return (
    <Stack spacing={2}>
      <Typography variant="body2">
        「<strong>{name}</strong>」で、ホームを増やすことを許可してください。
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
                {name}
              </Link>
            ) : (
              name
            )}
            を開いて、今のアカウントでログインします。
          </Typography>
        </li>
        <li>
          <Typography variant="body2">「ほかの鯖へのログインを許可」を開き、上のコードを入れます。</Typography>
        </li>
        <li>
          <Typography variant="body2">相手がこの鯖か確かめ、パスワードを入れ直して「増やす」を押します。</Typography>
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

/** 予約中・組のあとの状態。 */
const LinkState = ({
  link,
  busy,
  onCancel,
  onLeave,
  onEnd,
}: {
  link: AuroraHomeLink;
  busy: boolean;
  onCancel: () => void;
  onLeave: () => void;
  onEnd: () => void;
}) => {
  const peer = link.peer_name || 'ほかの鯖';
  const silentDays = link.last_ok_at ? Math.floor((Date.now() / 1000 - link.last_ok_at) / DAY) : 0;
  const nodeId = (
    <Box sx={{ fontFamily: 'monospace', fontSize: '0.75rem', wordBreak: 'break-all', mt: 0.5 }}>{link.peer_node_id_display}</Box>
  );
  if (link.state === 'requested') {
    return (
      <Alert severity="info" action={<Button color="inherit" size="small" onClick={onCancel} disabled={busy}>やめる</Button>}>
        「{peer}」の許可を待っています。
      </Alert>
    );
  }
  if (link.state === 'waiting') {
    return (
      <Alert severity="warning">
        <AlertTitle>「{peer}」をホームに足す予約があります</AlertTitle>
        {link.effective_at && <>{moveTimeText(link.effective_at)} に決まります。</>}
        決まると、ほかの鯖のこのアカウントに、この鯖からも「{peer}」からも入れるようになります。
        {!link.acked && <>「{peer}」がまだ予約を受け取っていません（受け取らないまま決まる時刻になると、取り消されます）。</>}
        心当たりがなければ取り消して、パスワードを変えてください。
        {nodeId}
        <Button color="warning" variant="contained" size="small" onClick={onCancel} disabled={busy} sx={{ mt: 1 }}>
          予約を取り消す
        </Button>
      </Alert>
    );
  }
  if (link.state !== 'done') {
    return <Alert severity="info">「{peer}」とのホームを増やす要求：{LAST_TEXT[link.state] ?? link.state}</Alert>;
  }
  return (
    <Stack spacing={1}>
      {link.paired ? (
        <Alert severity="success">
          <AlertTitle sx={{ mb: 0.5 }}>ホーム：この鯖・「{peer}」</AlertTitle>
          ほかの鯖のこのアカウントには、この鯖からも「{peer}」からも入れます。パスワードの変更などは、鯖ごとに効きます（もう片方のログインは切れません）。
          {nodeId}
        </Alert>
      ) : (
        <Alert severity="info">
          決まりました。「{peer}」の証明を受け取るのを待っています（届くまで、はじめの 1 日は 5 分ごと、そのあとは 1 時間ごとに聞きます）。
        </Alert>
      )}
      {link.peer_state === 'you_left' && (
        <Alert severity="warning">
          「{peer}」は、この鯖がもう組から外したと記録しています（この鯖をバックアップから戻したのかもしれません）。ほかの鯖にもそう伝わるよう、もう一度［この鯖をホームから外す］を押してください。
        </Alert>
      )}
      {link.peer_state === 'not_found' && (
        <Alert severity="warning">
          「{peer}」に組の記録がありません（「{peer}」をバックアップから戻したのかもしれません）。この鯖の管理者に相談してください。
        </Alert>
      )}
      {link.peer_account === 'gone' && <Alert severity="warning">「{peer}」のアカウントは消されました。この鯖からは今までどおり入れます。</Alert>}
      {link.peer_account === 'revoked' && <Alert severity="warning">「{peer}」のアカウントは止められています。この鯖からは今までどおり入れます。</Alert>}
      {silentDays >= 1 && (
        <Typography variant="body2" color="warning.main">
          「{peer}」に {silentDays} 日届いていません。
        </Typography>
      )}
      {link.can_end && (
        <Typography variant="body2" color="text.secondary">
          「{peer}」に 30 日届いていないので、組を終えられます（「{peer}」が別のノード ID で戻ったときなど）。
        </Typography>
      )}
      {link.paired && (
        <Stack direction="row" spacing={1} flexWrap="wrap" useFlexGap>
          <Button size="small" color="error" variant="outlined" onClick={onLeave} disabled={busy}>
            この鯖をホームから外す
          </Button>
          {link.can_end && (
            <Button size="small" color="warning" variant="outlined" onClick={onEnd} disabled={busy}>
              組を終える
            </Button>
          )}
        </Stack>
      )}
    </Stack>
  );
};

/** 組が終わったあと（外した・相手が外した・終えた）。 */
const EndedState = ({ last }: { last: AuroraHomeLink }) => {
  const peer = last.peer_name || 'ほかの鯖';
  const when = last.left_at ? `${moveTimeText(last.left_at)} に` : '';
  const reenter = last.reenter ?? [];
  return (
    <Stack spacing={1} sx={{ mb: 2 }}>
      {last.state === 'left' && (
        <Alert severity="info">
          {when}この鯖を、「{peer}」とのホームの組から外しました。ほかの鯖のこのアカウントには、「{peer}」から入ってください。{''}
          この鯖のアカウントは、ふつうのアカウントに戻りました（このアカウントでは、ほかの鯖のアカウントを引っ越せません）。
        </Alert>
      )}
      {last.state === 'peer_left' && (
        <Alert severity="info">
          {when}「{peer}」がホームの組から外れました。この鯖のアカウントは、ふつうのアカウントに戻りました。ほかの鯖のこのアカウントには、この鯖から今までどおり入れます。
        </Alert>
      )}
      {last.state === 'ended' && last.ended_by === 'peer' && (
        <Alert severity="info">
          {when}「{peer}」が組を終えました。この鯖のアカウントは、ふつうのアカウントに戻りました。ほかの鯖のこのアカウントには、この鯖から今までどおり入れます。{''}
          「{peer}」からも入れるままです（外すには、各鯖の管理者に頼みます）。
        </Alert>
      )}
      {last.state === 'ended' && last.ended_by !== 'peer' && (
        <Alert severity="info">
          {when}「{peer}」との組を終えました。この鯖のアカウントは、ふつうのアカウントに戻りました。ほかの鯖のこのアカウントには、この鯖から今までどおり入れます。{''}
          「{peer}」からも入れるままです（外すには、各鯖の管理者に頼みます）。
        </Alert>
      )}
      {last.state !== 'left' && reenter.length > 0 && (
        <Alert severity="warning">
          前の組のころ「{peer}」で許可していて、この鯖からまだ入っていない鯖があります。次の組を作る前に、この鯖から一度ずつ入ってください（入らないまま次の組を作ると、
          その鯖では、この鯖から入ると別のアカウントになることがあります）：{reenter.join('・')}
        </Alert>
      )}
    </Stack>
  );
};

/** [この鯖をホームから外す] の確かめ（Docs/AuroraLoginMultiHome.md 3.7・5.1）。開くと相手に今の状態を聞く。 */
const LeaveDialog = ({
  link,
  isLocal,
  needMfa,
  onClose,
  onDone,
}: {
  link: AuroraHomeLink;
  isLocal: boolean;
  needMfa: boolean;
  onClose: () => void;
  onDone: (msg: string) => void;
}) => {
  const peer = link.peer_name || 'ほかの鯖';
  const [check, setCheck] = useState<AuroraHomeLeaveCheck | null>(null);
  const [password, setPassword] = useState('');
  const [mfaCode, setMfaCode] = useState('');
  const [askMfa, setAskMfa] = useState(needMfa);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const recheck = useCallback(async () => {
    try {
      setCheck(await auroraLoginApi.homeLeaveCheck());
    } catch (err) {
      setError(loginErrorText(err, '相手の状態を確かめられませんでした。'));
    }
  }, []);
  useEffect(() => {
    recheck();
  }, [recheck]);
  const submit = async () => {
    if (!check) return;
    setBusy(true);
    setError('');
    try {
      await auroraLoginApi.homeLeave({
        password: isLocal ? password : undefined,
        mfa_code: isLocal && askMfa ? mfaCode : undefined,
        confirm: '外す',
        accept_unreachable: !check.peer_reached,
      });
      onDone(`この鯖を、ホームから外しました。ほかの鯖のこのアカウントには、「${peer}」から入ってください。`);
    } catch (err) {
      const data = (err as { response?: { data?: { mfa_required?: boolean; peer_unreachable?: boolean } } }).response?.data;
      if (data?.mfa_required) setAskMfa(true);
      setError(loginErrorText(err, '外せませんでした。'));
      if (data?.peer_unreachable) recheck();
    } finally {
      setPassword('');
      setMfaCode('');
      setBusy(false);
    }
  };
  return (
    <ConfirmDialog
      open
      title="この鯖をホームから外す"
      confirmLabel="外す"
      color="error"
      busy={busy}
      error={error}
      disabled={!check || check.peer_left || (isLocal && (!password || (askMfa && !mfaCode)))}
      typeWord={check && !check.peer_left ? '外す' : undefined}
      onConfirm={submit}
      onClose={onClose}
    >
      {!check ? (
        <Stack direction="row" spacing={1} alignItems="center">
          <CircularProgress size={16} />
          <Typography variant="body2">「{peer}」の今の状態を確かめています</Typography>
        </Stack>
      ) : check.peer_left ? (
        <Alert severity="info">
          「{peer}」がもう組から外れているので、外せません（最後の 1 つのホームです）。この鯖のアカウントは、ふつうのアカウントに戻っています。
        </Alert>
      ) : (
        <Stack spacing={1.5}>
          <Typography variant="body2">
            外すと、ほかの鯖のこのアカウントには、<strong>「{peer}」からしか入れなくなります</strong>。この鯖からは戻せません（戻すには、各鯖の管理者に頼みます）。
          </Typography>
          <Alert severity="error">
            <strong>「{peer}」に心当たりがなければ、外さないでください。</strong>
            外すと、アカウントを「{peer}」の持ち主に渡すことになります。その場合は、各鯖の管理者に「{peer} を外す」を頼んでください
            {check.ask_servers.length > 0 ? `：${check.ask_servers.join('・')}` : '。'}
          </Alert>
          {check.not_entered.length > 0 && (
            <Typography variant="body2">
              「{peer}」からまだ入っていない鯖では、「{peer}」から一度入るまで、このアカウントに入れません：{check.not_entered.join('・')}
            </Typography>
          )}
          {!check.peer_reached && (
            <Alert severity="warning">「{peer}」に届きません。「{peer}」がもう外していると、どちらからも入れなくなります。</Alert>
          )}
          {isLocal ? (
            <>
              <input type="text" name="username" autoComplete="username" value="" readOnly hidden />
              <TextField
                size="small"
                fullWidth
                type="password"
                label="この鯖のパスワード"
                autoComplete="current-password"
                value={password}
                onChange={(e) => setPassword(e.target.value)}
              />
              {askMfa && (
                <TextField
                  size="small"
                  fullWidth
                  label="6 桁のコード または 予備コード"
                  autoComplete="one-time-code"
                  value={mfaCode}
                  onChange={(e) => setMfaCode(e.target.value)}
                />
              )}
            </>
          ) : (
            <Typography variant="body2" color="text.secondary">
              確かめのため、この鯖にログインし直してから 10 分以内に外してください。
            </Typography>
          )}
        </Stack>
      )}
    </ConfirmDialog>
  );
};

/** [組を終える]（相手に 30 日届かない。Docs/AuroraLoginMultiHome.md 6.2）。 */
const EndDialog = ({
  link,
  isLocal,
  needMfa,
  onClose,
  onDone,
}: {
  link: AuroraHomeLink;
  isLocal: boolean;
  needMfa: boolean;
  onClose: () => void;
  onDone: (msg: string) => void;
}) => {
  const peer = link.peer_name || 'ほかの鯖';
  const [password, setPassword] = useState('');
  const [mfaCode, setMfaCode] = useState('');
  const [askMfa, setAskMfa] = useState(needMfa);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const submit = async () => {
    setBusy(true);
    setError('');
    try {
      await auroraLoginApi.homeEnd({ password: isLocal ? password : undefined, mfa_code: isLocal && askMfa ? mfaCode : undefined, confirm: '終える' });
      onDone(`「${peer}」との組を終えました。`);
    } catch (err) {
      const data = (err as { response?: { data?: { mfa_required?: boolean } } }).response?.data;
      if (data?.mfa_required) setAskMfa(true);
      setError(loginErrorText(err, '終えられませんでした。'));
    } finally {
      setPassword('');
      setMfaCode('');
      setBusy(false);
    }
  };
  return (
    <ConfirmDialog
      open
      title="組を終える"
      confirmLabel="終える"
      color="warning"
      busy={busy}
      error={error}
      disabled={isLocal && (!password || (askMfa && !mfaCode))}
      typeWord="終える"
      onConfirm={submit}
      onClose={onClose}
    >
      <Stack spacing={1.5}>
        <Typography variant="body2">
          「{peer}」に 30 日届いていません。組を終えると、この鯖のアカウントはふつうのアカウントに戻り、別の鯖と組めるようになります。
          ほかの鯖のこのアカウントには、この鯖から今までどおり入れます。
        </Typography>
        <Typography variant="body2" color="text.secondary">
          「{peer}」の行は、ほかの鯖ではその鯖の管理者が外すまで残ります。「{peer}」が戻ってきても、組は終わったままです。
        </Typography>
        {isLocal ? (
          <>
            <input type="text" name="username" autoComplete="username" value="" readOnly hidden />
            <TextField
              size="small"
              fullWidth
              type="password"
              label="この鯖のパスワード"
              autoComplete="current-password"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
            />
            {askMfa && (
              <TextField
                size="small"
                fullWidth
                label="6 桁のコード または 予備コード"
                autoComplete="one-time-code"
                value={mfaCode}
                onChange={(e) => setMfaCode(e.target.value)}
              />
            )}
          </>
        ) : (
          <Typography variant="body2" color="text.secondary">
            確かめのため、この鯖にログインし直してから 10 分以内に終えてください。
          </Typography>
        )}
      </Stack>
    </ConfirmDialog>
  );
};

export const AuroraHomeLinkSection = () => {
  const { user } = useAuth();
  const [st, setSt] = useState<AuroraHomeLinkStatus | null>(null);
  const [error, setError] = useState('');
  const [message, setMessage] = useState<{ ok: boolean; text: string } | null>(null);
  const [from, setFrom] = useState('');
  const [password, setPassword] = useState('');
  const [mfaCode, setMfaCode] = useState('');
  const [needMfa, setNeedMfa] = useState(false);
  const [start, setStart] = useState<AuroraMoveStart | null>(null);
  const [busy, setBusy] = useState(false);
  const [dialog, setDialog] = useState<'leave' | 'end' | null>(null);
  const starting = useRef(false);
  const isLocal = user?.provider === 'local';

  const load = useCallback(async () => {
    try {
      setSt(await auroraLoginApi.homeLinkStatus());
      setError('');
    } catch (err) {
      setError(loginErrorText(err, '読み込めませんでした。'));
    }
  }, []);
  useEffect(() => {
    load();
  }, [load]);
  useEffect(() => {
    if (!isLocal) return;
    axios
      .get<{ enabled: boolean }>('/api/auth/mfa')
      .then((r) => setNeedMfa(!!r.data.enabled))
      .catch(() => setNeedMfa(false));
  }, [isLocal]);

  const onEnd = useCallback(
    (msg?: string, ok?: boolean) => {
      setStart(null);
      setMessage(msg ? { ok: !!ok, text: msg } : null);
      if (ok) invalidateMoveNotices();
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
      setStart(await auroraLoginApi.homeLinkStart({ from, password: isLocal ? password : undefined, mfa_code: isLocal && needMfa ? mfaCode : undefined }));
    } catch (err) {
      setError(loginErrorText(err, '始められませんでした。'));
    } finally {
      setPassword('');
      setMfaCode('');
      starting.current = false;
      setBusy(false);
    }
  };

  const cancel = async () => {
    setBusy(true);
    setError('');
    try {
      await auroraLoginApi.homeLinkCancel();
      invalidateMoveNotices();
      setMessage({ ok: true, text: st.link?.state === 'waiting' ? '予約を取り消しました。心当たりがなければ、パスワードを変えてください。' : '要求を取り下げました。' });
    } catch (err) {
      setError(loginErrorText(err, '取り消せませんでした。'));
    } finally {
      setBusy(false);
      load();
    }
  };

  const days = Math.round(st.delay_hours / 24);
  const link = st.link;
  const last = st.last;

  return (
    <Box>
      <Typography variant="h6" gutterBottom>
        ホーム
      </Typography>

      {link && !start && (
        <LinkState link={link} busy={busy} onCancel={cancel} onLeave={() => setDialog('leave')} onEnd={() => setDialog('end')} />
      )}
      {link && (link.state === 'waiting' || link.state === 'done') && <PeerList peers={link.peers} peerName={link.peer_name || 'ほかの鯖'} />}
      {!link && last && !start && (last.state === 'left' || last.state === 'peer_left' || last.state === 'ended') && <EndedState last={last} />}
      {!link && last && !start && LAST_TEXT[last.state] && (
        <Alert severity="info" sx={{ mb: 2 }}>
          「{last.peer_name || 'ほかの鯖'}」とのホームを増やす要求：{LAST_TEXT[last.state] ?? last.state}
          {last.state === 'cancelled' && last.cancelled_by && <>（{CANCELLED_BY_TEXT[last.cancelled_by] ?? last.cancelled_by}）</>}
        </Alert>
      )}

      {start ? (
        <HomeWait start={start} onEnd={onEnd} />
      ) : st.can_start ? (
        <Stack spacing={1.5}>
          <Typography variant="body2" color="text.secondary">
            ほかの鯖にある、あなたのアカウント（今のホーム）に、この鯖のアカウントをもう 1 つのホームとして足します。足すと、つながっている鯖の
            同じアカウント（作品・チームはそのまま）に、どちらの鯖からでも入れるようになり、片方の鯖が止まっても、もう片方から入れます。
            決まるのは、今のホームで許可してから {days} 日後です。ホームは 2 つまでです。
          </Typography>
          <Typography variant="body2" color="text.secondary">
            この鯖の管理者は、ほかの鯖のあなたのアカウントに入れるようになります。信じられる鯖のときだけ足してください。
          </Typography>
          {st.unavailable ? (
            <Alert severity="warning">Aurora-Link に届かないため、いまは始められません。</Alert>
          ) : st.sources.length === 0 ? (
            <Typography variant="body2" color="text.secondary">
              選べる鯖がありません（この鯖とログイン共有をしていて、ホームを増やす機能に対応している鯖だけ選べます）。
            </Typography>
          ) : (
            <Stack spacing={1}>
              <FormControl size="small" fullWidth>
                <InputLabel id="home-from-label">今のホームの鯖</InputLabel>
                <Select labelId="home-from-label" label="今のホームの鯖" value={from} onChange={(e) => setFrom(e.target.value)}>
                  {st.sources.map((s) => (
                    <MenuItem key={s.node_id} value={s.node_id}>
                      {s.name || s.node_id_display}
                      {!s.online && '（オフライン）'}
                    </MenuItem>
                  ))}
                </Select>
              </FormControl>
              {isLocal ? (
                <>
                  <input type="text" name="username" autoComplete="username" value="" readOnly hidden />
                  <TextField
                    size="small"
                    fullWidth
                    type="password"
                    label="この鯖のパスワード"
                    helperText="確かめのため、この鯖のパスワードを入れ直してください"
                    autoComplete="current-password"
                    value={password}
                    onChange={(e) => setPassword(e.target.value)}
                  />
                  {needMfa && (
                    <TextField
                      size="small"
                      fullWidth
                      label="6 桁のコード または 予備コード"
                      autoComplete="one-time-code"
                      value={mfaCode}
                      onChange={(e) => setMfaCode(e.target.value)}
                    />
                  )}
                </>
              ) : (
                <Typography variant="body2" color="text.secondary">
                  確かめのため、この鯖にログインし直してから 10 分以内に始めてください。
                </Typography>
              )}
              <Box>
                <Button variant="contained" onClick={begin} disabled={!from || busy || (isLocal && (!password || (needMfa && !mfaCode)))}>
                  {busy ? <CircularProgress size={20} color="inherit" /> : 'コードを出す'}
                </Button>
              </Box>
            </Stack>
          )}
        </Stack>
      ) : (
        !link &&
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
      {link && dialog === 'leave' && (
        <LeaveDialog
          link={link}
          isLocal={isLocal}
          needMfa={needMfa}
          onClose={() => setDialog(null)}
          onDone={(msg) => {
            setDialog(null);
            setMessage({ ok: true, text: msg });
            invalidateMoveNotices();
            load();
          }}
        />
      )}
      {link && dialog === 'end' && (
        <EndDialog
          link={link}
          isLocal={isLocal}
          needMfa={needMfa}
          onClose={() => setDialog(null)}
          onDone={(msg) => {
            setDialog(null);
            setMessage({ ok: true, text: msg });
            load();
          }}
        />
      )}
    </Box>
  );
};
