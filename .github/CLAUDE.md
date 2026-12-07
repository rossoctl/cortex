# .github — agent notes: CI, images and releases

Loaded by Claude Code when you read a file under `.github/`. The repo-wide rules,
including the PR title format and the Go checks that CI gates on, are in the root
[`CLAUDE.md`](../CLAUDE.md).

## CI/CD Workflows

| Workflow | Trigger | Purpose |
|----------|---------|---------|
| `ci.yaml` | PR, push to main/release-*, nightly schedule | Pre-commit; `go vet`, build and tests for all 7 modules, and for each `cmd/cortex` and `cmd/cortex-envoy` profile that `Build + test each shipped profile` builds (`local`, `full`, `lite`, `hostegress`, `envoy`), failing any but `hostegress` that links `cmd/cortex/internal/vmcontrol`; a macOS job for `peerproc`, `tlsbridge`, `cmd/cortex` and `cmd/agentop`; a Windows job that builds core and `cmd/cortex` and tests `bootstrap`, the session archive and the cost ledger, without `-race` (`go-ci-windows`); the cgo `cpex` builds (`go-ci-cpex`); `go mod tidy -diff` for all 7 modules; proxy-init iptables, Python, install-script, release-notes-script, release-promote-script, `check-hostegress-driver.sh` and `ci_unacquired.sh` tests; and moca's egress conformance suite against the `hostegress` build (`moca-conformance`, see [below](#moca-conformance)). The README demo job runs as 3 legs (`asset`, `stills`, `rest`), and lint runs in `rest`; on a PR the demo legs run only when `scripts/readme-demo/` or `docs/assets/` changed, and a `core/` or `cmd/agentop` break lands on the push run to main (see `main-failure-report.yaml`), and a nightly scheduled run finds a stale demo asset within a day. When `dependabot-tidy.yml` pushes a tidy commit, it closes and reopens the PR. GitHub holds the reopened CI run until a maintainer approves it. The agentop job runs `cmd/agentop/cli` and `cmd/agentop/tui` through `scripts/dev/go-test-shards.sh -race -coverprofile`, and prints one coverage total; the other agentop packages, the shim in `cmd/agentop` included, run in one `go test`. `go fmt` rewrites rather than fails, so it does not gate. On a PR, the `changes` job lists the changed files, and each job runs only when one of its paths changed (`core/` runs every Go job). Pre-commit, plugin profiles, Python tests and the tidy check always run. A draft PR runs no job in `ci.yaml`, `build.yaml`, `codeql.yaml`, `praxis.yaml` or `security-scans.yaml`: each job has `if: github.event.pull_request.draft != true`, and `ready_for_review` starts the first full run. In `ci.yaml` only `changes` and the jobs with no `needs` carry the `if`, because a job whose `needs` skipped also skips. A new job with no `needs` must carry it too. A push runs every job, and so does a PR that changes `ci.yaml` or `go.work`. Give a new job a path rule there. A test that reads a file outside its module (a doc, the `Makefile`, `cmd/` source from core) needs that file in its job's rule too |
| `build.yaml` | Tag push (`v*`), push to main, manual; PRs to main build amd64 only, and only when the packaging paths in the workflow's `paths:` filter changed (Go source is excluded: `ci.yaml` builds the same binaries with the same tags) | Multi-arch Docker builds for the three images below. Every Go image passes `GO_BUILD_TAGS` naming a profile — plugins are all opt-in, so an image built without tags registers none. The matrix uses `fail-fast: false`. There is no `type=gha` layer cache: its blobs evicted the Go caches from the repo's 10 GB Actions cache. The Dockerfiles download modules in their own layer, with up to 3 tries |
| `praxis.yaml` | PR to main/release-*, push to main, on `praxis/**`, `docs/praxis-policy.md` or the Go parser paths it ports | `cargo fmt --check`, clippy and tests for `praxis/`. A failure blocks only when `praxis/`, the policy page, the workflow, or the Go side of praxis mode (the hop, the egress listener, `cmd/cortex`'s praxis wiring) changed |
| `security-scans.yaml` | PR to main | Dependency review, shellcheck, YAML lint, Hadolint, Bandit, Trivy |
| `codeql.yaml` | PR to main (skips `**.md`), every push to main | CodeQL for Go and Python. The push run is the baseline that the PR check compares with, so an alert already on main is not new for a PR |
| `scorecard.yaml` | Weekly / push to main | OpenSSF Scorecard security health metrics |
| `praxis-latest.yaml` | Weekly (Monday), manual | Builds and tests `cortex-gateway` against the newest Praxis on crates.io. On failure it opens one issue, or comments on the open one. It blocks nothing |
| `release-binaries.yaml` | Tag push (`v*`), manual; push to main publishes the main-latest channel when `MAIN_CHANNEL_ENABLED` is set | Release tarballs — see [Release binaries](#release-binaries) |
| `ci-rerun-unacquired.yaml` | `workflow_run` after a failed `ci.yaml` run | Reruns the failed jobs when every failed job got no hosted runner (GitHub gives up after about 15 minutes, mostly on `macos-latest`). It stops at attempt 4, and it skips a PR run that a newer run replaced, because that rerun cancels the newer run. `scripts/ci_unacquired.sh` decides, and holds the attempt limit |
| `main-failure-report.yaml` | `workflow_run` after a `CI` or `Build-Publish` run | When a run on main fails (a push or the nightly schedule), opens one issue ("Main branch CI failed") or comments on the open one. A CI run whose every failed job got no runner is not reported while `ci-rerun-unacquired.yaml` will rerun it, and is reported as such once no rerun is left (`scripts/ci_unacquired.sh`). Nobody watches the Actions tab for a red main, and the demo and Docker PR gates lean on main-run detection. Close the issue once main is green again |
| `pr-verifier.yml` | PR | PR title check |
| `spellcheck_action.yml` | PR | Spellcheck on markdown files — **disabled** (`if: false`) |
| `site-dispatch.yaml` | Push to main on `scripts/install.sh`, manual | Sends `docs-updated` to `rossoctl/.github`, so the site's `/cortex/install.sh` copy updates in minutes, not at its daily schedule. Needs the `SITE_DISPATCH_TOKEN` secret; without it, a warning only |

Also: `release-smoke-linux.yaml` and `release-smoke-macos.yaml` (install a just-published release as a user does, on each platform; both counted by `scripts/collect-install-stats.sh`), `release-promote.yaml` (see [Release binaries](#release-binaries)), `dependabot-tidy.yml`, `install-stats.yaml`, `project.yml`, `self-assign.yml`, `stale.yaml`.

**Give each setup-go cache key one job per OS.** The key is the hash of
`cache-dependency-path`, and setup-go saves only when the key misses. The first job
that ends saves the key, and every later job restores that cache and does not save.
In #2311, the short moca job saved the cortex leg's key with no `-race` builds, and
the cortex leg went from 2.7 to 6.6 min. A second job on the same key sets `cache: false`.

### moca-conformance

The job builds moca's `moca-egress-conformance` runner from a clone of
`rossoctl/moca` at the commit in `scripts/moca-conformance/MOCA_COMMIT`, runs
it against the `hostegress` build, and hands the output to
`scripts/moca-conformance/check.sh`. It passes while the failing cases are
exactly those in `known-failures.txt`, so a fix removes its line. Add a name
only in a change that moves `MOCA_COMMIT`; otherwise fix what broke the case.

To move to a newer moca, set `MOCA_COMMIT` to that commit, build the runner
and `hostegress` as the job does, and run
`moca-egress-conformance -bin <cortex>` (its listeners bind `127.0.0.1:0`, so
it leaves a running Cortex alone). List each new failure under the issue that
will make it pass.

## `cortex` carries the commands

`cmd/cortex` imports `cmd/agentop/cli`, so one binary is both the proxy and
`cortex <command>`; `cmd/agentop` itself is a shim that execs it. Three
consequences land in this directory:

- **Both `cortex` Dockerfiles must `COPY cmd/agentop/`** — `cmd/cortex/go.mod`
  replaces that module with `../agentop`, and `go mod download` reads the go.mod of
  every replace target. Miss it and the download layer fails inside `docker build`
  only: no local build, no `go vet` and no unit test sees it, so it lands on a push
  or a tag. `core/audits`'s `TestDockerfilesCopyEveryReplaceTarget` is the guard;
  adding a replace to `cmd/cortex` is a two-file change.
- **A change under `cmd/agentop/` changes the `cortex` binary**, so `ci.yaml`'s
  `changes` job runs the `cortex` matrix leg and the `cpex` leg on it too.
- **One version number.** `release-binaries.yaml` stamps `-X main.version` into
  `cortex` only; the shim declares no version symbol and answers `--version` by
  exec'ing cortex. `dependabot.yml` needs agentop's indirect pins repeated under
  `/cmd/cortex`, since a bump arriving through cortex's own go.mod does not consult
  the `/cmd/agentop` entry.

## Container Images

All images are pushed to `ghcr.io/rossoctl/cortex/` from `build.yaml`:

| Image | Source | Description |
|-------|--------|-------------|
| `authbridge-envoy` | `cmd/cortex-envoy/Dockerfile` | envoy-sidecar combined image: Envoy + cortex-envoy (ext_proc, `envoy` profile) |
| `cortex-extproc` | `cmd/cortex-envoy/Dockerfile.extproc` | cortex-envoy alone (ext_proc, `envoy` profile), distroless static, no Envoy and no shell, for a platform that runs its own Envoy. Published as `ghcr.io/rossoctl/cortex/cortex-extproc`. The name follows the product, because no other repository selects it by name yet. `authbridge-envoy` does not change |
| `proxy-init` | `deploy/proxy-init/Dockerfile.init` | Alpine + iptables init container (envoy-sidecar + proxy-sidecar enforce-redirect modes) |

CI no longer builds the legacy `authbridge-unified`, `authbridge-light`,
`client-registration` and `spiffe-helper` images. Older release tags still publish them.

CI also stopped building `authbridge`, `authbridge-lite`, `authbridge-cpex` and
`sparc-service`. The archived operator was the only thing that pulled the first
three, and it pins `v0.7.0-alpha.10`. `sparc-service` moved to
`rossoctl/cortex-demos` (`finance-sparc/sparc-service/`). The tags that are already
published stay in the registry. The Dockerfiles stay, for local builds:
`cmd/cortex/Dockerfile` (profile `full` or `lite`) and `cmd/cortex-cpex/Dockerfile`.
No CI job builds them now, so a change that breaks them shows up only in a local
`podman build`. `core/audits`'s `TestDockerfilesCopyEveryReplaceTarget` still checks
their `COPY` lines. `cmd/cortex-cpex/Dockerfile` needs the `cpex` tag and the plugin
tags of the `cpex` profile in `GO_BUILD_TAGS`; it reads the FFI pins in
`cmd/cortex-cpex/` itself.

### Adding a New Component Image to CI

1. Add an entry to the `build.yaml` matrix (`image_config` array), with `name`, `context` and `dockerfile` fields.
2. For a Go image, add a case to the "Resolve build args" step that sets `GO_BUILD_TAGS` from a profile. Without it, the Dockerfile fails.
3. The image is pushed to `ghcr.io/rossoctl/cortex/<name>`.

## Release binaries

`v*` tag pushes trigger `release-binaries.yaml`, which cross-compiles `cortex` and
`agentop` for linux/darwin × amd64/arm64 and attaches tarballs to the GitHub Release.
Its default `cortex` tarball, `cortex_<ver>_<os>_<arch>.tar.gz`, is built with the
default plugin set (the `full` profile). The `lite` profile does not ship, and opt-in plugins such as `sessionbudget` and
`context-guru` are built from source. To publish a pure-Go variant, append a
`<suffix>:<build-tags>` entry to the `proxy_variants` array in the workflow — never
enumerate combos.

The laptop cpex build is removed, and so is the `build-cpex` job. `publish` still
writes `cortex-cpex_*` tarballs for darwin/arm64 and linux/amd64/arm64, as copies of
the `cortex_*` ones: an agentop from before the removal asks for that name, and the copy
lets it move a cpex install to the default build. `install.sh --cpex` exits with an error that
names `--praxis` and `docs/praxis-policy.md`. An install that runs a cpex build moves to
the default `cortex` on `cortex update`, which prints one line that says so. When
its config names the `cpex` plugin, the update stops before it downloads, because the
default `cortex` does not start on that config.

The praxis-mode gateway ships as `cortex-gateway_<ver>_<os>_<arch>.tar.gz`, from the
`build-gateway` matrix job: darwin/arm64 natively, and linux/amd64 and linux/arm64 as
static musl binaries in `rust:alpine`. `scripts/build-gateway.sh` builds it and
`scripts/check-gateway-linkage.sh` checks that it is standalone. It is optional: a
failed `build-gateway` leg does not block the release.

The `hostegress` variant ships as `cortex-hostegress_<ver>_linux_<arch>.tar.gz`, for
linux/amd64 and linux/arm64 only, with the binary `cortex` inside. It is for moca's KVM
hosts, in place of `/usr/local/bin/moca-egress`. The build loop skips it for darwin and
windows, because the moca driver is Unix only and moca's hosts are Linux. The build job
runs `scripts/check-hostegress-driver.sh` on the linux/amd64 binary. The script starts
it with `MOCA_EGRESS_CONTROL_SOCK`, `MOCA_EGRESS_CONTROL_UIDS` (the runner's uid) and
`MOCA_EGRESS_ALLOW=example.com:443`, waits for the control socket to accept, and stops
it with `SIGTERM`. `publish` fails if either tarball is missing. `checksums.txt` lists
both, and both are attested.

The workflow's jobs are `version`, `build`, `build-gateway` (all
`contents: read`) and `publish`. Only `publish` writes. It refuses to publish unless
every expected tarball arrived, except the gateway tarballs: a missing one gives a
warning. It writes one `checksums.txt` over all of them, and attests every tarball's
build provenance.

A new stable release (`vX.Y.Z`) is created as a **prerelease**, so nothing installs it
yet. When both release smoke workflows have passed for the release run that published
it, `release-promote.yaml` (`scripts/release_promote.sh`) clears the flag. It also sets
Latest, unless a higher stable version exists. The promote workflow finds that release
run from the end of each smoke run's title, `, release run <id>`: a run started by
`workflow_run` records it nowhere else, so the smoke workflows' `run-name:` lines are
part of the contract. A tag push runs the `release-binaries.yaml` in the tagged commit, so
only a tag on a commit that has this step is staged at all: one on an older commit, such
as a backport from `release-0.6` or `release-0.7`, publishes an ordinary release that
takes Latest. Only a release the publish step **creates** is staged. An existing one
keeps its flags, because the auto-updater follows Latest both ways, and flagging a
live release would take installs back a version. CONTRIBUTING's "A release is tested
before it is Latest" is the maintainer-facing version.
