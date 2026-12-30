FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.25@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/scip-build ./cmd/scip-build
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -trimpath -o /out/scip-build ./cmd/scip-build

FROM node:22-alpine@sha256:83d923b3c7447fd998cbada9d918d67f64efc7375a104f4ce681f0e8cd496400
ARG SCIP_TS_VERSION=0.4.0
RUN npm install -g "@sourcegraph/scip-typescript@${SCIP_TS_VERSION}" && npm cache clean --force \
    && adduser -D -H -u 65532 builder
COPY --from=build /out/scip-build /usr/local/bin/scip-build
ENV HOME=/tmp \
    npm_config_cache=/tmp/.npm \
    SCIP_INDEXER_CMD='scip-typescript index --output "$SCIP_OUT_FILE"'
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/scip-build"]
