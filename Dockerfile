# syntax=docker/dockerfile:1

# ---- build stage: full Go toolchain, discarded after the build ----
FROM golang:1.26-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0

# Download modules in their own layer so code changes don't re-download them.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
ARG VERSION=dev
# CGO_ENABLED=0: fully static binary, runs on distroless/static (no libc).
# -trimpath and -s -w: no local paths or debug symbols in the binary.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/ledgerd ./cmd/ledgerd

# ---- runtime stage ----
# distroless/static: no shell, no package manager, no libc. The only
# executable in the image is ours, which leaves very little to exploit.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/ledgerd /ledgerd
# Numeric UID/GID (the distroless "nonroot" user). Kubernetes can only
# verify runAsNonRoot when the image user is numeric.
USER 65532:65532
EXPOSE 8080
# No curl in distroless: the binary probes its own /healthz.
HEALTHCHECK --interval=10s --timeout=3s --start-period=10s --retries=3 CMD ["/ledgerd", "-healthcheck"]
ENTRYPOINT ["/ledgerd"]
