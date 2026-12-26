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
  AuroraInviteInspection,
  AuroraPeerStatus,
  AuroraSettings,
  AuroraStatus,
  AuroraPublicBlocked,
  MAX_ENDPOINT_LEN,
  MAX_INVITE_LEN,
  MAX_NAME_LEN,
  MAX_REASON_LEN,
  NOT_IN_USE_TEXT,
  auroraAdminApi,
  auroraApi,
  auroraCodeText,
  auroraErrorText,
  errorStatus,
  formatAgo,
  formatBytes,
  formatNodeId,
  formatUnixTime,
  isCoreMissing,
  nodeIdGroups,
  normalizeInviteCode,
  peerDisplayNames,
  previewInvite,
  publicEndpointProblem,
  serverErrorCode,
  shortNodeId,
} from '../api/aurora';
import { copyText } from '../utils/clipboard';
import { BackupState, backupApi } from '../api/backup';
import { BackupAlerts, BackupStatusLine, backupSummary } from '../components/BackupNotice';
import {
  AuroraAccountHome,
  AuroraAddedViaHome,
  AuroraAdminMove,
  AuroraAdminHomeLink,
  AuroraMoveBlock,
  AuroraHomeWatch,
  AuroraLinkedAccount,
  AuroraLoginEvent,
  AuroraLoginInfo,
  AuroraPeerKey,
  LOGIN_EVENT_LABELS,
  SiteClosingAdmin,
  auroraLoginAdminApi,
  closingDateText,
  loginErrorText,
} from '../api/auroraLogin';
import { invalidateSiteNotice } from '../components/SiteNotice';
import { ConfirmDialog } from '../components/ConfirmDialog';
import { useAuthConfig } from '../api/authConfig';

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
  public_added: { label: '自動の相手を足した', color: 'info' },
  public_pruned: { label: '自動の相手を消した', color: 'default' },
  login_end: { label: 'ログインを切った（共通ログイン）', color: 'info' },
  login_end_failed: { label: 'ログインを切れなかった（共通ログイン）', color: 'warning' },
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

// 今すぐ孤立する、を確かめるために打ち込ませる言葉
const ISOLATE_WORD = 'ISOLATE';
// 自動公開モードを ON にする、を確かめるために打ち込ませる言葉
const PUBLIC_WORD = 'PUBLIC';

/**
 * 既定のホーム（ID 鯖。AURORA_LOGIN_DEFAULT_HOME）とのつながりを切る操作に出す知らせ（Docs/AuroraLoginIdServer.md 2.4。D-4）。
 * ID 鯖は全員のホームなので、止める・消す・ログイン共有を切る・全体を止める・孤立する・まとめて止めると、
 * この鯖の一般の人が全員切れる。打ち込みの確かめ（typeWord）と一緒に出す。
 */
const DefaultHomeCutAlert = ({ what }: { what: string }) => (
  <Alert severity="error">
    <AlertTitle>ID 鯖の人が全員切れます</AlertTitle>
    {what}と、この鯖の一般の人（ID 鯖のアカウントで入っている人）が全員、その場でログインが切れ、新しく入れなくなります（開いたままの画面も、長くて 15 分で使えなくなります）。
    管理者はこの鯖のパスワードで入れます。ID 鯖が落ちている・届かないだけなら、止めずに待ってください（ログイン中の人は最長 7 日使い続けられます）。
  </Alert>
);
// 自動の相手の上限（edge の MaxPublicPeers。状態に無いときの表示用）
const DEFAULT_MAX_PUBLIC_PEERS = 32;

// 閉じる予定を入れるときの打ち込み（サーバーの closingConfirmWord と同じ）
const CLOSING_WORD = '閉じる';
const LOCKED_TEXT = '間違いが続いたので、しばらく受け付けません。10 分ほど待ってからお試しください。';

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

/** 公開するコンテンツ（ジャンル。4.17）。key は設定の項目 */
type GenreKey = 'share_enabled' | 'music_share_enabled' | 'apps_share_enabled' | 'sites_share_enabled' | 'teams_share_enabled';
const GENRES: { key: GenreKey; label: string; help: string }[] = [
  { key: 'share_enabled', label: '動画', help: '全体公開の動画' },
  { key: 'music_share_enabled', label: '音楽', help: '全体公開の曲' },
  { key: 'apps_share_enabled', label: 'ゲーム', help: '全体公開のゲーム' },
  { key: 'sites_share_enabled', label: '静的サイト', help: '全体公開の静的サイト' },
  { key: 'teams_share_enabled', label: 'チーム', help: '公開チームの名前・説明・メンバーの数・投稿' },
];

interface SettingsForm {
  enabled: boolean;
  share_enabled: boolean;
  music_share_enabled: boolean;
  apps_view_enabled: boolean;
  apps_share_enabled: boolean;
  sites_share_enabled: boolean;
  teams_view_enabled: boolean;
  teams_share_enabled: boolean;
  public_mode: boolean;
  node_name: string;
  alert_policy: AlertPolicy;
  alert_threshold: string;
  quarantine_threshold: string;
}

const toForm = (s: AuroraSettings): SettingsForm => ({
  enabled: s.enabled,
  share_enabled: s.share_enabled,
  music_share_enabled: s.music_share_enabled,
  apps_view_enabled: s.apps_view_enabled,
  apps_share_enabled: s.apps_share_enabled,
  sites_share_enabled: s.sites_share_enabled,
  teams_view_enabled: s.teams_view_enabled,
  teams_share_enabled: s.teams_share_enabled,
  public_mode: s.public_mode,
  node_name: s.node_name,
  alert_policy: s.alert_policy,
  alert_threshold: String(s.alert_threshold),
  quarantine_threshold: String(s.quarantine_threshold),
});

const SettingsSection = ({
  settings,
  publicSupported,
  maxPublicPeers,
  tcpPort,
  onSaved,
  notify,
  defaultHome,
}: {
  settings: AuroraSettings;
  /** edge が自動公開モードを知っているか（古い edge には public_mode を送らない） */
  publicSupported: boolean;
  maxPublicPeers: number;
  /** TCP の待ち受けのポート（0 は待ち受けていない） */
  tcpPort: number;
  onSaved: (st: AuroraStatus) => void;
  notify: Notify;
  /** つないでいる相手に既定のホーム（ID 鯖）がいれば、そのノード ID */
  defaultHome?: string;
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

  // ほかの鯖のゲーム・静的サイトを出す先（AURORA_APPS_ORIGIN）が設定されているか（公開の状態から読む。null は読めていない）
  const [appsConfigured, setAppsConfigured] = useState<boolean | null>(null);
  useEffect(() => {
    let cancelled = false;
    auroraApi
      .status()
      .then((st) => {
        if (!cancelled) setAppsConfigured(st.apps.configured);
      })
      .catch(() => {
        if (!cancelled) setAppsConfigured(null);
      });
    return () => {
      cancelled = true;
    };
  }, []);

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

  // 保存の前に、変わる項目を並べて確かめる（守りに効く切り替えを 1 回の操作で変えない）
  const [confirmOpen, setConfirmOpen] = useState(false);
  const onOff = (v: boolean) => (v ? 'ON' : 'OFF');
  const changes: { label: string; from: string; to: string; risky: boolean }[] = [];
  if (form.enabled !== settings.enabled) changes.push({ label: 'Aurora-Link を使う', from: onOff(settings.enabled), to: onOff(form.enabled), risky: true });
  // 公開するコンテンツ（古い edge では、音楽は動画・静的サイトはゲームと同じ値で、別には変えられない）
  const genreSplit = settings.genres_split;
  for (const g of GENRES) {
    if (!genreSplit && (g.key === 'music_share_enabled' || g.key === 'sites_share_enabled')) continue;
    if (form[g.key] !== settings[g.key])
      changes.push({ label: `公開するコンテンツ：${g.label}`, from: onOff(settings[g.key]), to: onOff(form[g.key]), risky: form[g.key] });
  }
  if (form.apps_view_enabled !== settings.apps_view_enabled)
    changes.push({
      label: 'ほかの鯖のゲーム・静的サイトを見られるようにする',
      from: onOff(settings.apps_view_enabled),
      to: onOff(form.apps_view_enabled),
      risky: form.apps_view_enabled,
    });
  if (form.teams_view_enabled !== settings.teams_view_enabled)
    changes.push({
      label: 'チームを見る',
      from: onOff(settings.teams_view_enabled),
      to: onOff(form.teams_view_enabled),
      risky: form.teams_view_enabled,
    });
  if (form.public_mode !== settings.public_mode)
    changes.push({ label: '自動公開モード', from: onOff(settings.public_mode), to: onOff(form.public_mode), risky: form.public_mode });
  if (name !== settings.node_name) changes.push({ label: '相手に見せるこの鯖の名前', from: settings.node_name || '(なし)', to: name, risky: false });
  if (form.alert_policy !== settings.alert_policy)
    changes.push({
      label: '他の鯖からの隔離の知らせ',
      from: POLICY_LABELS[settings.alert_policy],
      to: POLICY_LABELS[form.alert_policy],
      risky: true,
    });
  if (!alertError && alertThreshold !== settings.alert_threshold)
    changes.push({ label: '知らせのしきい値（鯖の数）', from: String(settings.alert_threshold), to: String(alertThreshold), risky: true });
  if (!quarantineError && quarantineThreshold !== settings.quarantine_threshold)
    changes.push({ label: '隔離する点数', from: String(settings.quarantine_threshold), to: String(quarantineThreshold), risky: true });
  // 新しく公開するジャンル
  const genresOn = GENRES.filter((g) => (genreSplit || (g.key !== 'music_share_enabled' && g.key !== 'sites_share_enabled')) && form[g.key] && !settings[g.key]);
  // 守りを弱める変更（自動の隔離をやめる・しきい値を上げる）
  const weakens =
    (settings.alert_policy === 'auto' && form.alert_policy !== 'auto') ||
    (form.alert_policy === 'off' && settings.alert_policy !== 'off') ||
    (!quarantineError && quarantineThreshold > settings.quarantine_threshold) ||
    (!alertError && form.alert_policy === 'auto' && alertThreshold > settings.alert_threshold);
  // 自動公開モードを ON にする（知らない鯖とつながる。言葉を打ち込んでから）
  const publicOn = publicSupported && form.public_mode && !settings.public_mode;
  const publicOff = publicSupported && !form.public_mode && settings.public_mode;

  const askSave = () => {
    if (invalid) return;
    setError('');
    if (changes.length === 0) {
      setDirty(false);
      return;
    }
    setConfirmOpen(true);
  };

  const save = async () => {
    if (invalid) return;
    setBusy(true);
    setError('');
    try {
      const st = await auroraAdminApi.updateSettings({
        enabled: form.enabled,
        share_enabled: form.share_enabled,
        // ゲーム・静的サイトの 2 つは、変えたときだけ送る（送らなければ edge は今の値のまま）
        ...(form.apps_view_enabled !== settings.apps_view_enabled ? { apps_view_enabled: form.apps_view_enabled } : {}),
        ...(form.apps_share_enabled !== settings.apps_share_enabled ? { apps_share_enabled: form.apps_share_enabled } : {}),
        // チームの 2 つも、変えたときだけ送る（古い edge は知らない項目を断る）
        ...(form.teams_view_enabled !== settings.teams_view_enabled ? { teams_view_enabled: form.teams_view_enabled } : {}),
        ...(form.teams_share_enabled !== settings.teams_share_enabled ? { teams_share_enabled: form.teams_share_enabled } : {}),
        // 音楽・静的サイトは保存のたびに 2 つとも送る（edge は送られるまで動画・ゲームの値に従うので、ここで別々に決める。
        // 古い edge は知らない項目を断るので送らない）
        ...(genreSplit ? { music_share_enabled: form.music_share_enabled, sites_share_enabled: form.sites_share_enabled } : {}),
        // 自動公開モードも、変えたときだけ送る（古い edge は知らない項目を 400 で断る）
        ...(publicSupported && form.public_mode !== settings.public_mode ? { public_mode: form.public_mode } : {}),
        node_name: name,
        alert_policy: form.alert_policy,
        alert_threshold: alertThreshold,
        quarantine_threshold: quarantineThreshold,
      });
      setDirty(false);
      setConfirmOpen(false);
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
          <Typography variant="subtitle1" component="h3" fontWeight="bold">
            公開するコンテンツ
          </Typography>
          <Typography variant="body2" color="text.secondary" sx={{ mb: 1.5 }}>
            ✓ を付けたジャンルの、ログインしていない人にも見える作品をすべて、つながっている鯖に見せます（チーム限定・リンク限定・非公開は見せません）。
            相手ごとの「見せる」「アプリを見せる」「チームを見せる」も ON の相手にだけ見せます。
          </Typography>
          <TableContainer sx={{ border: 1, borderColor: 'divider', borderRadius: 1, maxWidth: 640 }}>
            <Table size="small" aria-label="公開するコンテンツ">
              <TableHead>
                <TableRow>
                  <TableCell>ジャンル</TableCell>
                  <TableCell sx={{ display: { xs: 'none', sm: 'table-cell' } }}>見せるもの</TableCell>
                  <TableCell align="center" sx={{ width: 72 }}>
                    公開
                  </TableCell>
                </TableRow>
              </TableHead>
              <TableBody>
                {GENRES.map((g) => {
                  // 古い edge では、音楽は動画・静的サイトはゲームと同じ値（別には変えられない）
                  const linkedTo: GenreKey | null =
                    genreSplit ? null : g.key === 'music_share_enabled' ? 'share_enabled' : g.key === 'sites_share_enabled' ? 'apps_share_enabled' : null;
                  const checked = form[linkedTo ?? g.key];
                  const id = `aurora-genre-${g.key}`;
                  return (
                    <TableRow key={g.key} hover sx={{ '&:last-child td': { borderBottom: 0 } }}>
                      <TableCell component="th" scope="row">
                        <Box component="label" htmlFor={id} sx={{ cursor: linkedTo ? 'default' : 'pointer' }}>
                          <Typography variant="body2" fontWeight="medium">
                            {g.label}
                          </Typography>
                          <Typography variant="caption" color="text.secondary" sx={{ display: { xs: 'block', sm: 'none' } }}>
                            {g.help}
                          </Typography>
                          {linkedTo && (
                            <Typography variant="caption" color="text.secondary" sx={{ display: 'block' }}>
                              この edge では{linkedTo === 'share_enabled' ? '動画' : 'ゲーム'}と同じ
                            </Typography>
                          )}
                        </Box>
                      </TableCell>
                      <TableCell sx={{ display: { xs: 'none', sm: 'table-cell' }, color: 'text.secondary' }}>{g.help}</TableCell>
                      <TableCell align="center" padding="checkbox">
                        <Checkbox
                          id={id}
                          checked={checked}
                          disabled={!!linkedTo}
                          onChange={(e) => change(g.key, e.target.checked)}
                        />
                      </TableCell>
                    </TableRow>
                  );
                })}
              </TableBody>
            </Table>
          </TableContainer>
        </Box>
        <Box>
          <Typography variant="subtitle1" component="h3" fontWeight="bold">
            ほかの鯖のものを見る
          </Typography>
          <FormControlLabel
            control={
              <Checkbox
                checked={form.apps_view_enabled}
                // 出す先（AURORA_APPS_ORIGIN）が無ければ ON にできない（OFF に戻すことはできる）
                disabled={appsConfigured === false && !form.apps_view_enabled}
                onChange={(e) => change('apps_view_enabled', e.target.checked)}
              />
            }
            label="ほかの鯖のゲーム・静的サイトを見られるようにする"
          />
          <FormHelperText sx={{ mt: 0 }}>
            相手の鯖の利用者が作ったゲーム・静的サイト（HTML・JavaScript）を、この鯖とは別のサイト（AURORA_APPS_ORIGIN で決めたドメイン）で
            動かして、この鯖の利用者に見せます。相手ごとの「アプリを見る」も ON のときだけです。
          </FormHelperText>
          {appsConfigured === false && (
            <FormHelperText sx={{ mt: 0 }} error>
              AURORA_APPS_ORIGIN が設定されていないので使えません（Docs/AuroraLink.md 4.13）。
            </FormHelperText>
          )}
        </Box>
        <Box>
          <FormControlLabel
            control={<Checkbox checked={form.teams_view_enabled} onChange={(e) => change('teams_view_enabled', e.target.checked)} />}
            label="チームを見る"
          />
          <FormHelperText sx={{ mt: 0 }}>
            ほかの鯖の公開チーム（名前・説明・メンバーの数・投稿）を、この鯖の利用者が読めるようにします。読むだけで、加入・投稿はできません。
            相手ごとの「チームを見る」も ON のときだけです。
          </FormHelperText>
        </Box>
        {publicSupported && (
          <Box>
            <FormControlLabel
              control={<Switch checked={form.public_mode} onChange={(e) => change('public_mode', e.target.checked)} />}
              label="自動公開モード"
            />
            <FormHelperText sx={{ mt: 0 }}>
              招待コードを交わさずに、自動公開モードの鯖どうしが自動でつながります（自動の相手は {maxPublicPeers} まで）。
              招待で足した相手の扱いは変わりません。OFF にすると、自動の相手とのトンネルを切ります（登録は消しません）。
            </FormHelperText>
            {tcpPort <= 0 && (
              <FormHelperText sx={{ mt: 0 }} error>
                この鯖は TCP で待ち受けていないので、相手からはつないでこられません（AURORA_TCP_PORT を設定し、そのポートを開けてください）。
              </FormHelperText>
            )}
          </Box>
        )}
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
        {error && !confirmOpen && <Alert severity="error">{error}</Alert>}
        <Stack direction="row" spacing={2}>
          <Button variant="contained" onClick={askSave} disabled={busy || invalid || !dirty}>
            {busy ? <CircularProgress size={20} color="inherit" /> : '保存'}
          </Button>
          <Button onClick={reset} disabled={busy || !dirty}>
            元に戻す
          </Button>
        </Stack>
      </Stack>
      <ConfirmDialog
        open={confirmOpen}
        title="設定を変えますか？"
        confirmLabel="変える"
        color={
          weakens ||
          publicOn ||
          (settings.enabled && !form.enabled) ||
          (!settings.apps_view_enabled && form.apps_view_enabled) ||
          genresOn.length > 0
            ? 'warning'
            : 'primary'
        }
        typeWord={defaultHome && settings.enabled && !form.enabled ? shortNodeId(defaultHome) : publicOn ? PUBLIC_WORD : undefined}
        busy={busy}
        error={error}
        disabled={invalid || changes.length === 0}
        onConfirm={save}
        onClose={() => setConfirmOpen(false)}
      >
        <Stack spacing={1.5}>
          <Typography variant="body2">次の項目を変えます。</Typography>
          <Box component="ul" sx={{ my: 0, pl: 3 }}>
            {changes.map((c) => (
              <li key={c.label}>
                <Typography variant="body2" sx={{ wordBreak: 'break-word' }}>
                  {c.label}：{c.from} → <strong>{c.to}</strong>
                </Typography>
              </li>
            ))}
          </Box>
          {settings.enabled && !form.enabled && (
            <Alert severity="warning">止めると、待ち受けのポートを閉じ、どの相手ともやり取りしなくなります。</Alert>
          )}
          {settings.enabled && !form.enabled && defaultHome && <DefaultHomeCutAlert what="Aurora-Link 全体を止める" />}
          {genresOn.length > 0 && (
            <Alert severity="warning">
              {genresOn.map((g) => g.label).join('・')}の、ログインしていない人にも見える作品を、相手ごとの設定が ON の相手に見せ始めます。
              {genresOn.some((g) => g.key === 'teams_share_enabled') && 'チームは投稿（投稿者の表示名を含む）も見せます。'}
            </Alert>
          )}
          {!settings.apps_view_enabled && form.apps_view_enabled && (
            <Alert severity="warning">
              ほかの鯖の利用者が作ったプログラムを、この鯖の利用者のブラウザーで動かすようになります（この鯖とは別のサイトに閉じ込めます）。
            </Alert>
          )}
          {!settings.teams_view_enabled && form.teams_view_enabled && (
            <Alert severity="info">相手ごとの「チームを見る」が ON の相手の公開チームを、この鯖の利用者が読めるようになります。</Alert>
          )}
          {weakens && (
            <Alert severity="warning">
              おかしな相手を自動で隔離しにくくなる変更です。理由があるときだけにしてください。
            </Alert>
          )}
          {publicOn && (
            <Alert severity="warning">
              <AlertTitle>自動公開モードを ON にします</AlertTitle>
              <Box component="ul" sx={{ my: 0, pl: 2.5 }}>
                <li>招待コードなしで、知らない鯖（自動公開モードの鯖）とつながります。</li>
                <li>この鯖の名前・ノード ID・接続先が、だれにでも見えるようになります（紹介で知らない鯖にも伝わります）。</li>
                <li>
                  「公開するコンテンツ」で ✓ を付けた動画・音楽を、自動の相手にも見せます。ゲーム・静的サイト・チームは、相手ごとに ON
                  にしない限り見せません。
                </li>
                <li>自動の相手は {maxPublicPeers} までです。つながらない・隔離した自動の相手は自動で消します。</li>
                <li>
                  扉（つないでくる口）は TCP の待ち受けだけです。AURORA_TCP_PORT を設定し、ルーター・ファイアウォールでそのポートを開けてください。
                  {tcpPort > 0 ? `（今は TCP ${tcpPort} で待ち受けています）` : '（今は TCP で待ち受けていません）'}
                </li>
              </Box>
            </Alert>
          )}
          {publicOff && (
            <Alert severity="info">
              扉を閉じ、紹介をやめ、自動の相手とのトンネルを切ります。自動の相手の登録は残り、ON に戻せばまたつながります。
            </Alert>
          )}
        </Stack>
      </ConfirmDialog>
    </Section>
  );
};

// --- 相手の表 ---

type ToggleKey =
  | 'enabled'
  | 'allow_view'
  | 'allow_share'
  | 'allow_apps_view'
  | 'allow_apps_share'
  | 'allow_teams_view'
  | 'allow_teams_share'
  | 'allow_login';

// 相手ごとの切り替え。on / off は、切り替えたときに何が起きるか（確かめのダイアログに出す）
const TOGGLES: { key: ToggleKey; label: string; help: string; on: string; off: string }[] = [
  {
    key: 'enabled',
    label: 'つなぐ',
    help: 'この相手とトンネルをつなぐ',
    on: 'この相手とトンネルをつなぎます。相手から届くようになります。',
    off: 'この相手とのトンネルを切ります。相手の動画も見られず、相手にも見せません。',
  },
  {
    key: 'allow_view',
    label: '見る',
    help: 'この鯖の利用者が相手の動画・音楽を見る',
    on: 'この鯖の利用者が、相手の鯖の動画（題・説明・サムネイル・動画）を見られるようにします。相手が送るデータをこの鯖で表示します。',
    off: 'この鯖の利用者は、相手の鯖の動画を見られなくなります。',
  },
  {
    key: 'allow_share',
    label: '見せる',
    help: '相手にこの鯖の動画・音楽を見せる',
    on: '相手の鯖に、この鯖の公開動画・音楽（ログインしていない人にも見えるもの）を見せます。「公開するコンテンツ」で ✓ を付けたジャンルだけです。',
    off: '相手の鯖に、この鯖の動画を見せなくなります。',
  },
  {
    key: 'allow_apps_view',
    label: 'アプリを見る',
    help: 'この鯖の利用者が相手のゲーム・静的サイトを見る',
    on:
      'この鯖の利用者が、相手の鯖のゲーム・静的サイトを遊べる・見られるようにします。中身は相手の鯖の人が作ったプログラムで、' +
      'この鯖とは別のサイトで動かします。全体の「ほかの鯖のゲーム・静的サイトを見られるようにする」も ON のときだけ見られます。',
    off: 'この鯖の利用者は、相手の鯖のゲーム・静的サイトを見られなくなります（キャッシュにあるものも数秒で出なくなります）。',
  },
  {
    key: 'allow_apps_share',
    label: 'アプリを見せる',
    help: '相手にこの鯖のゲーム・静的サイトを見せる',
    on:
      '相手の鯖に、この鯖の公開ゲーム・静的サイト（ログインしていない人にも見えるもの）を見せます。' +
      '「公開するコンテンツ」で ✓ を付けたジャンル（ゲーム・静的サイト）だけです。',
    off: '相手の鯖に、この鯖のゲーム・静的サイトを見せなくなります（相手の鯖のキャッシュに 10 分ほど残ることがあります）。',
  },
  {
    key: 'allow_teams_view',
    label: 'チームを見る',
    help: 'この鯖の利用者が相手の公開チームを見る',
    on:
      'この鯖の利用者が、相手の鯖の公開チーム（名前・説明・メンバーの数・投稿）を読めるようにします。読むだけで、加入・投稿はできません。' +
      '全体の「チームを見る」も ON のときだけ見られます。',
    off: 'この鯖の利用者は、相手の鯖のチームを見られなくなります。',
  },
  {
    key: 'allow_teams_share',
    label: 'チームを見せる',
    help: '相手にこの鯖の公開チームを見せる',
    on:
      '相手の鯖に、この鯖の公開チーム（ログインしていない人にも見えるもの）の名前・説明・メンバーの数・投稿（投稿者の表示名を含む）を見せます。' +
      '「公開するコンテンツ」でチームに ✓ を付けたときだけ見せます。',
    off: '相手の鯖に、この鯖のチームを見せなくなります。',
  },
  {
    key: 'allow_login',
    label: 'ログイン共有',
    help: '相手の鯖のアカウントでこの鯖に入る・この鯖のアカウントで相手の鯖に入る（招待の相手だけ）',
    on:
      '相手の鯖の利用者が、相手の鯖で許可して、この鯖にアカウントを作って入れるようになります（この鯖の利用者も相手の鯖に入れます）。' +
      '管理者のアカウントはどちらの鯖でも使えません。相手の管理者もオンにしたときだけ動きます。' +
      '下の「ほかの鯖のアカウント」に出る相手のログインの鍵の指紋を、相手の管理者と見比べておくと安心です。',
    off: '相手の鯖のアカウントで入っている人は、15 分ほどで切れます。アカウントと作品は残ります（オンに戻すと、また入れます）。',
  },
];

const PeersSection = ({
  status,
  onPeer,
  reload,
  notify,
  nameOf,
  defaultHome,
}: {
  status: AuroraStatus;
  onPeer: (p: AuroraPeerStatus) => void;
  reload: () => void;
  notify: Notify;
  nameOf: NameOf;
  /** 既定のホーム（ID 鯖）のノード ID（無ければ空） */
  defaultHome: string;
}) => {
  const [pending, setPending] = useState<Record<string, boolean>>({});
  // 確かめてから行う操作（削除・隔離の解除・切り替え）
  const [confirm, setConfirm] = useState<
    | { kind: 'delete' | 'release' | 'keep'; peer: AuroraPeerStatus }
    | { kind: 'toggle'; peer: AuroraPeerStatus; key: ToggleKey; on: boolean }
    | null
  >(null);
  const [confirmBusy, setConfirmBusy] = useState(false);
  const [confirmError, setConfirmError] = useState('');
  const threshold = status.settings.quarantine_threshold;

  const label = (p: AuroraPeerStatus) => nameOf(p.node_id);

  const openConfirm = (c: NonNullable<typeof confirm>) => {
    setConfirmError('');
    setConfirm(c);
  };

  const runConfirm = async () => {
    if (!confirm) return;
    const { peer } = confirm;
    setConfirmBusy(true);
    setConfirmError('');
    setPending((s) => ({ ...s, [peer.node_id]: true }));
    try {
      if (confirm.kind === 'toggle') {
        const { key, on } = confirm;
        const t = TOGGLES.find((x) => x.key === key);
        onPeer(await auroraAdminApi.updatePeer(peer.node_id, { [key]: on }));
        notify('success', `「${label(peer)}」の「${t?.label ?? key}」を${on ? ' ON ' : ' OFF '}にしました。`);
      } else if (confirm.kind === 'delete') {
        await auroraAdminApi.deletePeer(peer.node_id);
        notify(
          'success',
          peer.origin === 'public'
            ? `「${label(peer)}」を削除し、ブロックの一覧に入れました。`
            : `「${label(peer)}」を削除しました。`,
        );
      } else if (confirm.kind === 'keep') {
        onPeer(await auroraAdminApi.keepPeer(peer.node_id));
        notify('success', `「${label(peer)}」を招待の相手に変えました。自動では消されません。`);
      } else {
        onPeer(await auroraAdminApi.releasePeer(peer.node_id));
        notify('success', `「${label(peer)}」の隔離を解きました。`);
      }
      setConfirm(null);
      reload();
    } catch (err) {
      setConfirmError(
        auroraErrorText(
          err,
          confirm.kind === 'delete'
            ? '削除できませんでした。'
            : confirm.kind === 'release'
              ? '隔離を解けませんでした。'
              : confirm.kind === 'keep'
                ? '残せませんでした。'
                : '変えられませんでした。',
        ),
      );
    } finally {
      setConfirmBusy(false);
      setPending((s) => ({ ...s, [peer.node_id]: false }));
    }
  };

  const toggles = TOGGLES;
  const publicMode = status.settings.public_mode;
  // 紹介元の表示（相手の表にいれば表示名、いなければノード ID の頭）
  const introducerName = (id: string) => (status.peers.some((x) => x.node_id === id) ? nameOf(id) : shortNodeId(id));
  const confirmToggle = confirm?.kind === 'toggle' ? TOGGLES.find((t) => t.key === confirm.key) : undefined;
  // ID 鯖とのつながりを切る操作か（止める・ログイン共有を切る・消す。Docs/AuroraLoginIdServer.md 2.4）
  const cutsDefaultHome =
    !!confirm &&
    !!defaultHome &&
    confirm.peer.node_id === defaultHome &&
    (confirm.kind === 'delete' ||
      (confirm.kind === 'toggle' && !confirm.on && (confirm.key === 'enabled' || confirm.key === 'allow_login') && confirm.peer[confirm.key]));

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
                      <Stack direction="row" spacing={1} alignItems="center" flexWrap="wrap" useFlexGap>
                        <Typography variant="body2" fontWeight={700} sx={{ wordBreak: 'break-word' }}>
                          {p.name || '(名前なし)'}
                        </Typography>
                        {p.origin === 'public' && (
                          <Chip size="small" color="info" variant="outlined" label="自動" title="自動公開モードで自動に足した相手" />
                        )}
                        {defaultHome === p.node_id && (
                          <Chip size="small" color="primary" label="ID 鯖" title="この鯖の一般の人のホーム（AURORA_LOGIN_DEFAULT_HOME）。止めると全員が切れます" />
                        )}
                      </Stack>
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
                      <Typography variant="caption" color="text.secondary" display="block">
                        相手はこの鯖にアプリを見せて{p.remote_apps ? 'いる' : 'いない'}
                      </Typography>
                      <Typography variant="caption" color="text.secondary" display="block">
                        相手はこの鯖にチームを見せて{p.remote_teams ? 'いる' : 'いない'}
                      </Typography>
                      {p.origin !== 'public' && (
                        <Typography variant="caption" color={p.allow_login && !p.remote_login ? 'warning.main' : 'text.secondary'} display="block">
                          相手はこの鯖とログインを共有して{p.remote_login ? 'いる' : 'いない'}
                        </Typography>
                      )}
                      {p.remote_public && (
                        <Typography variant="caption" color="text.secondary" display="block">
                          相手は自動公開モード
                        </Typography>
                      )}
                      {p.origin === 'public' && (
                        <>
                          <Typography variant="caption" color="text.secondary" display="block" sx={{ wordBreak: 'break-word' }}>
                            紹介元：{p.introduced_by ? introducerName(p.introduced_by) : 'なし（アドレス・扉で直接）'}
                          </Typography>
                          {!publicMode && (
                            <Typography variant="caption" color="warning.main" display="block">
                              自動公開モードが OFF なので、つないでいません
                            </Typography>
                          )}
                          {publicMode && p.verified_at <= 0 && (
                            <Typography variant="caption" color="text.secondary" display="block">
                              まだ一度もつながっていません（10 分つながらなければ自動で消えます）
                            </Typography>
                          )}
                        </>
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
                        {/* すぐには変えず、確かめのダイアログを出す */}
                        <Switch
                          size="small"
                          checked={p[t.key]}
                          disabled={busy || (t.key === 'allow_login' && p.origin === 'public')}
                          title={t.key === 'allow_login' && p.origin === 'public' ? '自動の相手とはログインを共有できません（「残す」で招待の相手にすると使えます）' : undefined}
                          onChange={(e) => openConfirm({ kind: 'toggle', peer: p, key: t.key, on: e.target.checked })}
                          inputProps={{ 'aria-label': `${t.label}（${p.name || p.node_id}）` }}
                        />
                      </TableCell>
                    ))}
                    <TableCell align="right">
                      <Stack direction="row" spacing={1} justifyContent="flex-end">
                        {p.origin === 'public' && (
                          <Button
                            size="small"
                            variant="outlined"
                            disabled={busy}
                            onClick={() => openConfirm({ kind: 'keep', peer: p })}
                            sx={{ whiteSpace: 'nowrap' }}
                          >
                            残す
                          </Button>
                        )}
                        {p.quarantined && (
                          <Button
                            size="small"
                            variant="outlined"
                            disabled={busy}
                            onClick={() => openConfirm({ kind: 'release', peer: p })}
                            sx={{ whiteSpace: 'nowrap' }}
                          >
                            隔離を解く
                          </Button>
                        )}
                        <Button size="small" color="error" disabled={busy} onClick={() => openConfirm({ kind: 'delete', peer: p })}>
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
        title={
          confirm?.kind === 'delete'
            ? '相手を削除'
            : confirm?.kind === 'release'
              ? '隔離を解く'
              : confirm?.kind === 'keep'
                ? '自動の相手を残しますか？'
                : `「${confirmToggle?.label ?? ''}」を ${confirm?.kind === 'toggle' && confirm.on ? 'ON' : 'OFF'} にしますか？`
        }
        confirmLabel={
          confirm?.kind === 'delete'
            ? '削除する'
            : confirm?.kind === 'release'
              ? '隔離を解く'
              : confirm?.kind === 'keep'
                ? '残す'
                : confirm?.kind === 'toggle' && confirm.on
                ? 'ON にする'
                : 'OFF にする'
        }
        color={confirm?.kind === 'delete' ? 'error' : confirm?.kind === 'release' ? 'warning' : 'primary'}
        // 削除と隔離の解除は、相手のノード ID の頭を打ち込んでから（別の相手を選んでいないかを確かめる）
        // ID 鯖を止める・ログイン共有を切るときも打ち込ませる（D-4）
        typeWord={confirm && (confirm.kind === 'delete' || confirm.kind === 'release' || cutsDefaultHome) ? shortNodeId(confirm.peer.node_id) : undefined}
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
            {cutsDefaultHome && (
              <DefaultHomeCutAlert
                what={confirm.kind === 'delete' ? 'ID 鯖を削除する' : confirm.kind === 'toggle' && confirm.key === 'enabled' ? 'ID 鯖とのトンネルを切る' : 'ID 鯖とのログイン共有を切る'}
              />
            )}
            {confirm.kind === 'delete' && confirm.peer.origin !== 'public' && (
              <Typography variant="body2">
                トンネルを切り、登録を消します。もう一度つなぐには、招待コードをやり取りし直す必要があります。
              </Typography>
            )}
            {confirm.kind === 'delete' && confirm.peer.origin === 'public' && (
              <Typography variant="body2">
                トンネルを切り、登録を消して、ブロックの一覧に入れます。扉・紹介ではもう自動で足しません（ブロックの一覧で解除できます）。
              </Typography>
            )}
            {confirm.kind === 'keep' && (
              <>
                <Typography variant="body2">
                  この自動の相手を、招待で足した相手（ふつうの相手）に変えます。自動の掃除で消されなくなり、自動公開モードを OFF にしてもつながったままになります。
                  自動の相手には戻せません。
                </Typography>
                <Typography variant="body2" color="warning.main">
                  この相手からの「隔離した」という知らせも、自動の隔離の票に数えるようになります。信頼できる相手だけを残してください。
                </Typography>
              </>
            )}
            {confirm.kind === 'release' && (
              <>
                <Typography variant="body2">
                  隔離を解くと点数が 0 に戻り、またつなぎます。隔離の理由を確かめ、相手の管理者と話してから解いてください。
                </Typography>
                {confirm.peer.quarantine_reason && (
                  <Typography variant="body2" color="error" sx={{ wordBreak: 'break-word' }}>
                    隔離の理由：{confirm.peer.quarantine_reason}
                  </Typography>
                )}
                {confirm.peer.reports.length > 0 && (
                  <Typography variant="body2" color="warning.main">
                    ほかの鯖からも、この相手を隔離したという知らせが {confirm.peer.reports.length} 件届いています。
                  </Typography>
                )}
              </>
            )}
            {confirm.kind === 'toggle' && confirmToggle && (
              <>
                <Typography variant="body2">{confirm.on ? confirmToggle.on : confirmToggle.off}</Typography>
                {confirm.on && confirm.peer.quarantined && (
                  <Alert severity="info">この相手は隔離中です。ON にしても、隔離を解くまではやり取りしません。</Alert>
                )}
                {confirm.on && confirm.key === 'allow_login' && <BackupStatusLine />}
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
  const [inspecting, setInspecting] = useState(false);
  const [inspectError, setInspectError] = useState('');
  const [error, setError] = useState('');
  // サーバー（edge）が取り込むときと同じ検査で読んだ中身。ダイアログはこちらのノード ID を出す
  const [inspected, setInspected] = useState<{ code: string; info: AuroraInviteInspection } | null>(null);

  const normalized = normalizeInviteCode(code);
  // 貼ったときの下見（表示と形の確かめだけ。署名・期限・鍵の一致・ノード ID はサーバーが確かめる）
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

  // 貼り直したら、読んでもらった中身は使わない
  useEffect(() => {
    setInspected(null);
    setInspectError('');
  }, [normalized]);

  const info = inspected && inspected.code === normalized ? inspected.info : null;
  // ブラウザーで読んだノード ID と、サーバーが読んだノード ID が違う（同じ名前の項目が重なった招待など）
  const mismatch = !!info && !!preview && info.node_id !== preview.node_id;
  const blocked = !info || mismatch || info.already_registered || !!info.conflict || info.node_id === status.node_id;

  const openDialog = async () => {
    if (!preview || problem) return;
    setChecked(false);
    setError('');
    setInspectError('');
    setInspecting(true);
    try {
      const res = await auroraAdminApi.inspectInvite(normalized);
      setInspected({ code: normalized, info: res });
      setOpen(true);
    } catch (err) {
      setInspected(null);
      setInspectError(auroraErrorText(err, '招待コードを確かめられませんでした。'));
    } finally {
      setInspecting(false);
    }
  };

  const submit = async () => {
    if (!info || blocked || !checked) return;
    setBusy(true);
    setError('');
    try {
      // 確かめたノード ID を送る（サーバーが読み直したものと違えば断られる）
      const added = await auroraAdminApi.addPeer(normalized, allowView, allowShare, info.node_id);
      setOpen(false);
      setCode('');
      reload();
      // 確かめたノード ID と、実際に登録されたノード ID が違えば知らせる（すり替えに気づけるように）
      if (added.node_id !== info.node_id) {
        notify(
          'error',
          `追加された相手のノード ID（${formatNodeId(added.node_id)}）が、確かめたもの（${formatNodeId(info.node_id)}）と違います。相手の表で確かめ、違っていれば削除してください。`,
        );
        return;
      }
      notify('success', `「${info.name || shortNodeId(info.node_id)}」を追加しました。相手もこの鯖の招待コードを追加すると、数十秒でつながります。`);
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
            招待コードの中身（下見。まだ確かめていません。ノード ID は次の画面で、この鯖が確かめたものを出します）
          </Typography>
          <InfoRow label="名前">{preview.name || '(名前なし)'}</InfoRow>
          <InfoRow label="接続先">
            {preview.endpoints.length > 0 ? preview.endpoints.join('、') : 'なし（この鯖からはつなぎに行かず、相手からつないでくるのを待ちます）'}
          </InfoRow>
          {preview.expires_at > 0 && <InfoRow label="期限">{formatUnixTime(preview.expires_at)}</InfoRow>}
        </Box>
      )}
      <Stack direction={{ xs: 'column', sm: 'row' }} spacing={2} sx={{ mt: 1 }}>
        <FormControlLabel
          control={<Checkbox checked={allowView} onChange={(e) => setAllowView(e.target.checked)} />}
          label="相手の動画・音楽を見る"
        />
        <FormControlLabel
          control={<Checkbox checked={allowShare} onChange={(e) => setAllowShare(e.target.checked)} />}
          label="相手にこの鯖の動画・音楽を見せる"
        />
      </Stack>
      {inspectError && (
        <Alert severity="error" sx={{ mt: 1 }}>
          {inspectError}
        </Alert>
      )}
      <Button variant="contained" sx={{ mt: 1 }} disabled={!preview || !!problem || inspecting} onClick={openDialog}>
        {inspecting ? <CircularProgress size={20} color="inherit" /> : 'ノード ID を確かめて追加する'}
      </Button>

      <ConfirmDialog
        open={open}
        title="ノード ID を確かめてください"
        confirmLabel="追加する"
        busy={busy}
        error={error}
        disabled={!checked || blocked}
        onConfirm={submit}
        onClose={() => setOpen(false)}
      >
        {info && (
          <Stack spacing={2}>
            <Typography sx={{ wordBreak: 'break-word' }}>
              相手の名前：<strong>{info.name || '(名前なし)'}</strong>
            </Typography>
            <NodeIdBig id={info.node_id} />
            {mismatch && (
              <Alert severity="error">
                このブラウザーで読んだノード ID（{formatNodeId(preview?.node_id ?? '')}）と、この鯖が読んだノード ID が違います。
                招待コードが細工されているおそれがあります。追加しないでください。
              </Alert>
            )}
            {info.already_registered && <Alert severity="warning">この相手はもう登録されています。</Alert>}
            {info.conflict && (
              <Alert severity="warning">
                {auroraCodeText(info.conflict) ?? 'トンネルのアドレスがほかの相手とぶつかります。このままでは追加できません。'}
              </Alert>
            )}
            <InfoRow label="接続先">
              {info.endpoints.length > 0 ? info.endpoints.join('、') : 'なし（相手からつないでくるのを待ちます）'}
            </InfoRow>
            {info.expires_at > 0 && <InfoRow label="期限">{formatUnixTime(info.expires_at)}</InfoRow>}
            <InfoRow label="見る・見せる">
              相手の動画を{allowView ? '見る' : '見ない'}・この鯖の動画を{allowShare ? '見せる' : '見せない'}
            </InfoRow>
            <Typography variant="body2">
              相手の鯖の管理者に、相手の画面の「この鯖」にあるノード ID を電話や対面で読み上げてもらい、上と 1 文字も違わないか確かめてください。
              違っていたら、招待コードがすり替えられているおそれがあります。追加しないでください。
            </Typography>
            <FormControlLabel
              control={<Checkbox checked={checked} disabled={blocked} onChange={(e) => setChecked(e.target.checked)} />}
              label="ノード ID を相手と確かめた"
            />
          </Stack>
        )}
      </ConfirmDialog>
    </Section>
  );
};

// --- 自動公開モード（アドレスで繋ぐ・ブロックの一覧。4.14） ---

const PublicSection = ({
  status,
  reload,
  notify,
  nameOf,
}: {
  status: AuroraStatus;
  reload: () => void;
  notify: Notify;
  nameOf: NameOf;
}) => {
  const pub = status.public;
  const publicMode = status.settings.public_mode;
  const [endpoint, setEndpoint] = useState('');
  const [joining, setJoining] = useState(false);
  const [joinResult, setJoinResult] = useState<{ severity: 'success' | 'info' | 'error'; text: string } | null>(null);
  const [unblock, setUnblock] = useState<AuroraPublicBlocked | null>(null);
  const [unblockBusy, setUnblockBusy] = useState(false);
  const [unblockError, setUnblockError] = useState('');

  const ep = endpoint.trim();
  const shapeProblem = publicEndpointProblem(ep);
  const problem = shapeProblem || (ep && status.endpoints.includes(ep) ? 'この鯖自身の接続先です。相手の鯖のアドレスを入れてください。' : '');

  const join = async () => {
    if (!ep || problem || joining) return;
    const known = new Set(status.peers.map((p) => p.node_id));
    setJoining(true);
    setJoinResult(null);
    try {
      const p = await auroraAdminApi.publicJoin(ep);
      const who = `「${p.name || '(名前なし)'}」（${formatNodeId(p.node_id)}）`;
      if (known.has(p.node_id)) {
        setJoinResult({ severity: 'info', text: `${who}は、もう登録されている相手でした（何も変えていません）。` });
      } else {
        setJoinResult({
          severity: 'success',
          text: `${who}を自動の相手として足しました。数十秒でつながります。知らない相手なら、相手の表で確かめてください。`,
        });
        notify('success', '自動の相手を足しました。');
        setEndpoint('');
      }
      reload();
    } catch (err) {
      setJoinResult({ severity: 'error', text: auroraErrorText(err, 'つなげませんでした。') });
    } finally {
      setJoining(false);
    }
  };

  const runUnblock = async () => {
    if (!unblock) return;
    setUnblockBusy(true);
    setUnblockError('');
    try {
      await auroraAdminApi.unblockPublic(unblock.node_id);
      notify('success', `${formatNodeId(unblock.node_id)} をブロックの一覧から外しました。`);
      setUnblock(null);
      reload();
    } catch (err) {
      setUnblockError(
        auroraErrorText(err, '解除できませんでした。', { 404: 'ブロックの一覧にありません（もう解除されています）。' }),
      );
    } finally {
      setUnblockBusy(false);
    }
  };

  if (!pub) return null;
  const door = status.door;

  return (
    <Section title="自動公開モード">
      <Stack spacing={2}>
        {publicMode ? (
          <>
            {!pub.enabled && (
              <Alert severity="warning">
                自動公開モードは ON ですが、扉が開いていません（Aurora-Link が止まっている・孤立中・TCP で待ち受けていない、のどれかです）。
              </Alert>
            )}
            <Box>
              <InfoRow label="扉">
                {pub.enabled ? `開いています（TCP ${status.listening.tcp}）` : '閉じています'}
              </InfoRow>
              <InfoRow label="自動の相手">
                {pub.peers} / {pub.max_peers || DEFAULT_MAX_PUBLIC_PEERS}
              </InfoRow>
              <InfoRow label="最後の紹介">{formatAgo(pub.last_exchange)}</InfoRow>
              <InfoRow label="種（AURORA_PUBLIC_SEEDS）">{pub.seeds.length > 0 ? pub.seeds.join('、') : 'なし'}</InfoRow>
              {door && (
                <InfoRow label="扉の数（起動から）">
                  依頼 {door.door_requests}・受け入れ {door.door_accepted}・断り {door.door_refused}・回数の上限で切った {door.door_limited}
                </InfoRow>
              )}
            </Box>

            <Divider />
            <Box>
              <Typography variant="subtitle1" fontWeight={700}>
                アドレスで繋ぐ
              </Typography>
              <Typography variant="body2" color="text.secondary" sx={{ mb: 2 }}>
                自動公開モードの鯖の TCP の接続先を入れると、その鯖とおたがいのカードを交わして、自動の相手として足します。
                つながった相手の紹介で、ほかの公開の鯖ともつながっていきます。
              </Typography>
              <Stack direction={{ xs: 'column', sm: 'row' }} spacing={2} alignItems={{ sm: 'flex-start' }}>
                <TextField
                  label="相手のアドレス"
                  placeholder="tcp://example.com:7443"
                  value={endpoint}
                  onChange={(e) => {
                    setEndpoint(e.target.value);
                    setJoinResult(null);
                  }}
                  size="small"
                  error={!!problem}
                  helperText={problem || 'tcp://ホスト:ポート（IPv6 は tcp://[2001:db8::1]:7443）'}
                  inputProps={{ maxLength: MAX_ENDPOINT_LEN + 10, spellCheck: false, autoComplete: 'off' }}
                  InputProps={{ sx: { fontFamily: 'monospace' } }}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter') join();
                  }}
                  sx={{ flex: 1, maxWidth: 520 }}
                />
                <Button variant="contained" onClick={join} disabled={!ep || !!problem || joining} sx={{ whiteSpace: 'nowrap' }}>
                  {joining ? <CircularProgress size={20} color="inherit" /> : '繋ぐ'}
                </Button>
              </Stack>
              {joinResult && (
                <Alert severity={joinResult.severity} sx={{ mt: 2, wordBreak: 'break-word' }}>
                  {joinResult.text}
                </Alert>
              )}
            </Box>
          </>
        ) : (
          <Typography variant="body2" color="text.secondary">
            自動公開モードは OFF です。アドレスで繋ぐには、設定で ON にしてください。
          </Typography>
        )}

        <Divider />
        <Box>
          <Typography variant="subtitle1" fontWeight={700}>
            ブロックの一覧（{pub.blocked.length}）
          </Typography>
          <Typography variant="body2" color="text.secondary" sx={{ mb: 1 }}>
            管理者が削除した自動の相手・隔離したまま 24 時間たった自動の相手です。扉・紹介では足しません（招待コードでは足せます）。
          </Typography>
          {pub.blocked.length === 0 ? (
            <Typography variant="body2" color="text.secondary">
              ありません。
            </Typography>
          ) : (
            <TableContainer sx={{ maxHeight: 400 }}>
              <Table size="small" stickyHeader>
                <TableHead>
                  <TableRow>
                    <TableCell>ノード ID</TableCell>
                    <TableCell>理由</TableCell>
                    <TableCell>時刻</TableCell>
                    <TableCell align="right">操作</TableCell>
                  </TableRow>
                </TableHead>
                <TableBody>
                  {pub.blocked.map((b) => (
                    <TableRow key={b.node_id}>
                      <TableCell sx={{ fontFamily: 'monospace', wordBreak: 'break-all', minWidth: 200 }}>{formatNodeId(b.node_id)}</TableCell>
                      <TableCell sx={{ wordBreak: 'break-word' }}>{b.reason || '理由なし'}</TableCell>
                      <TableCell sx={{ whiteSpace: 'nowrap' }}>{formatUnixTime(b.at)}</TableCell>
                      <TableCell align="right">
                        <Button
                          size="small"
                          onClick={() => {
                            setUnblockError('');
                            setUnblock(b);
                          }}
                        >
                          解除
                        </Button>
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </TableContainer>
          )}
        </Box>
      </Stack>

      <ConfirmDialog
        open={!!unblock}
        title="ブロックを解除しますか？"
        confirmLabel="解除する"
        color="warning"
        busy={unblockBusy}
        error={unblockError}
        onConfirm={runUnblock}
        onClose={() => setUnblock(null)}
      >
        {unblock && (
          <Stack spacing={1.5}>
            <Typography variant="body2" sx={{ fontFamily: 'monospace', wordBreak: 'break-all' }}>
              {formatNodeId(unblock.node_id)}
            </Typography>
            {status.peers.some((p) => p.node_id === unblock.node_id) && (
              <Typography variant="body2">（相手の表の「{nameOf(unblock.node_id)}」）</Typography>
            )}
            <Typography variant="body2">
              解除すると、この鯖が扉でつないできたり紹介されたりしたとき、また自動の相手として足すようになります。
            </Typography>
            {unblock.reason && (
              <Typography variant="body2" color="text.secondary" sx={{ wordBreak: 'break-word' }}>
                ブロックの理由：{unblock.reason}
              </Typography>
            )}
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
      const sc = serverErrorCode(err);
      // 解除コードの締め出しは edge の "too many wrong codes; try again later"（429）。
      // 同じ 429 でも core の "rate_limited"・nginx の 429 は回数の上限なので、下の auroraErrorText に任せる
      if (s === 429 && /^too many wrong codes|try again later|locked/i.test(sc)) setError(LOCKED_TEXT);
      // 403 でも "forbidden" は管理者でない（ログインが切れた・権限が外れた）とき
      else if (s === 403 && sc !== 'forbidden') setError('解除コードが違います。');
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
  defaultHome,
}: {
  status: AuroraStatus;
  onStatus: (st: AuroraStatus) => void;
  notify: Notify;
  /** つないでいる相手に既定のホーム（ID 鯖）がいれば、そのノード ID */
  defaultHome?: string;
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
        typeWord={ISOLATE_WORD}
        busy={busy}
        error={error}
        onConfirm={submit}
        onClose={() => setOpen(false)}
      >
        <Stack spacing={2}>
          {defaultHome && <DefaultHomeCutAlert what="孤立する" />}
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

// --- 共通ログイン（ほかの鯖のアカウント・ログインの鍵・記録。Docs/AuroraLogin.md 8.3） ---

const ACCOUNT_STATUS: Record<string, { label: string; color: 'default' | 'success' | 'warning' | 'error' }> = {
  active: { label: '使える', color: 'success' },
  suspended: { label: '止めている', color: 'warning' },
  deleted_data: { label: '消した', color: 'default' },
};

const HOME_STATE: Record<string, string> = {
  revoked: 'ホーム鯖で許可が取り消された',
  gone: 'ホーム鯖にアカウントが無い',
  rescued: 'この鯖のふつうのアカウントに切り替えた（救済）',
  moved: 'ホーム鯖から引っ越した（本人は引っ越し先から入る）',
  superseded: '本人がもう一方のアカウントを選んだため止めた',
};

const MOVE_STATE: Record<AuroraAdminMove['state'], { label: string; color: 'default' | 'success' | 'warning' | 'error' }> = {
  waiting: { label: '予約中', color: 'warning' },
  done: { label: '決まった', color: 'success' },
  cancelled: { label: '取り消した', color: 'default' },
};

const CANCELLED_BY: Record<string, string> = {
  self: '本人',
  admin: '管理者',
  password: 'パスワードの変更など',
  temp_password: '仮パスワード',
  mfa: '二段階認証を有効にした',
  logout_others: 'ほかの端末をログアウト',
  peer: '相手の鯖で取り消された',
  deleted: 'アカウントを消した',
  system: '条件を満たさなくなった',
};

/** ホームを増やす予約と組の状態（Docs/AuroraLoginMultiHome.md 3.6）。 */
const HOME_LINK_STATE: Record<string, { label: string; color: 'default' | 'success' | 'warning' | 'error' }> = {
  requested: { label: '許可待ち', color: 'default' },
  waiting: { label: '予約中', color: 'warning' },
  done: { label: '組ができた', color: 'success' },
  cancelled: { label: '取り消した', color: 'default' },
  failed: { label: '届かず終わった', color: 'error' },
  denied: { label: '拒否された', color: 'default' },
};

/** 引っ越し先の 1 行（「引っ越し先：鯖C（ノード ID）」。Docs/AuroraLoginMove.md 7.1） */
const movedToText = (m: NonNullable<AuroraLinkedAccount['moved_to']>) => `引っ越し先：${m.name || '(名前なし)'}（${m.node_id_display}）`;

const DAY_MS = 24 * 60 * 60 * 1000;

const HIDE_XS = { display: { xs: 'none', sm: 'table-cell' } } as const;

/** この鯖からの引っ越しの状態（表の「状態」の列。スマホでは人の下）。 */
const MoveStateInfo = ({ move: m }: { move: AuroraAdminMove }) => (
  <>
    <Chip size="small" variant="outlined" color={MOVE_STATE[m.state]?.color ?? 'default'} label={MOVE_STATE[m.state]?.label ?? m.state} />
    {m.state === 'cancelled' && m.cancelled_by && (
      <Typography variant="caption" color="text.secondary" display="block">
        {CANCELLED_BY[m.cancelled_by] ?? m.cancelled_by}
      </Typography>
    )}
    {m.state === 'waiting' && (
      <Typography variant="caption" color={m.acked_at ? 'text.secondary' : 'warning.main'} display="block">
        {m.acked_at ? '引っ越し先が予約を受け取った' : '引っ越し先がまだ予約を受け取っていない（受け取らないまま決まる日になると取り消す）'}
      </Typography>
    )}
    {m.state === 'done' && (
      <Typography variant="caption" color="text.secondary" display="block">
        {m.fetched_at ? '引っ越し先が受け取った' : 'まだ受け取られていない'}
      </Typography>
    )}
  </>
);

const HOME_ROW_STATE: Record<string, string> = {
  left: '本人が外した',
  cut: 'この鯖で外した',
};

/** アカウントのホーム（ホームが 2 つ以上・外したホームがあるときは全部。Docs/AuroraLoginMultiHome.md 3.7 の鯖B の管理画面）。 */
const AccountHomes = ({ account: a, homeName }: { account: AuroraLinkedAccount; homeName: (id: string, fallback?: string) => string }) => {
  const rows = a.homes ?? [];
  const pending = a.pending_homes ?? [];
  if (rows.length <= 1 && (rows[0]?.state ?? 'ok') === 'ok' && pending.length === 0) {
    return <>{homeName(a.home_node_id, a.home_name)}</>;
  }
  return (
    <>
      {rows.map((h) => (
        <Typography
          key={`${h.node_id}:${h.user_id}`}
          variant="body2"
          display="block"
          color={h.state === 'ok' ? 'text.primary' : 'text.secondary'}
          sx={{ wordBreak: 'break-word' }}
        >
          {homeName(h.node_id, h.name)}
          {HOME_ROW_STATE[h.state] && `（${HOME_ROW_STATE[h.state]}）`}
          {h.added_by === 'cert' && h.added_via && (
            <Typography component="span" variant="caption" color="text.secondary" display="block">
              {homeName(h.added_via)} の証明で足した
            </Typography>
          )}
        </Typography>
      ))}
      {pending.map((p) => (
        <Typography key={`p:${p.node_id}:${p.user_id}`} variant="body2" display="block" color="text.secondary" sx={{ wordBreak: 'break-word' }}>
          {homeName(p.node_id, p.name)}（待ち。まだ入ってきていない）
          <Typography component="span" variant="caption" color="text.secondary" display="block">
            {homeName(p.added_via)} の証明で知った{p.counted ? '・救済の入口に数える' : ''}
          </Typography>
        </Typography>
      ))}
    </>
  );
};

/** アカウントの状態の札と、ホーム鯖の状態・救済の記録（一覧の「状態」の列。スマホでは表示名の下）。 */
const AccountStateInfo = ({ account: a }: { account: AuroraLinkedAccount }) => {
  const st = ACCOUNT_STATUS[a.status] ?? { label: a.status, color: 'default' as const };
  return (
    <>
      <Chip size="small" variant="outlined" color={st.color} label={st.label} />
      {HOME_STATE[a.home_state] && (
        <Typography variant="caption" color="text.secondary" display="block">
          {HOME_STATE[a.home_state]}
        </Typography>
      )}
      {a.moved_to && (
        <Typography variant="caption" color="text.secondary" display="block" sx={{ wordBreak: 'break-all' }}>
          {movedToText(a.moved_to)}
          {a.moved_to.known && !a.moved_to.registered && '・ログイン共有の相手にいない'}
        </Typography>
      )}
      {a.superseded && (
        <Typography variant="caption" color="text.secondary" display="block" sx={{ wordBreak: 'break-word' }}>
          {formatUnixTime(a.superseded.at)}・使うほう：{a.superseded.kept_username || '(消したアカウント)'}
          {a.superseded.kept_created_at ? `（${formatUnixTime(a.superseded.kept_created_at)} に作ったアカウント）` : ''}
        </Typography>
      )}
      {a.relink && (
        <Typography variant="caption" color="text.secondary" display="block" sx={{ wordBreak: 'break-word' }}>
          {formatUnixTime(a.relink.at)} に {a.relink.from_name || '(名前なし)'} から付け替えた（前の表示名：{a.relink.old_username || '—'}）
        </Typography>
      )}
      {a.choice_pending && (
        <Typography variant="caption" color="warning.main" display="block">
          同じ人のアカウントがほかにもある。本人がまだ選んでいない
        </Typography>
      )}
      {a.rescue && (
        <Typography variant="caption" color="text.secondary" display="block" sx={{ wordBreak: 'break-word' }}>
          {formatUnixTime(a.rescue.at)}・{a.rescue.by || '(消した管理者)'}・ユーザー名 {a.rescue.login_id}
          <br />
          元の表示名：{a.rescue.old_username}
          <br />
          メモ：{a.rescue.note}
        </Typography>
      )}
    </>
  );
};

/** ホーム鯖に最後に届いた時刻の 1 行（救済の条件。Docs/AuroraLoginMove.md 7.1）。 */
const homeReachText = (w: AuroraHomeWatch): string => {
  if (w.last_ok_at) {
    const days = Math.floor((Date.now() - w.last_ok_at * 1000) / DAY_MS);
    return `最後に届いた：${days >= 1 ? `${formatUnixTime(w.last_ok_at)}（${days} 日前）` : formatAgo(w.last_ok_at)}`;
  }
  return `${formatUnixTime(w.watch_started_at)} から記録しているが、まだ届いていない`;
};

/** 見回りが止まっているときの文（S-3。オーナー決定 2026-12-21）。 */
const watchStaleText = (w: AuroraHomeWatch): string =>
  `見張れていない（${w.watch_last_seen_at ? `${formatUnixTime(w.watch_last_seen_at)} から` : 'まだ一度も見張れていない'}${
    w.watch_fail_reason ? `・${w.watch_fail_reason}` : ''
  }）`;

/** 何で見張っているか（I5 の 2）。見張れていない・記録が無いときは空。 */
const watchModeText = (w: AuroraHomeWatch): string => {
  if (w.watch_stale) return '';
  // 最後の見回りが失敗していても、最後の成功から 5 分のあいだは見張れている扱い（そのあいだは失敗を添える）
  const failed = w.watch_fail_reason ? `（最後の確かめは失敗：${w.watch_fail_reason}）` : '';
  if (w.watch_mode === 'net')
    return `。見張り：インターネット（相手が 1 つ以下で、相手と握手できていないが、この鯖はインターネットに届いている）${failed}`;
  if (w.watch_mode === 'peer') return `。見張り：Aurora-Link の相手との握手${failed}`;
  return failed ? `。${failed}` : '';
};

/** 自動の隔離の文（S-2。オーナー決定 2026-12-21）。 */
const autoQuarantineText = (w: AuroraHomeWatch): string =>
  `自動で隔離中（救済までの日数は数えません。${w.quarantined_at ? `${formatUnixTime(w.quarantined_at)} から・` : ''}${w.quarantine_kind ?? ''}）`;

/** 救済を断るホーム鯖の側の理由（見張れていない・自動で隔離中）。無ければ空。 */
const rescueHoldText = (w: AuroraHomeWatch | undefined, days: number): string => {
  if (!w) return '';
  if (w.watch_stale)
    return `この鯖は、いまホーム鯖を${watchStaleText(w)}ので、切り替えられません。Aurora-Link（edge・core）が動いているか、この鯖が外とつながっているかを確かめてください。見張れるようになった時刻から ${days} 日を数え直します。${
      w.watch_net
        ? 'Aurora-Link の相手が鯖A だけ（または鯖A を止めた・消して相手が無い）のときは、鯖A が落ちていても、この鯖がインターネットに届いていれば見張れている扱いになります（相手が 2 つ以上なら、どれかの相手と握手できていることが要ります）。'
        : ''
    }`;
  if (w.auto_quarantined)
    return `この鯖の Aurora-Link が、ホーム鯖を${autoQuarantineText(w)}。隔離が解けた時刻か、管理者がつながりを消した・止めた時刻から ${days} 日を数えます。`;
  return '';
};

/**
 * Aurora-Link の状態が読めない（edge・core が止まっている）ときにも、共通ログインの見回りが止まっていることを出す（S-3）。
 * そのときは下の共通ログインの欄が出ないので、ここで知らせる。
 */
const LoginWatchNotice = () => {
  const [w, setW] = useState<AuroraHomeWatch | null>(null);
  useEffect(() => {
    let alive = true;
    auroraLoginAdminApi
      .accounts()
      .then((a) => {
        if (alive) setW((a.homes ?? []).find((h) => h.watch_stale) ?? null);
      })
      .catch(() => {});
    return () => {
      alive = false;
    };
  }, []);
  if (!w) return null;
  return (
    <Alert severity="warning" sx={{ mt: 2 }}>
      {`共通ログイン：この鯖は、いまホーム鯖を${watchStaleText(w)}。そのあいだは救済（ふつうのアカウントへの切り替え）はできず、見張れるようになった時刻から日数を数え直します。`}
    </Alert>
  );
};

/**
 * 見張りを今の edge のノード ID で始め直す（Docs/AuroraLoginMove.md 7.1 の「edge のノード ID が変わったとき」。PR #59 見直しのあとで 1）。
 * edge のデータを失って見張りが止まり（new_edge）、ホーム鯖が落ちていて招待を交わし直せないときに使う。管理者のパスワードで確かめる。
 */
const WatchRestartDialog = ({
  self,
  prev,
  days,
  isLocalAdmin,
  onClose,
  onDone,
}: {
  self: string;
  prev?: string;
  days: number;
  isLocalAdmin: boolean;
  onClose: () => void;
  onDone: (r: { watching: boolean; watch_mode?: 'peer' | 'net'; watch_fail_reason?: string }) => void;
}) => {
  const [adminPassword, setAdminPassword] = useState('');
  const [adminCode, setAdminCode] = useState('');
  const [needCode, setNeedCode] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const submit = async () => {
    setBusy(true);
    setError('');
    try {
      const r = await auroraLoginAdminApi.restartWatch({ node_id: self, admin_password: adminPassword, admin_code: adminCode });
      onDone(r);
      onClose();
    } catch (err) {
      const data = (err as { response?: { data?: { mfa_required?: boolean } } }).response?.data;
      if (data?.mfa_required) setNeedCode(true);
      setError(loginErrorText(err));
    } finally {
      setAdminPassword('');
      setAdminCode('');
      setBusy(false);
    }
  };
  return (
    <ConfirmDialog
      open
      title="見張りを始め直す"
      confirmLabel="始め直す"
      color="warning"
      busy={busy}
      error={error}
      disabled={isLocalAdmin && adminPassword === ''}
      onConfirm={submit}
      onClose={onClose}
    >
      <Typography variant="body2" sx={{ mb: 1 }}>
        この鯖の Aurora-Link（edge）のノード ID が変わったため、ホーム鯖の見張りを止めています。今の edge のノード ID で見張りを始め直します。
      </Typography>
      <Box sx={{ mb: 1.5, p: 1.5, bgcolor: 'grey.50', borderRadius: 1, border: 1, borderColor: 'divider' }}>
        <Typography variant="body2" color="text.secondary">
          今の edge
        </Typography>
        <Typography variant="body2" sx={{ fontFamily: 'monospace', wordBreak: 'break-all', mb: prev ? 1 : 0 }}>
          {formatNodeId(self)}
        </Typography>
        {prev && (
          <>
            <Typography variant="body2" color="text.secondary">
              前の edge
            </Typography>
            <Typography variant="body2" sx={{ fontFamily: 'monospace', wordBreak: 'break-all' }}>
              {formatNodeId(prev)}
            </Typography>
          </>
        )}
      </Box>
      <Typography variant="body2" sx={{ mb: 1 }}>
        {`始め直すと、いま一覧に無いホーム鯖は「つながりを消した」扱いになり、救済までの ${days} 日は押した時刻から数えます。Aurora-Link の相手が無ければ、この鯖がインターネットに届いているかで見張ります。`}
      </Typography>
      <Alert severity="info" sx={{ mb: 1 }}>
        ホーム鯖が動いているなら、押さずにホーム鯖と招待を交わし直してください（握手できれば自動で始まります）。ホーム鯖が落ちていて交わし直せないときだけ使います。
      </Alert>
      {isLocalAdmin && (
        <Stack spacing={1.5} sx={{ mt: 1 }}>
          <TextField
            label="あなた（管理者）のパスワード"
            type="password"
            value={adminPassword}
            onChange={(e) => setAdminPassword(e.target.value)}
            size="small"
            fullWidth
            required
            autoComplete="current-password"
          />
          {needCode && (
            <TextField
              label="あなたの 6 桁のコード または 予備コード"
              value={adminCode}
              onChange={(e) => setAdminCode(e.target.value)}
              size="small"
              fullWidth
              required
              autoComplete="one-time-code"
            />
          )}
        </Stack>
      )}
    </ConfirmDialog>
  );
};

/**
 * 救済（ほかの鯖のアカウントを、この鯖のふつうのアカウントに切り替える）のダイアログ。Docs/AuroraLoginMove.md 7.2〜7.4。
 * 本人確認の手引きを出し、新しいユーザー名・確かめたことのメモ・表示名の打ち込み・管理者のパスワードを入れさせる。
 * 仮パスワードは 1 回だけ出す。
 */
/**
 * 付け替えを戻す（Docs/AuroraLoginMove.md 6.5）・選び直させる（4.9 の 4）。管理者のパスワードと、表示名の打ち込みで確かめる。
 */
const RevertDialog = ({
  kind,
  account,
  isLocalAdmin,
  onClose,
  onDone,
}: {
  kind: 'undo' | 'rechoose';
  account: AuroraLinkedAccount;
  isLocalAdmin: boolean;
  onClose: () => void;
  onDone: () => void;
}) => {
  const [adminPassword, setAdminPassword] = useState('');
  const [adminCode, setAdminCode] = useState('');
  const [needCode, setNeedCode] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const submit = async () => {
    setBusy(true);
    setError('');
    try {
      const body = { admin_password: adminPassword, admin_code: adminCode };
      if (kind === 'undo') await auroraLoginAdminApi.undoRelink(account.id, body);
      else await auroraLoginAdminApi.rechoose(account.id, body);
      onDone();
      onClose();
    } catch (err) {
      const data = (err as { response?: { data?: { mfa_required?: boolean } } }).response?.data;
      if (data?.mfa_required) setNeedCode(true);
      setError(loginErrorText(err));
    } finally {
      setAdminPassword('');
      setAdminCode('');
      setBusy(false);
    }
  };
  return (
    <ConfirmDialog
      open
      title={kind === 'undo' ? '付け替えを戻す' : '選び直させる'}
      confirmLabel={kind === 'undo' ? '戻す' : '選び直させる'}
      color="warning"
      busy={busy}
      error={error}
      disabled={isLocalAdmin && adminPassword === ''}
      typeWord={account.username}
      onConfirm={submit}
      onClose={onClose}
    >
      {kind === 'undo' ? (
        <>
          <Typography variant="body2" sx={{ mb: 1 }}>
            「{account.username}」を、引っ越しの前のホーム鯖（{account.relink?.from_name || '(名前なし)'}）のアカウントに戻します。
            表示名も前のもの（{account.relink?.old_username || '—'}）に戻し、このアカウントのセッションは全部切れます。
          </Typography>
          {account.relink?.by_choice ? (
            <Typography variant="body2" sx={{ mb: 1 }}>
              {'この付け替えは、本人が選ぶ画面で選んだものです。そのとき止めた、選ぶ前に使っていたアカウント（' +
                (account.relink.choice_prev_username || '—') +
                '）も元に戻します。引っ越し先から入ると、そのアカウントになります。この引っ越しの証明は、もう使いません。'}
            </Typography>
          ) : (
            <Typography variant="body2" sx={{ mb: 1 }}>
              {'本人が「乗っ取られて付け替えられた」と言ってきたとき用です。この引っ越しの証明は、もう使いません（引っ越し先から入ると、別の新しいアカウントになります）。'}
            </Typography>
          )}
          <Alert severity="info" sx={{ mb: 1 }}>
            前のホーム鯖がもう無ければ、戻しても本人は入れません。そのときは救済（ふつうのアカウントに切り替える）を使ってください。
          </Alert>
        </>
      ) : (
        <>
          <Typography variant="body2" sx={{ mb: 1 }}>
            本人が選んだ結果を取り消し、選ぶ前に戻します（止めたアカウントを戻し、付け替えたアカウントも元のホーム鯖に戻します）。
            本人が次に今のホーム鯖から入ると、もう一度、選ぶ画面が出ます。関わるアカウントのセッションは切れます。
          </Typography>
          <Typography variant="body2" sx={{ mb: 1 }} color="text.secondary">
            本人から「選び間違えた」と連絡を受け、本人と確かめたときに使ってください。
          </Typography>
        </>
      )}
      {isLocalAdmin && (
        <Stack spacing={1.5} sx={{ mt: 1 }}>
          <TextField
            label="あなた（管理者）のパスワード"
            type="password"
            value={adminPassword}
            onChange={(e) => setAdminPassword(e.target.value)}
            size="small"
            fullWidth
            required
            autoComplete="current-password"
          />
          {needCode && (
            <TextField
              label="あなたの 6 桁のコード または 予備コード"
              value={adminCode}
              onChange={(e) => setAdminCode(e.target.value)}
              size="small"
              fullWidth
              required
              autoComplete="one-time-code"
            />
          )}
        </Stack>
      )}
    </ConfirmDialog>
  );
};

/** ホームの行の名前（打ち込みの言葉にも使う。サーバーと同じく、名前が無ければノード ID）。 */
const homeRowName = (h: AuroraAccountHome): string => h.name || h.node_id_display;

/**
 * アカウントのホームを外す・戻す（Docs/AuroraLoginMultiHome.md 5.3）。行を選び、外すなら理由のメモ・管理者のパスワード・ホームの名前の打ち込み。
 * 外すときは、そのホームの証明で足したホーム（added_via）を一緒に外せる（悪い管理者のホームが足したホームを残さないため）。
 */
const HomeEditDialog = ({
  account: a,
  isLocalAdmin,
  homeName,
  onClose,
  onDone,
}: {
  account: AuroraLinkedAccount;
  isLocalAdmin: boolean;
  homeName: (id: string, fallback?: string) => string;
  onClose: () => void;
  onDone: (msg: string) => void;
}) => {
  const rows = a.homes ?? [];
  const [target, setTarget] = useState<{ kind: 'cut' | 'restore'; row: AuroraAccountHome } | null>(null);
  const [also, setAlso] = useState<string[]>([]);
  const [note, setNote] = useState('');
  const [adminPassword, setAdminPassword] = useState('');
  const [adminCode, setAdminCode] = useState('');
  const [needCode, setNeedCode] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const okCount = rows.filter((h) => h.state === 'ok').length;
  const key = (h: { node_id: string; user_id: string }) => `${h.node_id}:${h.user_id}`;
  const addedVia = target ? rows.filter((h) => h.state !== 'cut' && h.added_via === target.row.node_id && key(h) !== key(target.row)) : [];

  const choose = (kind: 'cut' | 'restore', row: AuroraAccountHome) => {
    setTarget({ kind, row });
    setAlso([]);
    setNote('');
    setError('');
  };
  const submit = async () => {
    if (!target) return;
    setBusy(true);
    setError('');
    try {
      const body = { node_id: target.row.node_id, user_id: target.row.user_id, note, admin_password: adminPassword, admin_code: adminCode };
      if (target.kind === 'cut') {
        const list = addedVia.filter((h) => also.includes(key(h))).map((h) => ({ node_id: h.node_id, user_id: h.user_id }));
        await auroraLoginAdminApi.cutHome(a.id, { ...body, also: list, confirm: homeRowName(target.row) });
        onDone(`「${a.username}」のホーム「${homeName(target.row.node_id, target.row.name)}」を外しました。`);
      } else {
        await auroraLoginAdminApi.restoreHome(a.id, body);
        onDone(`「${a.username}」のホーム「${homeName(target.row.node_id, target.row.name)}」を戻しました。`);
      }
    } catch (err) {
      const data = (err as { response?: { data?: { mfa_required?: boolean } } }).response?.data;
      if (data?.mfa_required) setNeedCode(true);
      setError(loginErrorText(err));
    } finally {
      setAdminPassword('');
      setAdminCode('');
      setBusy(false);
    }
  };

  if (!target) {
    return (
      <Dialog open onClose={onClose} maxWidth="sm" fullWidth>
        <DialogTitle>ホームを外す・戻す</DialogTitle>
        <DialogContent>
          <Typography variant="body2" sx={{ mb: 1.5 }}>
            「{a.username}」の入口のホームです。外すと、そのホームからは入れなくなり、そのホームから入っているセッションは切れます（ほかのホームからは入れます）。
            本人から連絡を受けたとき（盗まれた・心当たりの無いホームが足された）に使います。
          </Typography>
          <Stack divider={<Divider flexItem />} spacing={1}>
            {rows.map((h) => (
              <Stack
                key={key(h)}
                direction={{ xs: 'column', sm: 'row' }}
                spacing={1}
                justifyContent="space-between"
                alignItems={{ xs: 'stretch', sm: 'center' }}
              >
                <Box sx={{ minWidth: 0 }}>
                  <Typography variant="body2" sx={{ wordBreak: 'break-word' }}>
                    {homeName(h.node_id, h.name)}
                    {h.display && (
                      <Typography component="span" variant="caption" color="text.secondary" sx={{ ml: 1 }}>
                        表示のホーム
                      </Typography>
                    )}
                  </Typography>
                  <Typography variant="caption" color="text.secondary" display="block" sx={{ wordBreak: 'break-word' }}>
                    {h.state === 'ok' ? '入口' : HOME_ROW_STATE[h.state]}
                    {h.state === 'cut' && h.cut_at ? `（${formatUnixTime(h.cut_at)}）` : ''}
                    {h.state === 'left' && h.left_at ? `（${formatUnixTime(h.left_at)}）` : ''}
                    {h.added_by === 'cert' && h.added_via ? `・${homeName(h.added_via)} の証明で足した` : ''}
                  </Typography>
                </Box>
                <Box sx={{ flexShrink: 0, textAlign: 'right' }}>
                  {h.state !== 'cut' && (
                    <Button
                      size="small"
                      color="error"
                      disabled={h.state === 'ok' && okCount <= 1}
                      title={h.state === 'ok' && okCount <= 1 ? '最後の入口は外せません' : undefined}
                      onClick={() => choose('cut', h)}
                    >
                      外す
                    </Button>
                  )}
                  {h.state !== 'ok' && (
                    <Button size="small" color="warning" disabled={okCount >= 2} onClick={() => choose('restore', h)}>
                      戻す
                    </Button>
                  )}
                </Box>
              </Stack>
            ))}
          </Stack>
          {okCount <= 1 && (
            <Typography variant="caption" color="text.secondary" display="block" sx={{ mt: 1.5 }}>
              最後の入口は外せません。止めるか、ホームが消えていれば救済を使ってください。
            </Typography>
          )}
          {okCount >= 2 && rows.some((h) => h.state !== 'ok') && (
            <Typography variant="caption" color="text.secondary" display="block" sx={{ mt: 1.5 }}>
              入口は 2 つまでです。外したホームを戻すには、先にほかのホームを外してください。
            </Typography>
          )}
        </DialogContent>
        <DialogActions>
          <Button onClick={onClose}>閉じる</Button>
        </DialogActions>
      </Dialog>
    );
  }

  const name = homeName(target.row.node_id, target.row.name);
  return (
    <ConfirmDialog
      open
      title={target.kind === 'cut' ? 'ホームを外す' : 'ホームを戻す'}
      confirmLabel={target.kind === 'cut' ? '外す' : '戻す'}
      color={target.kind === 'cut' ? 'error' : 'warning'}
      busy={busy}
      error={error}
      disabled={note.trim() === '' || (isLocalAdmin && adminPassword === '')}
      typeWord={target.kind === 'cut' ? homeRowName(target.row) : undefined}
      onConfirm={submit}
      onClose={() => setTarget(null)}
    >
      {target.kind === 'cut' ? (
        <Stack spacing={1.5}>
          <Typography variant="body2">
            「{a.username}」から、ホーム「{name}」を外します。そのホームからは入れなくなり、そのホームから入っているセッションは切れます。
            外したホームは、別の相手との組では戻りません（同じ相手と組み直したときと、ここの［戻す］で戻ります）。
          </Typography>
          {target.row.display && (
            <Typography variant="body2" color="text.secondary">
              表示のホームなので、表示名は残ったホームのものに替わります（本人がそのホームから次に入ったとき）。戻しても表示のホームは戻りません。
            </Typography>
          )}
          {addedVia.length > 0 && (
            <Box>
              <Typography variant="body2">「{name}」の証明で足したホームです。一緒に外すものを選んでください：</Typography>
              {addedVia.map((h) => (
                <FormControlLabel
                  key={key(h)}
                  control={
                    <Checkbox
                      size="small"
                      checked={also.includes(key(h))}
                      onChange={(e) => setAlso((v) => (e.target.checked ? [...v, key(h)] : v.filter((k) => k !== key(h))))}
                    />
                  }
                  label={<Typography variant="body2">{homeName(h.node_id, h.name)}</Typography>}
                  sx={{ display: 'flex', ml: 0 }}
                />
              ))}
            </Box>
          )}
        </Stack>
      ) : (
        <Stack spacing={1.5}>
          <Typography variant="body2">
            「{a.username}」のホーム「{name}」を、入口に戻します（{HOME_ROW_STATE[target.row.state]}もの）。本人から連絡を受け、本人と確かめたときに使ってください。
          </Typography>
          <Typography variant="body2" color="text.secondary">
            戻した時刻より前の「外す」の知らせでは、また外れません。表示のホームは戻しません。
          </Typography>
        </Stack>
      )}
      <Stack spacing={1.5} sx={{ mt: 1.5 }}>
        <TextField
          label="理由のメモ"
          value={note}
          onChange={(e) => setNote(e.target.value)}
          size="small"
          fullWidth
          required
          multiline
          minRows={2}
          inputProps={{ maxLength: 500 }}
        />
        {isLocalAdmin && (
          <TextField
            label="あなた（管理者）のパスワード"
            type="password"
            value={adminPassword}
            onChange={(e) => setAdminPassword(e.target.value)}
            size="small"
            fullWidth
            required
            autoComplete="current-password"
          />
        )}
        {isLocalAdmin && needCode && (
          <TextField
            label="あなたの 6 桁のコード または 予備コード"
            value={adminCode}
            onChange={(e) => setAdminCode(e.target.value)}
            size="small"
            fullWidth
            required
            autoComplete="one-time-code"
          />
        )}
      </Stack>
    </ConfirmDialog>
  );
};

/** まとめて止めるときに出す、その鯖の証明で足したホーム（Docs/AuroraLoginMultiHome.md 5.3。見直し M-2）。 */
const AddedViaList = ({ node, homeName }: { node: string; homeName: (id: string, fallback?: string) => string }) => {
  const [list, setList] = useState<AuroraAddedViaHome[] | null>(null);
  useEffect(() => {
    let alive = true;
    auroraLoginAdminApi
      .addedVia(node)
      .then((r) => alive && setList(r.homes.filter((h) => h.state !== 'cut')))
      .catch(() => alive && setList([]));
    return () => {
      alive = false;
    };
  }, [node]);
  if (!list || list.length === 0) return null;
  return (
    <Alert severity="warning">
      「{homeName(node)}」の証明で足したホームがあります。止めても、これらのホームからは入れます。心当たりが無ければ、アカウントの［ホーム］から一緒に外してください：
      <Box component="ul" sx={{ m: 0, mt: 0.5, pl: 2.5 }}>
        {list.slice(0, 20).map((h) => (
          <li key={`${h.node_id}:${h.user_id}`}>
            <Typography variant="body2" sx={{ wordBreak: 'break-word' }}>
              {h.username || '—'}：{homeName(h.node_id, h.name)}
            </Typography>
          </li>
        ))}
      </Box>
      {list.length > 20 && <Typography variant="caption">ほか {list.length - 20} 件</Typography>}
    </Alert>
  );
};

/**
 * 止めた鯖を含む引っ越しを、手で付け替える（Docs/AuroraLoginMultiHome.md 5.6）。理由のメモ・管理者のパスワード・付け替え先の名前の打ち込み。
 * 付け替える直前に、サーバーが表 M を通し直す（鎖の署名・戻した引っ越し・止めた鯖が増えていないか）。
 */
const MoveBlockRelinkDialog = ({
  block: b,
  isLocalAdmin,
  onClose,
  onDone,
}: {
  block: AuroraMoveBlock;
  isLocalAdmin: boolean;
  onClose: () => void;
  onDone: () => void;
}) => {
  const [note, setNote] = useState('');
  const [adminPassword, setAdminPassword] = useState('');
  const [adminCode, setAdminCode] = useState('');
  const [needCode, setNeedCode] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const submit = async () => {
    setBusy(true);
    setError('');
    try {
      await auroraLoginAdminApi.relinkMoveBlock(b.id, { note, confirm: b.to_name, admin_password: adminPassword, admin_code: adminCode });
      onDone();
      onClose();
    } catch (err) {
      const data = (err as { response?: { data?: { mfa_required?: boolean } } }).response?.data;
      if (data?.mfa_required) setNeedCode(true);
      setError(loginErrorText(err));
    } finally {
      setAdminPassword('');
      setAdminCode('');
      setBusy(false);
    }
  };
  return (
    <ConfirmDialog
      open
      title="手で付け替える"
      confirmLabel="付け替える"
      color="warning"
      busy={busy}
      error={error}
      disabled={note.trim() === '' || (isLocalAdmin && adminPassword === '')}
      typeWord={b.to_name}
      onConfirm={submit}
      onClose={onClose}
    >
      <Typography variant="body2" sx={{ mb: 1 }}>
        「{b.account_username || '(名前なし)'}」を、元のホーム（{b.from_name || '—'}）から「{b.to_name}」のアカウントに付け替えます。
        作品・チームはそのままで、元のホームから入ったセッションは切れます。あとで「付け替えを戻す」で戻せます。
      </Typography>
      <Alert severity="warning" sx={{ mb: 1 }}>
        本人だと確かめてから使ってください。確かめに使えるのは、止めていない元のホームの管理者の答え・本人だけが知ること（この鯖の作品や下書きの中身）・
        前から知っている本人の連絡先などです。止めている鯖（{b.blocked.join('・') || '—'}）の管理者の言うことや、その鯖が出した証明は使わないでください。
        付け替え先の鯖の言うことだけでも付け替えないでください。
      </Alert>
      <Stack spacing={1.5} sx={{ mt: 1 }}>
        <TextField
          label="本人をどう確かめたか（メモ）"
          value={note}
          onChange={(e) => setNote(e.target.value)}
          size="small"
          fullWidth
          required
          multiline
          minRows={2}
          inputProps={{ maxLength: 500 }}
        />
        {isLocalAdmin && (
          <TextField
            label="あなた（管理者）のパスワード"
            type="password"
            value={adminPassword}
            onChange={(e) => setAdminPassword(e.target.value)}
            size="small"
            fullWidth
            required
            autoComplete="current-password"
          />
        )}
        {isLocalAdmin && needCode && (
          <TextField
            label="あなたの 6 桁のコード または 予備コード"
            value={adminCode}
            onChange={(e) => setAdminCode(e.target.value)}
            size="small"
            fullWidth
            required
            autoComplete="one-time-code"
          />
        )}
      </Stack>
    </ConfirmDialog>
  );
};

const RescueDialog = ({
  account,
  homeName,
  isLocalAdmin,
  watch,
  waitDays,
  onClose,
  onDone,
}: {
  account: AuroraLinkedAccount | null;
  homeName: string;
  isLocalAdmin: boolean;
  /** ホーム鯖の見張りの状態（見張れていない・自動で隔離中なら、理由を出して切り替えさせない） */
  watch?: AuroraHomeWatch;
  waitDays: number;
  onClose: () => void;
  onDone: () => void;
}) => {
  const [loginId, setLoginId] = useState('');
  const [note, setNote] = useState('');
  const [confirmName, setConfirmName] = useState('');
  const [adminPassword, setAdminPassword] = useState('');
  const [adminCode, setAdminCode] = useState('');
  const [needCode, setNeedCode] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [result, setResult] = useState<{ temp: string; loginId: string; username: string; warning?: string } | null>(null);
  const [copied, setCopied] = useState(false);

  useEffect(() => {
    if (!account) return;
    setLoginId('');
    setNote('');
    setConfirmName('');
    setAdminPassword('');
    setAdminCode('');
    setNeedCode(false);
    setError('');
    setResult(null);
    setCopied(false);
  }, [account]);

  if (!account) return null;
  const nameOk = confirmName.trim() === account.username;
  // 引っ越した人で、引っ越し先がまだログイン共有の相手にいる（自動の隔離中も）：本人はそこから入れるので切り替えない（7.1）
  const hold =
    account.rescue_problem === 'moved'
      ? '引っ越し先の鯖が、この鯖のログイン共有の相手にいます（オフライン・自動の隔離中も含む）。本人はその鯖から入れるので、切り替えられません。'
      : rescueHoldText(watch, waitDays);
  const canSubmit = !busy && !hold && loginId.trim() !== '' && note.trim() !== '' && nameOk && (!isLocalAdmin || adminPassword !== '');

  const submit = async () => {
    if (!canSubmit) return;
    setBusy(true);
    setError('');
    try {
      const r = await auroraLoginAdminApi.rescue(account.id, {
        login_id: loginId.trim(),
        note: note.trim(),
        confirm_name: confirmName.trim(),
        admin_password: adminPassword,
        admin_code: adminCode,
      });
      setResult({ temp: r.temp_password, loginId: r.login_id, username: r.username, warning: r.warning });
      onDone();
    } catch (err) {
      const data = (err as { response?: { data?: { mfa_required?: boolean } } }).response?.data;
      if (data?.mfa_required) setNeedCode(true);
      setError(loginErrorText(err));
    } finally {
      setAdminPassword('');
      setAdminCode('');
      setBusy(false);
    }
  };

  return (
    // 仮パスワードを出したあとは、外側を触っても Esc でも閉じない（写す前に消えると、もう出せない）。「閉じる」だけで閉じる
    <Dialog open onClose={busy || result ? undefined : onClose} maxWidth="sm" fullWidth scroll="body">
      <DialogTitle>ふつうのアカウントに切り替える（救済）</DialogTitle>
      <DialogContent>
        {result ? (
          <Stack spacing={2}>
            <Alert severity="success">
              「{account.username}」を、この鯖のふつうのアカウントに切り替えました。表示名は「{result.username}」になりました。作品はそのままです。
            </Alert>
            <InfoRow label="ユーザー名" mono>
              {result.loginId}
            </InfoRow>
            <InfoRow label="仮パスワード" mono>
              <Stack direction="row" spacing={1} alignItems="center" flexWrap="wrap" useFlexGap>
                <Box component="span" sx={{ fontSize: '1.1rem', letterSpacing: '0.05em' }}>
                  {result.temp}
                </Box>
                <Button
                  size="small"
                  startIcon={<ContentCopyIcon fontSize="small" />}
                  onClick={async () => setCopied(await copyText(result.temp))}
                >
                  {copied ? '写しました' : '写す'}
                </Button>
              </Stack>
            </InfoRow>
            {result.warning && <Alert severity="warning">{result.warning}</Alert>}
            <Alert severity="warning">
              この画面を閉じると、仮パスワードは二度と出せません。本人に直接、安全な方法で渡してください。
              本人は、ふつうのログイン画面でこのユーザー名と仮パスワードで入り、新しいパスワードに変えます。
              これからは「{homeName}」からはこのアカウントに入れません。
            </Alert>
          </Stack>
        ) : (
          <Stack spacing={2}>
            <Box>
              <Typography sx={{ wordBreak: 'break-word' }} fontWeight={700}>
                「{account.username}」（{homeName} のアカウント）
              </Typography>
              <Typography variant="body2" color="text.secondary" sx={{ wordBreak: 'break-all' }}>
                ホーム鯖での ID：<Box component="span" sx={{ fontFamily: 'monospace' }}>{account.home_user_id}</Box>
              </Typography>
            </Box>
            {/* まだ救済できない（待つべき状態）：どの理由も橙でそろえる */}
            {hold && <Alert severity="warning">{hold}</Alert>}
            {account.moved_to && (
              <Alert severity="info">
                {movedToText(account.moved_to)}
                <br />
                {watch?.blocked_at
                  ? // 元のホーム鯖を止めている：止めた鯖を通る引っ越しは断るので、引っ越し先からは入れない（止めた日から数えて救済する）
                    `元のホーム鯖をこの鯖で止めているので、本人は引っ越し先からも入れません。${formatUnixTime(watch.rescue_ready_at)} 以降に、ここで切り替えられます。`
                  : `${account.moved_to.name || '引っ越し先の鯖'} とつなげば、本人は救済しなくても ${account.moved_to.name || 'その鯖'} から入れます。`}
              </Alert>
            )}
            <Typography variant="body2">
              ホーム鯖が無くなって入れなくなった人を、この鯖のユーザー名とパスワードで入れるアカウントに切り替えます。
              作品・チームはそのまま本人のものです。元には戻せません。
            </Typography>
            <Alert severity="warning" icon={<WarningAmberIcon />}>
              <AlertTitle>本人だと確かめてから切り替えてください</AlertTitle>
              <Box component="ul" sx={{ m: 0, pl: 2.5, '& li': { mb: 0.5 } }}>
                <li>表示名・公開の作品・自己紹介など、だれでも見られるものは証拠にしない。</li>
                <li>本人しか知らないこと（非公開・下書きの作品の題名、入っているチームの中のことなど）を、答えを言わずに聞く。</li>
                <li>依頼が来た道だけで決めない。以前からやり取りのある連絡先でも確かめる。</li>
                <li>急がせる・脅す・「ホーム鯖の管理者に頼まれた」は疑う。1 人から何人分も頼まれたら特に慎重に。</li>
                <li>ホーム鯖の元の管理者に聞けるなら、上の ID の人がだれかを確かめてもらう。</li>
                <li>この鯖の回線が最近切れていなかったか確かめる（同じ LAN の相手とだけつながっていたあいだは、鯖A に届かなくても、この鯖には見分けられません）。</li>
                <li>迷ったら切り替えない。作品は消えないので、待っても本人は困りません。</li>
              </Box>
            </Alert>
            <TextField
              label="新しいユーザー名（ログイン ID。本人に決めてもらう）"
              value={loginId}
              onChange={(e) => setLoginId(e.target.value)}
              size="small"
              fullWidth
              required
              autoComplete="off"
              helperText="半角の英小文字・数字・_ で 3〜20 文字。ほかの人と同じ名前は使えません。"
              inputProps={{ maxLength: 20, autoCapitalize: 'none', spellCheck: false }}
            />
            <TextField
              label="本人と確かめた方法（記録に残ります）"
              value={note}
              onChange={(e) => setNote(e.target.value)}
              size="small"
              fullWidth
              required
              multiline
              minRows={2}
              helperText="例：非公開の作品の題名を答えてもらった・前から使っている連絡先でも確かめた。合言葉・パスワード・連絡先の秘密は書かないでください。"
              inputProps={{ maxLength: 500 }}
            />
            <TextField
              label="確かめのため、このアカウントの表示名をそのまま打ってください"
              value={confirmName}
              onChange={(e) => setConfirmName(e.target.value)}
              size="small"
              fullWidth
              required
              autoComplete="off"
              placeholder={account.username}
              error={confirmName !== '' && !nameOk}
              inputProps={{ maxLength: 255, spellCheck: false }}
            />
            {isLocalAdmin ? (
              <>
                <TextField
                  label="あなた（管理者）のパスワード"
                  type="password"
                  value={adminPassword}
                  onChange={(e) => setAdminPassword(e.target.value)}
                  size="small"
                  fullWidth
                  required
                  autoComplete="current-password"
                />
                {needCode && (
                  <TextField
                    label="あなたの 6 桁のコード または 予備コード"
                    value={adminCode}
                    onChange={(e) => setAdminCode(e.target.value)}
                    size="small"
                    fullWidth
                    required
                    autoComplete="one-time-code"
                  />
                )}
              </>
            ) : (
              <Typography variant="body2" color="text.secondary">
                Google でログインしている管理者は、ログインし直してから 10 分以内だけ使えます。
              </Typography>
            )}
            {error && <Alert severity="error">{error}</Alert>}
          </Stack>
        )}
      </DialogContent>
      <DialogActions>
        {result ? (
          <Button onClick={onClose} variant="contained">
            閉じる
          </Button>
        ) : (
          <>
            <Button onClick={onClose} disabled={busy}>
              やめる
            </Button>
            <Button onClick={submit} variant="contained" color="warning" disabled={!canSubmit}>
              {busy ? <CircularProgress size={20} color="inherit" /> : '切り替えて仮パスワードを出す'}
            </Button>
          </>
        )}
      </DialogActions>
    </Dialog>
  );
};

type LoginConfirm =
  | { kind: 'suspend' | 'resume' | 'delete'; account: AuroraLinkedAccount }
  | { kind: 'block' | 'unblock'; node: string }
  | { kind: 'accept'; key: AuroraPeerKey }
  | { kind: 'cancelMove'; move: AuroraAdminMove }
  | { kind: 'cancelHomeLink'; link: AuroraAdminHomeLink };

const SubHeading = ({ children, action }: { children: ReactNode; action?: ReactNode }) => (
  <Stack direction="row" alignItems="center" justifyContent="space-between" spacing={2} sx={{ mb: 1 }}>
    <Typography variant="subtitle1" component="h3" fontWeight={700}>
      {children}
    </Typography>
    {action}
  </Stack>
);

const LoginSharingSection = ({
  status,
  notify,
  nameOf,
  isLocalAdmin,
}: {
  status: AuroraStatus;
  notify: Notify;
  nameOf: NameOf;
  isLocalAdmin: boolean;
}) => {
  const [info, setInfo] = useState<AuroraLoginInfo | null>(null);
  const [accounts, setAccounts] = useState<AuroraLinkedAccount[]>([]);
  const [homeWatch, setHomeWatch] = useState<AuroraHomeWatch[]>([]);
  const [rescueWaitDays, setRescueWaitDays] = useState(7);
  const [newEdge, setNewEdge] = useState<{ self?: string; prev?: string } | null>(null);
  const [restartOpen, setRestartOpen] = useState(false);
  const [rescueTarget, setRescueTarget] = useState<AuroraLinkedAccount | null>(null);
  const [revertTarget, setRevertTarget] = useState<{ kind: 'undo' | 'rechoose'; account: AuroraLinkedAccount } | null>(null);
  const [blocked, setBlocked] = useState<string[]>([]);
  const [keys, setKeys] = useState<AuroraPeerKey[]>([]);
  const [events, setEvents] = useState<AuroraLoginEvent[]>([]);
  const [moves, setMoves] = useState<AuroraAdminMove[]>([]);
  const [homeLinks, setHomeLinks] = useState<AuroraAdminHomeLink[]>([]);
  const [moveBlocks, setMoveBlocks] = useState<AuroraMoveBlock[]>([]);
  const [relinkTarget, setRelinkTarget] = useState<AuroraMoveBlock | null>(null);
  const [homeTarget, setHomeTarget] = useState<AuroraLinkedAccount | null>(null);
  const [error, setError] = useState('');
  const [backup, setBackup] = useState<BackupState | null>(null);
  const [confirm, setConfirm] = useState<LoginConfirm | null>(null);
  const [busy, setBusy] = useState(false);
  const [confirmError, setConfirmError] = useState('');

  const load = useCallback(async () => {
    try {
      const [i, a, k, e] = await Promise.all([
        auroraLoginAdminApi.info(),
        auroraLoginAdminApi.accounts(),
        auroraLoginAdminApi.keys(),
        auroraLoginAdminApi.audit(100),
      ]);
      setInfo(i);
      setAccounts(a.accounts);
      setBlocked(a.blocked_homes);
      setHomeWatch(a.homes ?? []);
      setRescueWaitDays(a.rescue_wait_days ?? 7);
      setNewEdge(a.watch_new_edge ?? null);
      setKeys(k.keys);
      setEvents(e.events);
      setError('');
    } catch (err) {
      setError(loginErrorText(err, '共通ログインの状態を読み込めませんでした。'));
    }
    // この鯖からの引っ越し（読めなくても、ほかは出す）
    try {
      setMoves((await auroraLoginAdminApi.moves()).moves);
    } catch {
      setMoves([]);
    }
    // ホームを増やす予約と組（Docs/AuroraLoginMultiHome.md 3.6。読めなくても、ほかは出す）
    try {
      setHomeLinks((await auroraLoginAdminApi.homeLinks()).links);
    } catch {
      setHomeLinks([]);
    }
    // 止めた鯖を含む引っ越しで断った記録（Docs/AuroraLoginMultiHome.md 5.6。読めなくても、ほかは出す）
    try {
      setMoveBlocks((await auroraLoginAdminApi.moveBlocks()).blocks);
    } catch {
      setMoveBlocks([]);
    }
    // バックアップの記録（読めなくても、ほかは出す）
    try {
      setBackup(await backupApi.state());
    } catch {
      setBackup(null);
    }
  }, []);
  useEffect(() => {
    load();
  }, [load]);

  // ホーム鯖ごと（アカウントのある鯖・止めている鯖・ログイン共有をオンにしている相手）
  const homes = useMemo(() => {
    const ids = new Set<string>([...accounts.map((a) => a.home_node_id), ...blocked]);
    status.peers.filter((p) => p.allow_login).forEach((p) => ids.add(p.node_id));
    return [...ids].map((id) => ({
      id,
      count: accounts.filter((a) => a.home_node_id === id && a.status !== 'deleted_data' && a.home_state !== 'rescued' && a.home_state !== 'superseded').length,
      blocked: blocked.includes(id),
      watch: homeWatch.find((w) => w.node_id === id),
    }));
  }, [accounts, blocked, status.peers, homeWatch]);

  const staleWatch = homeWatch.find((w) => w.watch_stale);

  const homeName = (id: string, fallback?: string) =>
    status.peers.some((p) => p.node_id === id) ? nameOf(id) : fallback || formatNodeId(id);

  const run = async () => {
    if (!confirm) return;
    setBusy(true);
    setConfirmError('');
    try {
      switch (confirm.kind) {
        case 'suspend':
          await auroraLoginAdminApi.suspend(confirm.account.id);
          notify('success', `「${confirm.account.username}」を止めました。`);
          break;
        case 'resume':
          await auroraLoginAdminApi.resume(confirm.account.id);
          notify('success', `「${confirm.account.username}」を戻しました。`);
          break;
        case 'delete':
          await auroraLoginAdminApi.remove(confirm.account.id);
          notify('success', `「${confirm.account.username}」と、その作品を消しました。`);
          break;
        case 'block':
        case 'unblock':
          await auroraLoginAdminApi.blockHome(confirm.node, confirm.kind === 'block');
          notify(
            'success',
            confirm.kind === 'block'
              ? `「${homeName(confirm.node)}」からのログインを止めました。`
              : `「${homeName(confirm.node)}」からのログインを戻しました。`,
          );
          break;
        case 'accept':
          await auroraLoginAdminApi.acceptKey(confirm.key.node_id, confirm.key.pending_kid || '');
          notify('success', `「${homeName(confirm.key.node_id)}」の新しいログインの鍵を認めました。`);
          break;
        case 'cancelMove':
          await auroraLoginAdminApi.cancelMove(confirm.move.id);
          notify('success', `「${confirm.move.username}」の引っ越しの予約を取り消しました。`);
          break;
        case 'cancelHomeLink':
          await auroraLoginAdminApi.cancelHomeLink(confirm.link.id);
          notify('success', `「${confirm.link.username}」のホームを増やす予約を取り消しました。`);
          break;
      }
      setConfirm(null);
      load();
    } catch (err) {
      setConfirmError(loginErrorText(err));
    } finally {
      setBusy(false);
    }
  };

  const confirmTitle = (() => {
    if (!confirm) return '';
    switch (confirm.kind) {
      case 'suspend':
        return 'このアカウントを止めますか？';
      case 'resume':
        return 'このアカウントを戻しますか？';
      case 'delete':
        return 'このアカウントを消しますか？';
      case 'block':
        return 'この鯖からのログインをまとめて止めますか？';
      case 'unblock':
        return 'この鯖からのログインを戻しますか？';
      case 'accept':
        return '新しいログインの鍵を認めますか？';
      case 'cancelMove':
        return '引っ越しの予約を取り消しますか？';
      case 'cancelHomeLink':
        return 'ホームを増やす予約を取り消しますか？';
    }
  })();

  return (
    <Section
      title="ほかの鯖のアカウント（共通ログイン）"
      action={
        <Button size="small" startIcon={<RefreshIcon />} onClick={load}>
          更新
        </Button>
      }
    >
      {error && <Alert severity="warning" sx={{ mb: 2 }}>{error}</Alert>}
      {backup && backup.notices.length > 0 && (
        <Box sx={{ mb: 2 }}>
          <BackupAlerts state={backup} />
        </Box>
      )}
      {info && (
        <Box sx={{ mb: 2 }}>
          <InfoRow label="共通ログイン">
            {info.enabled ? '使う（相手ごとの「ログイン共有」をオンにした招待の相手だけ）' : '使わない（.env の AURORA_LOGIN_ENABLED が true でない）'}
          </InfoRow>
          <InfoRow label="この鯖のログインの鍵" mono={!!info.kid_display}>
            {info.kid_display || '設定されていません（AURORA_LOGIN_SIGNING_KEY が無いので、この鯖の人はほかの鯖へのログインを許可できません）'}
          </InfoRow>
          {backup && (
            <>
              <InfoRow label="最後のバックアップ">{backupSummary(backup).last}</InfoRow>
              <InfoRow label="戻せるか確かめた日">{backupSummary(backup).check}</InfoRow>
            </>
          )}
          {info.enabled && (
            <InfoRow label="上限">
              このログインは最長 {info.session_max_days} 日・ホーム鯖に届かなくても {info.offline_grace_days} 日まで続く・新しいアカウントはホーム鯖ごとに 1 日{' '}
              {info.max_new_per_day} 個、合計 {info.max_accounts} 個まで
            </InfoRow>
          )}
        </Box>
      )}

      <Divider sx={{ my: 2 }} />
      <SubHeading>アカウント（{accounts.length}）</SubHeading>
      {staleWatch && (
        <Alert severity="warning" sx={{ mb: 1.5 }}>
          {`この鯖は、いまホーム鯖を${watchStaleText(staleWatch)}。そのあいだは救済できず、見張れるようになった時刻から ${rescueWaitDays} 日を数え直します。Aurora-Link（edge・core）が動いているか確かめてください。`}
        </Alert>
      )}
      {newEdge && (
        <Alert
          severity="warning"
          sx={{ mb: 1.5 }}
          action={
            <Button color="warning" size="small" variant="outlined" disabled={!newEdge.self} onClick={() => setRestartOpen(true)} sx={{ whiteSpace: 'nowrap' }}>
              見張りを始め直す
            </Button>
          }
        >
          {newEdge.self
            ? 'この鯖の Aurora-Link（edge）のノード ID が変わったため、見張りを止めています。ホーム鯖とも招待を交わし直してください（交わし直していないホーム鯖は、どれかの相手と最初に握手した時刻から日数を数えます）。ホーム鯖が落ちていて交わし直せないときは「見張りを始め直す」を使います。'
            : 'この鯖の Aurora-Link（edge）のノード ID が変わったため、見張りを止めています。edge に届かないので、今のノード ID を読めません。'}
        </Alert>
      )}
      {homes.length > 0 && (
        <Stack spacing={0.5} sx={{ mb: 1.5 }}>
          {homes.map((h) => (
            <Stack key={h.id} direction="row" spacing={1} alignItems="center" flexWrap="wrap" useFlexGap>
              <Typography variant="body2" fontWeight={700} sx={{ wordBreak: 'break-word' }}>
                {homeName(h.id)}
              </Typography>
              <Typography variant="body2" color="text.secondary">
                {h.count} 人
              </Typography>
              {h.blocked && <Chip size="small" color="warning" label="ログインを止めている" />}
              {h.watch?.removed_at && <Chip size="small" variant="outlined" label="つながりを消した（ログイン共有の相手に無い）" />}
              {/* 救済できるか（サーバーの rescue_ready）と同じ条件で出す。つながりを消した直後などは、最後に届いてから 7 日たっていても出さない */}
              {h.watch?.auto_quarantined && <Chip size="small" color="warning" label="自動で隔離中（救済までの日数は数えません）" />}
              {h.watch?.rescue_ready && <Chip size="small" color="error" variant="outlined" label={`${rescueWaitDays} 日以上届いていない`} />}
              <Button
                size="small"
                color={h.blocked ? 'primary' : 'warning'}
                onClick={() => {
                  setConfirmError('');
                  setConfirm({ kind: h.blocked ? 'unblock' : 'block', node: h.id });
                }}
              >
                {h.blocked ? '戻す' : 'まとめて止める'}
              </Button>
              {h.watch?.closing_at && (
                <Typography variant="caption" color="warning.dark" sx={{ flexBasis: '100%', pl: { xs: 0, sm: 1 }, fontWeight: 700 }}>
                  {`${homeName(h.id)} は ${closingDateText(h.watch.closing_at)} に閉じる予定。ひもづいたアカウント ${h.count + (h.watch.closing_relinked ?? 0)} 人（付け替え済み ${h.watch.closing_relinked ?? 0} 人）`}
                </Typography>
              )}
              {h.watch && (
                <Typography variant="caption" color="text.secondary" sx={{ flexBasis: '100%', pl: { xs: 0, sm: 1 } }}>
                  {homeReachText(h.watch)}
                  {watchModeText(h.watch)}
                  {h.watch.watch_stale
                    ? `。${watchStaleText(h.watch)}ので、救済できません`
                    : h.watch.auto_quarantined
                      ? `。${autoQuarantineText(h.watch)}。救済できません`
                      : h.watch.rescue_ready
                        ? '。この鯖の人は、ふつうのアカウントに切り替えられます（救済）'
                        : `。救済できるのは ${formatUnixTime(h.watch.rescue_ready_at)} 以降（届かない日が続けば）`}
                </Typography>
              )}
            </Stack>
          ))}
        </Stack>
      )}
      {accounts.length === 0 ? (
        <Typography variant="body2" color="text.secondary">
          まだほかの鯖のアカウントはありません。
        </Typography>
      ) : (
        // スマホ（xs）では、ジャンルの表と同じく、ホーム鯖・日付・状態の列を隠して表示名の下にまとめ、操作は縦に並べる。
        // 入れ物の中のスクロールもやめる（縦と横の両方にスクロールしなくても「切り替える」が押せるように）
        <TableContainer sx={{ maxHeight: { sm: 420 } }}>
          <Table size="small" stickyHeader sx={{ minWidth: { sm: 900 } }}>
            <TableHead>
              <TableRow>
                <TableCell>表示名</TableCell>
                <TableCell sx={HIDE_XS}>ホーム鯖</TableCell>
                <TableCell sx={HIDE_XS}>作った日</TableCell>
                <TableCell sx={HIDE_XS}>最後のログイン</TableCell>
                <TableCell sx={HIDE_XS}>状態</TableCell>
                <TableCell align="right">操作</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {accounts.map((a) => (
                <TableRow key={a.id}>
                  <TableCell sx={{ wordBreak: 'break-word', minWidth: { sm: 140 } }}>
                    {a.username || '—'}
                    {/* 選ばなかったアカウントは、選んだほうと同じ表示名・同じホームになることがあるので見分ける（見直し L-4） */}
                    {a.home_state === 'superseded' && (
                      <Typography component="span" variant="body2" color="text.secondary">
                        （止めた）
                      </Typography>
                    )}
                    <Box sx={{ display: { xs: 'block', sm: 'none' }, mt: 0.5 }}>
                      <Typography variant="caption" color="text.secondary" display="block">
                        {(a.homes ?? []).length > 1
                          ? (a.homes ?? []).map((h) => homeName(h.node_id, h.name) + (HOME_ROW_STATE[h.state] ? `（${HOME_ROW_STATE[h.state]}）` : '')).join('・')
                          : homeName(a.home_node_id, a.home_name)}
                        ・最後のログイン {formatUnixTime(a.last_login_at)}
                      </Typography>
                      <AccountStateInfo account={a} />
                    </Box>
                  </TableCell>
                  <TableCell sx={{ ...HIDE_XS, wordBreak: 'break-word', minWidth: 120 }}>
                    <AccountHomes account={a} homeName={homeName} />
                  </TableCell>
                  <TableCell sx={{ ...HIDE_XS, whiteSpace: 'nowrap' }}>{formatUnixTime(a.created_at)}</TableCell>
                  <TableCell sx={{ ...HIDE_XS, whiteSpace: 'nowrap' }}>{formatUnixTime(a.last_login_at)}</TableCell>
                  <TableCell sx={{ ...HIDE_XS, minWidth: a.rescue ? 300 : 120 }}>
                    <AccountStateInfo account={a} />
                  </TableCell>
                  <TableCell align="right" sx={{ verticalAlign: { xs: 'top', sm: 'middle' } }}>
                    {a.status !== 'deleted_data' && (
                      <Stack
                        direction={{ xs: 'column', sm: 'row' }}
                        spacing={{ xs: 0.5, sm: 1 }}
                        justifyContent="flex-end"
                        alignItems={{ xs: 'flex-end', sm: 'center' }}
                        flexWrap="wrap"
                        useFlexGap
                      >
                        {/* 見張れていない・自動で隔離中も押せる（ダイアログで理由を見せる。切り替えはさせない） */}
                        {(a.rescue_ok ||
                          a.rescue_problem === 'watch_stale' ||
                          a.rescue_problem === 'home_quarantined' ||
                          (a.rescue_problem === 'moved' && !!a.moved_to)) && (
                          <Button
                            size="small"
                            color={a.rescue_ok ? 'warning' : 'inherit'}
                            // 救済できない行（見張れていない・自動で隔離中）は、押せないように見える色にする（押すと理由を見せる）
                            sx={{ whiteSpace: 'nowrap', ...(a.rescue_ok ? {} : { color: 'text.disabled' }) }}
                            title={a.rescue_ok ? 'ふつうのアカウントに切り替える' : 'いまは切り替えられません（押すと理由を出します）'}
                            onClick={() => setRescueTarget(a)}
                          >
                            切り替える（救済）
                          </Button>
                        )}
                        {a.relink && (
                          <Button size="small" color="warning" sx={{ whiteSpace: 'nowrap' }} onClick={() => setRevertTarget({ kind: 'undo', account: a })}>
                            付け替えを戻す
                          </Button>
                        )}
                        {a.choice_resettable && (
                          <Button size="small" color="warning" sx={{ whiteSpace: 'nowrap' }} onClick={() => setRevertTarget({ kind: 'rechoose', account: a })}>
                            選び直させる
                          </Button>
                        )}
                        {a.home_state !== 'rescued' && a.home_state !== 'superseded' && ((a.homes ?? []).length > 1 || (a.homes ?? []).some((h) => h.state !== 'ok')) && (
                          <Button size="small" sx={{ whiteSpace: 'nowrap' }} onClick={() => setHomeTarget(a)}>
                            ホーム
                          </Button>
                        )}
                        {a.home_state !== 'rescued' && a.home_state !== 'superseded' && (
                          <Button
                            size="small"
                            sx={{ whiteSpace: 'nowrap' }}
                            onClick={() => {
                              setConfirmError('');
                              setConfirm({ kind: a.status === 'suspended' ? 'resume' : 'suspend', account: a });
                            }}
                          >
                            {a.status === 'suspended' ? '戻す' : '止める'}
                          </Button>
                        )}
                        <Button
                          size="small"
                          color="error"
                          sx={{ whiteSpace: 'nowrap' }}
                          onClick={() => {
                            setConfirmError('');
                            setConfirm({ kind: 'delete', account: a });
                          }}
                        >
                          消す
                        </Button>
                      </Stack>
                    )}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </TableContainer>
      )}

      <Divider sx={{ my: 2 }} />
      <SubHeading>相手のログインの鍵</SubHeading>
      {keys.length === 0 ? (
        <Typography variant="body2" color="text.secondary">
          まだ控えた鍵はありません（相手の鯖のアカウントで最初に入るときに控えます）。
        </Typography>
      ) : (
        <Stack spacing={1}>
          {keys.map((k) => (
            <Box key={k.node_id}>
              <InfoRow label={homeName(k.node_id)} mono>
                {k.kid_display}
              </InfoRow>
              {k.pending_kid && (
                <Alert
                  severity="warning"
                  sx={{ mt: 0.5 }}
                  action={
                    <Button
                      color="inherit"
                      size="small"
                      onClick={() => {
                        setConfirmError('');
                        setConfirm({ kind: 'accept', key: k });
                      }}
                    >
                      新しい鍵を認める
                    </Button>
                  }
                >
                  この鯖のログインの鍵が変わりました（新しい指紋 <Box component="span" sx={{ fontFamily: 'monospace' }}>{k.pending_kid_display}</Box>）。
                  認めるまで、この鯖のアカウントでは新しく入れません。相手の管理者に、鍵を替えたか確かめてください。
                </Alert>
              )}
            </Box>
          ))}
        </Stack>
      )}

      <Divider sx={{ my: 2 }} />
      <SubHeading>この鯖からの引っ越し（{moves.filter((m) => m.state === 'waiting').length} 件が予約中）</SubHeading>
      {moves.length === 0 ? (
        <Typography variant="body2" color="text.secondary">
          まだありません。この鯖の人が、ほかの鯖へ引っ越すと出ます。
        </Typography>
      ) : (
        // スマホ（xs）では、アカウントの表と同じく、引っ越し先・日付・状態の列を隠して人の下にまとめる（「取り消す」が右に外れないように。見直し L-5）
        <TableContainer sx={{ maxHeight: { sm: 360 } }}>
          <Table size="small" stickyHeader sx={{ minWidth: { sm: 720 } }}>
            <TableHead>
              <TableRow>
                <TableCell>人</TableCell>
                <TableCell sx={HIDE_XS}>引っ越し先</TableCell>
                <TableCell sx={HIDE_XS}>予約した日</TableCell>
                <TableCell sx={HIDE_XS}>決まる・決まった日</TableCell>
                <TableCell sx={HIDE_XS}>状態</TableCell>
                <TableCell align="right">操作</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {moves.map((m) => (
                <TableRow key={m.id}>
                  <TableCell sx={{ wordBreak: 'break-word' }}>
                    {m.username || '(消したアカウント)'}
                    <Box sx={{ display: { xs: 'block', sm: 'none' }, mt: 0.5 }}>
                      <Typography variant="caption" color="text.secondary" display="block" sx={{ wordBreak: 'break-word' }}>
                        → {m.to_name || '(名前なし)'}・{m.state === 'done' ? '決まった' : '決まる'}日 {formatUnixTime(m.done_at ?? m.effective_at)}
                      </Typography>
                      <MoveStateInfo move={m} />
                    </Box>
                  </TableCell>
                  <TableCell sx={{ ...HIDE_XS, wordBreak: 'break-word', minWidth: 140 }}>
                    {m.to_name || '(名前なし)'}
                    <Typography variant="caption" color="text.secondary" display="block" sx={{ fontFamily: 'monospace', wordBreak: 'break-all' }}>
                      {m.to_node_id_display}
                    </Typography>
                  </TableCell>
                  <TableCell sx={{ ...HIDE_XS, whiteSpace: 'nowrap' }}>{formatUnixTime(m.requested_at)}</TableCell>
                  <TableCell sx={{ ...HIDE_XS, whiteSpace: 'nowrap' }}>{formatUnixTime(m.done_at ?? m.effective_at)}</TableCell>
                  <TableCell sx={HIDE_XS}>
                    <MoveStateInfo move={m} />
                  </TableCell>
                  <TableCell align="right">
                    {m.state === 'waiting' && (
                      <Button
                        size="small"
                        color="warning"
                        sx={{ whiteSpace: 'nowrap' }}
                        onClick={() => {
                          setConfirmError('');
                          setConfirm({ kind: 'cancelMove', move: m });
                        }}
                      >
                        取り消す
                      </Button>
                    )}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </TableContainer>
      )}

      <Divider sx={{ my: 2 }} />
      <SubHeading>ホームを増やす予約と組（{homeLinks.filter((l) => l.state === 'waiting').length} 件が予約中）</SubHeading>
      {homeLinks.length === 0 ? (
        <Typography variant="body2" color="text.secondary">
          まだありません。この鯖の人が、ほかの鯖とホームの組を作ろうとすると出ます。
        </Typography>
      ) : (
        <Stack spacing={1} divider={<Divider flexItem />}>
          {homeLinks.map((l) => (
            <Stack key={l.id} direction="row" spacing={1} alignItems="flex-start" justifyContent="space-between">
              <Box sx={{ minWidth: 0 }}>
                <Typography variant="body2" sx={{ wordBreak: 'break-word' }}>
                  {l.username || '(消したアカウント)'} ＋ {l.peer_name || '(名前なし)'}
                  <Typography component="span" variant="caption" color="text.secondary" sx={{ ml: 1 }}>
                    {l.role === 'approver' ? 'この鯖で許可' : 'この鯖で始めた'}
                  </Typography>
                </Typography>
                <Typography variant="caption" color="text.secondary" display="block" sx={{ fontFamily: 'monospace', wordBreak: 'break-all' }}>
                  {l.peer_node_id_display}
                </Typography>
                <Stack direction="row" spacing={1} alignItems="center" flexWrap="wrap" useFlexGap sx={{ mt: 0.5 }}>
                  <Chip size="small" variant="outlined" color={HOME_LINK_STATE[l.state]?.color ?? 'default'} label={HOME_LINK_STATE[l.state]?.label ?? l.state} />
                  <Typography variant="caption" color="text.secondary">
                    {l.state === 'done' ? `決まった日 ${formatUnixTime(l.done_at ?? 0)}` : l.effective_at ? `決まる日 ${formatUnixTime(l.effective_at)}` : `要求 ${formatUnixTime(l.requested_at)}`}
                  </Typography>
                </Stack>
                {l.state === 'cancelled' && l.cancelled_by && (
                  <Typography variant="caption" color="text.secondary" display="block">
                    {CANCELLED_BY[l.cancelled_by] ?? l.cancelled_by}
                  </Typography>
                )}
                {l.state === 'waiting' && !l.acked && (
                  <Typography variant="caption" color="warning.main" display="block">
                    相手がまだ予約を受け取っていない（受け取らないまま決まる日になると取り消す）
                  </Typography>
                )}
                {l.state === 'done' && !l.paired_at && (
                  <Typography variant="caption" color="text.secondary" display="block">
                    相手の証明を待っている
                  </Typography>
                )}
              </Box>
              {l.state === 'waiting' && (
                <Button
                  size="small"
                  color="warning"
                  sx={{ whiteSpace: 'nowrap', flexShrink: 0 }}
                  onClick={() => {
                    setConfirmError('');
                    setConfirm({ kind: 'cancelHomeLink', link: l });
                  }}
                >
                  取り消す
                </Button>
              )}
            </Stack>
          ))}
        </Stack>
      )}

      <Divider sx={{ my: 2 }} />
      <SubHeading>止めた鯖を含む引っ越し（{moveBlocks.filter((b) => b.can_relink).length} 件が手で付け替えられる）</SubHeading>
      {moveBlocks.length === 0 ? (
        <Typography variant="body2" color="text.secondary">
          まだありません。まとめて止めた鯖を通る引っ越しで、この鯖のアカウントへの付け替えを断ると出ます。
        </Typography>
      ) : (
        <Stack spacing={1} divider={<Divider flexItem />}>
          {moveBlocks.map((b) => (
            <Stack key={b.id} direction="row" spacing={1} alignItems="flex-start" justifyContent="space-between">
              <Box sx={{ minWidth: 0 }}>
                <Typography variant="body2" sx={{ wordBreak: 'break-word' }}>
                  {b.account_username || (b.sources > 1 ? `${b.sources} つのアカウント` : '(アカウントなし)')} → {b.to_name}
                  {b.from_name && (
                    <Typography component="span" variant="caption" color="text.secondary" sx={{ ml: 1 }}>
                      元のホーム {b.from_name}
                    </Typography>
                  )}
                </Typography>
                <Typography variant="caption" color="text.secondary" display="block" sx={{ wordBreak: 'break-word' }}>
                  {formatUnixTime(b.at)}・止めている鯖：{b.blocked.join('・') || '—'}
                </Typography>
                <Typography variant="caption" color={b.can_relink ? 'text.primary' : 'text.secondary'} display="block" sx={{ wordBreak: 'break-word' }}>
                  {b.kind_text}
                </Typography>
                {b.relinked_at && (
                  <Typography variant="caption" color="success.main" display="block" sx={{ wordBreak: 'break-word' }}>
                    {formatUnixTime(b.relinked_at)} に手で付け替えた（メモ：{b.relink_note}）
                  </Typography>
                )}
              </Box>
              {b.can_relink && (
                <Button size="small" color="warning" sx={{ whiteSpace: 'nowrap', flexShrink: 0 }} onClick={() => setRelinkTarget(b)}>
                  手で付け替える
                </Button>
              )}
            </Stack>
          ))}
        </Stack>
      )}

      <Divider sx={{ my: 2 }} />
      <SubHeading>
        記録
        <Typography component="span" variant="caption" color="text.secondary" sx={{ ml: 1 }}>
          新しい順・最大 100 件
        </Typography>
      </SubHeading>
      {events.length === 0 ? (
        <Typography variant="body2" color="text.secondary">
          まだ記録はありません。
        </Typography>
      ) : (
        <TableContainer sx={{ maxHeight: 360 }}>
          {/* スマホでは横にスクロールさせる（列が細くなって 1 文字ずつ折り返さないように） */}
          <Table size="small" stickyHeader sx={{ minWidth: 720 }}>
            <TableHead>
              <TableRow>
                <TableCell>時刻</TableCell>
                <TableCell>種類</TableCell>
                <TableCell>相手</TableCell>
                <TableCell>人</TableCell>
                <TableCell>内容</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {events.map((e) => (
                <TableRow key={e.id}>
                  <TableCell sx={{ whiteSpace: 'nowrap' }}>{formatUnixTime(e.at)}</TableCell>
                  <TableCell sx={{ minWidth: 120 }}>{LOGIN_EVENT_LABELS[e.kind] ?? e.kind}</TableCell>
                  <TableCell sx={{ wordBreak: 'break-word', minWidth: 140 }}>{e.peer_node_id ? homeName(e.peer_node_id) : '—'}</TableCell>
                  <TableCell sx={{ wordBreak: 'break-word' }}>{e.username || (e.user_id ? '(消したアカウント)' : '—')}</TableCell>
                  <TableCell sx={{ wordBreak: 'break-word', color: 'text.secondary' }}>{e.detail}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </TableContainer>
      )}

      {homeTarget && (
        <HomeEditDialog
          key={homeTarget.id}
          account={homeTarget}
          isLocalAdmin={isLocalAdmin}
          homeName={homeName}
          onClose={() => setHomeTarget(null)}
          onDone={(msg) => {
            setHomeTarget(null);
            notify('success', msg);
            load();
          }}
        />
      )}
      {relinkTarget && (
        <MoveBlockRelinkDialog
          key={relinkTarget.id}
          block={relinkTarget}
          isLocalAdmin={isLocalAdmin}
          onClose={() => setRelinkTarget(null)}
          onDone={() => {
            notify('success', '付け替えました。本人は付け替え先の鯖から入れます。');
            load();
          }}
        />
      )}
      {restartOpen && newEdge?.self && (
        <WatchRestartDialog
          self={newEdge.self}
          prev={newEdge.prev}
          days={rescueWaitDays}
          isLocalAdmin={isLocalAdmin}
          onClose={() => setRestartOpen(false)}
          onDone={(r) => {
            if (r.watching) notify('success', r.watch_mode === 'net' ? '見張りを始め直しました（インターネットで見張っています）。' : '見張りを始め直しました。');
            else notify('warning', `見張りを始め直しましたが、まだ見張れていません：${r.watch_fail_reason ?? ''}`);
            load();
          }}
        />
      )}
      {revertTarget && (
        <RevertDialog
          key={`${revertTarget.kind}-${revertTarget.account.id}`}
          kind={revertTarget.kind}
          account={revertTarget.account}
          isLocalAdmin={isLocalAdmin}
          onClose={() => setRevertTarget(null)}
          onDone={() => {
            notify('success', revertTarget.kind === 'undo' ? '付け替えを戻しました。' : '選び直せるようにしました。本人が次に入ると、選ぶ画面が出ます。');
            load();
          }}
        />
      )}

      {/* 閉じたら部品ごと外す（仮パスワードを画面のメモリに残さない） */}
      {rescueTarget && (
        <RescueDialog
          key={rescueTarget.id}
          account={rescueTarget}
          homeName={homeName(rescueTarget.home_node_id, rescueTarget.home_name)}
          isLocalAdmin={isLocalAdmin}
          watch={homeWatch.find((w) => w.node_id === rescueTarget.home_node_id)}
          waitDays={rescueWaitDays}
          onClose={() => setRescueTarget(null)}
          onDone={() => {
            notify('success', '切り替えました。仮パスワードを本人に渡してください。');
            load();
          }}
        />
      )}

      <ConfirmDialog
        open={!!confirm}
        title={confirmTitle}
        confirmLabel={
          confirm?.kind === 'delete'
            ? '消す'
            : confirm?.kind === 'suspend' || confirm?.kind === 'block'
              ? '止める'
              : confirm?.kind === 'accept'
                ? '認める'
                : confirm?.kind === 'cancelMove' || confirm?.kind === 'cancelHomeLink'
                  ? '取り消す'
                  : '戻す'
        }
        color={
          confirm?.kind === 'delete'
            ? 'error'
            : confirm?.kind === 'suspend' || confirm?.kind === 'block' || confirm?.kind === 'accept' || confirm?.kind === 'cancelMove' || confirm?.kind === 'cancelHomeLink'
              ? 'warning'
              : 'primary'
        }
        typeWord={
          confirm?.kind === 'delete'
            ? 'DELETE'
            : confirm?.kind === 'block'
              ? shortNodeId(confirm.node)
              : confirm?.kind === 'accept'
                ? shortNodeId(confirm.key.node_id)
                : undefined
        }
        busy={busy}
        error={confirmError}
        onConfirm={run}
        onClose={() => setConfirm(null)}
      >
        {confirm && (confirm.kind === 'suspend' || confirm.kind === 'resume' || confirm.kind === 'delete') && (
          <Stack spacing={1.5}>
            <Typography sx={{ wordBreak: 'break-word' }}>
              「{confirm.account.username}」（{homeName(confirm.account.home_node_id, confirm.account.home_name)} のアカウント）
            </Typography>
            <Typography variant="body2">
              {confirm.kind === 'suspend' && 'この鯖に入れなくなり、いまのログインもすぐ切れます。作品は残り、あとで戻せます。'}
              {confirm.kind === 'resume' && 'またこの鯖に入れるようにします。'}
              {confirm.kind === 'delete' &&
                'この鯖でのアカウントと、この鯖に投稿した作品をすべて消します。元に戻せません。同じ人は、このアカウントでもう入り直せません。ホーム鯖のアカウントは消えません。'}
            </Typography>
          </Stack>
        )}
        {confirm && (confirm.kind === 'block' || confirm.kind === 'unblock') && (
          <Stack spacing={1.5}>
            <Typography sx={{ wordBreak: 'break-word' }}>
              「{homeName(confirm.node)}」（{formatNodeId(confirm.node)}）
            </Typography>
            <Typography variant="body2">
              {confirm.kind === 'block'
                ? 'この鯖のアカウントで入っている人を全員すぐにログアウトさせ、新しく入れないようにします。アカウントと作品は残ります。'
                : 'この鯖のアカウントで、また入れるようにします（ログイン共有がオンのときだけ）。'}
            </Typography>
            {confirm.kind === 'block' && info?.default_home && confirm.node === info.default_home && <DefaultHomeCutAlert what="ID 鯖からのログインをまとめて止める" />}
            {confirm.kind === 'block' && <AddedViaList node={confirm.node} homeName={homeName} />}
          </Stack>
        )}
        {confirm && confirm.kind === 'cancelMove' && (
          <Stack spacing={1.5}>
            <Typography sx={{ wordBreak: 'break-word' }}>
              「{confirm.move.username}」→「{confirm.move.to_name || confirm.move.to_node_id_display}」
            </Typography>
            <Typography variant="body2">
              本人から「自分は引っ越しを始めていない」と連絡を受けたときに取り消します。取り消すと、引っ越しは決まらず、何も残りません。
              本人には、パスワードを変えるよう伝えてください。
            </Typography>
          </Stack>
        )}
        {confirm && confirm.kind === 'cancelHomeLink' && (
          <Stack spacing={1.5}>
            <Typography sx={{ wordBreak: 'break-word' }}>
              「{confirm.link.username}」＋「{confirm.link.peer_name || confirm.link.peer_node_id_display}」
            </Typography>
            <Typography variant="body2">
              本人から「自分はホームを増やそうとしていない」と連絡を受けたときに取り消します。取り消すと組はできず、相手の鯖にも伝わります。
              本人には、パスワードを変えるよう伝えてください。
            </Typography>
          </Stack>
        )}
        {confirm && confirm.kind === 'accept' && (
          <Stack spacing={1.5}>
            <Typography sx={{ wordBreak: 'break-word' }}>「{homeName(confirm.key.node_id)}」</Typography>
            <InfoRow label="今まで" mono>
              {confirm.key.kid_display}
            </InfoRow>
            <InfoRow label="新しい鍵" mono>
              {confirm.key.pending_kid_display}
            </InfoRow>
            <Typography variant="body2">
              相手の管理者がログインの鍵を替えたと確かめられたときだけ認めてください。認めたあとは、新しい鍵の証明だけを受け付けます。
            </Typography>
          </Stack>
        )}
      </ConfirmDialog>
    </Section>
  );
};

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
/**
 * この鯖の設定（Docs/AuroraLoginMove.md 6.4・7.2 の 1）：
 *  - 入れなくなったときの連絡先（ログインの画面に出す。空なら出さない）
 *  - この鯖を閉じる予定（日付と一言。7 日より近い日は入れられない。30 日以上先を勧める。取り下げもできる）と、
 *    引っ越しの数（決まった・予約中・許可があって引っ越していない人、引っ越し先がまだ受け取っていない証明）
 */
const SiteSettingsSection = ({ notify }: { notify: Notify }) => {
  const [st, setSt] = useState<SiteClosingAdmin | null>(null);
  const [error, setError] = useState('');
  const [contact, setContact] = useState('');
  const [savingContact, setSavingContact] = useState(false);
  const [date, setDate] = useState('');
  const [message, setMessage] = useState('');
  const [confirm, setConfirm] = useState<'set' | 'withdraw' | null>(null);
  const [busy, setBusy] = useState(false);
  const [confirmError, setConfirmError] = useState('');

  const apply = useCallback((v: SiteClosingAdmin) => {
    setSt(v);
    setContact(v.contact);
    setMessage(v.closing?.message ?? '');
    setDate(v.closing ? new Date(v.closing.at * 1000).toLocaleDateString('sv-SE', { timeZone: 'Asia/Tokyo' }) : v.recommend_date);
  }, []);
  const load = useCallback(async () => {
    try {
      apply(await auroraLoginAdminApi.closing());
      setError('');
    } catch (err) {
      setError(loginErrorText(err, '読み込めませんでした。'));
    }
  }, [apply]);
  useEffect(() => {
    load();
  }, [load]);

  const saveContact = async () => {
    setSavingContact(true);
    try {
      const r = await auroraLoginAdminApi.setContact(contact);
      setContact(r.contact);
      setSt((s) => (s ? { ...s, contact: r.contact } : s));
      invalidateSiteNotice();
      notify('success', r.contact ? '連絡先を保存しました。ログインの画面に出ます。' : '連絡先を消しました。');
    } catch (err) {
      notify('error', loginErrorText(err, '保存できませんでした。'));
    } finally {
      setSavingContact(false);
    }
  };

  const run = async () => {
    if (!confirm) return;
    setBusy(true);
    setConfirmError('');
    try {
      if (confirm === 'set') {
        apply(await auroraLoginAdminApi.setClosing({ date, message, confirm: CLOSING_WORD }));
        notify('success', `閉じる予定を ${date.replace(/-0?/g, '/')} にしました。`);
      } else {
        apply(await auroraLoginAdminApi.withdrawClosing());
        notify('success', '閉じる予定を取り下げました。');
      }
      invalidateSiteNotice();
      setConfirm(null);
    } catch (err) {
      setConfirmError(loginErrorText(err, '保存できませんでした。'));
    } finally {
      setBusy(false);
    }
  };

  if (!st) {
    return (
      <Section title="この鯖の設定">
        {error ? <Alert severity="warning">{error}</Alert> : <CircularProgress size={20} />}
      </Section>
    );
  }
  const tooNear = !!date && date < st.min_date;
  const notRecommended = !!date && !tooNear && date < st.recommend_date;
  const s = st.stats;
  const contactChanged = contact.trim() !== st.contact;
  return (
    <Section title="この鯖の設定">
      <SubHeading>入れなくなったときの連絡先</SubHeading>
      <Typography variant="body2" color="text.secondary" sx={{ mb: 1 }}>
        {'ログインの画面に「入れなくなったとき：…」として出します（空なら出しません）。ほかの鯖のアカウントで入れなくなった人が、救済を頼むときに使います。' +
          'メールアドレス・SNS など、このサイトの外で連絡がつく方法を書いてください。'}
      </Typography>
      <Stack direction={{ xs: 'column', sm: 'row' }} spacing={1} alignItems={{ sm: 'flex-start' }}>
        <TextField
          value={contact}
          onChange={(e) => setContact(e.target.value)}
          size="small"
          fullWidth
          multiline
          minRows={2}
          placeholder="例：管理者の X（@example）に DM してください"
          inputProps={{ maxLength: 500, 'aria-label': '入れなくなったときの連絡先' }}
          helperText={`${contact.length} / 500 字`}
        />
        <Button variant="contained" onClick={saveContact} disabled={savingContact || !contactChanged} sx={{ whiteSpace: 'nowrap', flexShrink: 0 }}>
          {savingContact ? <CircularProgress size={20} color="inherit" /> : '保存する'}
        </Button>
      </Stack>

      <Divider sx={{ my: 2 }} />
      <SubHeading>この鯖を閉じる予定</SubHeading>
      {st.closing ? (
        <Alert severity="warning" sx={{ mb: 2 }}>
          <AlertTitle sx={{ mb: 0.5 }}>この鯖は {closingDateText(st.closing.at)} に閉じる予定です</AlertTitle>
          {st.closing.at * 1000 <= Date.now() && (
            <Box sx={{ mb: 0.5, fontWeight: 'bold' }}>日付を過ぎています。取り下げるか、日を延ばしてください。</Box>
          )}
          {'管理者でない全員に、どの画面にも帯を出しています。つながっている鯖にも、この鯖の人のログインの確かめのときに知らせています（その鯖が閉鎖の予告に対応していれば）。'}
          {st.moves_closed && `閉じる日が近いので、新しい引っ越しの予約は受けていません（予約してから決まるまで ${st.delay_hours} 時間かかるため）。`}
          {st.closing.message && (
            <Box sx={{ mt: 0.5, whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>一言：{st.closing.message}</Box>
          )}
          {/* スマホの幅でタイトルを押しつぶさないよう、ボタンは本文の下に置く（見直し L-5） */}
          <Box sx={{ mt: 1 }}>
            <Button
              color="inherit"
              size="small"
              variant="outlined"
              sx={{ whiteSpace: 'nowrap' }}
              onClick={() => {
                setConfirmError('');
                setConfirm('withdraw');
              }}
            >
              取り下げる
            </Button>
          </Box>
        </Alert>
      ) : (
        <Typography variant="body2" color="text.secondary" sx={{ mb: 1.5 }}>
          {`この鯖をやめるときは、閉じる日を入れてください。管理者でない全員に帯を出し、つながっている鯖の人にも知らせます。閉じる日の ${st.delay_hours} 時間前からは、` +
            '新しい引っ越しの予約を受けません。7 日より近い日は入れられません（30 日以上先を勧めます）。'}
        </Typography>
      )}

      {st.closing && (
        <Box sx={{ mb: 2 }}>
          <InfoRow label="引っ越し">
            決まった人 {s.moves_done} 人・予約中 {s.moves_waiting} 人・許可があって引っ越していない人 {s.granted_not_moved} 人
          </InfoRow>
          {s.moves_unfetched > 0 ? (
            <Alert severity="error" sx={{ mt: 1 }}>
              {`まだ受け取っていない引っ越しが ${s.moves_unfetched} 件あります。引っ越し先の鯖が証明を受け取るまで、この鯖を止めないでください` +
                '（「ほかの鯖のアカウント」の「この鯖からの引っ越し」で、受け取ったかが分かります）。'}
            </Alert>
          ) : (
            s.moves_done > 0 && (
              <Typography variant="body2" color="success.main" sx={{ mt: 0.5 }}>
                決まった引っ越しの証明は、全部引っ越し先に受け取られています。
              </Typography>
            )
          )}
        </Box>
      )}

      <Stack spacing={1.5} sx={{ maxWidth: 560 }}>
        <TextField
          type="date"
          label="閉じる日"
          size="small"
          value={date}
          onChange={(e) => setDate(e.target.value)}
          InputLabelProps={{ shrink: true }}
          inputProps={{ min: st.min_date }}
          error={tooNear}
          helperText={tooNear ? `${st.min_date.replace(/-0?/g, '/')} 以降にしてください（7 日より近い日は入れられません）。` : 'その日の 0 時（日本時間）に閉じる扱いにします。'}
        />
        {notRecommended && (
          <Alert severity="warning">
            {`30 日より近い日です。引っ越しには ${st.delay_hours} 時間の待ちがあり、本人が気づくまでと、引っ越し先の鯖とつなぐまでの時間も要るので、` +
              `30 日以上先（${st.recommend_date.replace(/-0?/g, '/')} 以降）を勧めます。`}
          </Alert>
        )}
        <TextField
          label="一言（帯に出します。なくてもよい）"
          size="small"
          value={message}
          onChange={(e) => setMessage(e.target.value)}
          multiline
          minRows={2}
          inputProps={{ maxLength: 200 }}
          helperText={`${message.length} / 200 字`}
        />
        <Box>
          <Button
            variant="contained"
            color="warning"
            disabled={!date || tooNear}
            onClick={() => {
              setConfirmError('');
              setConfirm('set');
            }}
          >
            {st.closing ? '閉じる予定を変える' : '閉じる予定を入れる'}
          </Button>
        </Box>
      </Stack>

      <ConfirmDialog
        open={confirm === 'set'}
        title={st.closing ? '閉じる予定を変える' : 'この鯖を閉じる予定を入れる'}
        confirmLabel="入れる"
        color="warning"
        busy={busy}
        error={confirmError}
        typeWord={CLOSING_WORD}
        onConfirm={run}
        onClose={() => setConfirm(null)}
      >
        <Typography variant="body2" sx={{ mb: 1 }}>
          閉じる日：<strong>{date.replace(/-0?/g, '/')}</strong>
        </Typography>
        <Typography variant="body2">
          {`管理者でない全員に、どの画面にも「この鯖は ${date.replace(/-0?/g, '/')} に閉じます」の帯を出し、つながっている鯖にも、この鯖の人のログインの確かめのときに知らせます。` +
            `閉じる日の ${st.delay_hours} 時間前からは、新しい引っ越しの予約を受けません。閉じる日を過ぎてこの鯖に届かなくなると、ほかの鯖の管理者は、閉じる日からこの鯖の人を救済できます。` +
            'あとで取り下げられます。'}
        </Typography>
      </ConfirmDialog>
      <ConfirmDialog
        open={confirm === 'withdraw'}
        title="閉じる予定を取り下げる"
        confirmLabel="取り下げる"
        busy={busy}
        error={confirmError}
        onConfirm={run}
        onClose={() => setConfirm(null)}
      >
        <Typography variant="body2">
          {'帯を消し、つながっている鯖にも（次のログインの確かめのときに）取り下げたことが伝わります。新しい引っ越しの予約も、また受けるようになります。'}
        </Typography>
      </ConfirmDialog>
    </Section>
  );
};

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
  // 既定のホーム（ID 鯖）。止める・消すなどで「全員が切れます」と出すのに使う（Docs/AuroraLoginIdServer.md 2.4。core はこの値を知らない）
  const authConfig = useAuthConfig();
  const defaultHome = authConfig?.default_home || '';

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

  // 相手の表示名（ほかの相手・「この鯖」・この鯖の名前と同じ名前なら、ノード ID の頭を添える）
  const displayNames = useMemo(
    () => peerDisplayNames(status?.peers ?? [], status ? ['この鯖', status.name] : ['この鯖']),
    [status],
  );
  const nameOf = useCallback<NameOf>(
    (id) => {
      if (status && id === status.node_id) return 'この鯖';
      return displayNames.get(id) || formatNodeId(id);
    },
    [status, displayNames],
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
        {!unavailable && <LoginWatchNotice />}
        {/* 閉じる予定・連絡先は Aurora-Link を使っていなくても設定できる */}
        <Box sx={{ mt: 3 }}>
          <SiteSettingsSection notify={notify} />
        </Box>
      </Container>
    );
  }

  // ID 鯖が相手の表にいて、つないでいるときだけ「全体を止める」「孤立する」で知らせる
  const connectedDefaultHome = status.peers.some((p) => p.node_id === defaultHome && p.enabled && p.allow_login) ? defaultHome : undefined;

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
        <SettingsSection
          settings={status.settings}
          publicSupported={!!status.public}
          maxPublicPeers={status.public?.max_peers || DEFAULT_MAX_PUBLIC_PEERS}
          tcpPort={status.listening.tcp}
          onSaved={applyStatus}
          notify={notify}
          defaultHome={connectedDefaultHome}
        />
        <PeersSection status={status} onPeer={applyPeer} reload={load} notify={notify} nameOf={nameOf} defaultHome={defaultHome} />
        <AddPeerSection status={status} reload={load} notify={notify} />
        {status.public && (status.settings.public_mode || status.public.blocked.length > 0) && (
          <PublicSection status={status} reload={load} notify={notify} nameOf={nameOf} />
        )}
        <LoginSharingSection status={status} notify={notify} nameOf={nameOf} isLocalAdmin={user?.provider !== 'google'} />
        <SiteSettingsSection notify={notify} />
        <EmergencySection status={status} onStatus={applyStatus} notify={notify} defaultHome={connectedDefaultHome} />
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
