FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.25@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/scip-build ./cmd/scip-build
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -trimpath -o /out/scip-build ./cmd/scip-build

FROM rust:1-slim@sha256:80ef3a39857119e38e07dec5b547e64e0834a0454a94786fd3b4addf82d18f97
RUN rustup component add rust-analyzer \
    && useradd -M -u 65532 -s /sbin/nologin builder
COPY --from=build /out/scip-build /usr/local/bin/scip-build
ENV HOME=/tmp \
    CARGO_HOME=/tmp/cargo \
    SCIP_INDEXER_CMD='rust-analyzer scip .'
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/scip-build"]
