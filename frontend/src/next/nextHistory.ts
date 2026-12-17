/**
 * 履歴の項目に Next.js の「ルートの木」を残さない。
 *
 * Next.js（App Router）は history.pushState / replaceState を差し替えて、どの項目にも __NA と
 * __PRIVATE_NEXTJS_INTERNALS_TREE（文書を開いたときの URL の app/[[...slug]] の slug 入りの木）を書く。
 * 戻る・進むでは、その木で自分の状態を戻そうとする（node_modules/next/dist/client/components/app-router.js の
 * handlePopState → restore）。同じ文書の中で書いた木なら手元のキャッシュに当たるが、F5・外のサイトから戻ったとき・
 * AuroraAppDocumentGuard の reload など、文書を読み直したあとに前の文書が書いた項目へ戻ると、木が手元に無いので
 * サーバーへ ?_rsc= を取りに行く。そのうえで react-router の state（usr・key・idx）を消して書き直し、取りに行けなければ
 * 文書ごと読み直す。旧 SPA ではどれも起きなかった。
 *
 * 画面は react-router が描き、Next.js のページは何も描かない（app/[[...slug]]/page.tsx は null）ので、Next.js の木は
 * いつも「今の文書の木」でかまわない。木が無い項目では Next.js は今の木で戻す（restore-reducer）ので、
 * - 書くとき：Next.js の差し替えより内側で history の書き込みを包み、木を外す（__NA は残す。消すと Next.js は reload する）。
 * - 戻るとき：前の版の文書が書いた項目に木が残っていても、popstate を Next.js より先に（capture で）受けて外す。
 *   react-router は event.state でなく window.history.state を読むので影響しない。
 *
 * Next.js の内部の名前に頼るので、next を上げたら「F5 → 戻る」「外へ出る → 戻る ×2」で ?_rsc= が出ないこと、
 * react-router の history.state（usr・key・idx）が残ることを確かめる（Docs/Frontend.md）。
 * Next.js が history を差し替えるのは AppRouter の useEffect の中なので、それより先（このモジュールを読んだとき）に入れる。
 */

const NEXT_TREE = '__PRIVATE_NEXTJS_INTERNALS_TREE';

const withoutTree = (data: unknown): unknown => {
  if (data === null || typeof data !== 'object' || !(NEXT_TREE in data)) return data;
  const rest: Record<string, unknown> = { ...(data as Record<string, unknown>) };
  delete rest[NEXT_TREE];
  return rest;
};

let installed = false;

export const installNextHistoryGuard = (): void => {
  if (installed || typeof window === 'undefined') return;
  installed = true;
  const { history } = window;

  const originalPushState = history.pushState.bind(history);
  const originalReplaceState = history.replaceState.bind(history);
  history.pushState = function pushState(data: unknown, unused: string, url?: string | URL | null) {
    return originalPushState(withoutTree(data), unused, url);
  };
  history.replaceState = function replaceState(data: unknown, unused: string, url?: string | URL | null) {
    return originalReplaceState(withoutTree(data), unused, url);
  };

  // 読み直す前の文書が今の項目に書いた木も外す（ハイドレーションの前に押された戻るでも Next.js はここを読む）
  if (history.state !== null && typeof history.state === 'object' && NEXT_TREE in history.state) {
    originalReplaceState(withoutTree(history.state), '');
  }

  window.addEventListener(
    'popstate',
    (event) => {
      const state: unknown = event.state;
      if (state !== null && typeof state === 'object' && NEXT_TREE in state) {
        Object.defineProperty(event, 'state', { value: withoutTree(state), configurable: true });
      }
    },
    true,
  );
};
