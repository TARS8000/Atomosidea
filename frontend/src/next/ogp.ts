import type { Metadata } from 'next';

/**
 * <head> のメタデータ（OGP）。サーバー（Next.js）だけで使う。
 * サイト全体の既定。作品ごとの OGP は各 page.tsx の generateMetadata が作る。
 */
export const SITE_NAME = 'Atmosidea';

/** og:url・og:image を絶対 URL にするための元（APP_URL。無ければ相対のまま）。 */
export const appUrl = (): URL | undefined => {
  const raw = process.env.APP_URL;
  if (!raw) return undefined;
  try {
    const u = new URL(raw);
    if (u.protocol !== 'http:' && u.protocol !== 'https:') return undefined;
    return u;
  } catch {
    return undefined;
  }
};

export const siteMetadata = (): Metadata => ({
  metadataBase: appUrl(),
  title: SITE_NAME,
  openGraph: {
    siteName: SITE_NAME,
    title: SITE_NAME,
    type: 'website',
  },
  twitter: {
    card: 'summary',
    title: SITE_NAME,
  },
});

/** 制御文字（C0・DEL・C1）と、表示を乱す書式文字（双方向の制御・ゼロ幅など）。 */
// eslint-disable-next-line no-control-regex
const UNSAFE_CHARS = /[\u0000-\u001F\u007F-\u009F\u00AD\u061C\u180E\u200B-\u200F\u202A-\u202E\u2060-\u206F\uFEFF\uFFF9-\uFFFB]/g;
/** 対になっていないサロゲート（壊れた文字）。 */
const LONE_SURROGATE = /[\uD800-\uDBFF](?![\uDC00-\uDFFF])|(?<![\uD800-\uDBFF])[\uDC00-\uDFFF]/g;

/**
 * OGP に入れる文字列を整える。制御文字などを空白にして空白をまとめ、max 文字（コードポイント）で切る。
 * エスケープ（< > & "）は Next.js の metadata がする。
 */
export const cleanOgpText = (raw: string, max: number): string => {
  const s = raw.replace(LONE_SURROGATE, '').replace(UNSAFE_CHARS, ' ').replace(/\s+/g, ' ').trim();
  const chars = Array.from(s);
  if (chars.length <= max) return s;
  return `${chars.slice(0, max - 1).join('').trimEnd()}…`;
};

/** 作品ページの og:type（動画は video.other、音楽は music.song、ゲーム・静的サイトは website）。 */
export type WorkOgType = 'website' | 'video.other' | 'music.song';

const OGP_TITLE_MAX = 100;
const OGP_DESCRIPTION_MAX = 200;

/**
 * 作品ページ（動画・ゲーム・静的サイト・音楽）の OGP。<title> はサイト全体の既定（'Atmosidea'）のまま変えず、
 * og:title・twitter:title だけを作品名にする。
 * og:url・og:image は APP_URL があるときだけ絶対 URL で出す（無ければ出さない）。
 * @param path ページのパス（例 /videos/<ID>。ID は形を確かめたもの）
 * @param thumbnailPath サムネイルのパス（/videos/thumbnails/...・/api/music/<ID>/cover/... など。形を確かめたもの。無ければ null）
 */
export const workMetadata = (work: {
  title: string;
  description: string;
  thumbnailPath: string | null;
  path: string;
  ogType: WorkOgType;
}): Metadata => {
  const base = appUrl();
  const title = cleanOgpText(work.title, OGP_TITLE_MAX) || SITE_NAME;
  const description = cleanOgpText(work.description, OGP_DESCRIPTION_MAX) || undefined;
  const url = base ? new URL(work.path, base) : undefined;
  const image = base && work.thumbnailPath ? new URL(work.thumbnailPath, base) : undefined;
  return {
    metadataBase: base,
    openGraph: {
      siteName: SITE_NAME,
      title,
      description,
      url,
      type: work.ogType,
      images: image ? [{ url: image, alt: title }] : undefined,
    },
    twitter: {
      card: image ? 'summary_large_image' : 'summary',
      title,
      description,
      images: image ? [{ url: image, alt: title }] : undefined,
    },
  };
};
