import type { NextConfig } from 'next';

/**
 * Next.js の設定。
 * - output: 'standalone'：Docker では .next/standalone の server.js だけを Node で動かす（frontend/Dockerfile の web）。
 *   画面の前には今までどおり nginx（frontend/nginx.conf）が立ち、CSP・回数制限・/api の中継はそちらが受け持つ。
 * - 使わない機能は切る：画像の最適化（/_next/image。過去に SSRF・RCE の CVE が出ている）、X-Powered-By。
 *   Server Actions・middleware（proxy）も使わない（ファイルを置かない）。
 * - ルートは app/[[...slug]] の 1 つだけ（どの URL もそこで受け、OGP だけ作る）。画面の中のルーティングは旧 SPA の
 *   src/App.tsx（react-router）のまま。ページ部品は src/views に置く（src/pages という名前は Next.js の Pages Router と重なるため使えない）。
 *   /upload-game などのリダイレクトも App.tsx の <Navigate> のまま。
 */
const nextConfig: NextConfig = {
  output: 'standalone',
  poweredByHeader: false,
  reactStrictMode: true,
  images: { unoptimized: true },
  // 末尾の / を 308 で外さない（旧 SPA は /videos/<id>/ もそのまま描いていた。ルートは app/[[...slug]] だけなので当たる）
  skipTrailingSlashRedirect: true,
  // <head> のメタデータ（<title>・OGP）を、どの依頼でも本文より先に <head> に入れる（Next.js の既定では、bot 以外には
  // 非同期のメタデータを本文のあとに流すので、作品のページでタブの <title> が一瞬無くなる。旧 SPA は最初から <head> にあった）。
  // 待つのは作品のページの公開 API の読み込みだけ（60 秒覚える・2 秒で打ち切る）
  htmlLimitedBots: /.*/,
};

export default nextConfig;
