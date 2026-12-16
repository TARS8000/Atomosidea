'use client';

/**
 * 画面の中身はブラウザだけで描く（旧 Vite の SPA と同じ）。サーバー（Next.js）が作るのは <head>（OGP など）だけ。
 *
 * 理由：
 * - ログインの状態は localStorage のトークンで持つ（src/api/session.ts）。サーバーでは誰が見ているか分からないので、
 *   サーバーで本文を描いても、ブラウザで描き直したときに中身が食い違う（画面のちらつき・見た目の変化になる）。
 * - ページや部品には、読み込んだ時点で window・localStorage を見るものがある（例：src/api/auroraAppPage.ts の
 *   「文書を読んだときのパス」）。サーバーで評価すると落ちるか、意味が変わる。
 * - MUI（emotion）のスタイルも、旧 SPA と同じくブラウザで <head> の末尾に入る。入る順番が変わらないので見た目も変わらない。
 *
 * ssr: false の dynamic import は、Shell とページ全部を 1 つの束としてブラウザで読み込む。束が読み込まれるまで本文は
 * 空（旧 SPA の空の <div id="root"> と同じ）。
 */
import dynamic from 'next/dynamic';
import type { ReactNode } from 'react';

const Shell = dynamic(() => import('./Shell'), { ssr: false });

export default function ClientRoot({ children }: { children: ReactNode }) {
  return <Shell>{children}</Shell>;
}
