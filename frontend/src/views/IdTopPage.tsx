import { useCallback, useEffect, useState } from 'react';
import { Alert, Box, Button, Chip, CircularProgress, Container, List, ListItem, ListItemText, Paper, Stack, Typography } from '@mui/material';
import OpenInNewIcon from '@mui/icons-material/OpenInNew';
import { AuroraSite, auroraLoginApi, loginErrorText } from '../api/auroraLogin';
import { AuroraLoginApprovePanel } from './AuroraLoginApprovePage';
import { AuroraGrantsSection } from './SecuritySettingsPage';
import { useAuth } from '../context/AuthContext';

/**
 * ID 鯖のトップ（ログインのあと。Docs/AuroraLoginIdServer.md 1.4）。
 * 「コードを入れる」「作品鯖の一覧（ログイン共有がオンの相手。開くリンク）」「許可した鯖の一覧」の 3 つだけ。
 * 作品鯖のログイン画面に出たコードを、ここですぐ入れられる（コードを URL に入れて開く近道は入れない。決めたこと 5）。
 */

/** 作品鯖の一覧。開くと、その鯖のログイン画面で「ID 鯖でログイン」を押してもらう。 */
const SitesSection = () => {
  const [sites, setSites] = useState<AuroraSite[] | null>(null);
  const [unavailable, setUnavailable] = useState(false);
  const [error, setError] = useState('');

  const load = useCallback(async () => {
    setError('');
    try {
      const r = await auroraLoginApi.sites();
      setSites(r.sites);
      setUnavailable(!!r.unavailable);
    } catch (err) {
      setError(loginErrorText(err, '読み込めませんでした。'));
    }
  }, []);
  useEffect(() => {
    load();
  }, [load]);

  return (
    <Box>
      <Typography variant="h6" component="h2" gutterBottom>作品鯖</Typography>
      <Typography variant="body2" color="text.secondary" gutterBottom>
        この ID 鯖のアカウントで入れる鯖です。開いて「ID 鯖でログイン」を押すとコードが出るので、上の欄に入れてください。
      </Typography>
      {sites === null && !error && <CircularProgress size={20} />}
      {unavailable && <Alert severity="warning" sx={{ mt: 1 }}>いまは一覧を読めません。しばらくしてから開き直してください。</Alert>}
      {sites && sites.length === 0 && !unavailable && (
        <Typography variant="body2" color="text.secondary">まだつながっている作品鯖がありません。</Typography>
      )}
      {sites && sites.length > 0 && (
        <List dense disablePadding>
          {sites.map((s) => (
            <ListItem
              key={s.node_id}
              disableGutters
              secondaryAction={
                s.url ? (
                  <Button
                    size="small"
                    variant="outlined"
                    href={s.url}
                    target="_blank"
                    rel="noopener noreferrer"
                    endIcon={<OpenInNewIcon fontSize="small" />}
                    aria-label={`${s.name || s.node_id_display} を開く`}
                  >
                    開く
                  </Button>
                ) : undefined
              }
            >
              <ListItemText
                primary={
                  <Stack direction="row" spacing={1} alignItems="center" sx={{ minWidth: 0 }}>
                    <Typography component="span" sx={{ wordBreak: 'break-word' }}>{s.name || '(名前なし)'}</Typography>
                    {!s.online && <Chip size="small" label="つながっていない" />}
                  </Stack>
                }
                secondary={
                  <Box component="span" sx={{ display: 'block', fontFamily: 'monospace', fontSize: '0.75rem', wordBreak: 'break-all' }}>
                    {s.url || s.node_id_display}
                  </Box>
                }
                sx={{ pr: s.url ? 10 : 0 }}
              />
            </ListItem>
          ))}
        </List>
      )}
      {error && <Alert severity="error" sx={{ mt: 1 }}>{error}</Alert>}
    </Box>
  );
};

const IdTopPage = () => {
  const { user } = useAuth();
  // 許可・拒否が決まったら、許可した鯖の一覧を読み直す
  const [grantsKey, setGrantsKey] = useState(0);
  const canApprove = !!user?.auroraCanApprove;

  return (
    <Container maxWidth="sm" sx={{ py: { xs: 2, sm: 4 } }}>
      <Stack spacing={3}>
        <Box>
          <AuroraLoginApprovePanel embedded onDecided={() => setGrantsKey((k) => k + 1)} />
        </Box>
        <Paper sx={{ p: { xs: 2, sm: 3 } }}>
          <SitesSection />
        </Paper>
        {canApprove && (
          <Paper sx={{ p: { xs: 2, sm: 3 } }}>
            <AuroraGrantsSection reloadKey={grantsKey} />
          </Paper>
        )}
      </Stack>
    </Container>
  );
};

export default IdTopPage;
