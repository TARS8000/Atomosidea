/**
 * 進み具合の表示に使う型と、文言を作る小さな関数。
 *
 * 後処理の進み具合は、各コンテンツの詳細 API（GET /api/videos/:id・/api/games/:id・/api/static-sites/:id・/api/music/:id）が
 * 処理中だけ "progress" として返す（backend/shared/progress の Progress と同じ形）。
 * 画面は stage で分岐せず label をそのまま出す。
 */

/** 詳細 API の "progress"。percent・eta_seconds・done・total は分からなければ省かれる。 */
export interface ContentProgress {
  /** 段階の機械向けの名前（例: converting / enhancing / extracting）。ログや試験用で、画面の分岐には使わない。 */
  stage: string;
  /** 画面に出す段階の説明（日本語） */
  label: string;
  /** この段階の進み具合（0〜100） */
  percent?: number;
  /** この段階が終わるまでの残り秒数の目安 */
  eta_seconds?: number;
  done?: number;
  total?: number;
  /** 最後に書かれた時刻（Unix ミリ秒） */
  updated_at?: number;
}

/**
 * 残り秒数を「あと約6分」「あと1分未満」のように丸める。
 * fine を立てると 1 分未満も「あと約20秒」のように秒で出す（送信中のバー用）。
 * 値が無い・おかしいときは空文字を返す。
 */
export function formatEta(seconds: number | null | undefined, fine = false): string {
  if (seconds == null || !Number.isFinite(seconds) || seconds < 0) return '';
  if (seconds < 60) {
    if (!fine) return 'あと1分未満';
    // 細かく出すと毎回変わって読みにくいので 5 秒刻みにする
    return `あと約${Math.max(5, Math.round(seconds / 5) * 5)}秒`;
  }
  const minutes = Math.round(seconds / 60);
  if (minutes < 60) return `あと約${minutes}分`;
  // 1 時間を超えたら 10 分刻みにする
  const rounded = Math.round(seconds / 600) * 10;
  const h = Math.floor(rounded / 60);
  const m = rounded % 60;
  return m === 0 ? `あと約${h}時間` : `あと約${h}時間${m}分`;
}

/** バイト数を「12.3 MB」のように出す（1 KB = 1024 バイト）。 */
export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return '';
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  if (bytes < 1024 * 1024 * 1024) return `${(bytes / 1024 / 1024).toFixed(1)} MB`;
  return `${(bytes / 1024 / 1024 / 1024).toFixed(2)} GB`;
}

/** 0〜100 に収めた整数の % を返す（分からなければ null）。100% は終わるまで出さないよう切り捨てる。 */
export function progressPercent(p: ContentProgress | null | undefined): number | null {
  if (!p || p.percent == null || !Number.isFinite(p.percent)) return null;
  return Math.min(100, Math.max(0, Math.floor(p.percent)));
}

/**
 * 進み具合を 1 行の文言にする。
 * 例: 「変換中 45%（あと約6分）」「スキャン待ち」
 */
export function describeProgress(p: ContentProgress): string {
  const pct = progressPercent(p);
  const eta = formatEta(p.eta_seconds);
  let text = p.label || '処理中';
  if (pct != null) text += ` ${pct}%`;
  if (eta) text += `（${eta}）`;
  return text;
}
