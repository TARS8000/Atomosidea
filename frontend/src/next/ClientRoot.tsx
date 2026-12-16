'use client';

/**
 * 画面の中身はブラウザだけで描く（旧 Vite の SPA と同じ）。サーバー（Next.js）が作るのは <head>（OGP など）だけ。
 *
 * ここで描くのは旧 SPA の src/App.tsx そのもの（テーマ・react-router の BrowserRouter・認証・ヘッダー・各ページ）。
 * ページを移るのは今までどおり react-router（history.pushState）で、Next.js のサーバーには依頼しない。
 * Next.js は pushState / replaceState / popstate を見て自分の状態を合わせる（react-router の履歴の状態は残す）。
 *
 * ブラウザだけで描く理由：
 * - ログインの状態は localStorage のトークンで持つ（src/api/session.ts）。サーバーでは誰が見ているか分からない。
 * - ページや部品には、読み込んだ時点で window を見るものがある（例：src/api/auroraAppPage.ts の「文書を読んだときのパス」。
 *   この束は文書を読んだ直後に 1 回だけ評価されるので、旧 SPA と同じ値になる）。
 * - MUI（emotion）のスタイルも旧 SPA と同じくブラウザで <head> の末尾に入るので、見た目が変わらない。
 *
 * ssr: false の dynamic import が読み込まれるまで本文は空（旧 SPA の空の <div id="root"> と同じ）。
 */
import dynamic from 'next/dynamic';

const App = dynamic(() => import('../App'), { ssr: false });

export default function ClientRoot() {
  return <App />;
}
