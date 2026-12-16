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
