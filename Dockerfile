# syntax=docker/dockerfile:1.7

# --- build stage ------------------------------------------------------------
FROM golang:1.25-alpine AS build
WORKDIR /src

# Cache go.mod resolution separately from the source tree so dependency-only
# changes don't bust the source-layer cache.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
# CGO_ENABLED=0 because both drivers we use are pure-Go (modernc.org/sqlite,
# jackc/pgx). Result is a fully static binary we can drop into distroless.
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" \
      -o /out/reverb ./cmd/reverb

# --- runtime stage ----------------------------------------------------------
# distroless/static: ~2MB base, no shell, no package manager, only ca-certs.
# nonroot runs as uid 65532.
FROM gcr.io/distroless/static:nonroot

COPY --from=build /out/reverb /usr/local/bin/reverb

# Default ports: 8080 (Pusher API + WS), 8443 (TLS when --tls-cert is set).
EXPOSE 8080 8443

USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/reverb"]
CMD ["--host", "0.0.0.0", "--port", "8080"]
