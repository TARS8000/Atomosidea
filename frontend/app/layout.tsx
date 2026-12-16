import type { Metadata, Viewport } from 'next';
import type { ReactNode } from 'react';
import ClientRoot from '../src/next/ClientRoot';
import { siteMetadata } from '../src/next/ogp';
import '../src/index.css';

/**
 * すべてのページの外側（旧 index.html）。<html lang>・<title>・viewport は旧 index.html と同じ値にしている。
 * 本文は ClientRoot がブラウザだけで描く（旧 SPA の src/App.tsx。理由は src/next/ClientRoot.tsx）。サーバーが作るのは <head> だけ。
 */
export const metadata: Metadata = siteMetadata();

/**
 * HTML は依頼のたびに作る（事前に作らない）。
 * - 事前に作ると Next.js は HTML に Cache-Control: s-maxage=31536000 を付ける。前に Cloudflare などを置くと、
 *   入れ替えたあとも古い HTML（古い JS の名前）が 1 年残ってしまう。旧 SPA の index.html もキャッシュさせていなかった。
 * - og:url などの絶対 URL の元（APP_URL）は、ビルドのときでなく動かすときの値を使いたい。
 * 作るのは <head> だけなので軽い。
 */
export const dynamic = 'force-dynamic';

export const viewport: Viewport = {
  width: 'device-width',
  initialScale: 1,
};

export default function RootLayout({ children }: { children: ReactNode }) {
  return (
    <html lang="en">
      <body>
        <ClientRoot />
        {/* ページ（app/[[...slug]]/page.tsx）は何も描かない。OGP のためにある */}
        {children}
      </body>
    </html>
  );
}
