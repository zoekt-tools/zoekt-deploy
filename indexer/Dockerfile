ARG ZOEKT_IMAGE=ghcr.io/sourcegraph/zoekt@sha256:032aca2c0e46b37bd32c151fa4845fe89a802b28e950bbf7eefed8e20e45656c
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.25@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -trimpath -o /zoekt-sync .

FROM ${ZOEKT_IMAGE}
COPY --from=build /zoekt-sync /usr/local/bin/zoekt-sync
