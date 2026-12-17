import { useEffect } from 'react';
import { useLocation } from 'react-router-dom';
import { needsFullLoad } from '../api/auroraAppPage';

/**
 * ほかの鯖のアプリのページへ・そのページから SPA の中で移ったら、文書を読み直す（Docs/AuroraLink.md 4.13.10）。
 * 画面の CSP（frame-src）はページごとに nginx が決め、SPA の中の移動では最初に読んだ文書のものが続くため：
 * - アプリのページへ移った → そのアプリのオリジンだけを許す CSP で読み直す（ワイルドカードの frame-src のままアプリを出さない）。
 * - アプリのページから移った → この鯖の利用者のゲーム・静的サイトを許す CSP で読み直す。
 * 読み直したあとは、文書のパスと今のパスが同じなので繰り返さない。
 */
const AuroraAppDocumentGuard = () => {
  const { pathname } = useLocation();
  useEffect(() => {
    if (needsFullLoad(window.location.pathname)) window.location.reload();
  }, [pathname]);
  return null;
};

export default AuroraAppDocumentGuard;
