---
name: release
description: Make a Cortex release - a minor release from main with a release branch, or a patch release with backports on that branch. Never freezes main.
---

# Release

Make a Cortex release without a freeze on `main`. A minor release gets its own
`release-X.Y` branch. All patches for that minor release go on that branch only.

## Table of Contents

- [When to Use](#when-to-use)
- [Rules](#rules)
- [Before Each Release](#before-each-release)
- [Minor Release](#minor-release)
- [Patch Release](#patch-release)
- [Check the Pipeline](#check-the-pipeline)
- [Workflow Diagram](#workflow-diagram)
- [Task Tracking](#task-tracking)
- [Troubleshooting](#troubleshooting)
- [Related Skills](#related-skills)

## When to Use

| Command | Use it to |
|---|---|
| `/release minor X.Y` | Make `vX.Y.0`: release candidates from `main`, then the `release-X.Y` branch |
| `/release patch X.Y.Z #A #B` | Cherry-pick the merged PRs `#A #B` to `release-X.Y`, then tag `vX.Y.Z` |
| `/release status vX.Y.Z` | Check the build, the smoke tests, the promotion and Latest |

## Rules

These rules come from the v0.10.x releases. Each patch there came from `main`.
`v0.10.3` had 169 commits, with dependency bumps and features in it. The only way to
keep a patch small was a freeze on `main`, and 40 PRs waited.

1. **Do not freeze `main`.** A patch never comes from `main`.
2. **Tag a patch on `release-X.Y` only.** It contains only the commits that you
   cherry-picked.
3. **Backport only critical bugs and security fixes.** Features go to the next minor
   release.
4. **Merge a fix to `main` first.** Then cherry-pick it with `-x`. If you do not do
   this, the next minor release has the bug again.
5. **Use only two tag forms:** `vX.Y.Z` and `vX.Y.Z-rc.N`. A tag with a different
   suffix stays a prerelease forever, because promote accepts only `vX.Y.Z`.
6. **Do not delete or move a published tag.** Install stats and the auto-updater read
   it. Make a new patch.
7. **Do not run `scripts/install.sh`, `cortex setup` or `agentop setup` on this machine to test.** They
   restart the proxy that all sessions use. The smoke tests install the release in CI.
8. **Ask the user before each `git push` of a tag or a branch.** A tag push publishes a
   release.
9. **The release owner names the fixes.** No label marks them. Critical bugs are rare,
   so a list in the command costs less than a label on each PR.

## Before Each Release

Do these steps for each mode.

1. Work in your own worktree (see AGENTS.md). Get all the tags from upstream. Your
   local tags can be old:

   ```bash
   git fetch https://github.com/rossoctl/cortex.git 'refs/tags/*:refs/tags/*' 'refs/heads/release-*:refs/base/release-*'
   ```

2. Make sure that nobody used the version:

   ```bash
   gh release view vX.Y.Z -R rossoctl/cortex
   ```

   Expected: `release not found`.

3. Make sure that CI passed on the commit that you will tag:

   ```bash
   gh run list -R rossoctl/cortex -w CI -c <sha> --json conclusion,event --jq '.[]'
   ```

   Expected: `"conclusion":"success"`. If the list is empty, CI did not run on that
   commit. Do not tag it. A PR run does not count: it tests the PR head, not the
   commit that the merge made. CI runs on a push to `release-X.Y` only if the
   branch's `ci.yaml` lists `release-*` under `push:`.

4. Make an annotated tag, in the same form as the earlier tags:

   ```bash
   git tag -a vX.Y.Z -m 'cortex vX.Y.Z' <sha>
   ```

## Minor Release

1. Find the commit on `main` (step 3 above must pass). Tag `vX.Y.0-rc.1` and push the
   tag:

   ```bash
   git push git@github.com:rossoctl/cortex.git vX.Y.0-rc.1
   ```

   A release candidate stays a prerelease. Users get it only with
   `install.sh --ref=vX.Y.0-rc.1`.

2. Make the release branch from the same commit, immediately. After this step, `main`
   is open again:

   ```bash
   git push git@github.com:rossoctl/cortex.git vX.Y.0-rc.1^{commit}:refs/heads/release-X.Y
   ```

3. Ask the user to protect `release-X.Y` on GitHub. It is a settings change that you
   cannot make from here.

4. Tell the user the install command for testers:

   ```bash
   curl -fsSL https://raw.githubusercontent.com/rossoctl/cortex/main/scripts/install.sh | sh -s -- --ref=vX.Y.0-rc.1
   ```

5. If testers find a bug, merge the fix to `main`, cherry-pick it to `release-X.Y`
   (see [Patch Release](#patch-release), steps 1-4), and tag `vX.Y.0-rc.2` on the
   branch tip.
6. When the testers have no more blocking bugs, tag `vX.Y.0` on the `release-X.Y` tip.
   Then do [Check the Pipeline](#check-the-pipeline).
7. Stop backports to the previous `release-X.(Y-1)` branch. Keep the branch. It records
   what shipped.

## Patch Release

1. Get the commit of each PR that the user named. If the user named no PRs, ask for
   them. Do not guess from titles:

   ```bash
   gh pr view <number> -R rossoctl/cortex --json state,mergeCommit,mergedAt,title --jq '"\(.state) \(.mergedAt) \(.mergeCommit.oid) \(.title)"'
   ```

   Expected: `MERGED`. If a PR is not merged to `main`, stop and tell the user.

2. Skip each fix that is already on the branch. A cherry-pick with `-x` records the
   source SHA:

   ```bash
   git log refs/base/release-X.Y --grep '<sha>' --oneline
   ```

   Output means that the fix is on the branch.

3. Make a branch from the release branch, and cherry-pick each fix. Do them from the
   oldest merge to the newest. Count the parents of each SHA first:

   ```bash
   git rev-list --parents -n1 <sha>
   ```

   Three SHAs in the output means a merge commit. Use `git cherry-pick -x -s -m 1 <sha>`.
   Two SHAs means a squash commit. Use `git cherry-pick -x -s <sha>`.

   If the branch's `ci.yaml` has no `release-*` under `push:`, also cherry-pick the
   merge commit of PR #2251. Without it, CI does not run on the merged tip, and step 5
   stops. Look at the `push:` block:

   ```bash
   git show refs/base/release-X.Y:.github/workflows/ci.yaml | sed -n '/^  push:/,/^[^ ]/p'
   ```

4. Run the checks in AGENTS.md ("Checks before you push") for each module that the
   fixes touch. Push the branch to your fork. Open one PR to `release-X.Y`:
   - Title: `Fix: Backport #A, #B to release-X.Y`.
   - Body: one line for each PR, and why it is critical.
   - `ci.yaml` runs on PRs to `release-*`.

5. After the PR merges, get the new branch tip. Then do steps 2-3 of
   [Before Each Release](#before-each-release) on it.
6. Tag `vX.Y.Z` on that tip, and push the tag. Then do
   [Check the Pipeline](#check-the-pipeline).

## Check the Pipeline

A `v*` tag push starts this chain: `Release binaries` → both smoke tests → `Release
promote`. A new stable release stays a prerelease until both smoke tests pass.

1. Watch the build (`headBranch` is the tag name):

   ```bash
   gh run list -R rossoctl/cortex -w release-binaries.yaml -b vX.Y.Z
   ```

2. Watch the smoke tests and the promotion. Their titles contain `for vX.Y.Z,`:

   ```bash
   gh run list -R rossoctl/cortex -w release-promote.yaml -L 100 --json displayTitle,conclusion --jq '.[] | select(.displayTitle | contains("for vX.Y.Z,"))'
   ```

   Each merge to `main` also starts two promote runs, so a small `-L` loses a release
   within hours. The comma stops `v0.10.1` from matching `v0.10.10`.

   A `skipped` run is normal. Two runs start for each release, one for each smoke
   test. Only the run after the second smoke test does the promotion. A re-run of a
   smoke test adds one more promote run.

3. Check the result:

   ```bash
   gh release view vX.Y.Z -R rossoctl/cortex --json isPrerelease,isDraft
   ```

   ```bash
   gh api repos/rossoctl/cortex/releases/latest --jq .tag_name
   ```

   Expected: `isPrerelease` is `false`. Latest is the highest stable version. A patch
   to an older line, such as `v0.10.5` after `v0.11.0`, does not take Latest. That is the
   expected result.

4. Read the release notes on the release page. `scripts/release_notes.sh` compares a
   stable tag with the previous stable tag that is an ancestor. On a release branch,
   that is the previous patch.

## Workflow Diagram

```mermaid
flowchart TD
    START(["/release"]) --> PRE["Before each release: fetch tags, version free, CI green"]:::git
    PRE --> MODE{"Mode?"}
    MODE -->|minor X.Y| RC["Tag vX.Y.0-rc.N on main"]:::git
    RC --> BR["Make release-X.Y from the rc commit, main stays open"]:::git
    BR --> TEST{"Blocking bug?"}
    TEST -->|Yes| FIX["Fix on main, cherry-pick, tag next rc"]:::git
    FIX --> TEST
    TEST -->|No| STABLE["Tag vX.Y.0 on release-X.Y"]:::git
    MODE -->|patch X.Y.Z| LIST["Get the merge commits of the named PRs"]:::github
    LIST --> PICK["Cherry-pick -x into one PR to release-X.Y"]:::git
    PICK --> MERGE["PR CI passes and merges"]:::ci
    MERGE --> PTAG["Tag vX.Y.Z on the branch tip"]:::git
    STABLE --> CHECK
    PTAG --> CHECK
    MODE -->|status| CHECK["Check: build, smoke tests, promote, Latest"]:::ci

    classDef git fill:#FF9800,stroke:#333,color:white
    classDef github fill:#E91E63,stroke:#333,color:white
    classDef ci fill:#2196F3,stroke:#333,color:white
```

## Task Tracking

On invocation:

1. TaskList: look for the tasks of this release.
2. Make one task for each step of the mode. Name:
   `<worktree> | <PR or none> | ad-hoc | release vX.Y.Z | <mode> | <step>`.
3. Mark each push of a tag or a branch as a separate task. The user must approve it.

## Troubleshooting

### A smoke test failed

**Symptom**: The release stays a prerelease. Promote does not run.
**Fix**: Read the smoke log. If the release has the bug, fix it and make the next
patch. If the cause is not the release (for example, a runner outage), re-run the
failed jobs first. A pass then promotes the release:

```bash
gh run rerun <run-id> -R rossoctl/cortex --failed
```

Promote by hand only if the release is still a prerelease after the re-run passes.
Ask the user first. This step does not check the smoke tests:

```bash
gh workflow run release-promote.yaml -R rossoctl/cortex -f tag=vX.Y.Z
```

CONTRIBUTING.md, "A release is tested before it is Latest", is the source for this
procedure.

### A bad release is already Latest

**Fix**: Do not delete or move its tag. Follow CONTRIBUTING.md, "Stopping a bad
release": mark the previous release Latest, then make the next patch. Ask the user
before you change a release's flags.

### The cherry-pick has a conflict

**Symptom**: `git cherry-pick` stops with a conflict.
**Fix**: Resolve the conflict, then `git cherry-pick --continue`. If the fix needs code
that is only on `main`, write the fix again for the branch. Keep the
`(cherry picked from commit <sha>)` line in the message, so step 2 of the patch
release finds it.

### The release took Latest from a newer line

**Symptom**: Latest went back to an older version.
**Cause**: The tagged commit has no staging step. `release-binaries.yaml` runs from the
tagged commit. The step is in `v0.10.2` and later. A tag on an older commit, for
example on `release-0.6` or `release-0.7`, publishes an ordinary release.
**Fix**: Make each release branch from `v0.10.2` or later. Do not tag the old
branches. Ask the user before you change a release's flags.

### The `:latest` container image moved back

**Symptom**: After a patch on an older line, `:latest` images are from that line.
**Cause**: `build.yaml` moves `:latest` on each `v*` tag and on each push to `main`.
The next merge to `main` moves it forward again. This is a known limit. Tell the user.

## Related Skills

- `pr-review`: review the backport PR
- `skills:validate`: check the format of this skill
