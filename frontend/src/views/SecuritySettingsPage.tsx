import { useCallback, useEffect, useState } from 'react';
import { useNavigate, useSearchParams } from 'react-router-dom';
import axios from 'axios';
import QRCode from 'qrcode';
import {
  Alert,
  Box,
  Button,
  Checkbox,
  Chip,
  CircularProgress,
  Container,
  Divider,
  FormControlLabel,
  List,
  ListItem,
  ListItemText,
  Paper,
  Stack,
  TextField,
  Typography,
} from '@mui/material';
import { useAuth } from '../context/AuthContext';
import { setMustChangePassword } from '../api/session';
import { AuroraGrant, auroraLoginApi, loginErrorText } from '../api/auroraLogin';
import { AuroraMoveSection } from '../components/AuroraMoveSection';
import { AuroraHomeLinkSection } from '../components/AuroraHomeLinkSection';
import { AuroraMyHomesSection } from '../components/AuroraMyHomesSection';
import { isIdServer, useAuthConfig } from '../api/authConfig';
import { continuing } from '../api/idLoginFlow';

/**
 * セキュリティ設定（auth-worker の account.go / mfa.go / session.go）。
 *  - パスワードの変更（ユーザー名で登録したアカウントだけ。Google のアカウントは Google で）
 *  - 二段階認証（認証アプリの 6 桁のコードと予備コード。同上）
 *  - ログイン中の端末（一覧と、ほかの端末のログアウト）
 *  - ほかの鯖へのログイン（共通ログインで許可した鯖の一覧と取り消し。Docs/AuroraLogin.md 8.4）
 *  - 引っ越し（ほかの鯖からこの鯖へ・この鯖からの予約の取り消し。Docs/AuroraLoginMove.md 4 章）
 *  - 管理者だけ：パスワードを忘れた人への仮パスワードの発行
 */

interface MfaStatus {
  available: boolean;
  enabled: boolean;
  recovery_codes_left: number;
  provider: string;
  login_id?: string;
  must_change_password: boolean;
}

interface SessionItem {
  id: string;
  created_at: string;
  last_used_at: string;
  user_agent: string;
  current: boolean;
}

const errorText = (err: unknown, fallback = '処理に失敗しました。'): string => {
  if (axios.isAxiosError(err)) {
    const msg = (err.response?.data as { error?: string } | undefined)?.error;
    if (msg) return msg;
  }
  return fallback;
};

const formatDate = (s: string) => new Date(s).toLocaleString('ja-JP');

/** User-Agent から「Chrome（Windows）」のような短い名前を作る。 */
const describeDevice = (ua: string): string => {
  if (!ua) return '不明な端末';
  const browser =
    /Edg\//.test(ua) ? 'Edge'
    : /OPR\//.test(ua) ? 'Opera'
    : /Firefox\//.test(ua) ? 'Firefox'
    : /Chrome\//.test(ua) ? 'Chrome'
    : /Safari\//.test(ua) ? 'Safari'
    : 'ブラウザ';
  const os =
    /iPhone|iPad/.test(ua) ? 'iPhone / iPad'
    : /Android/.test(ua) ? 'Android'
    : /Windows/.test(ua) ? 'Windows'
    : /Mac OS X|Macintosh/.test(ua) ? 'Mac'
    : /Linux/.test(ua) ? 'Linux'
    : '';
  return os ? `${browser}（${os}）` : browser;
};

/** 予備コードの表示（この画面を閉じると二度と見られない）。 */
const RecoveryCodes = ({ codes, onDone }: { codes: string[]; onDone: () => void }) => {
  const [copied, setCopied] = useState<'' | 'ok' | 'failed'>('');
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(codes.join('\n'));
      setCopied('ok');
    } catch {
      setCopied('failed');
    }
  };
  return (
    <Alert severity="warning" sx={{ mt: 2 }}>
      <Typography variant="subtitle2" gutterBottom>
        予備コード（いまだけ表示します）
      </Typography>
      <Typography variant="body2" gutterBottom>
        スマホをなくしたときに、6 桁のコードの代わりに 1 回ずつ使えます。紙に書くかパスワード管理アプリに保存してください。
      </Typography>
      <Box
        component="pre"
        sx={{ fontFamily: 'monospace', fontSize: '1rem', my: 1, display: 'grid', gridTemplateColumns: { xs: 'max-content', sm: 'repeat(2, max-content)' }, columnGap: 3 }}
      >
        {codes.map((c) => <span key={c}>{c}</span>)}
      </Box>
      <Stack direction="row" spacing={1}>
        <Button size="small" variant="outlined" onClick={copy}>
          {copied === 'ok' ? 'コピーしました' : copied === 'failed' ? 'コピーできませんでした（手で写してください）' : 'コピー'}
        </Button>
        <Button size="small" variant="contained" onClick={onDone}>保存しました</Button>
      </Stack>
    </Alert>
  );
};

const PasswordSection = ({ force, loginId, onChanged }: { force: boolean; loginId?: string; onChanged: () => void }) => {
  const [current, setCurrent] = useState('');
  const [next, setNext] = useState('');
  const [confirm, setConfirm] = useState('');
  const [error, setError] = useState('');
  const [message, setMessage] = useState('');
  const [busy, setBusy] = useState(false);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setMessage('');
    if (busy) return;
    if (next !== confirm) {
      setError('確認用のパスワードが一致しません。');
      return;
    }
    setBusy(true);
    try {
      const res = await axios.post<{ revoked_sessions: number }>('/api/auth/password', {
        current_password: current,
        new_password: next,
      });
      setMustChangePassword(false);
      setCurrent('');
      setNext('');
      setConfirm('');
      const n = res.data.revoked_sessions;
      setMessage(n > 0 ? `パスワードを変えました。ほかの端末 ${n} 台はログアウトしました。` : 'パスワードを変えました。');
      onChanged();
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Box component="form" onSubmit={submit}>
      <Typography variant="h6" gutterBottom>パスワードの変更</Typography>
      {/* パスワード管理アプリがどのアカウントのパスワードか分かるように（画面には出さない） */}
      <input type="text" name="username" autoComplete="username" value={loginId ?? ''} readOnly hidden />
      {force && (
        <Alert severity="info" sx={{ mb: 1 }}>
          仮のパスワードでログインしています。新しいパスワードに変えてください。
        </Alert>
      )}
      <TextField
        margin="dense" fullWidth required type="password" autoComplete="current-password"
        label={force ? '仮のパスワード' : '今のパスワード'} value={current} onChange={(e) => setCurrent(e.target.value)}
      />
      <TextField
        margin="dense" fullWidth required type="password" autoComplete="new-password" inputProps={{ minLength: 8 }}
        label="新しいパスワード（8 文字以上）" value={next} onChange={(e) => setNext(e.target.value)}
      />
      <TextField
        margin="dense" fullWidth required type="password" autoComplete="new-password"
        label="新しいパスワード（確認）" value={confirm} onChange={(e) => setConfirm(e.target.value)}
      />
      <Typography variant="body2" color="text.secondary" sx={{ mt: 1 }}>
        変えると、この端末以外はログアウトします。
      </Typography>
      {error && <Alert severity="error" sx={{ mt: 1 }}>{error}</Alert>}
      {message && <Alert severity="success" sx={{ mt: 1 }}>{message}</Alert>}
      <Button type="submit" variant="contained" sx={{ mt: 2 }} disabled={busy}>変更する</Button>
    </Box>
  );
};

const MfaSection = ({ status, reload, recoveryUsed }: { status: MfaStatus; reload: () => void; recoveryUsed: boolean }) => {
  const [setup, setSetup] = useState<{ secret: string; uri: string; qr: string } | null>(null);
  const [code, setCode] = useState('');
  const [password, setPassword] = useState('');
  const [codes, setCodes] = useState<string[] | null>(null);
  const [mode, setMode] = useState<'none' | 'disable' | 'regenerate'>('none');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);

  const reset = () => {
    setCode('');
    setPassword('');
    setError('');
  };

  const startSetup = async () => {
    reset();
    setBusy(true);
    try {
      const res = await axios.post<{ secret: string; otpauth_uri: string }>('/api/auth/mfa/setup');
      const qr = await QRCode.toDataURL(res.data.otpauth_uri, { margin: 1, width: 220 });
      setSetup({ secret: res.data.secret, uri: res.data.otpauth_uri, qr });
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  };

  const enable = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setBusy(true);
    try {
      const res = await axios.post<{ recovery_codes: string[] }>('/api/auth/mfa/enable', { password, code });
      setSetup(null);
      reset();
      setCodes(res.data.recovery_codes);
      reload();
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  };

  const confirmAction = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setBusy(true);
    try {
      if (mode === 'disable') {
        await axios.post('/api/auth/mfa/disable', { password, code });
      } else {
        const res = await axios.post<{ recovery_codes: string[] }>('/api/auth/mfa/recovery-codes', { password, code });
        setCodes(res.data.recovery_codes);
      }
      setMode('none');
      reset();
      reload();
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Box>
      <Typography variant="h6" gutterBottom>
        二段階認証{' '}
        {status.enabled ? <Chip size="small" color="success" label="有効" /> : <Chip size="small" label="無効" />}
      </Typography>
      <Typography variant="body2" color="text.secondary" gutterBottom>
        ログインのときに、パスワードに加えてスマホの認証アプリ（Google Authenticator、Microsoft Authenticator など）の 6 桁の数字を求めます。
      </Typography>

      {codes && <RecoveryCodes codes={codes} onDone={() => setCodes(null)} />}

      {!status.available && !status.enabled && (
        <Alert severity="info">二段階認証はまだ使えません（サーバーの設定待ちです）。</Alert>
      )}

      {status.available && !status.enabled && !setup && (
        <Button variant="contained" onClick={startSetup} disabled={busy}>設定を始める</Button>
      )}

      {setup && (
        <Box component="form" onSubmit={enable} sx={{ mt: 1 }}>
          <Typography variant="body2">1. 認証アプリでこの QR コードを読み取ります。</Typography>
          <Box component="img" src={setup.qr} alt="二段階認証の QR コード" sx={{ display: 'block', my: 1, width: 220, height: 220 }} />
          <Typography variant="body2">
            読み取れないときは、このキーを手で入れるか、
            <a href={setup.uri}>スマホならここを押して</a>アプリに追加します。
          </Typography>
          <Box component="code" sx={{ display: 'block', my: 1, fontSize: '0.95rem', wordBreak: 'break-all' }}>
            {setup.secret.replace(/(.{4})/g, '$1 ').trim()}
          </Box>
          <Typography variant="body2" sx={{ mt: 1 }}>2. アプリに出た 6 桁の数字と、今のパスワードを入れます（10 分以内）。</Typography>
          <TextField
            margin="dense" fullWidth required label="6 桁のコード" autoComplete="one-time-code"
            inputProps={{ inputMode: 'numeric', maxLength: 7 }} value={code} onChange={(e) => setCode(e.target.value)}
          />
          <TextField
            margin="dense" fullWidth required type="password" label="今のパスワード" autoComplete="current-password"
            value={password} onChange={(e) => setPassword(e.target.value)}
          />
          {error && <Alert severity="error" sx={{ mt: 1 }}>{error}</Alert>}
          <Stack direction="row" spacing={1} sx={{ mt: 2 }}>
            <Button type="submit" variant="contained" disabled={busy}>有効にする</Button>
            <Button onClick={() => { setSetup(null); reset(); }}>やめる</Button>
          </Stack>
        </Box>
      )}

      {status.enabled && mode === 'none' && (
        <>
          <Typography variant="body2" sx={{ mb: 1 }}>
            残りの予備コード：{status.recovery_codes_left} 個
          </Typography>
          {recoveryUsed && (
            <Alert severity="warning" sx={{ mb: 1 }}>
              予備コードを使ってログインしました（使った予備コードはもう使えません）。スマホをなくしたなら、二段階認証を設定し直してください。
            </Alert>
          )}
          {!recoveryUsed && status.recovery_codes_left <= 3 && (
            <Alert severity="warning" sx={{ mb: 1 }}>
              予備コードの残りが少なくなっています。作り直しておくと安心です。
            </Alert>
          )}
          <Stack direction={{ xs: 'column', sm: 'row' }} spacing={1}>
            <Button variant="outlined" onClick={() => { reset(); setMode('regenerate'); }}>予備コードを作り直す</Button>
            <Button variant="outlined" color="error" onClick={() => { reset(); setMode('disable'); }}>二段階認証を外す</Button>
          </Stack>
        </>
      )}

      {status.enabled && mode !== 'none' && (
        <Box component="form" onSubmit={confirmAction} sx={{ mt: 1 }}>
          <Typography variant="body2">
            {mode === 'disable' ? '二段階認証を外します。' : '予備コードを作り直します（今の予備コードは使えなくなります）。'}
            確認のため、パスワードと 6 桁のコード（または予備コード）を入れてください。
          </Typography>
          <TextField
            margin="dense" fullWidth required type="password" label="今のパスワード" autoComplete="current-password"
            value={password} onChange={(e) => setPassword(e.target.value)}
          />
          <TextField
            margin="dense" fullWidth required label="6 桁のコード または 予備コード" autoComplete="one-time-code"
            value={code} onChange={(e) => setCode(e.target.value)}
          />
          {error && <Alert severity="error" sx={{ mt: 1 }}>{error}</Alert>}
          <Stack direction="row" spacing={1} sx={{ mt: 2 }}>
            <Button type="submit" variant="contained" color={mode === 'disable' ? 'error' : 'primary'} disabled={busy}>
              {mode === 'disable' ? '外す' : '作り直す'}
            </Button>
            <Button onClick={() => { setMode('none'); reset(); }}>やめる</Button>
          </Stack>
        </Box>
      )}

      {!setup && mode === 'none' && error && <Alert severity="error" sx={{ mt: 1 }}>{error}</Alert>}
    </Box>
  );
};

const SessionsSection = ({ sessions, reload }: { sessions: SessionItem[]; reload: () => void }) => {
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);

  const revoke = async (id: string) => {
    setError('');
    setBusy(true);
    try {
      await axios.delete(`/api/auth/sessions/${id}`);
      reload();
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  };

  const revokeOthers = async () => {
    setError('');
    setBusy(true);
    try {
      await axios.post('/api/auth/sessions/revoke-others');
      reload();
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  };

  const others = sessions.filter((s) => !s.current).length;
  return (
    <Box>
      <Typography variant="h6" gutterBottom>ログイン中の端末</Typography>
      <List dense disablePadding>
        {sessions.map((s) => (
          <ListItem
            key={s.id}
            disableGutters
            secondaryAction={
              s.current ? <Chip size="small" color="primary" label="この端末" />
                : (
                  <Button
                    size="small" onClick={() => revoke(s.id)} disabled={busy}
                    aria-label={`${describeDevice(s.user_agent)}（最後に使った日時 ${formatDate(s.last_used_at)}）をログアウトさせる`}
                  >
                    ログアウトさせる
                  </Button>
                )
            }
          >
            <ListItemText
              primary={describeDevice(s.user_agent)}
              secondary={`最後に使った日時：${formatDate(s.last_used_at)} / ログイン：${formatDate(s.created_at)}`}
              sx={{ pr: 14 }}
            />
          </ListItem>
        ))}
        {sessions.length === 0 && (
          <Typography variant="body2" color="text.secondary">
            一覧に出せる端末はありません（以前の方式のログインは出ません。ログインし直すと出ます）。
          </Typography>
        )}
      </List>
      {error && <Alert severity="error" sx={{ mt: 1 }}>{error}</Alert>}
      <Button variant="outlined" sx={{ mt: 1 }} onClick={revokeOthers} disabled={busy || others === 0}>
        この端末以外をすべてログアウトさせる
      </Button>
    </Box>
  );
};

const formatUnixDate = (unix: number) => new Date(unix * 1000).toLocaleDateString('ja-JP');

/**
 * ほかの鯖へのログイン（共通ログインで許可した鯖）。取り消すと、その鯖のログインは 15 分ほどで切れる。
 * ID 鯖のトップにも出す（Docs/AuroraLoginIdServer.md 1.4）。reloadKey が変わると読み直す。
 */
export const AuroraGrantsSection = ({ reloadKey = 0 }: { reloadKey?: number }) => {
  const [grants, setGrants] = useState<AuroraGrant[] | null>(null);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState('');
  const [message, setMessage] = useState('');

  const load = useCallback(async () => {
    try {
      setGrants((await auroraLoginApi.grants()).grants);
    } catch (err) {
      setError(loginErrorText(err, '読み込めませんでした。'));
    }
  }, []);
  useEffect(() => {
    load();
  }, [load, reloadKey]);

  const revoke = async (g: AuroraGrant) => {
    setError('');
    setMessage('');
    setBusy(g.id);
    try {
      await auroraLoginApi.revokeGrant(g.id);
      setMessage(`「${g.name || g.node_id_display}」への許可を取り消しました。その鯖のログインは 15 分ほどで切れます。`);
      load();
    } catch (err) {
      setError(loginErrorText(err, '取り消せませんでした。'));
    } finally {
      setBusy('');
    }
  };

  return (
    <Box>
      <Typography variant="h6" gutterBottom>ほかの鯖へのログイン</Typography>
      <Typography variant="body2" color="text.secondary" gutterBottom>
        このアカウントで入るのを許可した、Aurora-Link でつながっている鯖です。覚えのない鯖があれば取り消してください。
      </Typography>
      {grants === null && !error && <CircularProgress size={20} />}
      {grants && grants.length === 0 && (
        <Typography variant="body2" color="text.secondary">まだどの鯖にも許可していません。</Typography>
      )}
      {grants && grants.length > 0 && (
        <List dense disablePadding>
          {grants.map((g) => (
            <ListItem
              key={g.id}
              disableGutters
              secondaryAction={
                <Button size="small" color="error" onClick={() => revoke(g)} disabled={!!busy}
                  aria-label={`${g.name || g.node_id_display} への許可を取り消す`}>
                  取り消す
                </Button>
              }
            >
              <ListItemText
                primary={g.name || '(名前なし)'}
                secondary={
                  <>
                    {`許可した日 ${formatUnixDate(g.created_at)} / 最後に使った日 ${formatUnixDate(g.last_used_at)}`}
                    <Box component="span" sx={{ display: 'block', fontFamily: 'monospace', fontSize: '0.75rem', wordBreak: 'break-all' }}>
                      {g.node_id_display}
                    </Box>
                  </>
                }
                sx={{ pr: 12 }}
              />
            </ListItem>
          ))}
        </List>
      )}
      {error && <Alert severity="error" sx={{ mt: 1 }}>{error}</Alert>}
      {message && <Alert severity="success" sx={{ mt: 1 }}>{message}</Alert>}
    </Box>
  );
};

const AdminTempPasswordSection = ({ isLocal, mfaEnabled }: { isLocal: boolean; mfaEnabled: boolean }) => {
  const [target, setTarget] = useState('');
  const [resetMfa, setResetMfa] = useState(false);
  const [adminPassword, setAdminPassword] = useState('');
  const [adminCode, setAdminCode] = useState('');
  // 「発行する」を押したあとの確認（もう一度押すと実行）
  const [confirming, setConfirming] = useState(false);
  const [result, setResult] = useState<{ target: string; password: string; mfaReset: boolean } | null>(null);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (busy) return;
    setError('');
    setResult(null);
    if (!confirming) {
      setConfirming(true);
      return;
    }
    setBusy(true);
    try {
      const res = await axios.post<{ temp_password: string; mfa_reset: boolean; username?: string }>('/api/auth/admin/temp-password', {
        username: target,
        reset_mfa: resetMfa,
        admin_password: adminPassword,
        admin_code: adminCode,
      });
      setResult({ target: res.data.username || target, password: res.data.temp_password, mfaReset: res.data.mfa_reset });
      setTarget('');
      setResetMfa(false);
    } catch (err) {
      setError(errorText(err));
    } finally {
      setAdminPassword('');
      setAdminCode('');
      setConfirming(false);
      setBusy(false);
    }
  };

  return (
    <Box component="form" onSubmit={submit}>
      <Typography variant="h6" gutterBottom>仮パスワードの発行（管理者）</Typography>
      <Typography variant="body2" color="text.secondary">
        パスワードを忘れた人（ユーザー名で登録したアカウント）に、仮のパスワードを出します。本人は次のログインで新しいパスワードに変えます。
        本人確認をしてから使ってください。管理者のアカウントには出せません。
      </Typography>
      <TextField
        margin="dense" fullWidth required label="その人のユーザー名（以前のアカウントはメールアドレス）" autoComplete="off"
        inputProps={{ autoCapitalize: 'none', spellCheck: false }}
        value={target} onChange={(e) => { setTarget(e.target.value); setConfirming(false); }}
      />
      <FormControlLabel
        control={<Checkbox checked={resetMfa} onChange={(e) => { setResetMfa(e.target.checked); setConfirming(false); }} />}
        label="二段階認証も外す（スマホをなくし、予備コードもない場合だけ）"
      />
      {isLocal ? (
        <>
          <TextField
            margin="dense" fullWidth required type="password" label="あなた（管理者）のパスワード" autoComplete="current-password"
            value={adminPassword} onChange={(e) => setAdminPassword(e.target.value)}
          />
          {mfaEnabled && (
            <TextField
              margin="dense" fullWidth required label="あなたの 6 桁のコード または 予備コード" autoComplete="one-time-code"
              value={adminCode} onChange={(e) => setAdminCode(e.target.value)}
            />
          )}
        </>
      ) : (
        <Typography variant="body2" color="text.secondary" sx={{ mt: 1 }}>
          Google でログインしている管理者は、ログインし直してから 10 分以内だけ使えます。
        </Typography>
      )}
      {error && <Alert severity="error" sx={{ mt: 1 }}>{error}</Alert>}
      {result && (
        <Alert severity="success" sx={{ mt: 1 }}>
          {result.target} の仮パスワード：<Box component="code" sx={{ fontSize: '1.05rem' }}>{result.password}</Box>
          <br />
          この画面を閉じると二度と表示できません。安全な方法で本人に伝えてください。
          {result.mfaReset && ' 二段階認証も外しました。'}
        </Alert>
      )}
      {confirming && (
        <Alert severity="warning" sx={{ mt: 1 }}>
          {target} のパスワードを仮のものに替え、その人のログインをすべて切ります。よければもう一度「発行する」を押してください。
        </Alert>
      )}
      <Stack direction="row" spacing={1} sx={{ mt: 1 }}>
        <Button type="submit" variant="contained" color="warning" disabled={busy}>
          {confirming ? '発行する（確定）' : '仮パスワードを発行する'}
        </Button>
        {confirming && <Button onClick={() => setConfirming(false)} disabled={busy}>やめる</Button>}
      </Stack>
    </Box>
  );
};

/**
 * 表示名（ID 鯖だけ。Docs/AuroraLoginIdServer.md 1.6 の決めたこと 7）。ID 鯖には profile-service が無いので、ここで変える。
 * 作品鯖には、次の確かめ（約 15 分ごと）で届く。
 */
const DisplayNameSection = () => {
  const { user, updateUser } = useAuth();
  const [name, setName] = useState(user?.username ?? '');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [message, setMessage] = useState('');
  const save = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setMessage('');
    setBusy(true);
    try {
      const r = await axios.put<{ name: string }>('/api/auth/display-name', { name });
      updateUser({ username: r.data.name });
      setName(r.data.name);
      setMessage('表示名を変えました。作品鯖には 15 分ほどで届きます。');
    } catch (err) {
      setError(errorText(err, '変えられませんでした。'));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Box component="form" onSubmit={save}>
      <Typography variant="h6" gutterBottom>表示名</Typography>
      <Typography variant="body2" color="text.secondary" gutterBottom>
        作品鯖であなたの名前として出ます。30 文字まで。「@」は使えません。
      </Typography>
      <TextField
        margin="dense"
        fullWidth
        label="表示名"
        value={name}
        onChange={(e) => setName(e.target.value)}
        inputProps={{ maxLength: 30 }}
      />
      {error && <Alert severity="error" sx={{ mt: 1 }}>{error}</Alert>}
      {message && <Alert severity="success" sx={{ mt: 1 }}>{message}</Alert>}
      <Button type="submit" variant="contained" sx={{ mt: 1 }} disabled={busy || !name.trim() || name.trim() === user?.username}>
        変える
      </Button>
    </Box>
  );
};

const SecuritySettingsPage = () => {
  const { isAuthenticated, user } = useAuth();
  const navigate = useNavigate();
  const [searchParams] = useSearchParams();
  const [status, setStatus] = useState<MfaStatus | null>(null);
  const [sessions, setSessions] = useState<SessionItem[]>([]);
  const [loadError, setLoadError] = useState('');
  // ID 鯖では表示名の欄を出す（Docs/AuroraLoginIdServer.md 1.4・1.6）
  const idServer = isIdServer(useAuthConfig());

  const load = useCallback(async () => {
    setLoadError('');
    try {
      const [mfaRes, sessRes] = await Promise.all([
        axios.get<MfaStatus>('/api/auth/mfa'),
        axios.get<{ sessions: SessionItem[] }>('/api/auth/sessions'),
      ]);
      setStatus(mfaRes.data);
      setSessions(sessRes.data.sessions);
      setMustChangePassword(mfaRes.data.must_change_password);
    } catch (err) {
      setLoadError(errorText(err, '設定を読み込めませんでした。'));
    }
  }, []);

  useEffect(() => {
    if (!isAuthenticated) {
      navigate('/login', { replace: true });
      return;
    }
    load();
  }, [isAuthenticated, navigate, load]);

  if (!isAuthenticated) return null;
  if (!status) {
    return (
      <Container maxWidth="sm" sx={{ py: 4 }}>
        {loadError ? (
          <Alert severity="error" action={<Button color="inherit" size="small" onClick={load}>再読み込み</Button>}>
            {loadError}
          </Alert>
        ) : (
          <CircularProgress />
        )}
      </Container>
    );
  }

  // 仮パスワードかどうかはサーバーの状態で決める（?force=1 は案内のためだけ）
  const force = status.must_change_password;
  const isLocal = status.provider === 'local';

  return (
    <Container maxWidth="sm" sx={{ py: { xs: 2, sm: 4 } }}>
      <Typography variant="h4" component="h1" gutterBottom>セキュリティ設定</Typography>
      {loadError && <Alert severity="error" sx={{ mb: 2 }}>{loadError}</Alert>}
      {/* 作品鯖の「ログイン」から来た途中（予備コード・仮パスワードで入った人）。設定が済んだら作品鯖へ戻れる（Docs/AuroraLoginIdServer.md 1.5.1） */}
      {idServer && !force && continuing() && (
        <Alert
          severity="info"
          sx={{ mb: 2 }}
          action={
            <Button color="inherit" size="small" onClick={() => navigate('/aurora/continue', { replace: true })}>
              作品鯖へ戻る
            </Button>
          }
        >
          作品鯖へのログインの途中です。
        </Alert>
      )}
      <Paper sx={{ p: { xs: 2, sm: 3 } }}>
        {/* Stack の区切り線は直下の子ごとに入るので、フラグメントでまとめずに並べる */}
        <Stack spacing={3} divider={<Divider flexItem />}>
          {!force && idServer && status.provider !== 'aurora' && <DisplayNameSection />}
          {isLocal && <PasswordSection force={force} loginId={status.login_id} onChanged={load} />}
          {isLocal && !force && (
            <MfaSection status={status} reload={load} recoveryUsed={searchParams.get('recovery') === '1'} />
          )}
          {!isLocal && status.provider !== 'aurora' && (
            <Typography variant="body2" color="text.secondary">
              Google でログインしているので、パスワードと二段階認証は Google アカウントの設定で管理してください。
            </Typography>
          )}
          {status.provider === 'aurora' && <AuroraMyHomesSection fallbackName={user?.home?.name || 'ほかの鯖'} />}
          {!force && <SessionsSection sessions={sessions} reload={load} />}
          {!force && user?.auroraCanApprove && <AuroraGrantsSection />}
          {!force && user?.auroraCanApprove && <AuroraHomeLinkSection />}
          {!force && user?.auroraCanApprove && <AuroraMoveSection />}
          {!force && user?.isAdmin && <AdminTempPasswordSection isLocal={isLocal} mfaEnabled={status.enabled} />}
        </Stack>
      </Paper>
    </Container>
  );
};

export default SecuritySettingsPage;
