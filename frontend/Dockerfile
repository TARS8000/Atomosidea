# 画面（Next.js）と、その前に立つ nginx の 2 つのイメージをこの 1 つの Dockerfile から作る。
#   target web   … Next.js のサーバー（node server.js）。サービス frontend-web（docker-compose.yml）
#   target nginx … 今までの nginx（CSP・回数制限・/api の中継・Aurora のアプリのホスト）。サービス frontend
# 画面の HTML・JS は web が返し、nginx は location / をそこへ中継する（frontend/nginx.conf）。

# ---- Build stage（Node.js 24 LTS。版を固定する） ----
FROM node:24.24.0-alpine AS builder
WORKDIR /app

# Set build arguments
ARG CACHE_BUSTER
# 名前は Vite のころのまま（compose・VM の make-compose.py が渡している）。中では NEXT_PUBLIC_ に移す
ARG VITE_STATIC_SITE_DOMAIN

# ブラウザに埋め込む値（ビルドのときに JS へ書き込まれる。旧 import.meta.env.VITE_STATIC_SITE_DOMAIN）
ENV NEXT_PUBLIC_STATIC_SITE_DOMAIN=${VITE_STATIC_SITE_DOMAIN}
ENV NEXT_TELEMETRY_DISABLED=1

COPY package*.json ./
# npm キャッシュのクリアと安定版オプションでのインストール
RUN npm ci --legacy-peer-deps
COPY . .

# Run the build command
RUN npm run build

# ---- Next.js のサーバー ----
FROM node:24.24.0-alpine AS web
# alpine の新しいタグが出るまで、ベースに入っている busybox・libssl3 などを修正版に上げる（CVE 監査 2026-12-18）。
# 動かすのは node server.js だけなので、node に同梱の npm・corepack・yarn は消す（同梱の npm の tar の HIGH を持ち込まない。CVE 監査 2026-12-19）
RUN apk upgrade --no-cache \
 && rm -rf /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/corepack /opt/yarn-* \
           /usr/local/bin/npm /usr/local/bin/npx /usr/local/bin/corepack /usr/local/bin/yarn /usr/local/bin/yarnpkg
WORKDIR /app
ENV NODE_ENV=production \
    NEXT_TELEMETRY_DISABLED=1 \
    HOSTNAME=0.0.0.0 \
    PORT=3000
# standalone は server.js と、動かすのに要る node_modules だけを持つ。静的なファイル（.next/static）は別に置く
COPY --from=builder --chown=root:root /app/.next/standalone ./
COPY --from=builder --chown=root:root /app/.next/static ./.next/static
# public/ のファイル（紹介ページのスクリーンショット public/landing/*.webp など）。standalone には入らないので別に置く
COPY --from=builder --chown=root:root /app/public ./public
# 動かす利用者は root でない node（ファイルは root のものなので、書き換えられない。compose で read_only にもする）
USER node
EXPOSE 3000
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
  CMD ["node", "-e", "fetch('http://127.0.0.1:3000/login').then(r=>process.exit(r.ok?0:1)).catch(()=>process.exit(1))"]
CMD ["node", "server.js"]

# ---- nginx（既定の target。compose で target を書かないビルドもこれになる） ----
# 版を固定する（stable-alpine のままだと、手元・サーバーに残った古いイメージが --build でも使われ続ける）。
# 1.30.7 以上は NGINX2Root（CVE-2026-123007 ほか 4 件）の修正版。上げるときはこの行を変える
FROM nginx:1.30.9-alpine AS nginx
# alpine の新しいタグが出るまで、ベースに入っている busybox・libssl3 などを修正版に上げる（CVE 監査 2026-12-18）
RUN apk upgrade --no-cache
COPY nginx.conf /etc/nginx/nginx.conf
# Aurora-Link のほかの鯖のゲーム・静的サイト（Docs/AuroraLink.md 4.13.9）。アプリのホストの server（静的）と、
# 起動のたびに AURORA_APPS_ORIGIN から /etc/nginx/aurora.d/*.conf を作るスクリプト（公式イメージの入口が動かす）
COPY nginx/aurora-apps.conf /etc/nginx/aurora-apps.conf
COPY docker-entrypoint.d/40-aurora-apps-origin.sh /docker-entrypoint.d/40-aurora-apps-origin.sh
# メンテナンス中の 503 とオーナーの合言葉のクッキー（MAINTENANCE_MODE。Docs/AuroraLoginIdServer.md 4.3）
COPY docker-entrypoint.d/50-maintenance.sh /docker-entrypoint.d/50-maintenance.sh
# 本当の接続元（NGINX_REAL_IP_FROM・NGINX_REAL_IP_HEADER。ID 鯖の nginx.id.conf だけが読む。Docs/AuroraLoginIdServerDeploy.md 1.4）
COPY docker-entrypoint.d/45-real-ip.sh /docker-entrypoint.d/45-real-ip.sh
RUN chmod 0755 /docker-entrypoint.d/40-aurora-apps-origin.sh /docker-entrypoint.d/45-real-ip.sh /docker-entrypoint.d/50-maintenance.sh && \
    mkdir -p /etc/nginx/aurora.d /etc/nginx/real-ip.d
EXPOSE 80
CMD ["nginx", "-g", "daemon off;"]
