import { Box, CircularProgress, LinearProgress, Typography } from '@mui/material';
import { ContentProgress, describeProgress, progressPercent } from '../api/progress';

interface ProcessingProgressProps {
  /** 詳細 API の progress（無ければ fallback の表示になる） */
  progress?: ContentProgress | null;
  /** progress が無いときに出す文言（今の status・processing_details から作ったもの） */
  fallback: string;
  /** 下に小さく出す補足（「しばらくお待ちください」など） */
  hint?: string;
  /** フォームの中などに小さく出すとき */
  dense?: boolean;
}

/**
 * アップロード後の処理（スキャン・変換・展開など）の進み具合。
 * - progress に percent があれば「変換中 45%（あと約6分）」と % のバー
 * - percent が無ければ label と不確定のバー
 * - progress 自体が無ければ（古いサーバー・Redis に無いなど）今までどおりくるくると fallback の文言
 */
const ProcessingProgress = ({ progress, fallback, hint = 'しばらくお待ちください。', dense = false }: ProcessingProgressProps) => {
  const textVariant = dense ? 'body2' : 'h6';
  if (!progress) {
    return (
      <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'center', textAlign: 'center', mt: dense ? 1 : 4 }} role="status" aria-live="polite">
        <CircularProgress size={dense ? 20 : 40} />
        <Typography variant={textVariant} sx={{ mt: dense ? 1 : 2 }}>{fallback}</Typography>
        {hint && <Typography variant="body2" color="text.secondary">{hint}</Typography>}
      </Box>
    );
  }

  const pct = progressPercent(progress);
  return (
    <Box sx={{ width: '100%', maxWidth: 560, mx: 'auto', mt: dense ? 1 : 4, textAlign: 'center' }} role="status" aria-live="polite">
      <Typography variant={textVariant} sx={{ mb: 1 }}>{describeProgress(progress)}</Typography>
      {pct != null ? (
        <LinearProgress variant="determinate" value={pct} aria-label={progress.label} sx={{ height: dense ? 4 : 8, borderRadius: 4 }} />
      ) : (
        <LinearProgress aria-label={progress.label} sx={{ height: dense ? 4 : 8, borderRadius: 4 }} />
      )}
      {hint && <Typography variant="body2" color="text.secondary" sx={{ mt: 1 }}>{hint}</Typography>}
    </Box>
  );
};

export default ProcessingProgress;
