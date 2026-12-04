# Publish the hostegress build as a release file (#2371) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `release-binaries.yaml` publishes `cortex-hostegress_<ver>_linux_{amd64,arm64}.tar.gz`, listed in `checksums.txt` and attested, and the build job checks that the amd64 binary carries the moca driver.

**Architecture:** The `hostegress` profile becomes one more entry in the workflow's `proxy_variants` array. The build loop skips that entry for darwin and windows. A new script, `scripts/check-hostegress-driver.sh`, starts a binary with moca's three variables and checks that the control socket accepts and that `SIGTERM` stops it with exit 0. The build job runs the script on the linux/amd64 binary. A stub-driven test pins the script, and a new `ci.yaml` job runs that test.

**Tech Stack:** GitHub Actions YAML, POSIX `sh`, `python3` (stdlib `socket` only, for the Unix socket connect and the test stubs).

**Spec:** issue #2371 (`gh -R rossoctl/cortex issue view 2371`). Parent #2042, Part 2.

## Global Constraints

- Tarball name: `cortex-hostegress_<TAG>_linux_<arch>.tar.gz`, `<arch>` is `amd64` and `arm64`. The binary inside is `cortex`. No darwin or windows hostegress file.
- Tags come from `scripts/profile-tags` (`profile_tags hostegress`, today `include_driver_moca,include_plugin_staticinject`). Never list tags by hand.
- Driver check: `MOCA_EGRESS_CONTROL_SOCK=<tmpdir>/control.sock`, `MOCA_EGRESS_CONTROL_UIDS=$(id -u)`, `MOCA_EGRESS_ALLOW=example.com:443`. Only linux/amd64 runs it in the release job, natively.
- No image, no `install.sh` change, no `agentop update` change.
- yamllint (as `security-scans.yaml` runs it): `relaxed`, line length 150. Release-notes lines are built one `add '...'` per line for that reason.
- Shell scripts pass `shellcheck` (security-scans runs it on every `*.sh`).
- Commits: `git commit -s`, and end with `Assisted-By: Claude (Anthropic AI) <noreply@anthropic.com>`. Text in ASD-STE100 style.

## Decisions (made here, with reasons)

1. **Linux-only by a skip in the loop, not a new entry format.** In the `for entry` loop: `[ "${entry%%:*}" = hostegress ] && [ "${os}" != linux ] && continue`, with a one-line comment (the moca driver is Unix only and moca's KVM hosts are Linux). Reason: one variant needs it; a third field in `<suffix>:<tags>` would change the documented format for one case.
2. **The driver check is a script, not inline YAML.** Reason: a script can be tested with stubs in CI and run against a native macOS `hostegress` build in the gate (verified by hand on darwin: the socket accepted after 0.4 s and `SIGTERM` stopped it). Inline YAML can only run on a release.
3. **The script starts the binary with `env -i`** plus the three variables. Reason: cmd/README says the hostegress build needs no `PATH` or `HOME`, as moca's unit runs it; `env -i` also keeps it away from the user's `~/.cortex`.
4. **Temp dir `mktemp -d /tmp/hostegress-check.XXXXXX`**, not `$TMPDIR`. Reason: macOS caps a Unix socket path at 104 bytes and `$TMPDIR` there is long.
5. **Waits are bounded polls on the condition**: connect every 0.1 s, at most `HOSTEGRESS_CHECK_TRIES` tries (default 100, so 10 s). After `SIGTERM`, poll `kill -0` at the same rate and budget. The env override exists only so the test does not wait 10 s.
6. **One release-notes line** names the new tarball, so a laptop user does not pick it. Reason: the notes describe every other asset.
7. **A new `ci.yaml` job** `hostegress-driver-script`, path rule `want hostegressdriver '^scripts/check-hostegress-driver'`, modeled on `gateway-linkage-script`. Reason: same pattern as the other release-time scripts.

## Review Focus

- The binary exits before the socket appears (bad env, wrong build): the script must fail at once with the log, not wait out the budget. Pinned by the `dies` stub case.
- A build without the driver (`full`) only warns and never makes the socket: the script must fail after the budget and must not leave the process running. Pinned by the `nosock` stub case, which also checks the pid is gone.
- `SIGTERM` gives a non-zero exit, or no exit: the script must fail. Pinned by the `badterm` case.
- The publish job's expected list must fail closed for a missing hostegress tarball, the same as for `cortex_*`. Checked in the review of T2 (the loop adds to `missing`, not a warning).
- The main-latest prune deletes assets that `dist/` lacks: the new files are in `dist/`, so nothing changes there. No test; reviewer reads it.

---

### Task T1: `scripts/check-hostegress-driver.sh`, its test, and the CI job

Depends on: none. Estimated lines: 190.

**Files:**
- Create: `scripts/check-hostegress-driver.sh` (~65 lines)
- Create: `scripts/check-hostegress-driver_test.sh` (~110 lines)
- Modify: `.github/workflows/ci.yaml`: add `want hostegressdriver '^scripts/check-hostegress-driver'` beside `want linkage` (line ~125), add `hostegressdriver` to the `changes` job outputs (next to `linkage`), and add the job after `gateway-linkage-script` (~line 848) (~15 lines).

**Interfaces:**
- Produces: `sh scripts/check-hostegress-driver.sh <path-to-cortex>`. Exit 0 when the control socket accepted and `SIGTERM` stopped the process with exit 0. Exit 1 otherwise, after it prints the reason and the binary's log to stderr. Exit 2 for a missing argument or a path that is not executable. Env `HOSTEGRESS_CHECK_TRIES` (default 100).

- [ ] **Step 1: Write the test** `scripts/check-hostegress-driver_test.sh`, in the style of `scripts/check-gateway-linkage_test.sh` (a `check <name> <want> <got>` helper, a pass/fail count, exit 1 on any fail). It writes stub binaries into a `mktemp -d` dir. Each stub is `#!/bin/sh` and runs `exec "<abs python3>" -I -c '...'`, with the python3 path from `command -v python3` written in (the script runs stubs under `env -i`, so no `PATH`). Cases, each with `HOSTEGRESS_CHECK_TRIES=20`:
  - `good`: listens on `$MOCA_EGRESS_CONTROL_SOCK`, accepts in a loop, exits 0 on `SIGTERM`. It exits 3 at start if `MOCA_EGRESS_CONTROL_UIDS` is not the test's `id -u` or `MOCA_EGRESS_ALLOW` is not `example.com:443`. Want exit 0.
  - `dies`: exits 1 at once and prints `boom`. Want exit 1, and stderr contains `boom` and `exited before` (the early-exit message).
  - `nosock`: sleeps 60 s, never makes the socket, writes its pid to a file named by an extra variable passed in through the stub body (not the env). Want exit 1, and after the script returns `kill -0 <pid>` fails.
  - `badterm`: as `good`, but exits 2 on `SIGTERM`. Want exit 1.
  - no argument: want exit 2. A path that does not exist: want exit 2.
- [ ] **Step 2: Run it, see it fail** (script missing). Run: `sh scripts/check-hostegress-driver_test.sh`. Expected: FAIL lines.
- [ ] **Step 3: Write the script.** `set -eu`. Make the temp dir (Decision 4), `trap` to kill the child and remove the dir on exit. Start `env -i MOCA_EGRESS_CONTROL_SOCK=... MOCA_EGRESS_CONTROL_UIDS="$(id -u)" MOCA_EGRESS_ALLOW=example.com:443 "$bin" >"$dir/log" 2>&1 &`. Poll (Decision 5): if `kill -0` fails, fail with `<bin> exited before the control socket accepted` and the log; if `python3 -I -c 'import socket,sys; s=socket.socket(socket.AF_UNIX); s.connect(sys.argv[1])' "$sock"` succeeds, stop polling. On budget out: fail with "control socket did not accept" and the log. Then `kill -TERM`, poll for the exit, and read the status with `rc=0; wait "$pid" || rc=$?` (a bare `wait` under `set -e` would end the script before it can print the reason). Require `rc` = 0, else fail with `SIGTERM gave exit <rc>` and the log. Print `ok: <bin> carries the moca driver` on success.
- [ ] **Step 4: Run the test, see it pass**, and run `shellcheck scripts/check-hostegress-driver.sh scripts/check-hostegress-driver_test.sh`. Expected: all PASS, no shellcheck output.
- [ ] **Step 5: Mutation check.** Remove the `kill -0` early-exit branch: the `dies` case must fail, because `exited before` is gone from stderr. Remove the `kill` in the trap: the `nosock` pid check must fail. Put both back.
- [ ] **Step 6: Real binary check.** Build `hostegress` natively and run the script on it:
  `GOWORK=off CGO_ENABLED=0 go -C cmd/cortex build -tags "$(go -C scripts/profile-tags run . hostegress)" -o "$PWD/dist/native/cortex" . && sh scripts/check-hostegress-driver.sh "$PWD/dist/native/cortex"`. Expected: `ok:`. Then build the `full` profile the same way with `HOSTEGRESS_CHECK_TRIES=20`: expected exit 1, "did not accept". `rm -rf dist`.
- [ ] **Step 7: Add the CI job** in `ci.yaml`: `hostegress-driver-script`, name `check-hostegress-driver.sh tests`, `needs: changes`, `if: needs.changes.outputs.hostegressdriver == 'true'`, `ubuntu-latest`, `timeout-minutes: 5`, the same pinned `actions/checkout` as its neighbors, step `sh scripts/check-hostegress-driver_test.sh`. A comment above it, as `gateway-linkage-script` has: the script runs only at release time.
- [ ] **Step 8: Commit** `ci: Add a check that the hostegress build carries the moca driver`.

### Task T2: The `hostegress` variant in `release-binaries.yaml`

Depends on: T1 (the build job calls `scripts/check-hostegress-driver.sh`). Estimated lines: 30.

**Files:**
- Modify: `.github/workflows/release-binaries.yaml`

**Interfaces:**
- Consumes: `sh scripts/check-hostegress-driver.sh <bin>` from T1.

- [ ] **Step 1: Variant.** In the "Build binaries (linux/darwin/windows, amd64/arm64)" step (keep that step name: the gate finds the step by it), add `hostegress_tags=$(profile_tags hostegress)` and the entry `"hostegress:${hostegress_tags}"` to `proxy_variants`. Add the skip from Decision 1 as the first line of the `for entry` loop body, before `build_proxy`. Write it as `if [ "${entry%%:*}" = hostegress ] && [ "${os}" != linux ]; then continue; fi`, so that its exit status never ends the loop under `set -e`. `build_proxy` already names the file `cortex-hostegress_${TAG}_${os}_${arch}.tar.gz` with `cortex` inside.
- [ ] **Step 2: Driver check step**, right after the build step, before the upload: name `Check that the hostegress build carries the moca driver`. It runs `mkdir -p "${RUNNER_TEMP}/hostegress"`, extracts `dist/cortex-hostegress_${TAG}_linux_amd64.tar.gz` there with `tar -xzf ... -C "${RUNNER_TEMP}/hostegress"`, and runs `sh scripts/check-hostegress-driver.sh "${RUNNER_TEMP}/hostegress/cortex"`. A comment: only linux/amd64, natively; the runner is amd64.
- [ ] **Step 3: Publish expected list.** In "Check every tarball is present, and write checksums.txt", after the main loop and before `if [ -n "${missing}" ]`, add a loop over `linux/amd64 linux/arm64` that appends `dist/cortex-hostegress_${TAG}_${os}_${arch}.tar.gz` to `missing` when it is not `-s`. `sha256sum ./*.tar.gz` and the attest step's `dist/*.tar.gz` already cover the new files: no change there.
- [ ] **Step 4: Release notes.** After the `cortex-gateway_*` block, add two `add` lines: `` '`cortex-hostegress_*` (linux amd64/arm64) is the egress proxy for moca KVM hosts,' `` and `` 'in place of `moca-egress`. It is not a laptop build.' ``
- [ ] **Step 5: Header comment.** In the file's top comment, one line: the `hostegress` variant is Linux only, for moca's KVM hosts.
- [ ] **Step 6: Verify.** Run the build step's script locally (gate step 3 below). Expected: `dist/cortex-hostegress_dev_linux_amd64.tar.gz` and `..._linux_arm64.tar.gz` exist, no darwin or windows hostegress file, and the old 12 files are still there. Then `yamllint` (gate step 4). `rm -rf dist`.
- [ ] **Step 7: Mutation check.** Remove the skip line: the run makes darwin and windows hostegress files and the gate's `! ls` fails. Put it back.
- [ ] **Step 8: Commit** `ci: Publish the hostegress build for linux amd64 and arm64`.

### Task T3: Docs

Depends on: none. Estimated lines: 25.

**Files:**
- Modify: `.github/CLAUDE.md` ("Release binaries" section, and the `ci.yaml` row of the workflow table)
- Modify: `cmd/README.md` ("hostegress build" section, line ~170-182)

Facts to write (all from this plan):
- [ ] **Step 1: `.github/CLAUDE.md`, "Release binaries".** Add a paragraph: the `hostegress` variant ships as `cortex-hostegress_<ver>_linux_<arch>.tar.gz` for linux/amd64 and linux/arm64 only, with the binary `cortex` inside. It is for moca's KVM hosts, in place of `/usr/local/bin/moca-egress`. The build loop skips it for darwin and windows, because the moca driver is Unix only and moca's hosts are Linux. The build job runs `scripts/check-hostegress-driver.sh` on the linux/amd64 binary: it starts it with `MOCA_EGRESS_CONTROL_SOCK`, `MOCA_EGRESS_CONTROL_UIDS` (the runner's uid) and `MOCA_EGRESS_ALLOW=example.com:443`, waits for the control socket to accept, and stops it with `SIGTERM`. `publish` fails if either tarball is missing. `checksums.txt` lists both and both are attested. In the `ci.yaml` table row, add `check-hostegress-driver.sh` beside the release-notes and release-promote script tests.
- [ ] **Step 2: `cmd/README.md`.** Replace "nothing publishes it yet." with: each release publishes it as `cortex-hostegress_<ver>_linux_amd64.tar.gz` and `..._linux_arm64.tar.gz` (the binary inside is `cortex`), for moca's KVM hosts. There is no darwin or windows file and no image.
- [ ] **Step 3: Run** `pre-commit run --files .github/CLAUDE.md cmd/README.md` (doc-link check). Expected: Passed.
- [ ] **Step 4: Commit** `docs: Name the hostegress release file`.

## PRs

| PR | Title | Parent | Tasks | estLines |
|---|---|---|---|---|
| P1 | `ci: Publish the hostegress build as a release file for moca's KVM hosts` | none | T1, T2, T3 | 245 |

One PR: the total is far under 2000 lines.

## Gate (from the worktree root)

1. `sh scripts/check-hostegress-driver_test.sh`
2. Native `hostegress` build and the driver check (T1 Step 6, first half).
3. The release build step, run locally: extract the step's `run` text with `python3 -I` and PyYAML, run it with `bash` and `GITHUB_WORKSPACE=$PWD TAG=dev VERSION=dev`, check the two files and the absence of non-linux hostegress files, `rm -rf dist`.
4. `yamllint -d '{extends: relaxed, rules: {line-length: {max: 150}}}' .github/workflows/release-binaries.yaml .github/workflows/ci.yaml`
5. `shellcheck scripts/check-hostegress-driver.sh scripts/check-hostegress-driver_test.sh`
6. `pre-commit run --from-ref <baseRef> --to-ref HEAD`

Gate check on the unchanged base (plan review, 2026-12-04): the `yamllint` step passes as written. The `shellcheck` step fails on the base only because T1 has not yet created the two scripts; it is called correctly and is kept as is. No step was changed.

`actionlint` is not in `.pre-commit-config.yaml` or installed here, so the gate cannot run it, although the issue names it. yamllint is what CI runs on workflows.

## For a human after review

Needs T1, T2 and T3 merged.

1. After the next release run (a `v*` tag, or main-latest when `MAIN_CHANNEL_ENABLED` is set): check that the release has `cortex-hostegress_<ver>_linux_amd64.tar.gz` and `..._linux_arm64.tar.gz`, that `checksums.txt` lists both, and that `gh attestation verify <file> --repo rossoctl/cortex` passes for each. Check that `release-smoke-linux.yaml` and `release-smoke-macos.yaml` passed for that run.
2. With moca's agreement to provide a test host: install the published `cortex` from the linux tarball in place of `/usr/local/bin/moca-egress` on one moca KVM host, with moca's unit and settings, and compare its behavior with moca's own proxy.
