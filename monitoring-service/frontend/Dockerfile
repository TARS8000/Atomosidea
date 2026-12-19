# ベースイメージ
FROM node:24.24.0-alpine AS builder
# alpine の新しいタグが出るまで、ベースに入っているパッケージを修正版に上げる（CVE 監査 2026-12-19。ビルド用だがコンテナとして動く）
RUN apk upgrade --no-cache

# 作業ディレクトリを設定
WORKDIR /app

# package.json と package-lock.json をコピー（lockfile どおりに入れる）
COPY package*.json ./

# 依存関係をインストール
RUN npm ci

# ソースコードをコピー
COPY . .

# Viteアプリケーションをビルド
RUN npm run build

# ビルド成果物（dist）はホストのボリュームに書き出され、mon-nginx が配信する（最終イメージへのコピーは不要）
