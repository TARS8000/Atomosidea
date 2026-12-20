FROM golang:1.27.5-alpine3.24 AS builder
WORKDIR /app

RUN apk add --no-cache git
COPY . .

WORKDIR /app/backend/music-service/music-api

# 公式プロキシを優先し、失敗したら goproxy.io、最後に直接取得する（"|" 区切りはどのエラーでも次に切り替える）
ENV GOPROXY="https://proxy.golang.org|https://goproxy.io|direct"
# 古い go.work（create_go_work.bat で作ったもの）がルートにあっても、このモジュールだけでビルドする
ENV GOWORK=off

RUN go mod download
RUN CGO_ENABLED=0 GOOS=linux go build -o main .

# --- Final Stage ---
FROM alpine:3.24.4
# alpine の新しいタグが出るまで、ベースに入っている busybox・libssl3 などを修正版に上げる（CVE 監査 2026-12-18）
RUN apk upgrade --no-cache
# ffmpeg はアップロードされた音楽・画像を読むので、修正版の下限を指定する（これより古い版しか無ければビルドが失敗する）
RUN apk --no-cache add ca-certificates tzdata 'ffmpeg>=8.1.4-r0'

WORKDIR /app
COPY --from=builder /app/backend/music-service/music-api/main ./main

EXPOSE 8086
CMD ["./main"]
