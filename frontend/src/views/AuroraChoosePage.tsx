import { useEffect, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import {
  Alert,
  Box,
  Button,
  Card,
  CardActionArea,
  CardContent,
  Chip,
  CircularProgress,
  Container,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  Paper,
  Stack,
  Typography,
} from '@mui/material';
import { alpha } from '@mui/material/styles';
import { useAuth } from '../context/AuthContext';
import { AuroraChoiceAccount, auroraLoginApi, loginErrorText } from '../api/auroraLogin';
import { formatUnixTime } from '../api/aurora';
import { invalidateMoveNotices } from '../components/AuroraMoveNotice';

/**
 * 同じ人のアカウントが 2 つ以上あるとき、どれを使うかを本人に 1 回だけ選ばせる（Docs/AuroraLoginMove.md 4.9 の 4・8 章の 9）。
 * 選ばなかったほうは止まる（作品は残る）。「あとで決める」なら今のアカウントのまま使い、次のログインでまた聞く。
 */

const dateText = (sec: number) => new Date(sec * 1000).toLocaleDateString('ja-JP');

const AccountCard = ({
  a,
  current,
  selected,
  onSelect,
}: {
  a: AuroraChoiceAccount;
  current: boolean;
  selected: boolean;
  onSelect: () => void;
}) => (
  <Card
    variant="outlined"
    sx={{
      borderWidth: 2,
      borderColor: selected ? 'primary.main' : 'divider',
      bgcolor: (t) => (selected ? alpha(t.palette.primary.main, 0.06) : t.palette.background.paper),
    }}
  >
    <CardActionArea onClick={onSelect} aria-pressed={selected}>
      <CardContent>
        <Stack direction="row" spacing={1} alignItems="center" flexWrap="wrap" useFlexGap sx={{ mb: 0.5 }}>
          <Typography variant="h6" component="h2" sx={{ wordBreak: 'break-word' }}>
            {a.username || '(名前なし)'}
          </Typography>
          {current ? <Chip size="small" color="primary" label="今入っているアカウント" /> : <Chip size="small" label="引っ越す前のアカウント" />}
        </Stack>
        <Typography variant="body2" color="text.secondary">
          ホーム鯖：{a.home_name || '(名前なし)'}
        </Typography>
        <Typography variant="body2" color="text.secondary">
          この鯖で作った日：{dateText(a.created_at)}・最後に入った日：{dateText(a.last_login_at)}
        </Typography>
      </CardContent>
    </CardActionArea>
  </Card>
);

const AuroraChoosePage = () => {
  const { user, login, logout } = useAuth();
  const navigate = useNavigate();
  const [data, setData] = useState<{ current: AuroraChoiceAccount; others: AuroraChoiceAccount[] } | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [selected, setSelected] = useState('');
  const [confirm, setConfirm] = useState(false);
  const [busy, setBusy] = useState(false);
  // 入り直すトークンを作れなかった（古いセッションはもう消えている）：ログイン画面へしか進ませない（見直し L-3）
  const [relogin, setRelogin] = useState(false);
  const [done, setDone] = useState('');

  useEffect(() => {
    let alive = true;
    auroraLoginApi
      .choice()
      .then((d) => alive && setData(d))
      .catch((err) => {
        if (!alive) return;
        const status = (err as { response?: { status?: number } }).response?.status;
        setError(status === 404 ? '選ぶものはありません。' : loginErrorText(err, '読み込めませんでした。'));
      })
      .finally(() => alive && setLoading(false));
    return () => {
      alive = false;
    };
  }, []);

  if (!user) return null;
  const all = data ? [data.current, ...data.others] : [];
  const chosen = all.find((a) => a.id === selected);
  const others = all.filter((a) => a.id !== selected);

  const later = async () => {
    setBusy(true);
    try {
      await auroraLoginApi.chooseLater();
    } catch {
      // 「あとで」は失敗しても困らない（次の画面でまた出るだけ）
    }
    invalidateMoveNotices();
    navigate('/', { replace: true });
  };

  const choose = async () => {
    if (!chosen) return;
    setBusy(true);
    setError('');
    try {
      const r = await auroraLoginApi.choose(chosen.id);
      invalidateMoveNotices();
      setConfirm(false);
      if (r.token) {
        login(r.token);
      }
      setRelogin(!!r.relogin && !r.token);
      setDone(
        r.relogin
          ? `「${chosen.username}」を使うようにしました。もう一度、ホーム鯖からログインしてください。`
          : `「${chosen.username}」を使うようにしました。`,
      );
    } catch (err) {
      setError(loginErrorText(err));
      setConfirm(false);
    } finally {
      setBusy(false);
    }
  };

  let body;
  if (loading) {
    body = (
      <Box sx={{ display: 'flex', justifyContent: 'center', py: 4 }}>
        <CircularProgress />
      </Box>
    );
  } else if (done) {
    body = (
      <>
        <Alert severity="success" sx={{ mb: 2 }}>
          {done}
        </Alert>
        <Typography variant="body2" color="text.secondary" sx={{ mb: 2 }}>
          選ばなかったアカウントは止めました。作品は消えていませんが、そのアカウントにはもう入れません。選び直したいときは、この鯖の管理者に連絡してください。
        </Typography>
        {relogin ? (
          <Button variant="contained" onClick={() => void logout()}>
            ログイン画面へ
          </Button>
        ) : (
          <Button variant="contained" onClick={() => navigate('/mypage', { replace: true })}>
            マイページへ
          </Button>
        )}
      </>
    );
  } else if (!data) {
    body = (
      <>
        <Alert severity="info" sx={{ mb: 2 }}>
          {error}
        </Alert>
        <Button variant="contained" onClick={() => navigate('/', { replace: true })}>
          トップへ
        </Button>
      </>
    );
  } else {
    body = (
      <>
        <Typography variant="body1" sx={{ mb: 2 }}>
          この鯖に、あなた（同じ人）のアカウントが {all.length} つあります。ホーム鯖を引っ越す前に作ったアカウントと、今のホーム鯖のアカウントです。
          使うアカウントを 1 つ選んでください。
        </Typography>
        <Alert severity="warning" sx={{ mb: 2 }}>
          選べるのは 1 回だけです。選ばなかったアカウントは止まり、入れなくなります（作品・チームはそのまま残りますが、あなたからは見えなくなります）。
          消したい作品があれば、先に消してください。アカウントを 1 つにまとめる（作品を移す）ことはできません。
        </Alert>
        <Stack spacing={1.5} sx={{ mb: 2 }}>
          {all.map((a) => (
            <AccountCard key={a.id} a={a} current={a.id === data.current.id} selected={a.id === selected} onSelect={() => setSelected(a.id)} />
          ))}
        </Stack>
        {error && (
          <Alert severity="error" sx={{ mb: 2 }}>
            {error}
          </Alert>
        )}
        {/* スマホでは「使う」を上に */}
        <Stack direction={{ xs: 'column-reverse', sm: 'row' }} spacing={1} justifyContent="flex-end">
          <Button onClick={later} disabled={busy}>
            あとで決める
          </Button>
          <Button variant="contained" disabled={!chosen || busy} onClick={() => setConfirm(true)}>
            {chosen ? '選んだアカウントを使う' : '使うアカウントを選んでください'}
          </Button>
        </Stack>
        <Typography variant="body2" color="text.secondary" sx={{ mt: 2 }}>
          「あとで決める」なら、今のアカウント（{data.current.username}）のまま使えます。次にログインしたとき、また聞きます。そのあいだ、ほかのアカウントには入れません。
        </Typography>
      </>
    );
  }

  return (
    <Container maxWidth="sm" sx={{ py: { xs: 2, sm: 4 } }}>
      <Typography variant="h4" component="h1" gutterBottom>
        使うアカウントを選ぶ
      </Typography>
      <Paper sx={{ p: { xs: 2, sm: 3 } }}>{body}</Paper>
      <Dialog open={confirm && !!chosen} onClose={busy ? undefined : () => setConfirm(false)} maxWidth="sm" fullWidth>
        <DialogTitle>「{chosen?.username}」を使いますか</DialogTitle>
        <DialogContent>
          <Typography variant="body2" sx={{ mb: 1 }}>
            次のアカウントは止まり、入れなくなります（作品は残ります）：
          </Typography>
          <Box component="ul" sx={{ mt: 0, pl: 3 }}>
            {others.map((o) => (
              <li key={o.id}>
                <Typography variant="body2" sx={{ wordBreak: 'break-word' }}>
                  {o.username}（{formatUnixTime(o.created_at)} に作成）
                </Typography>
              </li>
            ))}
          </Box>
          <Typography variant="body2" color="text.secondary">
            選び直しは、この鯖の管理者にしかできません。
          </Typography>
        </DialogContent>
        <DialogActions>
          <Button onClick={() => setConfirm(false)} disabled={busy}>
            やめる
          </Button>
          <Button variant="contained" color="warning" onClick={choose} disabled={busy}>
            {busy ? <CircularProgress size={20} color="inherit" /> : 'このアカウントを使う'}
          </Button>
        </DialogActions>
      </Dialog>
    </Container>
  );
};

export default AuroraChoosePage;
