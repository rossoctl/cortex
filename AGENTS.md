# AGENTS.md - Cortex

**cortex** gives agent workloads zero-trust token management with no application code
changes: SPIFFE/SPIRE workload identity, inbound JWT validation, and outbound OAuth 2.0
token exchange (RFC 8693). It runs as a sidecar that
[rossoctl/operator](https://github.com/rossoctl/operator) injects, and as a laptop
service that `scripts/install.sh` installs. **The laptop service is the priority.**

Start with [`core/README.md`](core/README.md) (packages), [`cmd/README.md`](cmd/README.md)
(binaries, modes, ports), [`docs/README.md`](docs/README.md) (reference index) and
[`CONTRIBUTING.md`](CONTRIBUTING.md) (build, test, lint, PR titles).

This file is the guide for every coding agent in this repo. Claude Code reads it through
[`CLAUDE.md`](CLAUDE.md), which imports it. Edit this file, not that one.

## Work in your own git worktree

Several agent sessions run against this repo at once. A shared working tree lets one
session's `git checkout` rewrite another's files. If this session did not start in its own
worktree, run this from the top-level checkout before you start:

```sh
git fetch https://github.com/rossoctl/cortex.git main:refs/base/<topic>
git worktree add .claude/worktrees/<topic> -b <branch> refs/base/<topic>
git diff --no-index AGENTS.md .claude/worktrees/<topic>/AGENTS.md
```

- Put the worktree under `.claude/worktrees/`: it is gitignored, and the teardown below
  expects it. Claude Code then loads only one copy of this file: the top-level copy. Other
  agents can load the top-level copy, the worktree's, or both. Where the `diff` shows a
  difference, follow the worktree's lines.
- Fetch into `refs/base/<topic>`. Do not branch from `FETCH_HEAD`, because other sessions
  overwrite it. Do not use `refs/worktree/`, because git reserves that namespace.
- Stay in the worktree. Do not change the top-level checkout.
- If `worktree add -b` fails, run `git worktree list`. A live worktree on that branch
  means another session holds it: pick another name. No worktree means a leftover branch.
- Teardown, from the top-level checkout: `git worktree remove .claude/worktrees/<topic>`,
  then `git branch -d <branch>`, then `git update-ref -d refs/base/<topic>`. If `-d` says
  *not fully merged*, update `main` first. Use `-D` only to discard work.

**Worktrees do not isolate the running Cortex.** All sessions share one
`~/.cortex/config.yaml` and one proxy on `:47600`, and every session's `HTTPS_PROXY`
points at that proxy. `cortex service restart` and `make dev-install` restart the proxy and
cut every attached session. `cortex setup`, `cortex service install` and
`scripts/install.sh` (which runs `agentop setup`) can restart it when they have something
to change. Coordinate before you run any of them.

## Commits and PRs

- Sign off every commit (`git commit -s`). CI fails a PR without `Signed-off-by`.
- End commit messages and PR bodies with an `Assisted-By:` line that names the agent,
  such as `Assisted-By: Claude (Anthropic AI) <noreply@anthropic.com>`. Never add
  `Co-Authored-By`, `Made-with` or `Generated with …` lines. Write the line yourself. The
  `commit-msg` hook rewrites a known AI tool's `Co-Authored-By` line as that tool's own
  `Assisted-By` line, but it runs only where a contributor has installed it.
- PR title: `<Prefix>: <Subject starting with uppercase>`. Prefixes are in
  [CONTRIBUTING.md](CONTRIBUTING.md#pr-title-convention).

## Naming: Cortex is the product, AuthBridge is the sidecar

The renames Kagenti → Rossoctl and abctl → agentop are complete. A new `kagenti` or `abctl`
string outside `docs/superpowers/` (old records there are frozen, but
new plans and specs still go there) is a mistake. The exceptions are code that removes a
pre-rename binary, and the v0.4 file name `kagenti-extensions_<ver>_checksums.txt` that
install-stats still counts.

The commands are now top-level `cortex` commands - `cortex doctor`, `cortex import`,
`cortex serve` - so new text says `cortex <command>`, not `agentop <command>`.
`agentop` stays as the name of the shim that execs `cortex`, and as a frozen name on
disk (`~/.cortex/agentop-config.yaml`, `AGENTOP_*`, the released tarball, the rc-file
markers); those keep it.

AuthBridge → Cortex is partial on purpose. Say **Cortex** for the product and its binaries
(`cortex`, `cortex-envoy`, `cortex-cpex`). Say **AuthBridge** for the injected sidecar
component and for these artifacts, which other systems address by name. **Do not rename
them:**

| Frozen name | Why |
|---|---|
| `authbridge`, `authbridge-envoy`, `authbridge-lite`, `authbridge-cpex` | Image names. The operator selects images by name |
| `authbridge-proxy` (container name) | The operator's `AuthBridgeProxyContainerName`. The binary inside is `cortex` |
| `x-authbridge-direction`, `x-authbridge-secret` | Wire protocol |
| `AUTHBRIDGE_*` | Env vars that users can have set |
| `authbridge-config{,-<agent>}`, `authbridge-runtime{,-config,-mtls}`, `authproxy-routes` | ConfigMaps that the operator creates and mounts |
| `/etc/authbridge/config.yaml` | The operator's volume spec |
| `abph_` | Credential-handle prefix, on the wire |
| `Spec.AuthBridgeMode`, `rossoctl.io/authbridge-mode` | The operator's CRD field and annotation. A rename needs coordinated PRs in two repos |

`authbridge-proxy` also survives where code stops, removes or adopts a v0.7.0 install.

## Nested CLAUDE.md files

Claude Code loads one of these when it reads a file in its directory, but not when it only
greps there. Other agents may not load them at all. Read the file before you change code
in its directory:

| File | Covers |
|---|---|
| [`core/plugins/CLAUDE.md`](core/plugins/CLAUDE.md) | Inbound JWT validation, outbound token exchange, route resolver, credential files |
| [`cmd/cortex/internal/vmcontrol/CLAUDE.md`](cmd/cortex/internal/vmcontrol/CLAUDE.md) | The MOCA SBX VM control channel |
| [`deploy/proxy-init/CLAUDE.md`](deploy/proxy-init/CLAUDE.md) | `init-iptables.sh` |
| [`.github/CLAUDE.md`](.github/CLAUDE.md) | CI workflows, container images, release binaries |

## Rules that break silently

- **Plugins are opt-in build tags.** Each plugin is in `core/plugins/all/plugins_<name>.go`
  behind `//go:build include_plugin_<name>`. A build with no `-tags` rejects every config.
  Tag sets come from [`scripts/profile-tags`](scripts/profile-tags/).
  A profile can also carry a driver, `include_driver_<name>`, for one host's control
  protocol: `hostegress` alone carries `moca` ([`cmd/cortex/internal/vmcontrol`](cmd/cortex/internal/vmcontrol/CLAUDE.md)).
- **Plugin contracts** are in [`docs/plugin-reference.md`](docs/plugin-reference.md). Read it
  before you add or change a plugin: body capabilities (`WritesResponseBody` controls SSE
  streaming), `MetricsProvider` forwarding through `configuredPlugin`, and `IsAction`
  classification.
- **`core/` is consumed outside this repo.** Removing exported API there is a cross-repo
  change.
- **The session API (`:9094`, `:47601` on a laptop) has no authentication**, and its
  payloads hold raw prompts and completions. Before you change `core/sessionapi/`,
  `core/session/` or what a listener records, read [`docs/session-api.md`](docs/session-api.md).
  `DELETE` does not clear the accountant's per-session state. The context-guru plugin
  erases its own (`pipeline.SessionEraser`, #1962); see that doc for what it keeps.
- **`listener.egress_allow_hosts` covers the forward proxy only.** The transparent listener
  and extproc do not consult it.
- **Memory changes:** measure `cortex` both as the proxy and as `cortex observe`
  — one binary now runs both — and remember that RSS is not heap.
- **Config hot-reload** does not apply every field. `validateReloadable` in
  `core/reloader/reloader.go` lists the fields that need a restart.

## Checks before you push

- Go: from each module that you touched, run `GOWORK=off go vet ./...` and `gofmt -l .`.
  Give `gofmt` a path: a bare `gofmt -l` reads stdin and exits 0.
  Of the two, only `vet` is a CI gate: CI's `go fmt` rewrites files and exits 0.
- If a change deletes a package or the last import of a dependency, run
  `go mod tidy -diff` in every module. CI gates on it.
- **The agentop commands are in `cmd/agentop/cli`, and `cortex` links them**, so
  `cortex <command>` and `agentop <sub>` are one code path; `cmd/agentop` itself is
  a shim that execs `cortex`. A change under `cmd/agentop/` changes the `cortex`
  binary: build and test `cmd/cortex` as well. `cmd/cortex/go.mod` replaces
  `github.com/rossoctl/cortex/cmd/agentop` with `../agentop`, which is what `GOWORK=off`
  builds resolve it through.
- `cmd/agentop/cli` tests are slow. While you work, run
  `scripts/dev/go-test-shards.sh -short cmd/agentop/cli`. Before you push, run the full
  commands in [CONTRIBUTING.md](CONTRIBUTING.md).
- Tests wait on events, not on the clock. Read
  [Tests and time](CONTRIBUTING.md#tests-and-time) before you write a test that waits.
  Mutation-check each fix: put the bug back and see the test fail.
- Log with `log/slog`.
- `deploy/proxy-init/init-iptables.sh` is `set -e` only. Do not add `pipefail`.
