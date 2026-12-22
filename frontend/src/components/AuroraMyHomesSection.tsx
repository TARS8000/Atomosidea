import { useEffect, useState } from 'react';
import { Alert, Box, Chip, CircularProgress, List, ListItem, ListItemText, Typography } from '@mui/material';
import { AuroraMyHome, auroraLoginApi } from '../api/auroraLogin';

/**
 * ほかの鯖のアカウント（共通ログインで入ったアカウント。鯖B）のホーム（Docs/AuroraLoginMultiHome.md 3.7）。
 * 「このアカウントのホーム：鯖A（いま入っている）・鯖C」と、ホームごとの最後に入った日。外れたホームと、まだ入ってきていないホームも出す。
 */

const NOTE_TEXT: Record<string, string> = {
  gone: 'その鯖でアカウントが消されました',
  revoked: 'その鯖で止められました',
  moved: 'その鯖から引っ越しました',
};

const STATE_TEXT: Record<string, string> = {
  left: '外れた',
  cut: 'この鯖の管理者が外した',
};

const dayText = (unix?: number) =>
  unix ? new Date(unix * 1000).toLocaleDateString('ja-JP', { year: 'numeric', month: 'numeric', day: 'numeric' }) : '';

export const AuroraMyHomesSection = ({ fallbackName }: { fallbackName: string }) => {
  const [homes, setHomes] = useState<AuroraMyHome[] | null>(null);
  const [pending, setPending] = useState<{ name: string; node_id_display: string }[]>([]);
  const [error, setError] = useState('');

  useEffect(() => {
    auroraLoginApi
      .myHomes()
      .then((r) => {
        setHomes(r.homes);
        setPending(r.pending);
      })
      .catch(() => setError('ホームを読み込めませんでした。'));
  }, []);

  const current = homes?.find((h) => h.current);
  const okCount = homes?.filter((h) => h.state === 'ok').length ?? 0;
  return (
    <Box>
      <Typography variant="h6" gutterBottom>
        ホーム
      </Typography>
      <Typography variant="body2" color="text.secondary">
        このアカウントは「{current?.name || fallbackName}」のアカウントで入っています。パスワードと二段階認証は、ホームの鯖で変えてください。
      </Typography>
      {error && (
        <Alert severity="error" sx={{ mt: 1 }}>
          {error}
        </Alert>
      )}
      {!homes && !error && <CircularProgress size={20} sx={{ mt: 1 }} />}
      {homes && homes.length > 1 && (
        <>
          <Typography variant="body2" sx={{ mt: 1 }}>
            {okCount >= 2
              ? 'このアカウントには、次のどちらの鯖からでも入れます。パスワードの変更やログアウトは、鯖ごとに効きます。'
              : 'このアカウントのホームです。'}
          </Typography>
          <List dense disablePadding sx={{ mt: 0.5 }}>
            {homes.map((h) => (
              <ListItem key={h.node_id_display} disableGutters sx={{ alignItems: 'flex-start' }}>
                <ListItemText
                  primary={
                    <Box component="span" sx={{ display: 'flex', flexWrap: 'wrap', alignItems: 'center', gap: 0.75 }}>
                      <span>{h.name}</span>
                      {h.current && <Chip size="small" color="primary" variant="outlined" label="いま入っている" />}
                      {h.state !== 'ok' && <Chip size="small" label={STATE_TEXT[h.state] ?? h.state} />}
                    </Box>
                  }
                  secondary={
                    <>
                      <Box component="span" sx={{ display: 'block', fontFamily: 'monospace', fontSize: '0.75rem', wordBreak: 'break-all' }}>
                        {h.node_id_display}
                      </Box>
                      {h.last_login_at ? `最後に入った日：${dayText(h.last_login_at)}` : 'まだここから入っていません'}
                      {h.note && NOTE_TEXT[h.note] ? `（${NOTE_TEXT[h.note]}）` : ''}
                    </>
                  }
                />
              </ListItem>
            ))}
          </List>
        </>
      )}
      {pending.length > 0 && (
        <Typography variant="body2" color="text.secondary" sx={{ mt: 1 }}>
          {pending.map((p) => `「${p.name}」`).join('・')}
          も、このアカウントのホームとして知らされていますが、まだその鯖から入ってきていません（その鯖から入ると、ここに加わります）。
        </Typography>
      )}
    </Box>
  );
};
