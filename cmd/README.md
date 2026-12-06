# Cortex binaries

Two sidecar binaries, `cortex` and `cortex-envoy`, plus the `agentop` shim.
The table below shows which are published.

`cortex` carries the commands as well: `cortex <command>` runs
[`agentop/cli`](agentop/cli/), the TUI and the setup, service, doctor, update,
configure, cost and export commands. `agentop` is a small shim that execs
`cortex "$@"`, so every existing `agentop …` command, script and service unit
keeps working. One binary means one version number: two of them could disagree about
each other, and did — see
[issue #2304](https://github.com/rossoctl/cortex/issues/2304).

The shim finds its `cortex` beside itself first and then on `PATH`. Beside first is
what makes `install.sh` work: it stages both binaries in one directory and runs the
staged `agentop setup --from <stage>` from inside it, before anything is on `PATH`.

Proxy and envoy each pin one deployment shape and refuse a mismatching
`mode:` at boot. Mode is selected at
build time by which binary you run, not at runtime via a flag. The `authbridge-lite`
and `authbridge-cpex` images are build variants of the proxy binary, not
separate binaries: `lite` is the proxy Dockerfile with the `lite` profile's
tags, `cpex` is `cortex` built with cgo and the `cpex` tag (see
[cpex builds](#cpex-builds)).

## Binaries

| Directory | Mode | Listeners | Plugins | Image (CI) |
|---|---|---|---|---|
| [`cortex/`](cortex/) | `proxy-sidecar` (default) | HTTP forward + reverse proxies | full, incl. parsers (see [`../scripts/profile-tags`](../scripts/profile-tags)) | not published since the operator was archived; `cmd/cortex/Dockerfile` builds it locally as `authbridge` |
| [`cortex-envoy/`](cortex-envoy/) | `envoy-sidecar` | gRPC ext_proc on `:9090` (hooked into Envoy) | full | `ghcr.io/rossoctl/cortex/authbridge-envoy` |
| `cortex-extproc` _(image of `cortex-envoy`; `cmd/cortex-envoy/Dockerfile.extproc`)_ | `envoy-sidecar` | gRPC ext_proc on `:9090` (a platform runs its own Envoy) | the `envoy` profile | `ghcr.io/rossoctl/cortex/cortex-extproc`. cortex-envoy alone, distroless static, no Envoy and no shell. The name follows the product, because no other repository selects it by name yet. `authbridge-envoy` does not change |
| `authbridge-lite` _(build variant of `cortex`)_ | `proxy-sidecar` | HTTP forward + reverse proxies | lite — `cortex` built with the `lite` profile, a sidecar minimum (see [`../scripts/profile-tags`](../scripts/profile-tags)) | not published; build `cmd/cortex/Dockerfile` with the `lite` profile |
| `authbridge-cpex` _(build variant of `cortex`; [`cortex-cpex/`](cortex-cpex/) holds its Dockerfile and FFI pins)_ | `proxy-sidecar` | HTTP forward + reverse proxies | the `cpex` profile: sidecar plugins + `cpex` (needs cgo; links `libcpex_ffi.a` from the CPEX release pinned in `CPEX_FFI_VERSION`) | not published; build `cmd/cortex-cpex/Dockerfile` locally |
| [`agentop/`](agentop/) — the shim; [`agentop/cli/`](agentop/cli/) is the commands, linked into `cortex` | n/a | n/a | n/a | not published as an image; released as a binary by `release-binaries.yaml` |

Each sidecar binary directory contains `main.go`, `go.mod`/`go.sum`,
`Dockerfile`, and `entrypoint.sh`; `agentop/` has neither a Dockerfile nor an
entrypoint, since it ships as a binary rather than an image, and `cortex-cpex/`
has no Go code — only the image's `Dockerfile`, `entrypoint.sh` and the
`CPEX_FFI_*` pins. `cortex/go.mod` replaces `github.com/rossoctl/cortex/cmd/agentop`
with `../agentop`, as it does `core`: CI and the Dockerfiles build with `GOWORK=off`,
where only the replace resolves it.

The commands add about 9 MB to every `cortex` build, the images included —
mostly `sigstore-go`, which `cortex update` uses to verify a release's provenance.
Against that, a laptop installs one 74 MB binary and a 2 MB shim instead of 65 MB plus
25 MB. The images carry the authbridge
binary and — for the envoy variant — the Envoy proxy itself. There is
no bundled `spiffe-helper` daemon and no `SPIRE_ENABLED` gate: SVIDs
are fetched in-process by `core/spiffe`'s Provider over the SPIRE
Workload API.

## Configuration

Every sidecar binary accepts `--config <path>`, pointing
at the YAML config file the operator mounts at
`/etc/authbridge/config.yaml`. The config schema and per-plugin
options are documented in
[`../docs/plugin-reference.md`](../docs/plugin-reference.md).
The session-events API at `:9094` is documented in
[`../docs/session-api.md`](../docs/session-api.md), hot-reload in
[`../docs/framework-architecture.md`](../docs/framework-architecture.md#9-config-hot-reload), and the supporting
ConfigMap contracts in
[`cortex-demos/CLAUDE.md`](https://github.com/rossoctl/cortex-demos/blob/main/CLAUDE.md#configmaps-and-secrets-expected-at-runtime).

The [hostegress build](#hostegress-build) also starts with no `--config` when
`MOCA_EGRESS_CONTROL_SOCK` is set, and needs no `PATH` or `HOME`. It then
requires `MOCA_EGRESS_CONTROL_UIDS` and, as moca's own egress proxy does,
`MOCA_EGRESS_ALLOW`, in moca's grammar (`host[:port]`, `*.suffix`, or `*`
alone for allow-all). `MOCA_EGRESS_ALLOW` is
required whenever `MOCA_EGRESS_CONTROL_SOCK` is set, with or without
`--config`. When both are set, `listener.egress_allow_hosts` wins, and keeps
its strict `host:port` grammar. It runs a built-in
config ([`cortex/hostegress.yaml`](cortex/hostegress.yaml)): the forward proxy
with the egress guard on, no transparent listener, no session store, no
hot-reload, and every listener on a loopback port the kernel picks. A local
process can reach that TCP forward proxy on `127.0.0.1`, but it refuses every
request with `403 no_binding`: only requests on the VM listeners have a
binding. On `SIGTERM` it stops at once, as moca's
egress proxy does: it closes every listener and open connection, then exits 0.
The socket, the uids and the allow list have no defaults here, so whatever
starts it sets each one explicitly. It also reads moca's
`MOCA_EGRESS_IDLE_TIMEOUT_S` (default 300), `MOCA_EGRESS_RESPONSE_HEADER_TIMEOUT_S`
(default: the idle value), `MOCA_EGRESS_RESOLVER` (`host:port`) and
`MOCA_EGRESS_PERMIT_CIDRS` (comma list). The timeouts take positive integers
only; zero is refused. A bad value is a startup error that names the variable;
an error never prints a CIDR value. A credential setting without
`MOCA_EGRESS_CREDENTIALS_URL` is a startup error; credentials themselves are
#2088. With the socket set, `listener.egress_guard.enabled` must be true. It
warns at startup naming any other `MOCA_EGRESS_` variable that is set, since
this config reads none of them. The VM control channel's notes
([`cmd/cortex/internal/vmcontrol`](../cmd/cortex/internal/vmcontrol/CLAUDE.md)) give the
full rules.

Every `cortex` build sends systemd `READY=1` once it serves, when
`NOTIFY_SOCKET` is set, so it can run as a `Type=notify` unit. Under
`--supervise` the proxy child sends it, so such a unit needs
`NotifyAccess=all`.

## Ports

**Proxy-sidecar (`cortex`, and its `authbridge-lite` and `authbridge-cpex` image variants):**

| Port | Purpose |
|---|---|
| 8080 | Reverse proxy (inbound, `inbound_interception: reverse-proxy` — the default) |
| 8081 | Forward proxy (outbound; HTTP_PROXY target) |
| 8082 | Transparent egress listener (enforce-redirect capture target) |
| 8083 | Transparent inbound listener (`inbound_interception: transparent`) |
| 9091 | Health (`listener.health_addr`) |
| 9093 | Stats / config inspection |
| 9094 | Session Events API (consumed by `cortex observe`) |

`8080` and `8083` are mutually exclusive: `inbound_interception` picks one
inbound mechanism, and the preset fills only that one's address.

All of these are overridable, which matters for running two proxies on one host:
a second instance on the default ports dies on a bind conflict. They are not all
under the same config key — everything above is a `listener.*` address except
`9093`, which is `stats.address`. The defaults bind every interface, which
is what Kubernetes probes and sidecar traffic need but not what a laptop wants;
local single-host setups typically pin them all to `127.0.0.1`. `cortex
--local` ships exactly such a config — see
[`docs/laptop-token-savings.md`](../docs/laptop-token-savings.md).

`8082` and `8083` are the iptables REDIRECT targets installed by
[`proxy-init`](../deploy/proxy-init/) and must match its `TRANSPARENT_PORT` /
`INBOUND_TRANSPARENT_PORT`. A mismatch redirects traffic to a dead port.

### Listener roles and interception (proxy-sidecar)

- `listener.roles` — which proxies run in proxy-sidecar mode. Empty (the
  default) runs **both** the reverse proxy (inbound) and the forward proxy
  (outbound). Set a subset to run a single shape: `roles: [forward]` is
  egress-only (the laptop TLS-bridge shape), `roles: [reverse]` is
  inbound-only JWT validation. `reverse_proxy_backend` is required only when
  the reverse role is active. Ignored outside proxy-sidecar mode.
- `listener.inbound_interception` — how inbound traffic reaches the reverse
  proxy's pipeline, with the reverse role active:
  - `reverse-proxy` (default) — the operator binds the sidecar on the agent's
    original port and relocates the agent to a free one ("port stealing"), so
    the Service needs no patching. Forwards to `reverse_proxy_backend`.
  - `transparent` — proxy-init PREROUTING-REDIRECTs inbound TCP to
    `listener.transparent_inbound_addr` (`:8083` by default); the listener
    recovers the port the client actually addressed via `SO_ORIGINAL_DST` and
    forwards there over loopback. The agent keeps its own port and every port
    it listens on is covered — not just the first declared one. Requires
    proxy-init (`NET_ADMIN`) and is Linux-only.
- `listener.transparent_proxy_addr` — the outbound transparent listener
  (`:8082` by default in the proxy-sidecar / lite presets) that
  enforce-redirect mode REDIRECTs the agent's bypass egress to. Binding it is
  harmless when nothing is redirected to it — cooperative HTTP_PROXY
  deployments simply never receive connections on it.

**Envoy-sidecar (`cortex-envoy`):**

| Port | Purpose |
|---|---|
| 15123 | Envoy outbound listener (iptables redirects here) |
| 15124 | Envoy inbound listener |
| 9090 | gRPC ext_proc (called by Envoy) |
| 9901 | Envoy admin |

## Choosing a binary

- **Default deployment**: use `cortex`. No Envoy, observable via
  `cortex observe`. Cooperative egress (HTTP_PROXY) needs no iptables; the always-on
  `enforce-redirect` egress guard and the opt-in transparent inbound listener
  both use [`proxy-init`](../deploy/proxy-init/).
- **Need ambient/transparent interception via Envoy**: use
  `cortex-envoy`. Requires the [`proxy-init`](../deploy/proxy-init/)
  iptables init container.
- **Size-constrained, no protocol-aware events needed**: use the
  `authbridge-lite` image — the `cortex` binary built with the
  `lite` profile from `scripts/profile-tags` (a sidecar
  minimum). Same listener layout, but without parsers/OPA — the viewer
  will only see denial events and basic auth-level invocations, not
  full A2A/MCP/Inference protocol context.

## hostegress build

`hostegress` is `cortex` built with the `hostegress` profile: the shared egress
proxy on a MOCA host. It is the one build that links the moca driver
(`include_driver_moca`), the VM control channel that
[`cmd/cortex/internal/vmcontrol`](../cmd/cortex/internal/vmcontrol/CLAUDE.md) describes, and
it carries `static-inject`. CI builds and tests it, and runs moca's egress
conformance suite against it (see
[`scripts/moca-conformance/`](../scripts/moca-conformance/));
each release publishes it as `cortex-hostegress_<ver>_linux_amd64.tar.gz`
and `cortex-hostegress_<ver>_linux_arm64.tar.gz` (the binary inside is
`cortex`), for moca's KVM hosts. There is no darwin or windows file and no
image.
The channel runs on Unix only: a non-Unix `hostegress` build exits at startup
when `MOCA_EGRESS_CONTROL_SOCK` is set. Every other `cortex` build ignores
the VM control channel's variables (`MOCA_EGRESS_CONTROL_*`, `MOCA_TENANCY`,
`MOCA_EGRESS_MAX_*`, `MOCA_EGRESS_ALLOW`, the timeouts, `MOCA_EGRESS_RESOLVER`,
`MOCA_EGRESS_PERMIT_CIDRS`), and warns at startup when `MOCA_EGRESS_CONTROL_SOCK` is
set.

## cpex builds

The `cpex` plugin links `libcpex_ffi.a` through cgo, so it is only in builds
of `cortex` made with cgo, the `cpex` build tag, and a profile that carries
the plugin. [`../scripts/fetch-cpex-ffi.sh`](../scripts/fetch-cpex-ffi.sh)
downloads and verifies the library pinned in `cortex-cpex/`.

- **`authbridge-cpex` image** — `cortex-cpex/Dockerfile` builds `cmd/cortex`
  with the `cpex` profile against the musl library, and installs it as
  `/usr/local/bin/cortex-cpex` so the entrypoint and container args are
  unchanged.

The laptop build (`make cortex-cpex`) is removed. The image is the only cpex
build left, so Kubernetes use is unchanged.

The image used to run its own `main.go`, a reduced copy of `cortex`'s. With
the same config, the `cortex` build differs from it in these ways:

- It binds the transparent egress listener (`:8082`), as the `authbridge`
  image does, so `enforce-redirect` egress works. Nothing reaches it without
  `proxy-init`'s iptables rules.
- It logs as `binary=cortex` instead of `cortex-cpex`.
- It honors the options the old main ignored — `listener.roles`,
  `inbound_interception`, `skip_hosts`, `tls_bridge` — and serves `/v1/usage`.
  The cost ledger and session archive stay off in a pod.
- It builds the SPIFFE provider only when something consumes it — mTLS,
  `identity.type: spiffe`, or a cpex `workload.audience` — rather than whenever
  a `spiffe:` block is present.
- `--supervise` exists but is not used by the entrypoint.
