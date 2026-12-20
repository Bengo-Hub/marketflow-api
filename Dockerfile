# syntax=docker/dockerfile:1.6

FROM golang:1.26-alpine AS builder
WORKDIR /app
RUN apk add --no-cache git ca-certificates
COPY go.mod go.sum ./
RUN GOTOOLCHAIN=auto go mod download
COPY . .
# Build api, worker, migrate, and seed binaries with service-prefixed names.
RUN GOTOOLCHAIN=auto CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /bin/marketflow-api     ./cmd/server && \
    GOTOOLCHAIN=auto CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /bin/marketflow-worker  ./cmd/worker && \
    GOTOOLCHAIN=auto CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /bin/marketflow-migrate ./cmd/migrate && \
    GOTOOLCHAIN=auto CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /bin/marketflow-seed    ./cmd/seed && \
    GOTOOLCHAIN=auto CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /bin/marketflow-meta-smoke ./cmd/meta-smoke && \
    GOTOOLCHAIN=auto CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /bin/marketflow-gbp-import ./cmd/gbp-import

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata && addgroup -S app && adduser -S app -G app
WORKDIR /app
COPY --from=builder /bin/marketflow-api     /usr/local/bin/marketflow-api
COPY --from=builder /bin/marketflow-worker  /usr/local/bin/marketflow-worker
COPY --from=builder /bin/marketflow-migrate /usr/local/bin/marketflow-migrate
COPY --from=builder /bin/marketflow-seed    /usr/local/bin/marketflow-seed
COPY --from=builder /bin/marketflow-meta-smoke /usr/local/bin/marketflow-meta-smoke
# One-off Business Profile copy from ordering (run by hand with kubectl exec); goes by 2027-01-10.
COPY --from=builder /bin/marketflow-gbp-import /usr/local/bin/marketflow-gbp-import
COPY scripts/entrypoint.sh /usr/local/bin/entrypoint.sh
RUN chmod +x /usr/local/bin/entrypoint.sh
USER app
EXPOSE 4000
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
