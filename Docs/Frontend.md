# 画面（frontend）

2026-12 に Vite＋react-router の SPA から **Next.js 16（App Router）** へ移した。オーナーの指示は「仕様・構成はそのまま」「画面の UI は変えない」で、
画面の見た目・動きは移す前（49b4e77）と同じにしてある。Next.js にした目的は、作品のページの **OGP**（URL を貼ったときのプレビュー）をサーバーで作ること。

## 仕組み

```
ブラウザ ── nginx（frontend、:80 → ホスト 3001）── /api/... は各サービスへ（今までどおり）
                 │
                 └─ それ以外（画面）── Next.js（frontend-web、:3000、frontend-web-net だけ）
```

- **本文はブラウザだけで描く**（旧 SPA と同じ）。サーバー（Next.js）が作るのは `<head>`（`<title>`・viewport・OGP）だけ。
  - ログインの状態は `localStorage` のトークン（`src/api/session.ts`）なので、サーバーでは誰が見ているか分からない。
    サーバーで本文を描いても、ブラウザで描き直したときに食い違う。
  - MUI（emotion）のスタイルも旧 SPA と同じくブラウザで `<head>` の末尾に入るので、見た目が変わらない。
- `app/layout.tsx` が `src/next/ClientRoot.tsx` を描き、それが `src/next/Shell.tsx`（旧 `App.tsx` の中身：テーマ・認証・ヘッダー・本文の枠）を
  `ssr: false` で読む。Shell はページ部品を全部 1 つの束として読み込む（ページを移っても部品の読み込み待ちが無い）。
- ルーティングは `app/` のフォルダ（下の表）。各 `page.tsx` は `<RoutePage name="..." />` を返すだけで、RoutePage が Shell の表からページ部品を描く。
- ページ部品は `src/views/`（旧 `src/pages/`。`src/pages` という名前は Next.js の Pages Router と重なるので使えない）。
- react-router の代わりは `src/next/router.tsx`。`useNavigate`・`useParams`・`useLocation`・`useSearchParams`・`Link`・`Navigate` を同じ使い方で
  Next.js の router の上に作ってある。各ページは import 元を替えただけ。react-router と同じく、先読み（prefetch）はせず、移っても画面の位置を動かさない。
- HTML は依頼のたびに作る（`export const dynamic = 'force-dynamic'`）。事前に作ると Next.js が `Cache-Control: s-maxage=31536000` を付け、
  前に Cloudflare などを置いたときに古い HTML が残るため。`<head>` だけなので軽い。
- ビルドのときに JS へ書き込む値：`NEXT_PUBLIC_STATIC_SITE_DOMAIN`（旧 `VITE_STATIC_SITE_DOMAIN`。compose のビルド引数の名前は `VITE_STATIC_SITE_DOMAIN` のまま）。

| URL | ページ部品（`src/views`） |
|---|---|
| `/` | HomePage |
| `/upload`（`/upload-game`・`/upload-static-site` は `next.config.ts` のリダイレクト） | UnifiedUploadPage |
| `/login`・`/register`・`/login/success` | LoginPage・RegisterPage・LoginSuccessPage |
| `/videos/[id]`・`/games/[id]`・`/static-sites/[id]` | VideoDetailPage・GameDetailPage・StaticSiteDetailPage（OGP あり） |
| `/adjust-game/[id]`・`/edit-game/[id]`・`/edit-video/[id]`・`/edit-static-site/[id]` | AdjustGamePage・EditGamePage・EditVideoPage・EditStaticSitePage |
| `/mypage`・`/edit-profile`・`/settings/security` | MyPage・EditProfilePage・SecuritySettingsPage |
| `/teams`・`/teams/[token]` | TeamListPage・TeamDetailPage |
| `/aurora`・`/aurora/[node]/videos|games|sites/[id]`・`/admin/aurora` | Aurora の各ページ（[AuroraLink.md](AuroraLink.md)） |
| どれにも当たらない | 本文は空（ヘッダーだけ。旧 SPA と同じ見た目）。状態は 404 |

## 動かし方

- Docker：`frontend/Dockerfile` の target `web`（Next.js の standalone、`node server.js`）がサービス `frontend-web`、
  target `nginx`（既定）がサービス `frontend`。`docker compose up -d --build frontend-web frontend`。
- 手元で画面だけ：`cd frontend && npm ci --legacy-peer-deps && npm run dev`（:3000。`/api` は無いので、API を使う画面は Docker の構成で見る）。
- 検査：`npx tsc --noEmit`、`npm run lint`、`npm run build`。

## 守り

- `frontend-web` は外へのポートが無く、`frontend-web-net`（internal）で nginx とだけつながる（外へ出られない・ほかのサービスに届かない）。
  read_only（書けるのは tmpfs の `.next/cache` と `/tmp`）、利用者 1000（node）、`cap_drop: ALL`、`no-new-privileges`、メモリ 384 MiB・pids 128。秘密値は持たない。
- nginx の `location /`：GET/HEAD だけ（Server Actions は使わない）、`Next-Action` ヘッダーは 404、`x-middleware-subrequest`・`x-middleware-prefetch` は消して渡す、
  回数制限 `req_page`（接続元 IP ごと 100r/s）。CSP などのヘッダーは server の `add_header` がそのまま付く（Aurora のアプリのページの `frame-src` も今までどおり）。
- 使わない Next.js の機能：画像の最適化（`images.unoptimized`）、Server Actions、middleware（proxy）、`next/og`。過去に CVE が出た場所なので足すときは気をつける。
- Next.js の版は固定（`package.json` の `next` は `16.5.2`）。セキュリティリリースが出たら上げる。
