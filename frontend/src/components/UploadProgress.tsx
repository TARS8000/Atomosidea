import { useCallback, useRef, useState } from 'react';
import type { AxiosProgressEvent } from 'axios';
import { Box, LinearProgress, Typography } from '@mui/material';
import { formatBytes, formatEta } from '../api/progress';

/** 送信の進み具合（画面に出す値）。 */
export interface UploadProgressState {
  /** 送り終えたバイト数（減らない） */
  loaded: number;
  /** 全体のバイト数 */
  total: number;
  /** 残り秒数の目安（速さがまだ分からなければ null） */
  etaSeconds: number | null;
}

/** 速さを測る範囲（ミリ秒）。直近この間に送れた量から速さを出す。 */
const RATE_WINDOW_MS = 8000;
/** 残り時間を出し始めるまでに要る測定時間（ミリ秒）。始まってすぐは速さがぶれるので出さない。 */
const MIN_RATE_SPAN_MS = 1500;
/** 画面を書き換える間隔（ミリ秒）。onUploadProgress は細かく呼ばれるので間引く。 */
const EMIT_INTERVAL_MS = 250;

interface Tracker {
  loaded: number;
  total: number;
  samples: { t: number; loaded: number }[];
  lastEmit: number;
}

/**
 * 送信の進み具合を数える hook。
 *
 * - start(total) で始め、report(loaded, total) で送り終えた量を渡す。reset() で消す。
 * - 送り終えた量は減らさない。分割アップロードで 1 つの部分を送り直すと axios の loaded は部分の頭に戻るが、
 *   表示の % は戻さず、送り直しが前の位置に追いつくまで止まって見えるだけにする。
 * - 残り時間は直近 8 秒の速さから出す（送り直しで止まっている間は速さが落ち、残り時間が延びる）。
 */
export function useUploadProgress() {
  const [progress, setProgress] = useState<UploadProgressState | null>(null);
  const trackerRef = useRef<Tracker | null>(null);

  const start = useCallback((total: number) => {
    const now = performance.now();
    trackerRef.current = { loaded: 0, total, samples: [{ t: now, loaded: 0 }], lastEmit: now };
    setProgress({ loaded: 0, total, etaSeconds: null });
  }, []);

  const report = useCallback((loaded: number, total: number) => {
    const tr = trackerRef.current;
    if (!tr) return;
    const now = performance.now();
    if (total > 0) tr.total = total;
    tr.loaded = Math.min(tr.total, Math.max(tr.loaded, loaded));

    tr.samples.push({ t: now, loaded: tr.loaded });
    // 測定範囲より古い点を捨てる（ただし速さを出すため少なくとも 1 点は範囲の外に残す）
    while (tr.samples.length > 2 && now - tr.samples[1].t > RATE_WINDOW_MS) {
      tr.samples.shift();
    }

    const done = tr.loaded >= tr.total;
    if (!done && now - tr.lastEmit < EMIT_INTERVAL_MS) return;
    tr.lastEmit = now;

    let etaSeconds: number | null = null;
    const first = tr.samples[0];
    const span = now - first.t;
    if (!done && span >= MIN_RATE_SPAN_MS) {
      const rate = (tr.loaded - first.loaded) / (span / 1000); // バイト/秒
      if (rate > 0) etaSeconds = (tr.total - tr.loaded) / rate;
    }
    setProgress({ loaded: tr.loaded, total: tr.total, etaSeconds });
  }, []);

  const reset = useCallback(() => {
    trackerRef.current = null;
    setProgress(null);
  }, []);

  /**
   * axios の onUploadProgress にそのまま渡せる形。
   * offset はこの送信より前に送った分、partSize はこの送信で数える量（省くと全体の残り）。
   * multipart は枠の分だけ e.total が大きいので、e.loaded / e.total の割合を partSize に掛けて数える。
   */
  const axiosHandler = useCallback(
    (offset = 0, partSize?: number) => (e: AxiosProgressEvent) => {
      const tr = trackerRef.current;
      if (!tr) return;
      const size = partSize ?? Math.max(0, tr.total - offset);
      const ratio = e.total ? Math.min(1, e.loaded / e.total) : 1;
      report(offset + ratio * size, tr.total);
    },
    [report],
  );

  return { progress, start, report, reset, axiosHandler };
}

interface UploadProgressProps {
  progress: UploadProgressState | null;
  /** 先頭の文言（既定は「アップロード中」） */
  label?: string;
  /** 送り終えたあと、サーバーの応答を待つ間に出す文言 */
  waitingLabel?: string;
}

/**
 * 送信中のバー。「アップロード中 45%（12.3 MB / 27.0 MB・あと約20秒）」のように出す。
 * 送り終えたら（サーバーが受け取って処理している間）不確定のバーにする。
 */
const UploadProgress = ({ progress, label = 'アップロード中', waitingLabel = '送信しました。サーバーの応答を待っています…' }: UploadProgressProps) => {
  if (!progress) return null;
  const { loaded, total, etaSeconds } = progress;
  const done = total > 0 && loaded >= total;
  // 100% は送り終えるまで出さない
  const pct = total > 0 ? Math.min(done ? 100 : 99, Math.floor((loaded * 100) / total)) : 0;

  let text: string;
  if (done) {
    text = waitingLabel;
  } else {
    const details = [`${formatBytes(loaded)} / ${formatBytes(total)}`];
    const eta = formatEta(etaSeconds, true);
    if (eta) details.push(eta);
    text = `${label} ${pct}%（${details.join('・')}）`;
  }

  return (
    <Box sx={{ width: '100%', my: 2 }} role="status" aria-live="polite">
      {done ? (
        <LinearProgress />
      ) : (
        <LinearProgress variant="determinate" value={pct} aria-label={label} />
      )}
      <Typography variant="body2" color="text.secondary" align="center" sx={{ mt: 0.5 }}>
        {text}
      </Typography>
    </Box>
  );
};

export default UploadProgress;
