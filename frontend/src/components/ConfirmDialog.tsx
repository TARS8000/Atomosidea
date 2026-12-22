import { ReactNode, useEffect, useState } from 'react';
import { Alert, Box, Button, CircularProgress, Dialog, DialogActions, DialogContent, DialogTitle, TextField, Typography } from '@mui/material';

/** 打ち込んで確かめる言葉の比べ方（全角・半角、大文字・小文字、空白と「-」の違いは問わない）。 */
export const normalizeWord = (s: string): string => s.normalize('NFKC').replace(/[\s\-‐－―ー]/g, '').toLowerCase();

/**
 * 確かめるためのダイアログ。typeWord を渡すと、その言葉を打ち込むまで実行のボタンを押せない（危ない操作用）。
 */
export const ConfirmDialog = ({
  open,
  title,
  children,
  confirmLabel,
  color = 'primary',
  busy,
  error,
  disabled,
  typeWord,
  onConfirm,
  onClose,
}: {
  open: boolean;
  title: string;
  children: ReactNode;
  confirmLabel: string;
  color?: 'primary' | 'error' | 'warning';
  busy: boolean;
  error?: string;
  disabled?: boolean;
  typeWord?: string;
  onConfirm: () => void;
  onClose: () => void;
}) => {
  const [typed, setTyped] = useState('');
  // 開き直すたびに打ち込んだ言葉を消す
  useEffect(() => {
    if (open) setTyped('');
  }, [open, typeWord]);
  const typedOk = !typeWord || normalizeWord(typed) === normalizeWord(typeWord);
  const canConfirm = !busy && !disabled && typedOk;
  return (
    <Dialog open={open} onClose={busy ? undefined : onClose} maxWidth="sm" fullWidth>
      <DialogTitle>{title}</DialogTitle>
      <DialogContent>
        {children}
        {typeWord && (
          <Box sx={{ mt: 2 }}>
            <Typography variant="body2" sx={{ mb: 1 }}>
              確かめのため、<Box component="strong" sx={{ fontFamily: 'monospace', fontSize: '1.05em' }}>{typeWord}</Box>{' '}
              と打ち込んでください。
            </Typography>
            <TextField
              value={typed}
              onChange={(e) => setTyped(e.target.value)}
              size="small"
              fullWidth
              autoComplete="off"
              placeholder={typeWord}
              inputProps={{ maxLength: 64, spellCheck: false, 'aria-label': `確かめの言葉（${typeWord}）` }}
              InputProps={{ sx: { fontFamily: 'monospace' } }}
              onKeyDown={(e) => {
                if (e.key === 'Enter' && canConfirm) onConfirm();
              }}
            />
          </Box>
        )}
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
        <Button onClick={onConfirm} variant="contained" color={color} disabled={!canConfirm}>
          {busy ? <CircularProgress size={20} color="inherit" /> : confirmLabel}
        </Button>
      </DialogActions>
    </Dialog>
  );
};

