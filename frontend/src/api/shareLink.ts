import axios from 'axios';

/**
 * プライベートリンク（リンク限定）。backend/shared/sharelink と対になる。
 *
 * - リンク限定の作品は一覧（全体・チーム・検索・Aurora-Link）に出ず、共有リンク（?share=<トークン>）を知っている人だけが見られる。
 * - 詳細 API（GET /api/<種類>/:id）は投稿者本人にだけ share_token を返す。閲覧者はページの ?share= をそのまま API に渡す。
 * - 投稿者は PUT /api/<種類>/:id/share でリンク限定の入り切りと、リンクの作り直し（古いリンクを無効にする）ができる。
 */

export type ShareKind = 'videos' | 'games' | 'static-sites';

export interface ShareState {
  is_private: boolean;
  share_token?: string;
}

/** 共有トークンの形（backend の sharelink.tokenPattern と同じ）。形の違うものは API に渡さない。 */
const SHARE_TOKEN_PATTERN = /^[A-Za-z0-9_-]{32}$/;

/** ページの URL の ?share= から、API に渡してよい共有トークンを取り出す（無い・形が違うなら null）。 */
export const shareTokenFromSearch = (search: string): string | null => {
  const token = new URLSearchParams(search).get('share');
  return token && SHARE_TOKEN_PATTERN.test(token) ? token : null;
};

/** 詳細 API の URL。共有トークンがあれば ?share= を付ける。 */
export const detailApiUrl = (kind: ShareKind, id: string, shareToken: string | null): string => {
  const base = `/api/${kind}/${encodeURIComponent(id)}`;
  return shareToken ? `${base}?share=${encodeURIComponent(shareToken)}` : base;
};

/** 共有リンク（この鯖の作品ページの URL）。 */
export const shareUrl = (kind: ShareKind, id: string, shareToken: string): string =>
  `${window.location.origin}/${kind}/${encodeURIComponent(id)}?share=${encodeURIComponent(shareToken)}`;

/** リンク限定の入り切り・リンクの作り直し（投稿者本人だけ）。 */
export const updateShare = async (
  kind: ShareKind,
  id: string,
  body: { private: boolean; regenerate?: boolean },
): Promise<ShareState> => {
  const res = await axios.put<ShareState>(`/api/${kind}/${encodeURIComponent(id)}/share`, body);
  return res.data;
};
