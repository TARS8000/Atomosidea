import { useEffect, useState } from 'react';
import { Alert, Box, Checkbox, CircularProgress, FormControlLabel, Paper, Stack, Typography } from '@mui/material';
import HubIcon from '@mui/icons-material/Hub';
import {
  AURORA_SHARE_HELP,
  AURORA_SHARE_LABEL,
  AuroraShareKind,
  auroraShareApi,
  auroraShareErrorText,
  useAuroraInstalled,
} from '../api/auroraShare';

interface CheckboxProps {
  checked: boolean;
  onChange: (checked: boolean) => void;
  /** 選べない（全体公開でないなど） */
  disabled?: boolean;
  /** 選べない理由（disabled のときに補足の代わりに出す） */
  disabledReason?: string;
  /** 保存中（チェックの横に小さく回る印を出す） */
  busy?: boolean;
}

/**
 * 「ほかの鯖（Aurora-Link）にも見せる」のチェック 1 つ（見た目だけ。保存は呼び出し側）。
 * この鯖で Aurora-Link が動いているかは呼び出し側で確かめる（useAuroraInstalled）。
 */
const AuroraShareCheckbox = ({ checked, onChange, disabled, disabledReason, busy }: CheckboxProps) => (
  <Box>
    <FormControlLabel
      control={<Checkbox checked={checked} disabled={disabled || busy} onChange={(e) => onChange(e.target.checked)} />}
      label={
        <Stack direction="row" alignItems="center" spacing={1} component="span">
          <span>{AURORA_SHARE_LABEL}</span>
          {busy && <CircularProgress size={14} />}
        </Stack>
      }
    />
    <Typography variant="caption" color="text.secondary" component="p" sx={{ ml: 4, mt: -0.5 }}>
      {disabled && disabledReason ? disabledReason : AURORA_SHARE_HELP}
    </Typography>
  </Box>
);

export default AuroraShareCheckbox;

type Target = { kind: AuroraShareKind; id: string } | { teamToken: string };

interface PanelProps {
  target: Target;
  /** 詳細 API が返した今の値（aurora_share） */
  initial: boolean;
  /** 全体公開（公開チーム）か。違えば選べない */
  selectable: boolean;
  disabledReason?: string;
}

/**
 * 編集画面・チームの設定に置く「ほかの鯖に見せる」の枠（ShareLinkPanel と同じ形）。チェックを変えるとその場で保存する。
 * この鯖で Aurora-Link が動いていないときは何も出さない。
 */
export const AuroraSharePanel = ({ target, initial, selectable, disabledReason }: PanelProps) => {
  const installed = useAuroraInstalled();
  const [value, setValue] = useState(initial);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  useEffect(() => setValue(initial), [initial]);

  if (!installed) return null;

  const handleChange = async (next: boolean) => {
    const prev = value;
    setValue(next);
    setBusy(true);
    setError('');
    try {
      if ('teamToken' in target) {
        await auroraShareApi.setTeam(target.teamToken, next);
      } else {
        setValue(await auroraShareApi.set(target.kind, target.id, next));
      }
    } catch (err) {
      console.error('Failed to update aurora_share:', err);
      setValue(prev);
      setError(auroraShareErrorText(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Paper variant="outlined" sx={{ p: 2, mt: 3 }}>
      <Stack direction="row" alignItems="center" spacing={1} sx={{ mb: 1 }}>
        <HubIcon fontSize="small" />
        <Typography variant="subtitle1" fontWeight="bold">
          ほかの鯖に見せる
        </Typography>
      </Stack>
      <AuroraShareCheckbox
        checked={value && selectable}
        onChange={handleChange}
        disabled={!selectable}
        disabledReason={disabledReason}
        busy={busy}
      />
      {error && (
        <Alert severity="error" sx={{ mt: 1 }}>
          {error}
        </Alert>
      )}
    </Paper>
  );
};
