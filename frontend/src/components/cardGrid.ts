/**
 * 作品カードの一覧の並べ方（トップ・マイページ・チーム・Aurora で共通）。
 * 1 枚 240px 以上を保ちながら、入るだけ列を増やす（スマホ 1 列〜PC 4 列）。子は 1 枚ずつのカード（を包む要素）。
 */
export const CARD_GRID_SX = {
  display: 'grid',
  gridTemplateColumns: 'repeat(auto-fill, minmax(min(100%, 240px), 1fr))',
  gap: 3,
} as const;
