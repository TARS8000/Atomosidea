import type { NextConfig } from 'next';

/**
 * Next.js の設定。
 * - output: 'standalone'：Docker では .next/standalone の server.js だけを Node で動かす（frontend/Dockerfile の web）。
 *   画面の前には今までどおり nginx（frontend/nginx.conf）が立ち、CSP・回数制限・/api の中継はそちらが受け持つ。
 * - 使わない機能は切る：画像の最適化（/_next/image。過去に SSRF・RCE の CVE が出ている）、X-Powered-By。
 *   Server Actions・middleware（proxy）も使わない（ファイルを置かない）。
 * - ルーティングは app/（このフォルダの直下）。旧 SPA のページ部品は src/views に置く（src/pages という名前は
 *   Next.js の Pages Router と重なるため使えない）。
 */
const nextConfig: NextConfig = {
  output: 'standalone',
  poweredByHeader: false,
  reactStrictMode: true,
  images: { unoptimized: true },
  // 旧 SPA の react-router の <Navigate replace>（/upload への統一）と同じ行き先
  async redirects() {
    return [
      { source: '/upload-game', destination: '/upload?type=game', permanent: false },
      { source: '/upload-static-site', destination: '/upload?type=site', permanent: false },
    ];
  },
};

export default nextConfig;
