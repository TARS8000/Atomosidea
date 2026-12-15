# Aurora-Link のイメージ（build context は backend/aurora-link。Docs/AuroraLink.md）。BuildKit で作る（docker compose・docker build の既定）。
#
#   --target edge      aurora-edge（本番）
#   --target core      aurora-core（本番。target を付けないとこれになる）
#   --target attack    試験だけ（test/e2e）。鍵を持つ・持たない攻撃者。本番のイメージには入らない
#   --target fakesite  試験だけ（test/e2e）。偽の Atomosidea
#   --target unittest  単体試験（go vet・go test）を回すだけ。イメージとしては使わない
#
# どのイメージも FROM scratch に静的バイナリを 1 つ置くだけ（シェル・パッケージなし）。uid 65532 で動く。
# 依存は go.mod・go.sum だけを先に入れて go mod download する（ソースを変えても取り直さない）。
# GOPROXY は --build-arg で替えられる（例：--build-arg GOPROXY=https://goproxy.cn,direct）。
# VERSION は -X main.version に入る（英数字と . _ + - だけ）。

FROM golang:1.27.5-alpine3.24 AS deps
ARG GOPROXY="https://proxy.golang.org|https://goproxy.io|direct"
ENV CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS="-buildvcs=false -mod=readonly" GOPROXY=${GOPROXY}
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY cmd ./cmd
COPY internal ./internal
# /data の元（中身なし・0700・あとで 65532 の持ち物にして写す）。名前付きボリュームを最初にマウントしたとき、
# この所有者と権限がボリュームに写る（root のままだと uid 65532 の edge が鍵を書けない）
RUN mkdir -p /rootfs/data && chmod 0700 /rootfs/data

# CA 証明書の束（core が Discord の Webhook に HTTPS で送るため。FROM scratch には無い）。
# alpine の ca-certificates パッケージの束を写す（golang の alpine イメージに入っている。入っていること・
# 中身があることをここで確かめ、無ければビルドを止める）
FROM golang:1.27.5-alpine3.24 AS certs
RUN apk info -e ca-certificates >/dev/null && test "$(grep -c 'BEGIN CERTIFICATE' /etc/ssl/certs/ca-certificates.crt)" -ge 50

FROM deps AS build-edge
ARG VERSION=dev
RUN case "${VERSION}" in "" | *[!A-Za-z0-9._+-]*) echo "VERSION must match [A-Za-z0-9._+-]+" >&2; exit 1 ;; esac \
 && go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/aurora-edge ./cmd/aurora-edge

FROM deps AS build-core
ARG VERSION=dev
RUN case "${VERSION}" in "" | *[!A-Za-z0-9._+-]*) echo "VERSION must match [A-Za-z0-9._+-]+" >&2; exit 1 ;; esac \
 && go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/aurora-core ./cmd/aurora-core

# ---- 試験だけ（本番の edge・core はこの段を使わない） ----
FROM deps AS build-attack
RUN go build -trimpath -ldflags "-s -w" -o /out/aurora-attack ./cmd/aurora-attack

FROM deps AS build-fakesite
COPY test ./test
RUN go build -trimpath -ldflags "-s -w" -o /out/fakesite ./test/e2e/fakesite

FROM deps AS unittest
COPY test ./test
RUN go vet ./... && go test -count=1 ./internal/... ./cmd/... ./test/e2e/fakesite/...

FROM scratch AS attack
COPY --from=deps --chown=65532:65532 /rootfs/ /
COPY --from=build-attack /out/aurora-attack /aurora-attack
USER 65532:65532
ENTRYPOINT ["/aurora-attack"]

FROM scratch AS fakesite
COPY --from=build-fakesite /out/fakesite /fakesite
USER 65532:65532
ENTRYPOINT ["/fakesite"]

# ---- 本番 ----
# edge：鍵と状態は /data（名前付きボリューム）。外に開くのは WireGuard の UDP 51820 / TCP 7443、
# 8080 は aurora-internal（core だけ）向けの内部 API
FROM scratch AS edge
COPY --from=deps --chown=65532:65532 /rootfs/ /
COPY --from=build-edge /out/aurora-edge /aurora-edge
USER 65532:65532
EXPOSE 51820/udp 7443/tcp 8080/tcp
ENTRYPOINT ["/aurora-edge"]
CMD ["serve"]

# core：書き込む場所はない。CA 証明書は Discord の Webhook（HTTPS）のためだけ
# （`aurora-core selfcheck` が読めることを確かめる）
FROM scratch AS core
COPY --from=certs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build-core /out/aurora-core /aurora-core
USER 65532:65532
EXPOSE 8080 8081
ENTRYPOINT ["/aurora-core"]
CMD ["serve"]
