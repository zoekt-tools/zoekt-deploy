FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.25@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/scip-build ./cmd/scip-build
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -trimpath -o /out/scip-build ./cmd/scip-build

FROM maven:3.9-eclipse-temurin-21@sha256:99e61abcff91a9b1333463bd8451fb18495d6eba9250ac66a338b518f8278320
ARG SCIP_JAVA_VERSION=v0.14.2
ARG SCIP_JAVA_SHA256=6620a8f2af822ccfa23fbf8a852560edd05c3834dc8cf779ca507abce71586dc
RUN curl -fsSL "https://github.com/scip-code/scip-java/releases/download/${SCIP_JAVA_VERSION}/scip-java-${SCIP_JAVA_VERSION}" -o /usr/local/bin/scip-java \
    && echo "${SCIP_JAVA_SHA256}  /usr/local/bin/scip-java" | sha256sum -c - \
    && chmod 0755 /usr/local/bin/scip-java \
    && useradd -M -u 65532 -s /sbin/nologin builder
COPY --from=build /out/scip-build /usr/local/bin/scip-build
ENV HOME=/tmp \
    GRADLE_USER_HOME=/tmp/.gradle \
    MAVEN_OPTS="-Duser.home=/tmp" \
    SCIP_INDEXER_CMD='scip-java index --output "$SCIP_OUT_FILE"'
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/scip-build"]
