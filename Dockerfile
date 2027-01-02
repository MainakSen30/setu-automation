# syntax=docker/dockerfile:1

# Build stage: compile static API and migration binaries with reproducible
# dependency downloads verified against go.sum.
# Official Go images publish 1.26.12 Alpine variants for 3.24/3.25 only; pin 3.24 explicitly
# (binaries are CGO_ENABLED=0 static; runtime Alpine below stays 3.22).
FROM golang:1.26.12-alpine3.24 AS build

WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=local

COPY go.mod go.sum ./
RUN go mod download && go mod verify

COPY cmd ./cmd
COPY internal ./internal

RUN go build -trimpath -ldflags="-s -w" -o /out/setu-api ./cmd/api \
 && go build -trimpath -ldflags="-s -w" -o /out/setu-migrate ./cmd/migrate

# Minimal runtime stage: CA certificates, migrations, non-root user, no build
# tooling or source tree. Local development only; not a production hardening
# claim.
FROM alpine:3.22

# Upgrade installed 3.22 packages (busybox, libssl3, libcrypto3, musl, ...) so OS
# security fixes from the Alpine 3.22 repositories are applied, not just ca-certificates.
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates \
 && addgroup -S -g 10001 setu \
 && adduser -S -D -H -u 10001 -G setu setu \
 && mkdir -p /app/migrations /var/lib/setu/email \
 && chown -R setu:setu /app /var/lib/setu/email

COPY --from=build /out/setu-api /usr/local/bin/setu-api
COPY --from=build /out/setu-migrate /usr/local/bin/setu-migrate
COPY --chown=setu:setu migrations /app/migrations
COPY scripts/api-entrypoint.sh /usr/local/bin/setu-entrypoint

WORKDIR /app
USER 10001:10001
EXPOSE 8090

ENTRYPOINT ["/usr/local/bin/setu-entrypoint"]
CMD ["/usr/local/bin/setu-api"]
