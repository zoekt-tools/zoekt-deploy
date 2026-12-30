FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.25@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
ARG TARGETOS
ARG TARGETARCH
ARG SCIP_GO_VERSION=v0.1.26
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/scip-build ./cmd/scip-build
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -trimpath -o /out/scip-build ./cmd/scip-build
RUN mkdir -p /tmp/scip-go && cd /tmp/scip-go && go mod init tmp \
    && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go get github.com/sourcegraph/scip-go/cmd/scip-go@${SCIP_GO_VERSION} \
    && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -o /out/scip-go github.com/sourcegraph/scip-go/cmd/scip-go

FROM golang:1.27.5-alpine3.25@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa
RUN adduser -D -H -u 65532 builder
COPY --from=build /out/scip-build /usr/local/bin/scip-build
COPY --from=build /out/scip-go /usr/local/bin/scip-go
ENV HOME=/tmp \
    GOPATH=/tmp/go \
    GOCACHE=/tmp/gocache \
    SCIP_INDEXER_CMD='scip-go --output "$SCIP_OUT_FILE"'
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/scip-build"]
