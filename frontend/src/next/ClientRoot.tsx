'use client';

/**
 * 画面の中身はブラウザだけで描く（旧 Vite の SPA と同じ）。サーバー（Next.js）が作るのは <head>（OGP など）だけ。
 *
 * ここで描くのは旧 SPA の src/App.tsx そのもの（テーマ・react-router の BrowserRouter・認証・ヘッダー・各ページ）。
 * ページを移るのも戻る・進むも今までどおり react-router（history.pushState と popstate）で、Next.js のサーバーには依頼しない。
 * Next.js は pushState / replaceState / popstate を見て自分の状態を合わせる（react-router の履歴の状態は残す）。
 * 履歴の項目には Next.js の木を残さない（./nextHistory.ts。文書を読み直したあとの戻る・進むで ?_rsc= を取りに行かせない）。
 *
 * ブラウザだけで描く理由：
 * - ログインの状態は localStorage のトークンで持つ（src/api/session.ts）。サーバーでは誰が見ているか分からない。
 * - ページや部品には、読み込んだ時点で window を見るものがある（例：src/api/auroraAppPage.ts の「文書を読んだときのパス」）。
 * - MUI（emotion）のスタイルも旧 SPA と同じくブラウザで <head> の末尾に入るので、見た目が変わらない。
 *
 * App の束は、このファイルをブラウザで評価したとき（ハイドレーションの前）に読み始め、マウントしたあとに描く。
 * next/dynamic（ssr: false）は Suspense を通るので、React が fallback を最低 300ms 出し続け、旧より描くのが遅れる。
 * 読み込むまで本文は空（旧 SPA の空の <div id="root"> と同じ）。サーバーとハイドレーションの最初の描画はどちらも null。
 */
import { useEffect, useState, type ComponentType } from 'react';
import { installNextHistoryGuard } from './nextHistory';
import { takeContinueAtEntry } from '../api/idLoginFlow';

let appModule: Promise<{ default: ComponentType }> | null = null;
if (typeof window !== 'undefined') {
  // ID 鯖の /aurora/continue#h=...：ログインの読み込み（期限切れならログイン画面へ移す）より前に、行きの値を覚えて URL から消す
  // （Docs/AuroraLoginIdServer.md 1.5.1）
  takeContinueAtEntry();
  installNextHistoryGuard();
  appModule = import('../App');
}

export default function ClientRoot() {
  const [App, setApp] = useState<ComponentType | null>(null);
  useEffect(() => {
    let live = true;
    void appModule?.then((m) => {
      if (live) setApp(() => m.default);
    });
    return () => {
      live = false;
    };
  }, []);
  return App ? <App /> : null;
}
