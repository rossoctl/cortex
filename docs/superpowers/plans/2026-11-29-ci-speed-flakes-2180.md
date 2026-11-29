# CI speed, noise and security reject-path tests (#2180) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make CI faster and less noisy (README demo split, Dependabot skip, module download retries, image cache, `fail-fast: false`, sharded agentop tests) and add tests for the security reject paths that issue #2180 lists.

**Architecture:** Workflow and Dockerfile edits for changes 1, 2, 4 and 5. A `-coverprofile` flag on `scripts/dev/go-test-shards.sh` and a systemd drop-in in one test for change 6. New `_test.go` files, one tick seam in `core/config`, and one bug fix in `LazyJWKSVerifier` for change 3.

**Tech Stack:** GitHub Actions YAML, bash, Dockerfile, Go 1.26 (`go test -cover`, `go tool covdata`).

**Spec:** issue rossoctl/cortex#2180 (`gh issue view 2180 --repo rossoctl/cortex`). This plan names every decision that the issue leaves open.

**Base:** `d72a2e193d73bd72a3cff23a4bdcd493f95bb107` (rossoctl/cortex main, 2026-11-29). Line numbers below are at this commit.

## Global Constraints

- Sign off every commit (`git commit -s`). End each commit message with `Assisted-By: Claude (Anthropic AI) <noreply@anthropic.com>`. No `Co-Authored-By` line.
- PR title: `<Prefix>: <Subject starting with uppercase>`.
- Read `core/plugins/CLAUDE.md` before you change code in `core/plugins/`.
- Tests wait on events, not on the clock (CONTRIBUTING.md "Tests and time"). No `time.Sleep`, no polling loop, no `time.After` guard. The `check-test-timing` pre-commit hook checks this.
- Mutation-check each new test: put the bug back, see the test fail, then restore.
- Go: in each module that you change, `GOWORK=off go vet ./...` and `gofmt -l <path>` are clean.
- Log with `log/slog`.
- Do not rename frozen AuthBridge names (image names `authbridge*` stay).

## Decisions the issue leaves open

1. **Retry loop form.** The issue's `for i in 1 2 3; do go mod download && break; sleep 5; done` exits 0 after the third failure (the last command is `sleep`). Use this form everywhere instead, which exits 1 after 3 failures:
   `n=0; until go mod download; do n=$((n+1)); [ "$n" -lt 3 ] || exit 1; sleep 5; done`
2. **`scripts/profile-tags` has no `go.sum`** (it has no dependencies). Use `cache-dependency-path: scripts/profile-tags/go.mod`. It gets no download step.
3. **"Go jobs" for the Dependabot skip** are the 9 jobs whose id starts with `go-`: `go-ci-core`, `go-ci-core-macos`, `go-ci-windows`, `go-ci-cpex`, `go-ci-profile-tags`, `go-ci-redis`, `go-ci-readme-demo`, `go-ci-authbridge-cmd`, `go-tidy-check`. `go-tidy-check` is included because an untidy Dependabot commit is the main cause of its red runs. `pre-commit` and the non-Go jobs still run.
4. **Required checks.** `gh api repos/rossoctl/cortex/branches/main/protection` and `.../rules/branches/main` show no required status-check names (checked 2026-11-29). So the README demo job can change its name to `Go CI (README demo, <leg>)`.
5. **Download steps** go in: `go-ci-core`, `go-ci-core-macos`, `go-ci-windows`, `go-ci-cpex` (inside its `run == 'true'` gate), `go-ci-redis`, `go-ci-readme-demo`, `go-ci-authbridge-cmd`. Not in `go-ci-profile-tags` (no dependencies) or `go-tidy-check` (tidy needs more than `go mod download` fetches).
6. **"Load a new value when the file changes".** After a poller loads a value, it stops. Nothing re-reads a loaded file (`core/plugins/CLAUDE.md`, "Credential file race condition"). A new watcher is out of scope. "Changes" is tested as: the file exists but is empty at start-up (`ReadCredentialFile` refuses an empty file), then gets a value.
7. **Poll seam.** Add `config.WaitForCredentialFileTicks(ctx, path, ticks <-chan time.Time)`. Each plugin gets two unexported test fields: `credTicks <-chan time.Time` and `onCredLoaded func()`. Both are nil in production. This follows the seam style that CONTRIBUTING lists (`archive.WithTicks`, evolve's `joinHook`).
8. **`LazyJWKSVerifier` has a real bug** (measured 2026-11-29 with a temporary probe test). When the first JWKS fetch fails (HTTP 500), every later `Verify` fails with `fetching JWKS: cached object is not a Set (was <nil>)`, also after the endpoint recovers. `jwk.Cache.Register` fails only on a whitelist rejection, and nothing sets a whitelist, so the "init failed, try again" branch in `lazy.go` is not reachable today. Fix: the lazy init also does the first fetch, and it keeps the verifier only when that fetch succeeds. Then the existing retry branch does what its comment says.
9. **`policy.forbidden` (`tokenexchange/plugin.go:703`) is not reachable.** `core/auth` never returns 403 on the outbound path (all outbound deny statuses in `auth.go` are 401 or 503), and `p.inner` is a concrete `*auth.Auth`. It gets no test. Do not delete it in this work.
10. **Shard coverage flag.** `-coverprofile FILE`, the same name that `go test` uses. Each shard writes to its own `-test.gocoverdir`, which is the test-binary form of `GOCOVERDIR`.
11. **Systemd drop-in value:** `RestartSec=5` (1 was too short: CI saw the restart finish before `status` ran).

## Review Focus

1. A Dependabot Go PR where `dependabot-tidy.yml` itself fails: the Go jobs show as skipped (green) and nothing reopens the PR. The tidy job's own red check is the only signal. T1 does not hide that failure. The reviewer checks that the tidy job still fails loudly, and that a skipped job is not mistaken for a pass.
2. Shards of `cmd/agentop` that run at the same time against the one real systemd `--user` session on the runner (3 tests use `requireRealSystemd`). Checked at the base: the two supervisor tests use transient units with the PID in the name (`cortex-test-crash-<pid>.service`, `cortex-test-stop-<pid>.service`), and only `TestServiceLifecycle_RealSystemd` uses `cortex.service`. So the unit names do not conflict. T1's CI run on the PR is the test for other shared state (for example a port that the installed service binds). If a shard fails because of shared state, do not change the shard split in this work: report it in the PR.
3. A coverage total that is wrong after the merge: duplicate `mode:` lines, or a mode mismatch between shard profiles and the `go test` profile. T3's step 3 compares the merged total with a plain `go test -cover` total.
4. A failed shard that is hidden by the coverage merge: the script must still exit 1 and print the full output, also when `-coverprofile` is set. T3's tests check this.
5. A Docker layer that has no `go.mod` of a `replace` target (`core/storage/redis` for `cmd/cortex` and `cmd/cortex-envoy`): `go mod download` then fails at once. T2's step checks a local build of each Dockerfile.

---

### Task T1: ci.yaml and dependabot-tidy.yml (changes 1, 2, 4 for ci.yaml, 6 for the job)

**Depends on:** T3 (the agentop step calls `go-test-shards.sh -coverprofile`).

**Files:**
- Modify: `.github/workflows/ci.yaml`
- Modify: `.github/workflows/dependabot-tidy.yml:80` (the `if:` on "Re-trigger CI on the PR")

- [ ] **Step 1: README demo matrix** (`go-ci-readme-demo`, `ci.yaml:390-418`)

  `strategy: { fail-fast: false, matrix: { include: [...] } }` with 3 entries, each with `leg` and `filter`:

  | leg | filter |
  |---|---|
  | `asset` | `-run '^TestCommittedAssetIsCurrent$'` |
  | `stills` | `-run '^TestCommittedStillsAreCurrent$'` |
  | `rest` | `-skip '^(TestCommittedAssetIsCurrent\|TestCommittedStillsAreCurrent)$'` |

  The `\|` in the table is Markdown escaping only. In the YAML, write a plain `|`: `filter: "-skip '^(TestCommittedAssetIsCurrent|TestCommittedStillsAreCurrent)$'"`.

  Job name: `Go CI (README demo, ${{ matrix.leg }})`. Lint step: `if: matrix.leg == 'rest'`. Test step: `go test -count=1 -v ${{ matrix.filter }} ./...`. Keep the existing comments. Add a comment: separate jobs, not parallel processes, because the capture waits on wall-clock settles (`scripts/readme-demo/tuicapture.go:238`, the 400 ms timeout for each command). Add `cache-dependency-path: scripts/readme-demo/go.sum`.

- [ ] **Step 2: Cache paths.** In each `setup-go`:
  - `go-ci-profile-tags`: `cache-dependency-path: scripts/profile-tags/go.mod`
  - `go-ci-core-macos` and `go-ci-windows`: a block list of `core/go.sum`, `cmd/cortex/go.sum`, `cmd/agentop/go.sum`
  - `go-tidy-check`: `cache-dependency-path: "**/go.sum"`
  - The other Go jobs already list the right file.

- [ ] **Step 3: Download steps.** Before the first Build or Vet step of each job in Decision 5, add a step named `Download modules` that uses the loop in Decision 1. For the single-module jobs, run it in the job's default working directory. For `go-ci-core-macos` and `go-ci-windows`, use `working-directory: .` and loop over `core cmd/cortex cmd/agentop` with `go -C "$m" mod download` in the `until`. For `go-ci-cpex`, loop over `core cmd/cortex`, with `if: steps.changes.outputs.run == 'true'`.

- [ ] **Step 4: Dependabot skip.** On each of the 9 jobs in Decision 3, add:

  ```yaml
  if: ${{ !(github.actor == 'dependabot[bot]' && startsWith(github.head_ref, 'dependabot/go_modules/') && github.event.action != 'reopened') }}
  ```

  Add one comment above the first one. The comment says that `dependabot-tidy.yml` closes and reopens every Dependabot Go PR, and that the reopened run is the full run. On `push` events, `head_ref` is empty, so `main` always runs.

- [ ] **Step 5: dependabot-tidy.yml.** Remove `if: steps.commit.outputs.changed == 'true'` from "Re-trigger CI on the PR". Change the comment above it: CI skips the Go jobs on Dependabot's own commits, so the reopen is the only full run, also when tidy changed nothing. On `reopened`, the actor is `github-actions[bot]`, and the job's `if: github.actor == 'dependabot[bot]'` stops a loop.

- [ ] **Step 6: Agentop sharded Test step** (`go-ci-authbridge-cmd`, `ci.yaml:506-511`). Keep the `AGENTOP_SYSTEMD_TESTS` env. Run:

  ```bash
  if [ "${{ matrix.binary }}" = agentop ]; then
    ../../scripts/dev/go-test-shards.sh -race -coverprofile "$RUNNER_TEMP/root.out" .
    ../../scripts/dev/go-test-shards.sh -race -coverprofile "$RUNNER_TEMP/tui.out" tui
    go test -v -race -coverprofile="$RUNNER_TEMP/rest.out" $(go list ./... | grep -v -e '/cmd/agentop$' -e '/cmd/agentop/tui$')
    { cat "$RUNNER_TEMP/root.out"; tail -n +2 "$RUNNER_TEMP/tui.out"; tail -n +2 "$RUNNER_TEMP/rest.out"; } > cover.out
  else
    go test -v -race -coverprofile=cover.out ./...
  fi
  go tool cover -func=cover.out | tail -1
  ```

  The step's shell is bash `-e`, so a failed shard script stops the step. The module path is `github.com/rossoctl/cortex/cmd/agentop` (checked 2026-11-29). At the base, `go list ./...` in `cmd/agentop` gives 13 packages, and the two `grep -v` patterns remove exactly 2 of them (the root and `tui`).

- [ ] **Step 7: Verify.** Run `python3 -c 'import yaml,sys; [yaml.safe_load(open(f)) for f in sys.argv[1:]]' .github/workflows/ci.yaml .github/workflows/dependabot-tidy.yml`. Expected: no error. If `actionlint` is on PATH, run it on both files: no new findings.

- [ ] **Step 8: Commit** `ci: Split the README demo job, skip untidy Dependabot Go commits, retry module downloads, shard agentop`.

### Task T2: Docker images (changes 4 for Dockerfiles and 5)

**Depends on:** none.

**Files:**
- Modify: `cmd/cortex/Dockerfile`, `cmd/cortex-envoy/Dockerfile`, `cmd/cortex-cpex/Dockerfile`
- Modify: `.github/workflows/build.yaml:45` (strategy) and the `build-push-action` step

- [ ] **Step 1: Dockerfiles.** In each builder stage, replace `COPY core/ core/` + `COPY cmd/<x>/ cmd/<x>/` with:
  1. `COPY` of only these files: `core/go.mod core/go.sum` to `core/`, `core/storage/redis/go.mod core/storage/redis/go.sum` to `core/storage/redis/`, and `cmd/<x>/go.mod cmd/<x>/go.sum` to `cmd/<x>/`. `<x>` is `cortex` for `cmd/cortex/Dockerfile` and `cmd/cortex-cpex/Dockerfile` (it builds `cmd/cortex`), and `cortex-envoy` for `cmd/cortex-envoy/Dockerfile`. Both cmd modules `replace` core and core/storage/redis, and `go mod download` needs the `go.mod` of each replace target.
  2. Move `ENV GOWORK=off` above it. In `cmd/cortex-cpex/Dockerfile`, also move `ENV GOTOOLCHAIN=auto` above it, because the toolchain download must happen before `go mod download`.
  3. `RUN cd cmd/<x> && n=0; until go mod download; do n=$((n+1)); [ "$n" -lt 3 ] || exit 1; sleep 5; done`
  4. Then the two original `COPY` lines of the source, and the build as before.
  Keep the `GO_BUILD_TAGS` check before the build. A comment says that the download layer is cached until a `go.mod` or `go.sum` changes.

- [ ] **Step 2: build.yaml.** Add `fail-fast: false` under `strategy:` of `build-and-push`. Add these lines to the `build-push-action` `with:`:

  ```yaml
  cache-from: type=gha,scope=${{ matrix.image_config.name }}
  cache-to: type=gha,mode=max,scope=${{ matrix.image_config.name }}
  ```

  The scope is the image name, so `authbridge` and `authbridge-lite` (same Dockerfile, different tags) do not overwrite each other's cache.

- [ ] **Step 3: Verify.** If `podman` or `docker` is available, build each Go image for amd64 with its profile, for example `podman build -f cmd/cortex/Dockerfile --build-arg GO_BUILD_TAGS="$(go -C scripts/profile-tags run . full)" .`. Expected: the build succeeds. Run it a second time after you touch a `.go` file: the `go mod download` layer shows as cached. If you cannot run a container build, write that in the task report. CI's `build.yaml` on the PR then builds the images. Check the YAML parse as in T1 step 7.

- [ ] **Step 4: Commit** `ci: Cache module downloads in image builds and stop one failed image from cancelling the rest`.

### Task T3: go-test-shards.sh coverage (change 6, script)

**Depends on:** none.

**Files:**
- Modify: `scripts/dev/go-test-shards.sh`

**Interfaces:**
- Produces: `scripts/dev/go-test-shards.sh [-n N] [-short] [-race] [-coverprofile FILE] <package dir>`. With `-coverprofile`, the script writes a text coverage profile (the `go tool cover` format, `mode: atomic`) for the package to FILE. FILE is relative to the caller's directory, not to `<package dir>`. Exit status and failure output are unchanged.

- [ ] **Step 1: Implement.**
  - Parse `-coverprofile FILE`. Make FILE absolute before any `cd`.
  - With it, build with `go test -c -cover -covermode=atomic` (add `-race` as before).
  - Give each shard `-test.gocoverdir="$tmp/cov.$i"` (make the directory first).
  - After `wait`, merge the shards that ran: `go tool covdata textfmt -i="<comma-joined cov dirs>" -o "$FILE"`. Merge also when a shard failed, but the exit status is still 1.
  - After "FAIL <dir> ...", print each failed test name: `grep -h -E '^\s*--- FAIL: ' "$tmp"/out.*`.
  - Update the usage text and the header comment.

- [ ] **Step 2: Test the flag on a small package.**
  Run: `scripts/dev/go-test-shards.sh -n 3 -coverprofile /tmp/shard.out core/config && go -C core tool cover -func=/tmp/shard.out | tail -1`
  Then: `GOWORK=off go -C core test -covermode=atomic -coverprofile=/tmp/plain.out ./config && go -C core tool cover -func=/tmp/plain.out | tail -1`
  Expected: the two totals are the same.

- [ ] **Step 3: Test the failure path.** Make `/tmp/ci2180-shardfail` with `go.mod` (`module shardfail`, `go 1.26`), `a.go` (`package shardfail`, `func Add(a, b int) int { return a + b }`), and `a_test.go` with `TestPassA`, `TestPassB` (both call `Add`) and `TestFails` (`t.Fatal("boom")`). Run `scripts/dev/go-test-shards.sh -n 3 -coverprofile /tmp/ci2180-fail.out /tmp/ci2180-shardfail`. Expected: exit 1, the shard's full output, and a `--- FAIL: <name>` line after the FAIL summary. Delete the copy.

- [ ] **Step 4: Commit** `feat: Add -coverprofile to go-test-shards.sh`.

### Task T4: Short RestartSec for TestServiceLifecycle_RealSystemd (change 6, test)

**Depends on:** none.

**Files:**
- Modify: `cmd/agentop/cmd_service_systemd_integration_test.go:395-436`

- [ ] **Step 1: Implement.** After the existing skip checks and before the install:
  - `dropIn := filepath.Join(filepath.Dir(realUnit), systemdUnit+".d")`. If it exists, `t.Skipf` (it is not this test's file).
  - Write `dropIn/restartsec.conf` with `[Service]\nRestartSec=5\n`, mode 0o644.
  - In the existing `t.Cleanup`, `os.RemoveAll(dropIn)` before the `daemon-reload`.
  - Add a comment above the drop-in: the drop-in shortens real restarts. `unitTimings` reads the unit file (`RestartSec=10`), so the waits stay upper limits, and the test ends when the restart occurs. The test does not assert the shipped `RestartSec`.
  - Do not change `unitTimings` or the waits.

- [ ] **Step 2: Verify.** `GOOS=linux GOWORK=off go -C cmd/agentop vet ./...` is clean. On macOS the test skips. The PR's `Go CI (authbridge agentop)` run is the real check: the test's time in the log falls from about 120 s to under about 30 s.

- [ ] **Step 3: Commit** `test: Use a short RestartSec drop-in in TestServiceLifecycle_RealSystemd`.

### Task T5: verifyPeerChain reject paths (change 3)

**Depends on:** none.

**Files:**
- Create: `core/tlsconfig/verify_test.go` (package `tlsconfig`; it uses `fakeSource` and the helpers in `testhelpers_test.go`)

- [ ] **Step 1: Write the tests.** Each one calls `verifyPeerChain(src, rawCerts)` directly:
  - `TestVerifyPeerChain_RejectsNoPeerCert`: `rawCerts` nil. `errors.Is(err, ErrNoPeerCert)`.
  - `TestVerifyPeerChain_RejectsTrustBundleError`: `fakeSource{bundleErr: errSourceUnready{}}`, one valid leaf. The error contains `trust bundle` and `errors.As` finds `errSourceUnready`.
  - `TestVerifyPeerChain_RejectsUnparsableLeaf`: `rawCerts = [][]byte{[]byte("not der")}`. The error contains `parse leaf`.
  - `TestVerifyPeerChain_RejectsUnparsableIntermediate`: valid leaf, then `[]byte("not der")`. The error contains `parse intermediate`.
  - `TestVerifyPeerChain_RejectsUntrustedChain`: a leaf from CA A, bundle with only CA B. The error contains `chain`.
  - `TestVerifyPeerChain_RejectsLeafSignedByUntrustedIntermediate`: bundle has root R. The chain is a leaf signed by intermediate I, and I is self-signed (not signed by R). The error contains `chain`. Add a local helper to make I if the existing helpers cannot.
  - `TestVerifyPeerChain_AcceptsTrustedLeaf`: leaf from the bundle's CA. `err == nil`.
  Get DER from the helpers' PEM with `pem.Decode`.

- [ ] **Step 2: Run** `GOWORK=off go -C core test -race -run TestVerifyPeerChain ./tlsconfig/`. Expected: PASS. Then `-coverprofile` and `go tool cover -func`: `verifyPeerChain` at 100%.

- [ ] **Step 3: Mutation-check.** One at a time: return nil in place of `ErrNoPeerCert`; return nil from the trust-bundle error branch; return nil on `leaf.Verify` error. Each one fails a test. Restore.

- [ ] **Step 4: Commit** `test: Cover verifyPeerChain's reject paths`.

### Task T6: Credential and audience file pollers (change 3)

**Depends on:** none.

**Files:**
- Modify: `core/config/resolve.go:47-78`
- Modify: `core/plugins/jwtvalidation/plugin.go` (struct at about line 200, `Init` at 324)
- Modify: `core/plugins/tokenexchange/plugin.go` (struct at 290, `pollCredentials` at 612)
- Create: `core/config/resolve_ticks_test.go`, `core/plugins/jwtvalidation/credfile_test.go`, `core/plugins/tokenexchange/credfile_test.go`

**Interfaces:**
- Produces: `func WaitForCredentialFileTicks(ctx context.Context, path string, ticks <-chan time.Time) (string, error)` in `core/config`. It has the same loop as `WaitForCredentialFile`, with the heartbeat, but it waits on `ticks` between reads. `WaitForCredentialFile` calls it with a 2 s `time.Ticker`.
- Produces: unexported fields `credTicks <-chan time.Time` and `onCredLoaded func()` on `JWTValidation` and on `TokenExchange`. When `credTicks` is non-nil, the poller uses `WaitForCredentialFileTicks` with it. `onCredLoaded`, when non-nil, is called after the identity update: in jwtvalidation after `UpdateIdentity`; in tokenexchange after `p.ready.Store(true)`.

- [ ] **Step 1: Write the tests.**
  - `core/config`: `TestWaitForCredentialFileTicks_ReadsOnTheTickAfterTheFileAppears`: the file is missing. Start the wait in a goroutine that sends its result on a channel. `ticks <- time.Time{}` (unbuffered: the send returns when the wait has read and missed). Write `"v1\n"`. `ticks <- time.Time{}`. The result is `"v1", nil`. Also `TestWaitForCredentialFileTicks_StopsOnCancel`: cancel; the result is `ctx.Err()`.
  - jwtvalidation, `TestInit_LoadsAnAudienceFileThatAppearsLater`: Configure with `issuer`, `jwks_url` (any URL, not fetched) and `audience_file` = a missing path in `t.TempDir()`. `p.Ready()` is false. Set `credTicks` and `onCredLoaded` (it closes `loaded`). `Init`. Send one tick, write `late-aud`, send one tick, `<-loaded`. `p.Ready()` is true. `p.inner.InboundAudiences()` is `["late-aud"]`. `t.Cleanup(Shutdown)`.
  - jwtvalidation, `TestInit_LoadsAnAudienceFileThatWasEmpty`: the same, but the file exists and is empty at Configure.
  - jwtvalidation, `TestInit_DoesNotPollWithALiteralAudience`: `audience` set. After `Init`, `p.bgCancel.Load()` is nil.
  - tokenexchange, `TestConfigure_ReadsCredentialFilesPresentAtStart`: both files exist (`file-id`, `file-secret`). Token server (`httptest`) records `r.FormValue("client_id")` and `client_secret`, and answers like `TestTokenExchange_ExchangeSuccess`. A routed exchange (same config shape as that test, with `client_id_file` and `client_secret_file`) sends `file-id` and `file-secret`. This covers `plugin.go:413` and `:421`.
  - tokenexchange, `TestInit_LoadsCredentialFilesThatAppearLater`: both files missing. `p.Ready()` is false. Set the seams, `Init`, one tick, write both files, one tick, `<-loaded`. `p.Ready()` is true. A routed exchange sends `late-id` and `late-secret`. This covers `Init`, `pollCredentials`, `auth.UpdateIdentity` and `exchange.Client.UpdateAuth`.
  - tokenexchange, `TestInit_LoadsAClientSecretFileThatWasEmpty`: `client_id` inline, `client_secret_file` empty at Configure, then written.

- [ ] **Step 2: Run them.** They do not compile (no seam yet).

- [ ] **Step 3: Implement** the seam as the Interfaces block says. Production behavior does not change.

- [ ] **Step 4: Run** `GOWORK=off go -C core test -race ./config/ ./plugins/jwtvalidation/ ./plugins/tokenexchange/ ./auth/ ./plugins/tokenexchange/exchange/`. Expected: PASS. With `-coverprofile`, the jwtvalidation `Init`, tokenexchange `Init` and `pollCredentials`, `UpdateIdentity` and `UpdateAuth` are no longer at 0%.

- [ ] **Step 5: Mutation-check.** One at a time: remove the `UpdateIdentity` call in the jwtvalidation goroutine (the test hangs at the audience check or fails); in `pollCredentials`, pass `p.cfg.Identity` in place of `pollIdentity` to `buildClientAuth` (the exchange sends the old, empty credentials); in `exchange.Client.UpdateAuth`, do not store `auth`. Each one fails or hangs a test. Restore.

- [ ] **Step 6: Commit** `test: Cover the audience and client credential file pollers`.

### Task T7: LazyJWKSVerifier tries again after a failed first fetch (change 3, bug fix)

**Depends on:** none.

**Files:**
- Modify: `core/plugins/jwtvalidation/validation/lazy.go:37-51`, `core/plugins/jwtvalidation/validation/jwks.go`
- Create: `core/plugins/jwtvalidation/validation/lazy_test.go`

**Interfaces:**
- Produces: unexported `func (v *JWKSVerifier) fetch(ctx context.Context) error` in `jwks.go`. It does `v.cache.Refresh(ctx, v.jwksURL)` and wraps the error as `fetching JWKS: %w`.

- [ ] **Step 1: Write the failing test** `TestLazyJWKSVerifier_RetriesAfterAFailedFirstFetch`. An `httptest` server answers 500 while an `atomic.Bool` `up` is false, and the key set from `setupTestJWKS`'s key while it is true (build the set as `setupTestJWKS` does). The token is from `signToken` with `iss`, `aud: ["a"]` and an `exp` 5 minutes ahead. The first `Verify` returns an error. Set `up`. The second `Verify` returns claims with no error. Also `TestLazyJWKSVerifier_KeepsTheVerifierAfterSuccess`: two successful `Verify` calls; the server counts one JWKS request.

- [ ] **Step 2: Run it.** Expected: FAIL. The second call returns `fetching JWKS: cached object is not a Set (was <nil>)`.

- [ ] **Step 3: Implement.** In `LazyJWKSVerifier.Verify`, after `NewJWKSVerifier` succeeds, call `inner.fetch(ctx)`. On an error, do not store `inner`. Unlock and return `JWKS verifier init: %w`. Change the doc comment: initialization includes the first key fetch.

- [ ] **Step 4: Run** `GOWORK=off go -C core test -race ./plugins/jwtvalidation/...`. Expected: PASS. Mutation-check: remove the `fetch` call; the first test fails.

- [ ] **Step 5: Commit** `fix: Try the JWKS fetch again after the first one fails`.

### Task T8: Deny-code branches (change 3)

**Depends on:** none.

**Files:**
- Create: `core/plugins/jwtvalidation/deny_test.go`, `core/plugins/tokenexchange/deny_test.go`

Each test checks the `pipeline.Reject` action, `action.Violation.Render()` status, the body's `error` code, and the recorded invocation (`pctx.Extensions.Invocations.Inbound` or `.Outbound`). Use the existing helpers (`invokeOnRequest`, `newTestJWTValidation`, `mockJWTVerifier`, `resolveTestPlugin`).

- [ ] **Step 1: jwtvalidation tests.**
  - `TestOnRequest_AudienceNotLoadedIs503`: the audience file is missing (not ready) and the request has a bearer token. Status 503, code `upstream.unreachable` (`plugin.go:421`). The invocation is `deny`.
  - `TestOnRequest_PlaceholderMintFailureIs503`: `placeholder_mode` on, a valid token through `mockJWTVerifier`, `pctx.Shared == nil`. Status 503, code `upstream.unreachable`, message `placeholder_mode requires a shared store`. The last invocation has the reason `placeholder_mint_failed` (`plugin.go:452`).
  - `TestConfigure_RejectsABadBypassPattern` (`plugin.go:295`) and `TestConfigure_RejectsABadPlaceholderTTL` (`plugin.go:308`): Configure returns an error that names the field.
- [ ] **Step 2: tokenexchange tests.**
  - `TestOnRequest_NotConfiguredIs503`: `NewTokenExchange()` with no Configure. Status 503, code `upstream.unreachable` (`plugin.go:664`).
  - `TestOnRequest_UnresolvedPlaceholderIs401`: `resolve_placeholders` on, a bearer `placeholder.Prefix+"x"` that the store does not hold. Status 401, code `auth.unauthorized`, reason `placeholder_unresolved`.
  - `TestOnRequest_SecondExchangeIsACacheHit`: two identical routed requests. The second records the reason `cache_hit` and `Details["cache_hit"] == "true"` (`plugin.go:711`).
  - `TestOnRequest_PassthroughRouteRecordsRoutePassthrough`: a rule with `"action":"passthrough"`. Continue, the reason `route_passthrough`, the header unchanged (`plugin.go:731`).
  - `TestConfigure_RejectsABadRoute`: a route that `routing.NewRouter` refuses (read `core/routing/router.go` for one). The error starts with `token-exchange routes:` (`plugin.go:438`).
  - No test for `policy.forbidden` (Decision 9).
- [ ] **Step 3: Run** `GOWORK=off go -C core test -race ./plugins/jwtvalidation/ ./plugins/tokenexchange/`. Expected: PASS.
- [ ] **Step 4: Mutation-check.** One at a time: change `code = "upstream.unreachable"` at jwtvalidation `:422` to `auth.unauthorized`; remove the mint-failure deny `return`; change `reason = "cache_hit"`; change `reason = "route_passthrough"`. Each one fails a test. Restore.
- [ ] **Step 5: Commit** `test: Cover the jwt-validation and token-exchange deny codes`.

### Task T9: Docs

**Depends on:** none. All facts are here.

**Files:**
- Modify: `.github/CLAUDE.md` (the `ci.yaml` and `build.yaml` rows of the CI/CD Workflows table)
- Modify: `CONTRIBUTING.md:533-539`
- Modify: `Makefile:36-40` (comment only)

- [ ] **Step 1:** In the `ci.yaml` row, add: the README demo job runs as 3 legs (`asset`, `stills`, `rest`), and lint runs in `rest`. Each Go job (id starts with `go-`) is skipped on a Dependabot commit on a `dependabot/go_modules/` branch, except on `reopened`. `dependabot-tidy.yml` closes and reopens every such PR, so the reopened run is the full run. The agentop leg runs `cmd/agentop` and `cmd/agentop/tui` through `scripts/dev/go-test-shards.sh -race -coverprofile`, and prints one coverage total. In the `build.yaml` row, add: `fail-fast: false`, and a GitHub Actions layer cache for each image (`type=gha`, scope = image name). The Dockerfiles download modules in their own layer, with up to 3 tries.
- [ ] **Step 2:** CONTRIBUTING.md: replace "CI always runs `go test -race ./...`." with: CI runs `cmd/agentop` and `cmd/agentop/tui` through `scripts/dev/go-test-shards.sh -race`, and the other agentop packages with `go test -race`. Add: `-coverprofile FILE` writes one merged coverage profile.
- [ ] **Step 3:** Makefile comment: remove "because that script writes no profile". Write: `make coverage` uses `go test -coverprofile` for each module.
- [ ] **Step 4: Commit** `docs: Describe the CI split, the Dependabot skip and shard coverage`.

---

## PRs

Total estimated counted lines: T1 160, T2 50, T3 40, T4 20, T5 140, T6 330, T7 70, T8 240, T9 15 = about 1,065. That is under 2,000, so there is **one PR**.

| PR | Title | Parent | Tasks | estLines |
|---|---|---|---|---|
| P1 | `CI: Make CI faster and less noisy, and test the security reject paths` | none | T1, T2, T3, T4, T5, T6, T7, T8, T9 | 1065 |

Order: T3 before T1. All other tasks can run at the same time. T6 and T8 both add test files in `core/plugins/jwtvalidation/` and `core/plugins/tokenexchange/`, but in different files. Only T6 changes the `plugin.go` files.

## Gate

From the worktree root:

```bash
GOWORK=off go -C core vet ./... && test -z "$(gofmt -l core cmd/agentop)" && GOOS=linux GOWORK=off go -C cmd/agentop vet ./... && GOWORK=off go -C core test -race ./config/... ./tlsconfig/... ./auth/... ./plugins/jwtvalidation/... ./plugins/tokenexchange/... && bash -n scripts/dev/go-test-shards.sh && scripts/dev/go-test-shards.sh -n 3 -coverprofile /tmp/ci2180-shard.out core/config && go -C core tool cover -func=/tmp/ci2180-shard.out | tail -1 && pre-commit run --from-ref d72a2e193d73bd72a3cff23a4bdcd493f95bb107 --to-ref HEAD
```

## For a human after review

These steps are not tasks. They need live CI runs and a Dependabot PR. Do them after P1 is open, then merged. They need all tasks.

1. On P1's CI run: check that each `Go CI (README demo, <leg>)` job takes under about 190 s, and that the run's wall clock is under about 330 s (`gh run view <id> --json jobs`).
2. On P1's CI run: check that `Go CI (authbridge agentop)` takes under about 150 s and prints a coverage total as its last Test line. Check that `TestServiceLifecycle_RealSystemd` takes under about 30 s.
3. On P1's `build.yaml` run: re-run the image jobs once. The second run's build log shows `CACHED` for the `go mod download` layer.
4. After merge, on the next Dependabot Go PR: check that the Go jobs are skipped on Dependabot's commit, and that a full CI run follows the close and reopen by `dependabot-tidy.yml`.
5. Close #2180 when 1 to 4 pass.
