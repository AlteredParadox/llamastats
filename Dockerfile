# syntax=docker/dockerfile:1
# Container image for llamastats. Two stages: compile the static binary with
# the Go toolchain go.mod names, then copy it into a small Alpine runtime
# (Alpine for its CA bundle and a shell to debug with; the binary needs
# nothing else).
#
# The build stage runs on the BUILD platform and cross-compiles with GOARCH
# (pure Go: no cgo), so a multi-arch build needs no QEMU emulation.
#
# go.mod decides the compiler, not the builder image: GOTOOLCHAIN is set to
# the version go.mod names, so the image is built with exactly the Go the
# release binaries are built with (setup-go reads the same file) and the
# govulncheck job's stdlib findings are fixed in one place. The golang tag
# below is only the bootstrap; when it is newer than go.mod the matching
# toolchain is downloaded once per build (cached by buildx).
#
# Base images are pinned by digest like the workflow actions are pinned by
# SHA; Dependabot (docker ecosystem) refreshes them. Keep the tag in the
# comment so the pin stays readable.
#
#   docker build --build-arg VERSION=$(git describe --tags) -t llamastats .
#   docker run -d -p 8080:8080 -e PROMETHEUS_URL=http://prometheus:9090 llamastats

# --- build stage ------------------------------------------------------------
FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
WORKDIR /src

# Module download is its own layer so source edits do not refetch it.
COPY go.mod ./
# The `toolchain` line if present, else the `go` line: the same rule the go
# command applies. Written to a file so the build step reads the same value.
# (Standard library only, so there is no go.sum yet; add it to the COPY above
# if a dependency is ever introduced.)
RUN tc=$(sed -n 's/^toolchain //p' go.mod); [ -n "$tc" ] || tc="go$(sed -n 's/^go //p' go.mod)"; \
    echo "$tc" > /toolchain && GOTOOLCHAIN="$tc" go mod download

COPY . .
ARG TARGETOS TARGETARCH VERSION=dev
# Same flags as `make build`. THIRD_PARTY_LICENSES.md is taken as committed;
# the release workflow verifies it against the module graph before any image
# is pushed (make notices-check).
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOTOOLCHAIN="$(cat /toolchain)" \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/llamastats . \
 && go version -m /out/llamastats | head -1

# --- runtime stage ----------------------------------------------------------
FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc

RUN addgroup -S llamastats \
 && adduser -S -G llamastats -H -h /nonexistent llamastats

COPY --from=build /out/llamastats /usr/local/bin/llamastats

USER llamastats
EXPOSE 8080
# Point this at your Prometheus (or pass -prometheus=...).
ENV PROMETHEUS_URL=http://localhost:9090

# No -addr in CMD: a flag would override LISTEN_ADDR. The default is :8080.
ENTRYPOINT ["/usr/local/bin/llamastats"]
