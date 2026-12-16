# 画面（frontend）

2026-12 に Vite＋react-router の SPA から **Next.js 16（App Router）** へ移した。オーナーの指示は「仕様・構成はそのまま」「画面の UI は変えない」で、
画面の見た目・動きは移す前（49b4e77）と同じにしてある。Next.js にした目的は、作品のページの **OGP**（URL を貼ったときのプレビュー）をサーバーで作ること。

## 仕組み

```
ブラウザ ── nginx（frontend、:80 → ホスト 3001）── /api/... は各サービスへ（今までどおり）
                 │
                 └─ それ以外（画面の文書）── Next.js（frontend-web、:3000、frontend-web-net だけ）
```

Next.js の公式の「Vite からの移行」と同じ形にしてある：

- ルートは `app/[[...slug]]/page.tsx` の **1 つだけ**。どの URL もここで受け、サーバーがするのは `<head>` を作ることだけ
  （`<title>`・viewport は旧 `index.html` と同じ値、作品のページは OGP。下の「OGP」）。HTTP の状態は旧 SPA と同じくどの URL も 200。
- 本文は `app/layout.tsx` の `src/next/ClientRoot.tsx` が、**旧 SPA の `src/App.tsx` をそのまま**ブラウザだけで描く（`ssr: false`）。
  画面の中のルーティングは今までどおり react-router（`BrowserRouter`・`<Routes>`）。ページ・部品のコードは移す前と同じ
  （違いは `src/pages` → `src/views` の名前と、`VITE_STATIC_SITE_DOMAIN` → `NEXT_PUBLIC_STATIC_SITE_DOMAIN` だけ）。
  - ページを移るのは react-router の `history.pushState` で、Next.js のサーバーには依頼しない（旧 SPA と同じ速さ・同じ履歴）。
    Next.js は `pushState`・`replaceState`・`popstate` を見て自分の状態を合わせ、react-router の履歴の状態は残す。
  - ブラウザだけで描く理由：ログインの状態は `localStorage` のトークン（`src/api/session.ts`）で、サーバーでは誰が見ているか分からない。
    読み込んだ時点で `window` を見る部品もある（`src/api/auroraAppPage.ts` の「文書を読んだときのパス」。この束は文書を読んだ直後に
    1 回だけ評価されるので、旧 SPA と同じ値になる）。MUI（emotion）のスタイルも旧 SPA と同じくブラウザで `<head>` の末尾に入る。
- `src/pages` という名前は Next.js の Pages Router と重なるので、ページ部品は `src/views/` に置く。
- URL の扱いは旧 SPA と同じ：大文字・小文字を区別しない、末尾の `/` もそのまま（`skipTrailingSlashRedirect`）、`/upload-game` などは
  `App.tsx` の `<Navigate>`。`%xx` を解けない URL（`/videos/%E0` など）は Next.js が 400・500 を返すので、nginx がトップの文書を返し、
  画面が元の URL で「見つかりません」を出す（`@frontend_web_fallback`）。`/_next/` 以下の無い名前だけは 404。
- HTML は依頼のたびに作る（`export const dynamic = 'force-dynamic'`）。事前に作ると Next.js が `Cache-Control: s-maxage=31536000` を付け、
  前に Cloudflare などを置いたときに古い HTML が残るため。`<head>` だけなので軽い。
- `<head>` のメタデータはどの依頼でも本文より先に `<head>` に入れる（`htmlLimitedBots: /.*/`。Next.js の既定では bot 以外には
  本文のあとに流すため、作品のページでタブの `<title>` が一瞬無くなる）。
- ビルドのときに JS へ書き込む値：`NEXT_PUBLIC_STATIC_SITE_DOMAIN`（compose のビルド引数の名前は `VITE_STATIC_SITE_DOMAIN` のまま）。

## OGP

`app/[[...slug]]/page.tsx` の `generateMetadata` が、`/videos/<id>`・`/games/<id>`・`/static-sites/<id>`（種類の部分は大文字・小文字を区別しない）
だけ作品の OGP を作る（中身は `src/next/ogpFetch.ts`・`src/next/ogp.ts`）。`<title>` は変えない（タブは今までどおり `Atmosidea`）。

- 読む先は環境変数 `OGP_API_ORIGIN`（この鯖の nginx、`http://frontend:80`）の詳細 API（`GET /api/videos/:id`・`/api/games/:id`・
  `/api/static-sites/:id`）だけで、**匿名で**読む（Authorization・Cookie なし、リダイレクトはたどらない、2 秒で打ち切り、256 KiB まで）。
- 使うのは `status = 'public'` で `team_id` が空（全体公開）のものだけ。公開チームの作品は匿名でも読めるが、一覧に出さない扱いに合わせて出さない。
  限定公開・非公開・読めない・形が違うときは、サイト全体の既定（`og:title` = `Atmosidea`）。
- ID は `[a-z0-9]{10}` に合うときだけ API を読む。結果（失敗も）は 60 秒・500 件までメモリに覚える（公開した直後の 60 秒は既定のことがある）。
- `og:url`・`og:image` は `APP_URL` を元にした絶対 URL。画像はサムネイル（`/videos/thumbnails/<id>` など）。
- 実際に SNS でプレビューが出るのは、外から届くようになってから（今の VM は Tailscale からしか届かない）。

## 動かし方

- Docker：`frontend/Dockerfile` の target `web`（Next.js の standalone、`node server.js`）がサービス `frontend-web`、
  target `nginx`（既定）がサービス `frontend`。`docker compose up -d --build frontend-web frontend`。
- 手元で画面だけ：`cd frontend && npm ci --legacy-peer-deps && npm run dev`（:3000。`/api` は無いので、API を使う画面は Docker の構成で見る）。
- 検査：`npx tsc --noEmit`、`npm run lint`、`npm run build`。

## 守り

- `frontend-web` は外へのポートが無く、`frontend-web-net`（internal）で nginx とだけつながる（外へ出られない・ほかのサービスに届かない）。
  read_only（書けるのは tmpfs の `.next/cache` と `/tmp`）、利用者 1000（node）、`cap_drop: ALL`、`no-new-privileges`、メモリ 384 MiB・pids 128。秘密値は持たない。
- nginx の `location /`：GET/HEAD だけ（Server Actions は使わない）、`Next-Action` ヘッダーは 404、`x-middleware-subrequest`・`x-middleware-prefetch` は消して渡す、
  回数制限 `req_page`（接続元 IP ごと 100r/s）、Node へ同時に送るのは 64 本まで（upstream の `max_conns`）。
  CSP などのヘッダーは server の `add_header` がそのまま付く（Aurora のアプリのページの `frame-src` も今までどおり）。
- `^~ /_next/static/`：決まった形のファイル名だけ（`%xx`・`..`・クエリ付きは 404）、回数制限は MinIO の配信と同じ `req_static`、
  nginx でキャッシュ（キーは `$uri` だけ）。
- 使わない Next.js の機能：画像の最適化（`images.unoptimized`）、Server Actions、middleware（proxy）、`next/og`。過去に CVE が出た場所なので足すときは気をつける。
- Next.js の版は固定（`package.json` の `next` は `16.5.2`）。セキュリティリリースが出たら上げる。
