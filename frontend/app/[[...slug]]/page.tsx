import type { Metadata } from 'next';
import { notFound } from 'next/navigation';
import { workPageMetadata, type WorkKind } from '../../src/next/ogpFetch';

/**
 * どの URL もこの 1 つのルートで受ける（Next.js の「Vite からの移行」と同じ形）。
 * 画面の中身は layout の ClientRoot が描く旧 SPA（src/App.tsx の react-router）がブラウザで決めるので、ここは何も描かない。
 * サーバーがするのは、作品のページの OGP（generateMetadata）だけ。
 *
 * react-router と同じく、URL の大文字・小文字は区別せず、末尾の / も受ける（next.config.ts の skipTrailingSlashRedirect）。
 * HTTP の状態は旧 SPA（nginx の try_files で何でも index.html）と同じく、どの URL も 200。
 */

/** 作品のページ（App.tsx の /videos/:id・/games/:id・/static-sites/:id・/music/:id）だけ OGP を作品のものにする。 */
const WORK_PAGES: Record<string, WorkKind> = {
  videos: 'video',
  games: 'game',
  'static-sites': 'staticSite',
  music: 'music',
};

export async function generateMetadata({ params }: { params: Promise<{ slug?: string[] }> }): Promise<Metadata> {
  const { slug = [] } = await params;
  // 末尾の / で空の部分ができることがあるので除く
  const parts = slug.filter((s) => s !== '');
  if (parts.length !== 2) return {};
  // ID 鯖（作品を置かない鯖。compose.id.yml の SITE_ROLE=id）は作品の API を読まない（Docs/AuroraLoginIdServer.md 11 章の L-1-6）
  if (process.env.SITE_ROLE === 'id') return {};
  const kind = WORK_PAGES[parts[0].toLowerCase()];
  if (!kind) return {};
  return workPageMetadata(kind, parts[1]);
}

export default async function Page({ params }: { params: Promise<{ slug?: string[] }> }) {
  const { slug = [] } = await params;
  // Next.js のファイル（/_next/...）に無い名前は 404（画面の HTML を返さない。旧 SPA には /_next は無かった）
  if (slug[0] === '_next') notFound();
  return null;
}
