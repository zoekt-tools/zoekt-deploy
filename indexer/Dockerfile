ARG ZOEKT_IMAGE=ghcr.io/sourcegraph/zoekt@sha256:032aca2c0e46b37bd32c151fa4845fe89a802b28e950bbf7eefed8e20e45656c
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.25@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -trimpath -o /zoekt-sync .

FROM ${ZOEKT_IMAGE}
COPY --from=build /zoekt-sync /usr/local/bin/zoekt-sync
