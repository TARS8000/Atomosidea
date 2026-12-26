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
- 本文は `app/layout.tsx` の `src/next/ClientRoot.tsx` が、**旧 SPA の `src/App.tsx` をそのまま**ブラウザだけで描く。
  App の束はハイドレーションの前に読み始め、マウントしたあとに描く（`next/dynamic` の `ssr: false` は Suspense を通るので、
  React が最低 300ms 待ってから描き、旧より遅れるため使わない）。
  画面の中のルーティングは今までどおり react-router（`BrowserRouter`・`<Routes>`）。ページ・部品のコードは移す前と同じ
  （違いは `src/pages` → `src/views` の名前と、`VITE_STATIC_SITE_DOMAIN` → `NEXT_PUBLIC_STATIC_SITE_DOMAIN` だけ）。
  - ページを移るのも戻る・進むも react-router（`history.pushState`・`popstate`）で、Next.js のサーバーには依頼しない
    （旧 SPA と同じ速さ・同じ履歴）。Next.js は `pushState`・`replaceState`・`popstate` を見て自分の状態を合わせ、react-router の履歴の状態は残す。
  - **履歴の項目に Next.js の木を残さない**（`src/next/nextHistory.ts`）。Next.js はどの項目にも文書を開いたときの木（slug 入り）を書き、
    戻る・進むでその木に戻そうとする。F5・外のサイトから戻ったとき・Aurora のアプリのページの読み直しのあとで、前の文書が書いた項目へ
    戻ると、木が手元に無いので `?_rsc=` をサーバーへ取りに行き、react-router の `usr`・`key`・`idx` を消し、取れなければ文書ごと読み直していた。
    `history` の書き込みを Next.js の差し替えより内側で包んで木を外し、`popstate` でも先に外す（`__NA` は残す）。Next.js の内部の名前
    （`__NA`・`__PRIVATE_NEXTJS_INTERNALS_TREE`）に頼るので、**next を上げたら**「画面の中で移る → F5 → 戻る・進む」と
    「外のサイトへ出る → 戻る ×2」で `?_rsc=` が出ないこと、`history.state` に `usr`・`key`・`idx` が残ることを確かめる。
  - ブラウザだけで描く理由：ログインの状態は `localStorage` のトークン（`src/api/session.ts`）で、サーバーでは誰が見ているか分からない。
    読み込んだ時点で `window` を見る部品もある（`src/api/auroraAppPage.ts` の「文書を読んだときのパス」。旧 SPA より束の評価が遅いので、
    `location` でなく文書の navigation の記録（`performance.getEntriesByType('navigation')`）から取る）。
    MUI（emotion）のスタイルも旧 SPA と同じくブラウザで `<head>` の末尾に入る。
- `src/pages` という名前は Next.js の Pages Router と重なるので、ページ部品は `src/views/` に置く。
- URL の扱いは旧 SPA と同じ：大文字・小文字を区別しない、末尾の `/` もそのまま（`skipTrailingSlashRedirect`）、`/upload-game` などは
  `App.tsx` の `<Navigate>`。`%xx` を解けない URL（`/videos/%E0` など）は Next.js が 400・500 を返し、`//` が入った URL は 308 で
  まとめるので、どちらも nginx がトップの文書を返し、画面が元の URL のまま描く（`@frontend_web_fallback`。旧の `try_files` と同じ）。
  `/_next/` 以下の無い名前だけは 404。
- HTML は依頼のたびに作る（`export const dynamic = 'force-dynamic'`）。事前に作ると Next.js が `Cache-Control: s-maxage=31536000` を付け、
  前に Cloudflare などを置いたときに古い HTML が残るため。`<head>` だけなので軽い。Next.js はこのとき `no-store` を付けるが、
  `no-store` の文書はブラウザの bfcache に入らず、外のサイト（Google のログインなど）から戻ると全部を読み直す（旧は bfcache に入った）。
  そのため nginx が `Cache-Control: no-cache`（と過去の `Expires`）に替える（毎回確かめさせるのは同じ）。
- `<head>` のメタデータはどの依頼でも本文より先に `<head>` に入れる（`htmlLimitedBots: /.*/`。Next.js の既定では bot 以外には
  本文のあとに流すため、作品のページでタブの `<title>` が一瞬無くなる）。
- ビルドのときに JS へ書き込む値：`NEXT_PUBLIC_STATIC_SITE_DOMAIN`（compose のビルド引数の名前は `VITE_STATIC_SITE_DOMAIN` のまま）。

## OGP

`app/[[...slug]]/page.tsx` の `generateMetadata` が、`/videos/<id>`・`/games/<id>`・`/static-sites/<id>`・`/music/<id>`（種類の部分は大文字・小文字を区別しない）
だけ作品の OGP を作る（中身は `src/next/ogpFetch.ts`・`src/next/ogp.ts`）。`<title>` は変えない（タブは今までどおり `Atmosidea`）。

- 読む先は環境変数 `OGP_API_ORIGIN`（この鯖の nginx の OGP 用の口、`http://frontend:8081`。compose で公開していない）の詳細 API（`GET /api/videos/:id`・`/api/games/:id`・
  `/api/static-sites/:id`・`/api/music/:id`）だけで、**匿名で**読む（Authorization・Cookie なし、リダイレクトはたどらない、1 秒で打ち切り、256 KiB まで）。
- 使うのは `status = 'public'` のものだけ。チームの作品は、匿名で読める公開チームのものだけ出す（非公開チームの作品は匿名では 404・403 に
  なるので出ない。2026-12-17 にオーナーが決めた）。限定公開・非公開・読めない・形が違うときは、サイト全体の既定（`og:title` = `Atmosidea`）。
- ID は `[a-z0-9]{10}` に合うときだけ API を読む。結果は 500 件までメモリに覚える：はっきりした結果（公開・公開でない・404・403）は 60 秒
  （公開した直後の 60 秒は既定のことがある）、一時的な失敗（429・5xx・時間切れ）は 5 秒。
- HTML は `generateMetadata` が終わるまで返らないので、API が遅い・止まっているときのために、読み込み中は同時に 8 本まで
  （超えたら読まずに既定）、一時的な失敗が 5 回続いたら 15 秒は読まずに既定にする（作品の OGP が出ないだけで、画面は変わらない）。
- OGP 用の口（nginx の `listen 8081`）は 4 種類の詳細 API の GET だけを通し、回数制限をかけない（利用者向けの `/api/` の `req_api` だと、
  OGP の読み込みはすべて frontend-web の 1 つの IP から出るので、作品のページを大量に開かれると枠が埋まり、本物の作品の OGP まで出なくなる）。
  量は上の同時 8 本・1 秒・覚える・休む、で抑える。
- 作品のページを開いてから画面の中で移っても、`<head>` の OGP は最初の文書のまま（クローラーは最初の文書しか見ないので害は無い）。
- `og:url`・`og:image` は `APP_URL` を元にした絶対 URL。画像はサムネイル（`/videos/thumbnails/<id>` など）。音楽は `og:type` が `music.song` で、画像はジャケット画像（`cover_path`）。
- 音楽の画面（`/upload?type=music`・`/music/:id`・`/edit-music/:id`、トップ・マイページの「音楽」タブ、チームの詳細の音楽の一覧）は [Music.md](Music.md) の 10 章。
- 実際に SNS でプレビューが出るのは、外から届くようになってから（今の VM は Tailscale からしか届かない）。

## 動かし方

- Docker：`frontend/Dockerfile` の target `web`（Next.js の standalone、`node server.js`）がサービス `frontend-web`、
  target `nginx`（既定）がサービス `frontend`。`docker compose up -d --build frontend-web frontend`。
- 手元で画面だけ：`cd frontend && npm ci --legacy-peer-deps && npm run dev`（:3000。`/api` は無いので、API を使う画面は Docker の構成で見る）。
- 検査：`npx tsc --noEmit`、`npm run lint`、`npm run build`。

## 守り

- `frontend-web` は外へのポートが無く、`frontend-web-net`（internal）で nginx とだけつながる（外へ出られない・ほかのサービスに届かない）。
  read_only（書けるのは tmpfs の `.next/cache` と `/tmp`）、利用者 1000（node）、`cap_drop: ALL`、`no-new-privileges`、メモリ 384 MiB・pids 128。秘密値は持たない。
- nginx の `location /`：GET/HEAD だけ（Server Actions は使わない）、`Next-Action` ヘッダーは 404、`x-middleware-subrequest`・`x-middleware-prefetch` と
  Next.js の画面の中の移動用のヘッダー（`RSC`・`Next-Router-State-Tree`・`Next-Router-Prefetch`・`Next-Router-Segment-Prefetch`・`Next-Url`）は消して渡す
  （壊れた値で Node に 500 と長いエラーのログを出させない）、
  回数制限 `req_page`（接続元 IP ごと 100r/s）、Node へ同時に送るのは 64 本まで（upstream の `max_conns`）。
  CSP などのヘッダーは server の `add_header` がそのまま付く（Aurora のアプリのページの `frame-src` も今までどおり）。
- `^~ /_next/static/`：決まった形のファイル名だけ（`%xx`・`..`・クエリ付きは 404）、回数制限は MinIO の配信と同じ `req_static`、
  nginx でキャッシュ（キーは `$uri` だけ）。形は正しいが無い名前はキャッシュに当たらず Node が 404 を返すので、Node に届く依頼の上限は
  1 つの IP あたり `req_page` と合わせて 200r/s になる（Node は 1 CPU で 100r/s 余りなので、1 人で詰まらせうるのは `req_page` だけのときと同じ）。
- `@frontend_web_fallback` に回した 400・500 は、nginx の記録では 200 になる（元の 500 は `frontend-web` のログに残る）。
- `frontend-web` のログは 10 MB × 3 で回す。
- 使わない Next.js の機能：画像の最適化（`images.unoptimized`）、Server Actions、middleware（proxy）、`next/og`。過去に CVE が出た場所なので足すときは気をつける。
- Next.js の版は固定（`package.json` の `next` は `16.5.2`）。セキュリティリリースが出たら上げる。
