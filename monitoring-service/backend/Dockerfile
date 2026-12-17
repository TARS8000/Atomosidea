# ビルドステージ
FROM golang:1.27.5-alpine3.24 AS builder

# Git や証明書など依存ライブラリの取得に必要なツールをインストール
RUN apk add --no-cache git ca-certificates

WORKDIR /app

# go.mod と go.sum をコピー（依存のダウンロードをレイヤーキャッシュし、go.sum で整合性を検証する）
COPY go.mod go.sum ./

ENV CGO_ENABLED=0

# 依存関係をダウンロード
RUN go mod download

# ソースコードをコピー
COPY . .

# アプリケーションをビルド
RUN GOOS=linux go build -o /monitoring-backend .

# 実行ステージ
FROM alpine:3.24.4
# alpine の新しいタグが出るまで、ベースに入っている busybox・libssl3 などを修正版に上げる（CVE 監査 2026-12-18）
RUN apk upgrade --no-cache

# TLS通信等に必要なルート証明書をコピー
RUN apk add --no-cache ca-certificates

WORKDIR /root/

# ビルドステージからコンパイル済みバイナリをコピー
COPY --from=builder /monitoring-backend .

# 実行可能ファイルを指定
CMD ["./monitoring-backend"]