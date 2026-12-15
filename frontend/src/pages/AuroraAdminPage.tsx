import { ReactNode, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Link as RouterLink } from 'react-router-dom';
import {
  Alert,
  AlertTitle,
  Box,
  Button,
  Checkbox,
  Chip,
  CircularProgress,
  Container,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  Divider,
  FormControl,
  FormControlLabel,
  FormHelperText,
  InputLabel,
  MenuItem,
  Paper,
  Select,
  Snackbar,
  Stack,
  Switch,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
  TextField,
  Typography,
} from '@mui/material';
import ContentCopyIcon from '@mui/icons-material/ContentCopy';
import RefreshIcon from '@mui/icons-material/Refresh';
import WarningAmberIcon from '@mui/icons-material/WarningAmber';
import { useAuth } from '../context/AuthContext';
import {
  AlertPolicy,
  AuroraEvent,
  AuroraInvite,
  AuroraPeerPatch,
  AuroraPeerStatus,
  AuroraSettings,
  AuroraStatus,
  MAX_INVITE_LEN,
  MAX_NAME_LEN,
  MAX_REASON_LEN,
  NOT_IN_USE_TEXT,
  auroraAdminApi,
  auroraErrorText,
  errorStatus,
  formatAgo,
  formatBytes,
  formatNodeId,
  formatUnixTime,
  isCoreMissing,
  nodeIdGroups,
  normalizeInviteCode,
  previewInvite,
  serverErrorCode,
} from '../api/aurora';

// 自動で読み直す間隔
const REFRESH_MS = 15000;

type Severity = 'success' | 'error' | 'info' | 'warning';
type Notify = (severity: Severity, text: string) => void;
type NameOf = (nodeId: string) => string;

// 出来事の種類（monitor.Kind）→ 日本語と色
const EVENT_KINDS: Record<string, { label: string; color: 'default' | 'error' | 'warning' | 'success' | 'info' }> = {
  unknown_path: { label: '決まりにないパス', color: 'warning' },
  bad_method: { label: '決まりにないメソッド', color: 'warning' },
  traversal: { label: 'パスの細工', color: 'error' },
  rate_limited: { label: '回数の上限を超えた', color: 'warning' },
  oversize_request: { label: '大きすぎる依頼', color: 'warning' },
  bad_signal: { label: '形の違う知らせ', color: 'warning' },
  identity_mismatch: { label: '鍵の食い違い', color: 'error' },
  invalid_response: { label: '形の違う応答', color: 'warning' },
  oversize_response: { label: '大きすぎる応答', color: 'warning' },
  bad_status: { label: '決まりにない応答コード', color: 'warning' },
  peer_report: { label: '他の鯖からの隔離の知らせ', color: 'warning' },
  quarantine: { label: '相手を隔離した', color: 'error' },
  release: { label: '隔離を解いた', color: 'success' },
  self_isolation: { label: 'この鯖の孤立化', color: 'error' },
  self_isolation_release: { label: '孤立を解いた', color: 'success' },
  peer_isolating: { label: '相手が孤立化した', color: 'error' },
  reported_us: { label: 'この鯖が隔離された', color: 'error' },
  tripwire: { label: 'トリップワイヤー', color: 'error' },
  info: { label: 'お知らせ', color: 'info' },
};

// 知らせの方針（store.Alert*）
const POLICY_LABELS: Record<AlertPolicy, string> = {
  off: '無視する',
  warn: '記録して画面に出すだけ',
  auto: '自動で隔離する',
};

const TRIPWIRE_LABELS: Record<string, string> = {
  internal_auth: '内部 API の鍵の誤りが続いた',
  core_violation: 'core から決まりにない依頼が続いた',
  file: 'ホストに isolate.request が置かれた',
};

// 孤立のきっかけ（Isolation.Source）を日本語にする
const sourceLabel = (s: string): string => {
  if (s === 'admin') return '管理者の操作';
  if (s === 'cli') return 'ホストからの操作（aurora-edge isolate）';
  if (s.startsWith('tripwire:')) {
    const name = s.slice('tripwire:'.length);
    return `トリップワイヤー（${TRIPWIRE_LABELS[name] ?? name}）`;
  }
  return s || '不明';
};

const LOCKED_TEXT = '間違いが続いたので、しばらく受け付けません。10 分ほど待ってからお試しください。';

/**
 * 文字列をクリップボードに写す。http（安全でない接続）では Clipboard API が使えないので、
 * 見えない textarea を選んで copy コマンドを使う。
 */
const copyText = async (text: string): Promise<boolean> => {
  try {
    if (window.isSecureContext && navigator.clipboard) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // 下の方法を試す
  }
  const ta = document.createElement('textarea');
  ta.value = text;
  ta.setAttribute('readonly', '');
  ta.style.position = 'fixed';
  ta.style.top = '0';
  ta.style.opacity = '0';
  document.body.appendChild(ta);
  ta.select();
  let ok = false;
  try {
    ok = document.execCommand('copy');
  } catch {
    ok = false;
  }
  document.body.removeChild(ta);
  return ok;
};

// --- 小さな部品 ---

/** 区切り付きの枠。 */
const Section = ({ title, action, children }: { title: string; action?: ReactNode; children: ReactNode }) => (
  <Paper sx={{ p: { xs: 2, sm: 3 } }}>
    <Stack direction="row" alignItems="center" justifyContent="space-between" spacing={2} sx={{ mb: 2 }}>
      <Typography variant="h6" component="h2">
        {title}
      </Typography>
      {action}
    </Stack>
    {children}
  </Paper>
);

/** 「項目：値」の 1 行。 */
const InfoRow = ({ label, children, mono }: { label: string; children: ReactNode; mono?: boolean }) => (
  <Stack direction={{ xs: 'column', sm: 'row' }} spacing={{ xs: 0, sm: 2 }} sx={{ py: 0.5 }}>
    <Typography variant="body2" color="text.secondary" sx={{ minWidth: 160, flexShrink: 0 }}>
      {label}
    </Typography>
    <Typography variant="body2" component="div" sx={{ wordBreak: 'break-all', fontFamily: mono ? 'monospace' : undefined }}>
      {children}
    </Typography>
  </Stack>
);

/** ノード ID を 4 文字ずつ大きく並べる（電話などで読み上げて確かめる用）。 */
const NodeIdBig = ({ id }: { id: string }) => (
  <Box
    sx={{
      fontFamily: 'monospace',
      fontSize: { xs: '1.05rem', sm: '1.3rem' },
      letterSpacing: '0.08em',
      display: 'flex',
      flexWrap: 'wrap',
      columnGap: 2,
      rowGap: 0.5,
      p: 1.5,
      bgcolor: 'grey.100',
      borderRadius: 1,
    }}
  >
    {nodeIdGroups(id).map((g, i) => (
      <Box component="span" key={i}>
        {g}
      </Box>
    ))}
  </Box>
);

/** 確かめるためのダイアログ。 */
const ConfirmDialog = ({
  open,
  title,
  children,
  confirmLabel,
  color = 'primary',
  busy,
  error,
  disabled,
  onConfirm,
  onClose,
}: {
  open: boolean;
  title: string;
  children: ReactNode;
  confirmLabel: string;
  color?: 'primary' | 'error';
  busy: boolean;
  error?: string;
  disabled?: boolean;
  onConfirm: () => void;
  onClose: () => void;
}) => (
  <Dialog open={open} onClose={busy ? undefined : onClose} maxWidth="sm" fullWidth>
    <DialogTitle>{title}</DialogTitle>
    <DialogContent>
      {children}
      {error && (
        <Alert severity="error" sx={{ mt: 2 }}>
          {error}
        </Alert>
      )}
    </DialogContent>
    <DialogActions>
      <Button onClick={onClose} disabled={busy}>
        やめる
      </Button>
      <Button onClick={onConfirm} variant="contained" color={color} disabled={busy || disabled}>
        {busy ? <CircularProgress size={20} color="inherit" /> : confirmLabel}
      </Button>
    </DialogActions>
  </Dialog>
);

/** 相手の状態の札。 */
const PeerStateChip = ({ peer }: { peer: AuroraPeerStatus }) => {
  if (peer.quarantined) return <Chip size="small" color="error" label="隔離中" />;
  if (!peer.enabled) return <Chip size="small" label="止めている" />;
  if (peer.remote_status === 'isolating') return <Chip size="small" color="error" variant="outlined" label="相手が孤立中" />;
  if (peer.online) return <Chip size="small" color="success" label="オンライン" />;
  return <Chip size="small" variant="outlined" label="オフライン" />;
};

// --- この鯖（名前・ノード ID・接続先・招待コード） ---

const ThisNodeSection = ({ status, notify }: { status: AuroraStatus; notify: Notify }) => {
  const [ttl, setTtl] = useState(168);
  const [invite, setInvite] = useState<AuroraInvite | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  const create = async () => {
    setBusy(true);
    setError('');
    try {
      setInvite(await auroraAdminApi.createInvite(ttl));
    } catch (err) {
      setInvite(null);
      setError(auroraErrorText(err, '招待コードを作れませんでした。'));
    } finally {
      setBusy(false);
    }
  };

  const copy = async () => {
    if (!invite) return;
    const ok = await copyText(invite.code);
    notify(ok ? 'success' : 'error', ok ? '招待コードをコピーしました。' : 'コピーできませんでした。コードを選んでコピーしてください。');
  };

  const { udp, tcp, up } = status.listening;
  const ports = [udp > 0 ? `UDP ${udp}` : '', tcp > 0 ? `TCP ${tcp}` : ''].filter(Boolean).join(' / ');
  const listening = up ? `${ports || 'なし'} で待ち受け中` : '止まっています（ポートは閉じています）';

  return (
    <Section title="この鯖">
      <InfoRow label="名前">{status.name || '(名前なし)'}</InfoRow>
      <InfoRow label="ノード ID" mono>
        {formatNodeId(status.node_id)}
      </InfoRow>
      <InfoRow label="接続先（招待に載る）">
        {status.endpoints.length > 0
          ? status.endpoints.join('、')
          : 'なし（相手からはつなげません。相手の招待に接続先があれば、こちらからつなぎに行きます）'}
      </InfoRow>
      <InfoRow label="待ち受け（コンテナの中）">{listening}</InfoRow>
      {status.tunnel_ip && (
        <InfoRow label="トンネルのアドレス" mono>
          {status.tunnel_ip}
        </InfoRow>
      )}
      {status.version && <InfoRow label="版">{status.version}</InfoRow>}

      <Divider sx={{ my: 2 }} />
      <Typography variant="subtitle1" fontWeight={700}>
        招待コード
      </Typography>
      <Typography variant="body2" color="text.secondary" sx={{ mb: 2 }}>
        相手の鯖の管理者に渡してください。秘密の情報は入っていませんが、相手は追加する前に、表示されたノード ID が上の ID と同じかを電話などであなたと確かめます。
        両方の鯖がおたがいの招待コードを追加すると、つながります。
      </Typography>
      <Stack direction={{ xs: 'column', sm: 'row' }} spacing={2} alignItems={{ sm: 'center' }}>
        <FormControl size="small" sx={{ minWidth: 140 }}>
          <InputLabel id="aurora-invite-ttl">有効期限</InputLabel>
          <Select<number> labelId="aurora-invite-ttl" label="有効期限" value={ttl} onChange={(e) => setTtl(Number(e.target.value))}>
            <MenuItem value={24}>1 日</MenuItem>
            <MenuItem value={168}>7 日</MenuItem>
            <MenuItem value={720}>30 日</MenuItem>
          </Select>
        </FormControl>
        <Button variant="contained" onClick={create} disabled={busy}>
          {busy ? <CircularProgress size={20} color="inherit" /> : '招待コードを作る'}
        </Button>
      </Stack>
      {error && (
        <Alert severity="error" sx={{ mt: 2 }}>
          {error}
        </Alert>
      )}
      {invite && (
        <Box sx={{ mt: 2 }}>
          <TextField
            value={invite.code}
            fullWidth
            multiline
            minRows={3}
            label="招待コード"
            InputProps={{ readOnly: true, sx: { fontFamily: 'monospace', fontSize: 13, wordBreak: 'break-all' } }}
            onFocus={(e) => e.target.select()}
          />
          <Stack direction="row" spacing={2} alignItems="center" sx={{ mt: 1 }}>
            <Button variant="outlined" startIcon={<ContentCopyIcon />} onClick={copy}>
              コピー
            </Button>
            <Typography variant="caption" color="text.secondary">
              期限：{formatUnixTime(invite.expires_at)}
            </Typography>
          </Stack>
        </Box>
      )}
    </Section>
  );
};

// --- 設定 ---

interface SettingsForm {
  enabled: boolean;
  share_enabled: boolean;
  node_name: string;
  alert_policy: AlertPolicy;
  alert_threshold: string;
  quarantine_threshold: string;
}

const toForm = (s: AuroraSettings): SettingsForm => ({
  enabled: s.enabled,
  share_enabled: s.share_enabled,
  node_name: s.node_name,
  alert_policy: s.alert_policy,
  alert_threshold: String(s.alert_threshold),
  quarantine_threshold: String(s.quarantine_threshold),
});

const SettingsSection = ({
  settings,
  onSaved,
  notify,
}: {
  settings: AuroraSettings;
  onSaved: (st: AuroraStatus) => void;
  notify: Notify;
}) => {
  const [form, setForm] = useState<SettingsForm>(() => toForm(settings));
  // 書きかけのあいだは、自動の読み直しで入力を上書きしない
  const [dirty, setDirty] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const serverKey = JSON.stringify(settings);

  useEffect(() => {
    if (!dirty) setForm(toForm(settings));
    // settings の中身が変わったときだけ（オブジェクトは読み直すたびに作り直される）
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [serverKey, dirty]);

  const change = <K extends keyof SettingsForm>(key: K, value: SettingsForm[K]) => {
    setForm((f) => ({ ...f, [key]: value }));
    setDirty(true);
  };

  const name = form.node_name.trim();
  const nameLen = Array.from(name).length;
  const alertThreshold = Number(form.alert_threshold);
  const quarantineThreshold = Number(form.quarantine_threshold);
  const nameError = nameLen === 0 ? '名前を入れてください。' : nameLen > MAX_NAME_LEN ? `${MAX_NAME_LEN} 文字までです。` : '';
  const alertError =
    !/^\d+$/.test(form.alert_threshold) || alertThreshold < 1 || alertThreshold > 10 ? '1〜10 の整数にしてください。' : '';
  const quarantineError =
    form.quarantine_threshold.trim() === '' || !Number.isFinite(quarantineThreshold) || quarantineThreshold < 10 || quarantineThreshold > 10000
      ? '10〜10000 の数にしてください。'
      : '';
  const invalid = !!(nameError || alertError || quarantineError);

  const save = async () => {
    if (invalid) return;
    setBusy(true);
    setError('');
    try {
      const st = await auroraAdminApi.updateSettings({
        enabled: form.enabled,
        share_enabled: form.share_enabled,
        node_name: name,
        alert_policy: form.alert_policy,
        alert_threshold: alertThreshold,
        quarantine_threshold: quarantineThreshold,
      });
      setDirty(false);
      onSaved(st);
      notify('success', '設定を保存しました。');
    } catch (err) {
      setError(auroraErrorText(err, '設定を保存できませんでした。'));
    } finally {
      setBusy(false);
    }
  };

  const reset = () => {
    setForm(toForm(settings));
    setDirty(false);
    setError('');
  };

  return (
    <Section title="設定">
      <Stack spacing={2}>
        <Box>
          <FormControlLabel
            control={<Switch checked={form.enabled} onChange={(e) => change('enabled', e.target.checked)} />}
            label="Aurora-Link を使う"
          />
          <FormHelperText sx={{ mt: 0 }}>
            止めると、待ち受けのポートも閉じ、どの相手ともやり取りしなくなります。
          </FormHelperText>
        </Box>
        <Box>
          <FormControlLabel
            control={<Switch checked={form.share_enabled} onChange={(e) => change('share_enabled', e.target.checked)} />}
            label="この鯖の動画を見せる"
          />
          <FormHelperText sx={{ mt: 0 }}>
            見せるのは、ログインしていない人にも見える動画（公開・チームなし）だけです。相手ごとの「見せる」も ON のときだけ見せます。
          </FormHelperText>
        </Box>
        <TextField
          label="相手に見せるこの鯖の名前"
          value={form.node_name}
          onChange={(e) => change('node_name', e.target.value)}
          error={!!nameError}
          helperText={nameError || `${MAX_NAME_LEN} 文字まで`}
          inputProps={{ maxLength: MAX_NAME_LEN * 2 }}
          size="small"
          sx={{ maxWidth: 480 }}
        />
        <Stack direction={{ xs: 'column', md: 'row' }} spacing={2} alignItems={{ md: 'flex-start' }}>
          <FormControl size="small" sx={{ minWidth: 240 }}>
            <InputLabel id="aurora-alert-policy">他の鯖からの隔離の知らせ</InputLabel>
            <Select<AlertPolicy>
              labelId="aurora-alert-policy"
              label="他の鯖からの隔離の知らせ"
              value={form.alert_policy}
              onChange={(e) => change('alert_policy', e.target.value as AlertPolicy)}
            >
              {(Object.keys(POLICY_LABELS) as AlertPolicy[]).map((p) => (
                <MenuItem key={p} value={p}>
                  {POLICY_LABELS[p]}
                </MenuItem>
              ))}
            </Select>
            <FormHelperText>「自動」は、別々の鯖が下の数以上、同じ相手を隔離したと知らせてきたら、こちらでも隔離します。</FormHelperText>
          </FormControl>
          <TextField
            label="知らせのしきい値（鯖の数）"
            type="number"
            size="small"
            value={form.alert_threshold}
            onChange={(e) => change('alert_threshold', e.target.value)}
            error={!!alertError}
            helperText={alertError || '1〜10'}
            inputProps={{ min: 1, max: 10, step: 1 }}
            sx={{ width: 220 }}
          />
          <TextField
            label="隔離する点数"
            type="number"
            size="small"
            value={form.quarantine_threshold}
            onChange={(e) => change('quarantine_threshold', e.target.value)}
            error={!!quarantineError}
            helperText={quarantineError || '10〜10000。相手の不正の点数がこれ以上になったら自動で隔離します'}
            inputProps={{ min: 10, max: 10000, step: 1 }}
            sx={{ width: 260 }}
          />
        </Stack>
        {error && <Alert severity="error">{error}</Alert>}
        <Stack direction="row" spacing={2}>
          <Button variant="contained" onClick={save} disabled={busy || invalid || !dirty}>
            {busy ? <CircularProgress size={20} color="inherit" /> : '保存'}
          </Button>
          <Button onClick={reset} disabled={busy || !dirty}>
            元に戻す
          </Button>
        </Stack>
      </Stack>
    </Section>
  );
};

// --- 相手の表 ---

const PeersSection = ({
  status,
  onPeer,
  reload,
  notify,
  nameOf,
}: {
  status: AuroraStatus;
  onPeer: (p: AuroraPeerStatus) => void;
  reload: () => void;
  notify: Notify;
  nameOf: NameOf;
}) => {
  const [pending, setPending] = useState<Record<string, boolean>>({});
  const [confirm, setConfirm] = useState<{ kind: 'delete' | 'release'; peer: AuroraPeerStatus } | null>(null);
  const [confirmBusy, setConfirmBusy] = useState(false);
  const [confirmError, setConfirmError] = useState('');
  const threshold = status.settings.quarantine_threshold;

  const label = (p: AuroraPeerStatus) => p.name || formatNodeId(p.node_id);

  const patch = async (p: AuroraPeerStatus, change: AuroraPeerPatch, what: string, on: boolean) => {
    setPending((s) => ({ ...s, [p.node_id]: true }));
    try {
      onPeer(await auroraAdminApi.updatePeer(p.node_id, change));
      notify('success', `「${label(p)}」の「${what}」を${on ? ' ON ' : ' OFF '}にしました。`);
    } catch (err) {
      notify('error', auroraErrorText(err, '変えられませんでした。'));
    } finally {
      setPending((s) => ({ ...s, [p.node_id]: false }));
    }
  };

  const openConfirm = (kind: 'delete' | 'release', peer: AuroraPeerStatus) => {
    setConfirmError('');
    setConfirm({ kind, peer });
  };

  const runConfirm = async () => {
    if (!confirm) return;
    const { kind, peer } = confirm;
    setConfirmBusy(true);
    setConfirmError('');
    try {
      if (kind === 'delete') {
        await auroraAdminApi.deletePeer(peer.node_id);
        notify('success', `「${label(peer)}」を削除しました。`);
      } else {
        onPeer(await auroraAdminApi.releasePeer(peer.node_id));
        notify('success', `「${label(peer)}」の隔離を解きました。`);
      }
      setConfirm(null);
      reload();
    } catch (err) {
      setConfirmError(auroraErrorText(err, kind === 'delete' ? '削除できませんでした。' : '隔離を解けませんでした。'));
    } finally {
      setConfirmBusy(false);
    }
  };

  const toggles: { key: 'enabled' | 'allow_view' | 'allow_share'; label: string; help: string }[] = [
    { key: 'enabled', label: 'つなぐ', help: 'この相手とトンネルをつなぐ' },
    { key: 'allow_view', label: '見る', help: 'この鯖の利用者が相手の動画を見る' },
    { key: 'allow_share', label: '見せる', help: '相手にこの鯖の動画を見せる' },
  ];

  return (
    <Section title={`相手の鯖（${status.peers.length}）`}>
      {status.peers.length === 0 ? (
        <Typography color="text.secondary">
          まだ相手がいません。下の「相手を追加」に、相手の鯖の招待コードを貼ってください。
        </Typography>
      ) : (
        <TableContainer>
          <Table size="small">
            <TableHead>
              <TableRow>
                <TableCell>相手</TableCell>
                <TableCell>状態</TableCell>
                <TableCell>最後の通信</TableCell>
                <TableCell align="right">点数</TableCell>
                <TableCell>隔離の理由・知らせ</TableCell>
                {toggles.map((t) => (
                  <TableCell key={t.key} align="center" title={t.help}>
                    {t.label}
                  </TableCell>
                ))}
                <TableCell align="right">操作</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {status.peers.map((p) => {
                const busy = !!pending[p.node_id];
                return (
                  <TableRow key={p.node_id}>
                    <TableCell sx={{ minWidth: 180 }}>
                      <Typography variant="body2" fontWeight={700} sx={{ wordBreak: 'break-word' }}>
                        {p.name || '(名前なし)'}
                      </Typography>
                      <Typography variant="caption" display="block" sx={{ fontFamily: 'monospace' }}>
                        {formatNodeId(p.node_id)}
                      </Typography>
                      {(p.endpoint || p.endpoints.length > 0) && (
                        <Typography variant="caption" color="text.secondary" display="block" sx={{ wordBreak: 'break-all' }}>
                          {p.endpoint || p.endpoints.join('、')}
                        </Typography>
                      )}
                      {p.remote_version && (
                        <Typography variant="caption" color="text.secondary" display="block">
                          版 {p.remote_version}
                        </Typography>
                      )}
                    </TableCell>
                    <TableCell>
                      <PeerStateChip peer={p} />
                    </TableCell>
                    <TableCell sx={{ whiteSpace: 'nowrap' }}>
                      <Typography variant="body2">ハンドシェイク：{formatAgo(p.last_handshake)}</Typography>
                      <Typography variant="body2">心拍：{formatAgo(p.last_heartbeat)}</Typography>
                      <Typography variant="caption" color="text.secondary">
                        受信 {formatBytes(p.rx_bytes)}・送信 {formatBytes(p.tx_bytes)}
                      </Typography>
                    </TableCell>
                    <TableCell align="right">
                      <Typography
                        variant="body2"
                        color={p.score >= threshold ? 'error' : p.score >= threshold / 2 ? 'warning.main' : 'text.primary'}
                      >
                        {p.score.toFixed(1)}
                      </Typography>
                    </TableCell>
                    <TableCell sx={{ minWidth: 200 }}>
                      {p.quarantined && (
                        <Typography variant="body2" color="error" sx={{ wordBreak: 'break-word' }}>
                          {p.quarantine_reason || '理由なし'}
                          {p.quarantined_at > 0 && `（${formatUnixTime(p.quarantined_at)}）`}
                        </Typography>
                      )}
                      {p.reports.map((r) => (
                        <Typography key={r.by} variant="caption" color="text.secondary" display="block" sx={{ wordBreak: 'break-word' }}>
                          {nameOf(r.by)} から：{r.reason || '理由なし'}
                        </Typography>
                      ))}
                      {!p.quarantined && p.reports.length === 0 && (
                        <Typography variant="body2" color="text.secondary">
                          —
                        </Typography>
                      )}
                    </TableCell>
                    {toggles.map((t) => (
                      <TableCell key={t.key} align="center">
                        <Switch
                          size="small"
                          checked={p[t.key]}
                          disabled={busy}
                          onChange={(e) => patch(p, { [t.key]: e.target.checked }, t.label, e.target.checked)}
                          inputProps={{ 'aria-label': `${t.label}（${p.name || p.node_id}）` }}
                        />
                      </TableCell>
                    ))}
                    <TableCell align="right">
                      <Stack direction="row" spacing={1} justifyContent="flex-end">
                        {p.quarantined && (
                          <Button size="small" variant="outlined" disabled={busy} onClick={() => openConfirm('release', p)} sx={{ whiteSpace: 'nowrap' }}>
                            隔離を解く
                          </Button>
                        )}
                        <Button size="small" color="error" disabled={busy} onClick={() => openConfirm('delete', p)}>
                          削除
                        </Button>
                      </Stack>
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        </TableContainer>
      )}

      <ConfirmDialog
        open={!!confirm}
        title={confirm?.kind === 'delete' ? '相手を削除' : '隔離を解く'}
        confirmLabel={confirm?.kind === 'delete' ? '削除する' : '隔離を解く'}
        color={confirm?.kind === 'delete' ? 'error' : 'primary'}
        busy={confirmBusy}
        error={confirmError}
        onConfirm={runConfirm}
        onClose={() => setConfirm(null)}
      >
        {confirm && (
          <Stack spacing={1.5}>
            <Typography sx={{ wordBreak: 'break-word' }}>
              「{label(confirm.peer)}」（{formatNodeId(confirm.peer.node_id)}）
            </Typography>
            {confirm.kind === 'delete' ? (
              <Typography variant="body2">
                トンネルを切り、登録を消します。もう一度つなぐには、招待コードをやり取りし直す必要があります。
              </Typography>
            ) : (
              <>
                <Typography variant="body2">
                  隔離を解くと点数が 0 に戻り、またつなぎます。隔離の理由を確かめ、相手の管理者と話してから解いてください。
                </Typography>
                {confirm.peer.quarantine_reason && (
                  <Typography variant="body2" color="error" sx={{ wordBreak: 'break-word' }}>
                    隔離の理由：{confirm.peer.quarantine_reason}
                  </Typography>
                )}
              </>
            )}
          </Stack>
        )}
      </ConfirmDialog>
    </Section>
  );
};

// --- 相手の追加 ---

const AddPeerSection = ({ status, reload, notify }: { status: AuroraStatus; reload: () => void; notify: Notify }) => {
  const [code, setCode] = useState('');
  const [allowView, setAllowView] = useState(true);
  const [allowShare, setAllowShare] = useState(true);
  const [open, setOpen] = useState(false);
  const [checked, setChecked] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  const normalized = normalizeInviteCode(code);
  // 表示のためだけに真ん中を読む（署名・期限・鍵の一致はサーバーが確かめる）
  const preview = useMemo(() => (normalized ? previewInvite(normalized) : null), [normalized]);
  const expired = !!preview && preview.expires_at > 0 && preview.expires_at * 1000 < Date.now();
  const problem = !normalized
    ? ''
    : normalized.length > MAX_INVITE_LEN
      ? '招待コードが長すぎます。'
      : !preview
        ? '招待コードの形が違います（aurora1. で始まり、「.」で区切られた 3 つの部分からなる文字列です）。'
        : preview.node_id === status.node_id
          ? 'この鯖自身の招待コードです。相手の鯖の招待コードを貼ってください。'
          : status.peers.some((p) => p.node_id === preview.node_id)
            ? 'この相手はもう登録されています。'
            : expired
              ? '招待コードの期限が切れています。相手に作り直してもらってください。'
              : '';

  const openDialog = () => {
    setChecked(false);
    setError('');
    setOpen(true);
  };

  const submit = async () => {
    if (!preview || problem || !checked) return;
    setBusy(true);
    setError('');
    try {
      await auroraAdminApi.addPeer(normalized, allowView, allowShare);
      setOpen(false);
      setCode('');
      notify('success', `「${preview.name || formatNodeId(preview.node_id)}」を追加しました。相手もこの鯖の招待コードを追加すると、数十秒でつながります。`);
      reload();
    } catch (err) {
      setError(auroraErrorText(err, '追加できませんでした。'));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Section title="相手を追加">
      <Typography variant="body2" color="text.secondary" sx={{ mb: 2 }}>
        相手の鯖の管理者から受け取った招待コードを貼ってください。追加する前に、表示されるノード ID を相手と電話などで確かめます。
      </Typography>
      <TextField
        label="相手の招待コード"
        value={code}
        onChange={(e) => setCode(e.target.value)}
        fullWidth
        multiline
        minRows={3}
        inputProps={{ maxLength: MAX_INVITE_LEN * 2, spellCheck: false, autoComplete: 'off' }}
        InputProps={{ sx: { fontFamily: 'monospace', fontSize: 13 } }}
        error={!!problem}
        helperText={problem || ' '}
      />
      {preview && (
        <Box sx={{ mt: 1, p: 2, border: 1, borderColor: 'divider', borderRadius: 1 }}>
          <Typography variant="caption" color="text.secondary">
            招待コードの中身（まだ確かめていません）
          </Typography>
          <InfoRow label="名前">{preview.name || '(名前なし)'}</InfoRow>
          <InfoRow label="ノード ID" mono>
            {formatNodeId(preview.node_id)}
          </InfoRow>
          <InfoRow label="接続先">
            {preview.endpoints.length > 0 ? preview.endpoints.join('、') : 'なし（この鯖からはつなぎに行かず、相手からつないでくるのを待ちます）'}
          </InfoRow>
          {preview.expires_at > 0 && <InfoRow label="期限">{formatUnixTime(preview.expires_at)}</InfoRow>}
        </Box>
      )}
      <Stack direction={{ xs: 'column', sm: 'row' }} spacing={2} sx={{ mt: 1 }}>
        <FormControlLabel
          control={<Checkbox checked={allowView} onChange={(e) => setAllowView(e.target.checked)} />}
          label="相手の動画を見る"
        />
        <FormControlLabel
          control={<Checkbox checked={allowShare} onChange={(e) => setAllowShare(e.target.checked)} />}
          label="相手にこの鯖の動画を見せる"
        />
      </Stack>
      <Button variant="contained" sx={{ mt: 1 }} disabled={!preview || !!problem} onClick={openDialog}>
        ノード ID を確かめて追加する
      </Button>

      <ConfirmDialog
        open={open}
        title="ノード ID を確かめてください"
        confirmLabel="追加する"
        busy={busy}
        error={error}
        disabled={!checked}
        onConfirm={submit}
        onClose={() => setOpen(false)}
      >
        {preview && (
          <Stack spacing={2}>
            <Typography sx={{ wordBreak: 'break-word' }}>
              相手の名前：<strong>{preview.name || '(名前なし)'}</strong>
            </Typography>
            <NodeIdBig id={preview.node_id} />
            <Typography variant="body2">
              相手の鯖の管理者に、相手の画面の「この鯖」にあるノード ID を電話や対面で読み上げてもらい、上と 1 文字も違わないか確かめてください。
              違っていたら、招待コードがすり替えられているおそれがあります。追加しないでください。
            </Typography>
            <FormControlLabel
              control={<Checkbox checked={checked} onChange={(e) => setChecked(e.target.checked)} />}
              label="ノード ID を相手と確かめた"
            />
          </Stack>
        )}
      </ConfirmDialog>
    </Section>
  );
};

// --- 孤立中の帯（解除コードで解く） ---

const IsolatedBanner = ({
  status,
  onStatus,
  notify,
}: {
  status: AuroraStatus;
  onStatus: (st: AuroraStatus) => void;
  notify: Notify;
}) => {
  const [open, setOpen] = useState(false);
  const [code, setCode] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const iso = status.isolation;

  const submit = async () => {
    const c = code.trim();
    if (!c) return;
    setBusy(true);
    setError('');
    try {
      const st = await auroraAdminApi.releaseIsolation(c);
      setOpen(false);
      setCode('');
      onStatus(st);
      notify('success', '孤立を解きました。相手の鯖でこの鯖が隔離されているときは、相手の管理者に解いてもらってください。');
    } catch (err) {
      const s = errorStatus(err);
      if (s === 429 || /too many|locked|later/i.test(serverErrorCode(err))) setError(LOCKED_TEXT);
      else if (s === 403) setError('解除コードが違います。');
      else setError(auroraErrorText(err, '孤立を解けませんでした。'));
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      <Alert
        severity="error"
        action={
          <Button
            color="inherit"
            size="small"
            onClick={() => {
              setError('');
              setOpen(true);
            }}
          >
            孤立を解く
          </Button>
        }
      >
        <AlertTitle>この鯖は孤立中です</AlertTitle>
        <Typography variant="body2" sx={{ wordBreak: 'break-word' }}>
          理由：{iso.reason || '（なし）'}
        </Typography>
        <Typography variant="body2">きっかけ：{sourceLabel(iso.source)}</Typography>
        <Typography variant="body2">いつから：{formatUnixTime(iso.since)}</Typography>
        <Typography variant="body2" sx={{ mt: 1 }}>
          全部の相手とのトンネルを切り、ポートを閉じています。原因を取り除いてから解いてください。
        </Typography>
      </Alert>
      <ConfirmDialog
        open={open}
        title="孤立を解く"
        confirmLabel="解く"
        busy={busy}
        error={error}
        disabled={!code.trim()}
        onConfirm={submit}
        onClose={() => setOpen(false)}
      >
        <Stack spacing={2}>
          <Typography variant="body2">
            解除コード（XXXXX-XXXXX の形）を入れてください。解除コードは、ホストで <code>docker logs</code>（aurora-edge のコンテナ）か
            <code> docker exec &lt;aurora-edge のコンテナ&gt; /aurora-edge status</code> で見られます。
            5 回間違えると、10 分のあいだ受け付けません。
          </Typography>
          <TextField
            label="解除コード"
            value={code}
            onChange={(e) => setCode(e.target.value)}
            autoFocus
            inputProps={{ maxLength: 32, autoComplete: 'off', spellCheck: false }}
            InputProps={{ sx: { fontFamily: 'monospace' } }}
            onKeyDown={(e) => {
              if (e.key === 'Enter' && code.trim() && !busy) submit();
            }}
          />
        </Stack>
      </ConfirmDialog>
    </>
  );
};

// --- 緊急の孤立化 ---

const EmergencySection = ({
  status,
  onStatus,
  notify,
}: {
  status: AuroraStatus;
  onStatus: (st: AuroraStatus) => void;
  notify: Notify;
}) => {
  const [open, setOpen] = useState(false);
  const [reason, setReason] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  const submit = async () => {
    setBusy(true);
    setError('');
    try {
      const st = await auroraAdminApi.isolate(reason.trim() || '管理者の操作');
      setOpen(false);
      setReason('');
      onStatus(st);
      notify('warning', '孤立しました。解除コードは aurora-edge のログで見られます。');
    } catch (err) {
      setError(auroraErrorText(err, '孤立できませんでした。'));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Section title="緊急時">
      {status.isolation.isolated ? (
        <Typography variant="body2">この鯖はいま孤立中です。解くときは、ページの上の「孤立を解く」を使ってください。</Typography>
      ) : (
        <Stack spacing={2} alignItems="flex-start">
          <Typography variant="body2">
            この鯖が乗っ取られた・ウイルスに感染した疑いがあるときに使います。全部の相手に「孤立します」と知らせてから、トンネルを全部切り、ポートを閉じます。
            知らせを受けた相手の鯖は、この鯖を自動で隔離します。
          </Typography>
          <Typography variant="body2" color="text.secondary">
            解くには解除コードが要ります（aurora-edge のログに出ます）。相手の鯖での隔離は、相手の管理者が解きます。
          </Typography>
          <Button
            variant="contained"
            color="error"
            startIcon={<WarningAmberIcon />}
            onClick={() => {
              setError('');
              setOpen(true);
            }}
          >
            今すぐ孤立する
          </Button>
        </Stack>
      )}
      <ConfirmDialog
        open={open}
        title="今すぐ孤立しますか？"
        confirmLabel="孤立する"
        color="error"
        busy={busy}
        error={error}
        onConfirm={submit}
        onClose={() => setOpen(false)}
      >
        <Stack spacing={2}>
          <Typography variant="body2">
            全部の相手（{status.peers.length} 台）に知らせてから、すべてのトンネルを切ります。解くまで、この鯖の利用者は他の鯖の動画を見られず、相手もこの鯖の動画を見られません。
          </Typography>
          <TextField
            label="理由（相手の鯖にも伝わります）"
            value={reason}
            onChange={(e) => setReason(e.target.value)}
            placeholder="例：不審なプロセスを見つけた"
            helperText={`秘密の情報は書かないでください。${MAX_REASON_LEN} 文字まで。空なら「管理者の操作」。`}
            inputProps={{ maxLength: MAX_REASON_LEN }}
            fullWidth
          />
        </Stack>
      </ConfirmDialog>
    </Section>
  );
};

// --- 出来事の記録 ---

const EventsSection = ({ events, error, nameOf }: { events: AuroraEvent[]; error: string; nameOf: NameOf }) => (
  <Section
    title="出来事の記録"
    action={
      <Typography variant="caption" color="text.secondary">
        新しい順・最大 100 件
      </Typography>
    }
  >
    {error && (
      <Alert severity="warning" sx={{ mb: 2 }}>
        {error}
      </Alert>
    )}
    {events.length === 0 ? (
      <Typography color="text.secondary">まだ記録はありません。</Typography>
    ) : (
      <TableContainer sx={{ maxHeight: 480 }}>
        <Table size="small" stickyHeader>
          <TableHead>
            <TableRow>
              <TableCell>時刻</TableCell>
              <TableCell>種類</TableCell>
              <TableCell>相手</TableCell>
              <TableCell>内容</TableCell>
              <TableCell align="right">点数</TableCell>
            </TableRow>
          </TableHead>
          <TableBody>
            {events.map((e, i) => {
              const k = EVENT_KINDS[e.kind];
              return (
                <TableRow key={`${e.time}-${i}`}>
                  <TableCell sx={{ whiteSpace: 'nowrap' }}>{formatUnixTime(e.time)}</TableCell>
                  <TableCell>
                    <Chip size="small" variant="outlined" color={k?.color ?? 'default'} label={k?.label ?? (e.kind || '不明')} />
                  </TableCell>
                  <TableCell sx={{ wordBreak: 'break-word' }}>{e.node_id ? nameOf(e.node_id) : 'この鯖'}</TableCell>
                  <TableCell sx={{ wordBreak: 'break-word' }}>{e.detail}</TableCell>
                  <TableCell align="right">{e.score > 0 ? e.score.toFixed(1) : ''}</TableCell>
                </TableRow>
              );
            })}
          </TableBody>
        </Table>
      </TableContainer>
    )}
  </Section>
);

/**
 * Aurora-Link の管理画面（/admin/aurora、管理者だけ）。
 * この鯖の情報と招待コード、設定、相手の表（切り替え・隔離の解除・削除）、相手の追加、緊急の孤立化と解除、出来事の記録。
 * 15 秒ごとに状態と出来事を読み直す。権限の判定はサーバー（aurora-core が /api/auth/me で確かめる）が行う。
 */
const AuroraAdminPage = () => {
  const { isAuthenticated, user } = useAuth();
  const isAdmin = !!user?.isAdmin;

  const [status, setStatus] = useState<AuroraStatus | null>(null);
  const [events, setEvents] = useState<AuroraEvent[]>([]);
  const [eventsError, setEventsError] = useState('');
  const [loadError, setLoadError] = useState('');
  const [unavailable, setUnavailable] = useState(false);
  const [forbidden, setForbidden] = useState(false);
  const [loaded, setLoaded] = useState(false);
  const [updatedAt, setUpdatedAt] = useState(0);
  const [notice, setNotice] = useState<{ severity: Severity; text: string; key: number } | null>(null);
  // 読み込みが重ならないようにする（読み込み中に頼まれたら、終わってからもう一度読む）・画面を離れたあとに state を変えない
  const inflight = useRef(false);
  const again = useRef(false);
  const mounted = useRef(false);
  // サーバーに 403 と言われたら、自動の読み直しをやめる
  const denied = useRef(false);

  const notify = useCallback<Notify>((severity, text) => setNotice({ severity, text, key: Date.now() }), []);

  const load = useCallback(async () => {
    if (inflight.current) {
      again.current = true;
      return;
    }
    inflight.current = true;
    try {
      const [st, ev] = await Promise.allSettled([auroraAdminApi.status(), auroraAdminApi.events(100)]);
      if (!mounted.current) return;
      if (st.status === 'fulfilled') {
        setStatus(st.value);
        setLoadError('');
        setUnavailable(false);
        setForbidden(false);
        setUpdatedAt(Date.now());
      } else if (errorStatus(st.reason) === 403) {
        denied.current = true;
        setForbidden(true);
      } else if (isCoreMissing(st.reason)) {
        setUnavailable(true);
        setStatus(null);
      } else {
        setLoadError(auroraErrorText(st.reason, '状態を読み込めませんでした。'));
      }
      if (ev.status === 'fulfilled') {
        setEvents(ev.value);
        setEventsError('');
      } else {
        setEventsError(auroraErrorText(ev.reason, '出来事を読み込めませんでした。'));
      }
    } finally {
      inflight.current = false;
      if (mounted.current) setLoaded(true);
    }
    if (again.current && mounted.current) {
      again.current = false;
      load();
    }
  }, []);

  useEffect(() => {
    mounted.current = true;
    if (!isAdmin) return;
    load();
    const t = window.setInterval(() => {
      // 見えていないタブ・管理者でないと分かったあとは読み直さない
      if (!document.hidden && !denied.current) load();
    }, REFRESH_MS);
    return () => {
      mounted.current = false;
      window.clearInterval(t);
    };
  }, [isAdmin, load]);

  const applyStatus = useCallback((st: AuroraStatus) => {
    setStatus(st);
    setUpdatedAt(Date.now());
  }, []);

  const applyPeer = useCallback((p: AuroraPeerStatus) => {
    setStatus((prev) => (prev ? { ...prev, peers: prev.peers.map((x) => (x.node_id === p.node_id ? p : x)) } : prev));
  }, []);

  const nameOf = useCallback<NameOf>(
    (id) => {
      if (status && id === status.node_id) return 'この鯖';
      const p = status?.peers.find((x) => x.node_id === id);
      return p?.name || formatNodeId(id);
    },
    [status],
  );

  if (!isAuthenticated || !user) {
    return (
      <Container maxWidth="md" sx={{ py: 4 }}>
        <Alert
          severity="info"
          action={
            <Button component={RouterLink} to="/login" color="inherit" size="small">
              ログイン
            </Button>
          }
        >
          このページは管理者だけが使えます。管理者のアカウントでログインしてください。
        </Alert>
      </Container>
    );
  }
  if (!isAdmin || forbidden) {
    return (
      <Container maxWidth="md" sx={{ py: 4 }}>
        <Alert severity="warning">
          このページは管理者だけが使えます。Aurora-Link の設定を変えたいときは、この鯖の管理者に頼んでください。
        </Alert>
      </Container>
    );
  }
  if (!loaded) {
    return (
      <Container sx={{ display: 'flex', justifyContent: 'center', py: 4 }}>
        <CircularProgress />
      </Container>
    );
  }
  if (unavailable || !status) {
    return (
      <Container maxWidth="md" sx={{ py: 4 }}>
        <Typography variant="h4" component="h1" gutterBottom>
          Aurora-Link の設定
        </Typography>
        {unavailable ? (
          <Alert
            severity="info"
            action={
              <Button color="inherit" size="small" onClick={load}>
                再読み込み
              </Button>
            }
          >
            <AlertTitle>{NOT_IN_USE_TEXT}</AlertTitle>
            使うには、ホストの .env に COMPOSE_PROFILES=aurora・AURORA_LINK_KEY・AURORA_NODE_NAME などを書き、
            docker compose up -d --build で aurora-edge と aurora-core を起こしてください（詳しくは Docs/AuroraLink.md）。
          </Alert>
        ) : (
          <Alert
            severity="error"
            action={
              <Button color="inherit" size="small" onClick={load}>
                再読み込み
              </Button>
            }
          >
            {loadError || '状態を読み込めませんでした。'}
          </Alert>
        )}
      </Container>
    );
  }

  return (
    <Container maxWidth="lg" sx={{ py: { xs: 2, sm: 4 } }}>
      <Stack direction={{ xs: 'column', sm: 'row' }} justifyContent="space-between" alignItems={{ sm: 'center' }} spacing={1} sx={{ mb: 2 }}>
        <Typography variant="h4" component="h1">
          Aurora-Link の設定
        </Typography>
        <Stack direction="row" spacing={1} alignItems="center">
          <Typography variant="caption" color="text.secondary">
            {updatedAt > 0 && `${new Date(updatedAt).toLocaleTimeString('ja-JP')} 時点（15 秒ごとに更新）`}
          </Typography>
          <Button size="small" startIcon={<RefreshIcon />} onClick={load}>
            更新
          </Button>
        </Stack>
      </Stack>

      <Stack spacing={3}>
        {loadError && <Alert severity="warning">最新の状態を読み込めませんでした：{loadError}</Alert>}
        {status.isolation.isolated && <IsolatedBanner status={status} onStatus={applyStatus} notify={notify} />}
        {status.reported_us.length > 0 && (
          <Alert severity="warning">
            <AlertTitle>他の鯖にこの鯖が隔離されています</AlertTitle>
            <Typography variant="body2">
              相手の鯖が、この鯖のふるまいをおかしいと判断して切っています。心当たりがあれば原因を取り除き、相手の管理者に連絡して隔離を解いてもらってください。
            </Typography>
            <Box component="ul" sx={{ my: 1, pl: 3 }}>
              {status.reported_us.map((r) => (
                <li key={`${r.by}-${r.at}`}>
                  <Typography variant="body2" sx={{ wordBreak: 'break-word' }}>
                    {nameOf(r.by)}：{r.reason || '理由なし'}
                    {r.at > 0 && `（${formatUnixTime(r.at)}）`}
                  </Typography>
                </li>
              ))}
            </Box>
          </Alert>
        )}
        {!status.settings.enabled && (
          <Alert severity="info">Aurora-Link は止めてあります（待ち受けのポートも閉じています）。下の設定の「Aurora-Link を使う」で動かせます。</Alert>
        )}

        <ThisNodeSection status={status} notify={notify} />
        <SettingsSection settings={status.settings} onSaved={applyStatus} notify={notify} />
        <PeersSection status={status} onPeer={applyPeer} reload={load} notify={notify} nameOf={nameOf} />
        <AddPeerSection status={status} reload={load} notify={notify} />
        <EmergencySection status={status} onStatus={applyStatus} notify={notify} />
        <EventsSection events={events} error={eventsError} nameOf={nameOf} />
      </Stack>

      {notice && (
        <Snackbar
          key={notice.key}
          open
          autoHideDuration={6000}
          onClose={(_, reason) => reason !== 'clickaway' && setNotice(null)}
          anchorOrigin={{ vertical: 'bottom', horizontal: 'center' }}
        >
          <Alert severity={notice.severity} variant="filled" onClose={() => setNotice(null)}>
            {notice.text}
          </Alert>
        </Snackbar>
      )}
    </Container>
  );
};

export default AuroraAdminPage;
