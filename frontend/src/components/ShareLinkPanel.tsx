import { useState } from 'react';
import axios from 'axios';
import { Alert, Box, Button, FormControlLabel, Paper, Stack, Switch, TextField, Typography } from '@mui/material';
import ContentCopyIcon from '@mui/icons-material/ContentCopy';
import RefreshIcon from '@mui/icons-material/Refresh';
import LinkIcon from '@mui/icons-material/Link';
import { ShareKind, ShareState, shareUrl, updateShare } from '../api/shareLink';
import { copyText } from '../utils/clipboard';

interface Props {
  kind: ShareKind;
  id: string;
  /** 詳細 API が返した今の状態（投稿者本人には share_token も入っている） */
  initial: ShareState;
}

/**
 * 投稿者本人だけに出す「プライベートリンク」の枠。
 * リンク限定の入り切り・共有リンクのコピー・作り直し（古いリンクを無効にする）ができる。
 */
const ShareLinkPanel = ({ kind, id, initial }: Props) => {
  const [state, setState] = useState<ShareState>(initial);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [copied, setCopied] = useState(false);

  const link = state.is_private && state.share_token ? shareUrl(kind, id, state.share_token) : '';

  const apply = async (body: { private: boolean; regenerate?: boolean }) => {
    setBusy(true);
    setError('');
    setCopied(false);
    try {
      setState(await updateShare(kind, id, body));
    } catch (err) {
      console.error('Failed to update share link:', err);
      setError(
        axios.isAxiosError(err) && err.response?.status === 404
          ? '共有の設定は投稿者本人だけが変えられます。'
          : '共有の設定を変えられませんでした。時間をおいてもう一度お試しください。',
      );
    } finally {
      setBusy(false);
    }
  };

  const handleRegenerate = () => {
    if (!window.confirm('リンクを作り直すと、今のリンクでは見られなくなります。作り直しますか？')) return;
    apply({ private: true, regenerate: true });
  };

  const handleCopy = async () => {
    setCopied(await copyText(link));
  };

  return (
    <Paper variant="outlined" sx={{ p: 2, mt: 3 }}>
      <Stack direction="row" alignItems="center" spacing={1} sx={{ mb: 1 }}>
        <LinkIcon fontSize="small" />
        <Typography variant="subtitle1" fontWeight="bold">
          プライベートリンク
        </Typography>
      </Stack>
      <FormControlLabel
        control={
          <Switch checked={state.is_private} disabled={busy} onChange={(e) => apply({ private: e.target.checked })} />
        }
        label="リンク限定にする（一覧や検索に出さず、リンクを知っている人だけが見られる）"
      />
      {link && (
        <Box sx={{ mt: 1 }}>
          <TextField
            value={link}
            fullWidth
            size="small"
            InputProps={{ readOnly: true }}
            onFocus={(e) => e.target.select()}
          />
          <Stack direction="row" spacing={1} sx={{ mt: 1 }}>
            <Button variant="contained" size="small" startIcon={<ContentCopyIcon />} onClick={handleCopy} disabled={busy}>
              {copied ? 'コピーしました' : 'リンクをコピー'}
            </Button>
            <Button variant="outlined" size="small" startIcon={<RefreshIcon />} onClick={handleRegenerate} disabled={busy}>
              リンクを作り直す
            </Button>
          </Stack>
          <Typography variant="caption" color="text.secondary" component="p" sx={{ mt: 1 }}>
            作り直すと今のリンクは使えなくなります。ただし、すでに中身（動画・ゲーム・サイト）を開いた人が作品の場所を覚えていれば、
            中身そのものは見られることがあります。
          </Typography>
        </Box>
      )}
      {error && (
        <Alert severity="error" sx={{ mt: 1 }}>
          {error}
        </Alert>
      )}
    </Paper>
  );
};

export default ShareLinkPanel;
