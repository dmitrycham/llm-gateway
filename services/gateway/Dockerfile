# syntax=docker/dockerfile:1
FROM golang:1.27.5-alpine3.24 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/gateway ./cmd/gateway

FROM build AS build-mockclaude
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/mockclaude ./cmd/mockclaude

# The mock Claude API for the Compose tests (profile mock-claude, target mockclaude). It
# sits before the runtime stage on purpose: the default target is the last stage, so the
# gateway image (image scan, Helm chart) never contains the mock. busybox wget serves its
# Compose healthcheck.
FROM alpine:3.24.4 AS mockclaude
RUN apk upgrade --no-cache && adduser -D -H -u 10001 app
COPY --from=build-mockclaude /out/mockclaude /usr/local/bin/mockclaude
USER 10001
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/mockclaude"]

# Alpine instead of distroless: busybox wget serves the Compose healthcheck.
# Kubernetes probes use httpGet and do not need it.
FROM alpine:3.24.4 AS runtime
# The base tag lags behind Alpine security fixes, and the release Trivy gate fails on
# fixable HIGH/CRITICAL findings: upgrade the installed packages from the 3.24 repo.
# release builds this stage with no-cache-filters, so a cached layer cannot hide new fixes.
RUN apk upgrade --no-cache && adduser -D -H -u 10001 app
COPY --from=build /out/gateway /usr/local/bin/gateway
USER 10001
EXPOSE 8080 8081
ENTRYPOINT ["/usr/local/bin/gateway"]
