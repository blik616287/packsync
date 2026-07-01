# Reproducible builder for packsync.
#
# Base images are pulled from AWS's public ECR mirror (no Docker Hub rate limits).
# The Go toolchain version is pinned here (source-controlled) so every build uses
# the same compiler. For a bit-reproducible build, pin the base image by digest:
#   FROM public.ecr.aws/docker/library/golang:1.22.2-alpine@sha256:<digest> AS build
#
# Stages:
#   artifact  — the bare static binary (extract with `--target artifact --output`)
#   run       — a runnable image bundling aws + oras (packsync shells out to them)
ARG BASE_REGISTRY=public.ecr.aws/docker/library
ARG GO_VERSION=1.22.2

FROM ${BASE_REGISTRY}/golang:${GO_VERSION}-alpine AS build
WORKDIR /src
# Module cache layer (no external deps today; keeps rebuilds fast when added).
COPY go.mod ./
RUN go mod download
COPY . .
ARG VERSION=docker
ARG TARGETOS=linux
ARG TARGETARCH=amd64
# CGO off => a fully static Go binary (no libc). -trimpath + stripped for reproducibility.
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/packsync .

# Extract-only: `docker build --target artifact --output type=local,dest=./dist`
# writes the bare static binary to ./dist/packsync.
FROM scratch AS artifact
COPY --from=build /out/packsync /packsync

# Runnable image: packsync shells out to `aws` and `oras` at runtime, so bundle them.
FROM ${BASE_REGISTRY}/alpine:3.20 AS run
ARG ORAS_VERSION=1.2.0
RUN apk add --no-cache aws-cli ca-certificates curl tar && \
    curl -fsSL "https://github.com/oras-project/oras/releases/download/v${ORAS_VERSION}/oras_${ORAS_VERSION}_linux_amd64.tar.gz" \
      | tar -xz -C /usr/local/bin oras && \
    apk del curl tar
COPY --from=build /out/packsync /usr/local/bin/packsync
ENTRYPOINT ["packsync"]
