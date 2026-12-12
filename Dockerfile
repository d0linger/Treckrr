# syntax=docker/dockerfile:1

# ---------- Build stage ----------
# Base images are pinned by DIGEST, not just by tag. A tag is mutable: alpine:3.24
# is rebuilt upstream whenever a package inside it is patched, so the same tag
# yields different content over time and two builds of identical source produce
# different images. Pinning makes a build reproducible and a rollback exact, and
# means a poisoned upstream tag cannot enter silently.
#
# The trade-off is deliberate: base security patches no longer arrive invisibly,
# they arrive as a Dependabot PR (the docker ecosystem updates the digest and
# keeps the tag comment in sync). That only works if those PRs get merged —
# pinning without that discipline freezes a known-vulnerable base, which is worse
# than following the tag. The weekly image scan in sbom.yml is the backstop that
# makes a stale pin visible.
#
# The build stage runs on the builder's own platform and cross-compiles for the
# target: a CGO-free Go build needs no emulation, so an arm64 image does not
# compile under QEMU. BuildKit sets BUILDPLATFORM, TARGETOS and TARGETARCH.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868 AS build

WORKDIR /src

# Dependencies in their own layer, from the COMMITTED go.mod/go.sum. Two reasons
# this is not `go mod tidy` over the full source tree:
#   - Integrity: tidy rewrites go.mod/go.sum, so a missing or wrong checksum is
#     silently added rather than failing the build. -mod=readonly (Go's default,
#     stated here so it cannot be lost to a stray GOFLAGS) makes the committed
#     checksums an enforced gate; `go mod verify` re-checks the downloaded
#     module cache against them.
#   - Caching: only go.mod/go.sum invalidate this layer, so a source-only change
#     no longer re-resolves and re-downloads the whole module graph.
COPY go.mod go.sum ./
RUN go mod download && go mod verify

COPY cmd ./cmd
COPY internal ./internal

# Build a static binary. CGO is off so the resulting binary is self-contained.
# TRECKRR_VERSION names the release (the publish workflow passes the git tag);
# the system page and the optional update check compare against it.
ARG TRECKRR_VERSION=dev
# Declared without a value so BuildKit's own platform values apply; an empty
# value (a builder without them) means the build stage's own platform.
ARG TARGETOS
ARG TARGETARCH
ENV CGO_ENABLED=0
RUN GOOS="$TARGETOS" GOARCH="$TARGETARCH" go build -trimpath -mod=readonly \
    -ldflags="-s -w -X github.com/d0linger/treckrr/internal/server.releaseVersion=${TRECKRR_VERSION}" \
    -o /out/treckrr ./cmd/treckrr

# ---------- Runtime stage ----------
FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc

# Non-root user & CA certs (for completeness; app talks only to local DB).
# postgresql18-client provides pg_dump/pg_restore for encrypted backups; the
# major version must match the Postgres server (postgres:18-alpine).
# Keep the versioned package: Alpine's default PostgreSQL may be a newer major
# (19 on Alpine 3.25), and its shared libpq follows that default. The 18 tools
# link against the newer libpq, which is supported; what has to stay on the
# server's major is pg_dump/pg_restore, and only the versioned package pins it.
# `apk upgrade` FIRST, and this is not optional hygiene. The digest pin above
# fixes the starting layer, which means the packages baked into it stay frozen at
# whatever Alpine shipped when that layer was built — while the Alpine repository
# keeps publishing security fixes for them. Without this the image ships
# known-vulnerable openssl for as long as the pin stands: the first run of the
# image scan caught exactly that, six fixed HIGH CVEs across libcrypto3, libssl3,
# libpq and postgresql18-client.
#
# Pinning and upgrading are complements, not alternatives: the pin makes the base
# layer reproducible, the upgrade makes the shipped packages current. Doing only
# the first is strictly worse than following the tag.
# Cache buster for the layer below, and only for that layer. `apk upgrade` pulls
# whatever Alpine currently ships, so a cached copy of this step silently ships
# the versions from whenever it was last built — which is precisely the staleness
# the upgrade exists to prevent. Publishing builds use no cache at all; the
# publish workflow still passes the run id here so its cached pull-request
# builds resolve packages afresh too. Local builds leave it at the default and
# keep full caching.
ARG APK_REFRESH=2026-12-02
RUN apk upgrade --no-cache \
	&& apk add --no-cache ca-certificates tzdata wget postgresql18-client \
	&& adduser -D -u 10001 treckrr
ENV TZ=Europe/Vienna
# The shipped 768 MiB profile starts with a 512 MiB Go heap ceiling, leaving
# room for pg_dump/pg_restore and /tmp. At startup Treckrr lowers this value for
# smaller cgroups; a stricter operator-set GOMEMLIMIT remains authoritative.
ENV GOMEMLIMIT=512MiB

# Provision the backup dir owned by the non-root app user. A named volume
# mounted here inherits this ownership on first creation, so uid 10001 can
# write dumps; without this, os.MkdirAll("/backups") / writing dumps fails
# with EACCES on a root-owned mount.
RUN mkdir -p /backups && chown treckrr:treckrr /backups
VOLUME ["/backups"]

WORKDIR /app
COPY --from=build /out/treckrr /app/treckrr
# So `docker exec treckrr-app treckrr restore …` resolves the binary.
ENV PATH="/app:${PATH}"

USER treckrr
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=3s --start-period=15s --retries=3 \
	CMD wget -qO- "http://127.0.0.1:${APP_PORT:-8080}/healthz" || exit 1

ENTRYPOINT ["/app/treckrr"]
