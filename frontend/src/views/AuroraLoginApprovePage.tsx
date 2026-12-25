import { useEffect, useState } from 'react';
import { Link as RouterLink, useNavigate } from 'react-router-dom';
import axios from 'axios';
import { Alert, Box, Button, CircularProgress, Container, Divider, Link, Paper, Stack, TextField, Typography } from '@mui/material';
import { useAuth } from '../context/AuthContext';
import { AuroraApproveLookup, auroraLoginApi, loginErrorText, moveTimeText } from '../api/auroraLogin';
import { invalidateMoveNotices } from '../components/AuroraMoveNotice';

/**
 * ほかの鯖へのログインを許可する（共通ログインのホーム鯖の側。Docs/AuroraLogin.md 8.2）。
 * ほかの鯖のログイン画面に出ている確認コードを入れ、どの鯖かを確かめてから許可・拒否する。
 * ログインから時間がたっていれば、パスワード（と二段階認証のコード）を入れ直してもらう。
 * 引っ越しの要求（purpose: move。Docs/AuroraLoginMove.md 4.5）なら赤い注意に替え、必ず確かめ直し、「引っ越す」と打たせる。
 */

/** 入力中のコードを「XXXX-XXXX」に整える（打ちやすさのため。サーバーも全角・小文字・区切りを問わない）。 */
const shapeCode = (raw: string): string => {
  const s = raw
    .normalize('NFKC')
    .toUpperCase()
    .replace(/[^A-Z0-9]/g, '')
    .slice(0, 8);
  return s.length > 4 ? `${s.slice(0, 4)}-${s.slice(4)}` : s;
};

const agoText = (unix: number): string => {
  const sec = Math.max(0, Math.round(Date.now() / 1000 - unix));
  if (sec < 60) return 'いま';
  return `${Math.floor(sec / 60)} 分前に`;
};

/**
 * 許可の欄（題と白いカード）。ページ（/aurora/login-approve）と、ID 鯖のトップ（Docs/AuroraLoginIdServer.md 1.4）で使う。
 * embedded：ID 鯖のトップに置くとき（題を小さくする）。onDecided：許可・拒否が決まったとき（トップの許可した鯖の一覧を読み直す）。
 */
export const AuroraLoginApprovePanel = ({ embedded = false, onDecided }: { embedded?: boolean; onDecided?: () => void }) => {
  const { isAuthenticated, isLoading, user } = useAuth();
  const navigate = useNavigate();
  const [code, setCode] = useState('');
  const [found, setFound] = useState<AuroraApproveLookup | null>(null);
  const [password, setPassword] = useState('');
  const [mfaCode, setMfaCode] = useState('');
  const [needMfa, setNeedMfa] = useState(false);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const [confirmWord, setConfirmWord] = useState('');
  const [result, setResult] = useState<{ state: 'approved' | 'denied' | 'scheduled'; name: string; at?: number; addHome?: boolean } | null>(null);

  useEffect(() => {
    if (!isLoading && !isAuthenticated) navigate('/login', { replace: true });
  }, [isLoading, isAuthenticated, navigate]);

  useEffect(() => {
    if (!found?.reauth_required) return;
    axios
      .get<{ enabled: boolean }>('/api/auth/mfa')
      .then((r) => setNeedMfa(!!r.data.enabled))
      .catch(() => setNeedMfa(false));
  }, [found]);

  if (!isAuthenticated || !user) return null;
  const isMove = found?.purpose === 'move';
  // ホームを増やす要求（Docs/AuroraLoginMultiHome.md 3.7）。引っ越しと同じく赤い注意・必ず確かめ直し・打ち込み
  const isAddHome = found?.purpose === 'add_home';
  const heavy = isMove || isAddHome;
  const word = found?.confirm_word || (isAddHome ? '増やす' : '引っ越す');

  const lookup = async (e: React.FormEvent) => {
    e.preventDefault();
    if (busy) return;
    setError('');
    setBusy(true);
    try {
      setFound(await auroraLoginApi.lookup(code));
    } catch (err) {
      setError(loginErrorText(err, 'コードを確かめられませんでした。'));
    } finally {
      setBusy(false);
    }
  };

  const decide = async (decision: 'allow' | 'deny') => {
    if (!found || busy) return;
    setError('');
    setBusy(true);
    try {
      const r = await auroraLoginApi.approve({
        code,
        decision,
        password: decision === 'allow' && found.reauth_required ? password : undefined,
        mfa_code: decision === 'allow' && found.reauth_required && needMfa ? mfaCode : undefined,
        confirm: decision === 'allow' && heavy ? confirmWord : undefined,
      });
      if (r.state === 'scheduled') invalidateMoveNotices();
      setResult({
        state: r.state === 'approved' ? 'approved' : r.state === 'scheduled' ? 'scheduled' : 'denied',
        name: found.name,
        at: r.effective_at,
        addHome: isAddHome,
      });
      onDecided?.();
    } catch (err) {
      setError(loginErrorText(err, decision === 'allow' ? '許可できませんでした。' : '拒否できませんでした。'));
      // 要求がもう無い・決まったなら、コードの入力に戻す
      if (axios.isAxiosError(err) && (err.response?.status === 404 || err.response?.status === 409)) setFound(null);
    } finally {
      setPassword('');
      setMfaCode('');
      setBusy(false);
    }
  };

  const reset = () => {
    setConfirmWord('');
    setFound(null);
    setResult(null);
    setCode('');
    setError('');
  };

  let body;
  if (user.isAdmin) {
    body = (
      <Alert severity="info">
        管理者のアカウントは、ほかの鯖へのログインに使えません（管理者の権限をほかの鯖に持ち出さないため）。
        ほかの鯖に入りたいときは、管理者でないアカウントを使ってください。
      </Alert>
    );
  } else if (user.home) {
    body = (
      <Alert severity="info">
        いまは「{user.home.name || 'ほかの鯖'}」のアカウントで入っています。許可はホーム鯖（そのアカウントを作った鯖）でしてください。
      </Alert>
    );
  } else if (result) {
    body = (
      <Stack spacing={2}>
        {result.state === 'scheduled' && result.addHome ? (
          <Alert severity="warning">
            「{result.name || 'ほかの鯖'}」をホームに足す予約をしました。{result.at ? `${moveTimeText(result.at)} に決まります。` : ''}
            それまでは、<Link component={RouterLink} to="/settings/security">セキュリティ設定</Link> の「ホーム」で取り消せます。
          </Alert>
        ) : result.state === 'scheduled' ? (
          <Alert severity="warning">
            「{result.name || 'ほかの鯖'}」への引っ越しを予約しました。{result.at ? `${moveTimeText(result.at)} に決まります。` : ''}
            それまでは、<Link component={RouterLink} to="/settings/security">セキュリティ設定</Link> の「引っ越し」で取り消せます。
          </Alert>
        ) : result.state === 'approved' ? (
          <Alert severity="success">
            許可しました。「{result.name || 'ほかの鯖'}」の画面に戻ってください。数秒でログインできます。
          </Alert>
        ) : (
          <Alert severity="info">拒否しました。「{result.name || 'ほかの鯖'}」にはログインしません。</Alert>
        )}
        {result.state !== 'scheduled' && <Typography variant="body2" color="text.secondary">
          許可した鯖は <Link component={RouterLink} to="/settings/security">セキュリティ設定</Link> の「ほかの鯖へのログイン」で見られ、いつでも取り消せます。
        </Typography>}
        <Box>
          <Button onClick={reset}>別のコードを入れる</Button>
        </Box>
      </Stack>
    );
  } else if (!found) {
    body = (
      <Box component="form" onSubmit={lookup}>
        <Typography variant="body2" color="text.secondary">
          ほかの鯖のログイン画面に出ている 8 文字のコードを入れてください。
        </Typography>
        <TextField
          margin="normal"
          fullWidth
          required
          autoFocus
          label="確認コード"
          placeholder="XXXX-XXXX"
          autoComplete="off"
          value={code}
          onChange={(e) => setCode(shapeCode(e.target.value))}
          inputProps={{ inputMode: 'text', autoCapitalize: 'characters', spellCheck: false, maxLength: 9 }}
          InputProps={{ sx: { fontFamily: 'monospace', fontSize: '1.4rem', letterSpacing: '0.12em' } }}
        />
        {error && <Alert severity="error" sx={{ mb: 1 }}>{error}</Alert>}
        <Button type="submit" variant="contained" disabled={busy || code.replace('-', '').length !== 8}>
          {busy ? <CircularProgress size={22} color="inherit" /> : '次へ'}
        </Button>
      </Box>
    );
  } else {
    body = (
      <Stack spacing={2}>
        <Box>
          <Typography variant="body2" color={heavy ? 'error' : 'text.secondary'} fontWeight={heavy ? 700 : undefined}>
            {isMove
              ? '引っ越し先の鯖（このアカウントの引っ越しの要求です）'
              : isAddHome
                ? 'ホームに足す鯖（このアカウントのホームを増やす要求です）'
                : 'ログインしようとしている鯖'}
          </Typography>
          <Typography variant="h5" component="p" sx={{ wordBreak: 'break-word', mt: 0.5 }}>
            {found.name || '(名前なし)'}
          </Typography>
          <Typography variant="body2" sx={{ fontFamily: 'monospace', wordBreak: 'break-all' }}>
            {found.node_id_display}
          </Typography>
          <Typography variant="body2" color="text.secondary" sx={{ mt: 0.5 }}>
            {agoText(found.requested_at)}始まった{isMove ? '引っ越しの要求' : isAddHome ? 'ホームを増やす要求' : 'ログイン'}です
            {!heavy && found.already_granted && '（この鯖には前にも許可しています）'}
          </Typography>
        </Box>
        {isMove ? (
          <Alert severity="error">
            <Typography variant="subtitle2" component="p" fontWeight={700} gutterBottom>
              このアカウントを「{found.name || 'ほかの鯖'}」へ引っ越します
            </Typography>
            <Box component="ul" sx={{ m: 0, pl: 2.5, '& li': { mb: 0.5 } }}>
              <li>あなたが自分で「{found.name || 'ほかの鯖'}」にアカウントを作り、そこで引っ越しを始めたときだけ進めてください。人に頼まれたコードなら拒否してください。</li>
              <li>
                {Math.round((found.delay_hours ?? 72) / 24)} 日後に決まります。決まると、ほかの鯖のこのアカウント（作品・チームはそのまま）には
                「{found.name || 'ほかの鯖'}」のアカウントで入るようになり、この鯖のアカウントでは入れなくなります。決まったあとは取り消せません。
              </li>
              <li>「{found.name || 'ほかの鯖'}」の管理者を信じられるときだけ進めてください（その鯖の管理者は、引っ越したアカウントを使えるようになります）。</li>
              <li>この鯖のアカウントと作品は、この鯖に残ります（引っ越しでは運ばれません）。</li>
            </Box>
          </Alert>
        ) : isAddHome ? (
          <Alert severity="error">
            <Typography variant="subtitle2" component="p" fontWeight={700} gutterBottom>
              「{found.name || 'ほかの鯖'}」を、このアカウントのもう 1 つのホームにします
            </Typography>
            <Box component="ul" sx={{ m: 0, pl: 2.5, '& li': { mb: 0.5 } }}>
              <li>
                「{found.name || 'ほかの鯖'}」のアカウントに入れる人は、ほかの鯖のあなたのアカウントにも入れるようになります。
                あなたが自分で「{found.name || 'ほかの鯖'}」にアカウントを作り、そこで始めたときだけ進めてください。人に頼まれたコードなら拒否してください。
              </li>
              <li>
                {Math.round((found.delay_hours ?? 72) / 24)} 日後に決まります。それまでは、この鯖でも「{found.name || 'ほかの鯖'}」でも取り消せます。
                決まったあと「{found.name || 'ほかの鯖'}」を外せるのは、その鯖だけです（困ったときは、各鯖の管理者に外してもらいます）。
              </li>
              <li>「{found.name || 'ほかの鯖'}」の管理者を信じられるときだけ進めてください。ホームは 2 つまでです。</li>
              <li>この鯖のアカウントと作品は、そのまま残ります。この鯖からも、今までどおり入れます。</li>
            </Box>
          </Alert>
        ) : (
          <Alert severity="warning">
            あなたが今、自分でこの鯖にログインしようとしているときだけ許可してください。人に頼まれたコードなら、拒否してください。
            許可すると、その鯖にあなたの表示名で入れます（管理者の権限は渡りません）。
          </Alert>
        )}
        {!heavy && found.old_version && (
          <Alert severity="warning">
            「{found.name || 'この鯖'}」は古い版のため、ここから入ると、「{found.old_version.partner_name}」から入っているアカウントとは別のアカウントになります。
            できれば「{found.old_version.partner_name}」から入ってください。
          </Alert>
        )}
        {heavy && found.grants && found.grants.length > 0 && (
          <Box>
            <Typography variant="body2" fontWeight={700}>
              {isAddHome ? '今ログインを許可している鯖' : '今ログインを許可している鯖（決まると、これらの鯖のログインは切れます）'}
            </Typography>
            <Box component="ul" sx={{ m: 0, mt: 0.5, pl: 2.5 }}>
              {found.grants.map((g) => (
                <li key={g.node_id_display}>
                  <Typography variant="body2" sx={{ wordBreak: 'break-word' }}>
                    {g.name || '(名前なし)'}
                    <Box component="span" sx={{ fontFamily: 'monospace', fontSize: '0.75rem', ml: 1, wordBreak: 'break-all' }}>
                      {g.node_id_display.slice(0, 9)}…
                    </Box>
                  </Typography>
                </li>
              ))}
            </Box>
            <Typography variant="body2" color="text.secondary">
              {isAddHome
                ? `「${found.name || 'ほかの鯖'}」がこれらの鯖とつながっているかは、「${found.name || 'ほかの鯖'}」の画面で確かめてください。つながっていない鯖には、この鯖から入ります。`
                : '引っ越し先がこれらの鯖とつながっているかは、引っ越し先の画面で確かめてください。つながっていない鯖には、つながるまで入れません。'}
            </Typography>
          </Box>
        )}
        {found.reauth_required && (
          <Box>
            <Typography variant="body2" sx={{ mb: 0.5 }}>
              確かめのため、
              {user.provider === 'local' ? 'パスワードをもう一度入れてください。' : 'この鯖にログインし直してから、もう一度お試しください。'}
            </Typography>
            {user.provider === 'local' && (
              <>
                <input type="text" name="username" autoComplete="username" value="" readOnly hidden />
                <TextField
                  margin="dense"
                  fullWidth
                  type="password"
                  label="パスワード"
                  autoComplete="current-password"
                  value={password}
                  onChange={(e) => setPassword(e.target.value)}
                />
                {needMfa && (
                  <TextField
                    margin="dense"
                    fullWidth
                    label="6 桁のコード または 予備コード"
                    autoComplete="one-time-code"
                    value={mfaCode}
                    onChange={(e) => setMfaCode(e.target.value)}
                  />
                )}
              </>
            )}
          </Box>
        )}
        {heavy && (
          <TextField
            fullWidth
            label={`「${word}」と打つ`}
            helperText={`確かめのため、「${word}」と打ってください`}
            autoComplete="off"
            value={confirmWord}
            onChange={(e) => setConfirmWord(e.target.value)}
            placeholder={word}
            inputProps={{ maxLength: 32, spellCheck: false }}
          />
        )}
        {error && <Alert severity="error">{error}</Alert>}
        <Stack direction="row" spacing={1} justifyContent="space-between">
          <Button color="inherit" onClick={() => decide('deny')} disabled={busy}>
            拒否
          </Button>
          <Button
            variant="contained"
            color={heavy ? 'error' : 'primary'}
            onClick={() => decide('allow')}
            disabled={
              busy ||
              (found.reauth_required && user.provider === 'local' && (!password || (needMfa && !mfaCode))) ||
              (heavy && confirmWord.trim() !== word)
            }
          >
            {busy ? <CircularProgress size={22} color="inherit" /> : isMove ? '引っ越す' : isAddHome ? '増やす' : '許可する'}
          </Button>
        </Stack>
      </Stack>
    );
  }

  return (
    <>
      <Typography variant={embedded ? 'h6' : 'h4'} component={embedded ? 'h2' : 'h1'} gutterBottom>
        {isMove ? '引っ越しの確かめ' : isAddHome ? 'ホームを増やす確かめ' : embedded ? 'コードを入れる' : 'ほかの鯖へのログインを許可'}
      </Typography>
      <Paper sx={{ p: { xs: 2, sm: 3 } }}>
        {body}
        {!user.isAdmin && !user.home && !result && (
          <>
            <Divider sx={{ my: 2.5 }} />
            <Typography variant="body2" color="text.secondary">
              Aurora-Link でつながっている鯖に、この鯖のアカウントで入るための画面です。コードは 10 分で使えなくなります。
            </Typography>
          </>
        )}
      </Paper>
    </>
  );
};

const AuroraLoginApprovePage = () => (
  <Container maxWidth="sm" sx={{ py: { xs: 2, sm: 4 } }}>
    <AuroraLoginApprovePanel />
  </Container>
);

export default AuroraLoginApprovePage;
