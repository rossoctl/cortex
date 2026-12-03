# AuthBridge proxy-sidecar combined image — cortex (HTTP
# forward + reverse proxies, no Envoy / no gRPC, full plugin set) in
# a single container.
#
# The agent uses HTTP_PROXY env var to route outbound traffic through
# the forward proxy; inbound traffic flows through the reverse proxy
# that takes over the agent's original port. SPIFFE credentials are
# obtained in-process via go-spiffe's WorkloadAPI client (no
# spiffe-helper sidecar binary).
#
# Uses alpine base (~5 MB) — needs bash for the supervisor entrypoint.
# cortex is CGO_ENABLED=0 static, so musl is fine.
#
# Build context: . (repository root; needs access to core/ and cmd/cortex/)
#
# core embeds github.com/rossoctl/context-guru (a published module, fetched via
# GOPROXY like any other dependency). It builds pure-Go — skeleton's cgo is behind
# the cg_skeleton build tag — so CGO_ENABLED=0 below stays correct.

# Stage 1: Build cortex binary.
# `-ldflags="-s -w"` drops the symbol table and DWARF debug info to
# shave ~30% off the binary. Go's runtime keeps `pclntab` separately,
# so panic stack traces still show function names.
FROM golang:1.26-alpine@sha256:9ce231b28998b32e116927c61aa5c406183061d4f3f2d61b292c88e7f6bdf7ca AS builder

RUN apk add --no-cache git

WORKDIR /app

ENV GOWORK=off
# Copy only the module files first, so the download layer below stays cached
# until a go.mod or go.sum changes. go mod download needs the go.mod of each
# replace target: core, core/storage/redis and cmd/agentop. Miss one and the
# download layer fails with "reading ../<dir>/go.mod: no such file or directory"
# before any source is copied.
COPY core/go.mod core/go.sum core/
COPY core/storage/redis/go.mod core/storage/redis/go.sum core/storage/redis/
COPY cmd/agentop/go.mod cmd/agentop/go.sum cmd/agentop/
COPY cmd/cortex/go.mod cmd/cortex/go.sum cmd/cortex/
RUN cd cmd/cortex && n=0; until go mod download; do n=$((n+1)); [ "$n" -lt 3 ] || exit 1; sleep 5; done

COPY core/ core/
# The agentop commands: cmd/cortex imports cmd/agentop/cli, so `cortex agentop
# <sub>` is in the image too. The shim in cmd/agentop itself is not built here —
# an image has no second binary to install — but its directory comes along,
# since the module is one replace target.
COPY cmd/agentop/ cmd/agentop/
COPY cmd/cortex/ cmd/cortex/

# Plugins are all opt-in, so a build with no tags registers none. Such an image
# is never a valid artifact: it crash-loops on any config naming a plugin, and
# degrades to a silent pass-through proxy on a config naming none. Fail here
# instead of at deploy. Pass a profile from scripts/profile-tags.
ARG GO_BUILD_TAGS=""
RUN test -n "${GO_BUILD_TAGS}" || { \
      echo "GO_BUILD_TAGS is required: plugins are opt-in and an untagged build registers none." >&2; \
      echo "Pass a profile, e.g. --build-arg GO_BUILD_TAGS=\"\$(go -C scripts/profile-tags run . full)\"" >&2; \
      exit 1; }
# VERSION is the image tag (build.yaml passes it): the metrics push sends it as service.version.
ARG VERSION=dev
RUN cd cmd/cortex && CGO_ENABLED=0 GOOS=linux go build -tags "${GO_BUILD_TAGS}" -ldflags="-s -w -X main.version=${VERSION}" -o /cortex .

# Stage 2: Runtime — alpine (has bash, ~5 MB base)
FROM alpine:3.20@sha256:beefdbd8a1da6d2915566fde36db9db0b524eb737fc57cd1367effd16dc0d06d

RUN apk add --no-cache bash ca-certificates

COPY --from=builder --chmod=755 /cortex /usr/local/bin/cortex
COPY --chmod=755 cmd/cortex/entrypoint.sh /usr/local/bin/entrypoint.sh

USER 1001

EXPOSE 8080 8081 9091 9093 9094

ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
