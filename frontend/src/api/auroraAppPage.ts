import { AuroraAppKind, appKindPath } from './aurora';

/**
 * ほかの鯖のアプリを埋め込むページ（/aurora/<ノード ID>/games/<ID>・/aurora/<ノード ID>/sites/<ID>）と、この文書の CSP
 * （Docs/AuroraLink.md 4.13.9・4.13.10）。
 *
 * nginx は、このページを「はじめから読んだ」ときだけ、CSP の frame-src をそのアプリのオリジン 1 つにする（ほかのページは
 * この鯖の利用者のゲーム・静的サイト（*.<host>）を許す）。CSP は最初に読んだ文書のものが SPA の中の移動のあいだも続くので、
 * - アプリの枠は、この文書をちょうどそのページの URL で読んだときだけ出す（appFrameAllowed）。
 * - アプリのページへ・アプリのページから SPA の中で移ったら、読み直す（needsFullLoad。AuroraAppDocumentGuard が使う）。
 * nginx の map（frontend/nginx/aurora-apps.conf の $aurora_app_page_label）と同じ形。%xx・大文字などの別の書き方は合わない。
 */
const APP_PAGE_RE = /^\/aurora\/([a-z2-7]{32})\/(games|sites)\/([a-z0-9]{10})\/?$/;

// この文書を読んだときのパス（nginx が CSP を決めた依頼の URL。SPA の中の移動や replaceState では変わらない）。
// このモジュールが評価されるのは文書を読んでから少しあと（Next.js の束のあと）なので、その間に戻る・進むがあっても
// ずれないよう、今の location でなく文書の navigation の記録から取る
const documentPath = (() => {
  const nav = performance.getEntriesByType?.('navigation')[0] as PerformanceNavigationTiming | undefined;
  try {
    return new URL(nav?.name || window.location.href).pathname;
  } catch {
    return window.location.pathname;
  }
})();

export const isAppPagePath = (pathname: string): boolean => APP_PAGE_RE.test(pathname);

/** 今の pathname に SPA の中で移ってきたので、文書を読み直さないと CSP が合わないか。 */
export const needsFullLoad = (pathname: string): boolean =>
  pathname !== documentPath && (isAppPagePath(pathname) || isAppPagePath(documentPath));

/** この画面が枠の中で開かれているか（この鯖の画面はどこの枠にも入れない。frame-ancestors 'none' と同じ守り）。 */
export const isFramed = (): boolean => {
  try {
    return window.self !== window.top;
  } catch {
    return true;
  }
};

/**
 * アプリ（kind・node・id）の枠を出してよいか：枠の中でなく、この文書をちょうどそのアプリのページの URL で読んでいて
 * （nginx がそのアプリのオリジンだけを frame-src にした CSP）、今もそのページにいる。
 */
export const appFrameAllowed = (kind: AuroraAppKind, node: string, id: string): boolean => {
  if (isFramed()) return false;
  const p = window.location.pathname;
  const m = APP_PAGE_RE.exec(p);
  return !!m && p === documentPath && m[1] === node && m[2] === appKindPath(kind) && m[3] === id;
};
