# Recording unattended agent runs

An unattended run is an agent that runs with nobody at a terminal: `claude -p` in a
script, a CI job, cron, a container. Cortex records these runs the same way it records
interactive work. Nothing has to watch at the time: the
[session archive](laptop-service.md#session-history-is-kept-in-cortexsessions) keeps every
session on disk, and you read it after the run ends.

This page uses GitHub Actions as the example. The same steps work in any CI system, and
on any machine where nobody answers a prompt.

**It needs Cortex v0.11.0 or later.** v0.10.4 has no `cortex export` and no
`cortex export-content`. Until v0.11.0 ships, install a release candidate
(`--ref=v0.11.0-rc.5`) or the main build (`--ref=main`).

- [What Cortex does with no terminal](#what-cortex-does-with-no-terminal)
- [Record a run in GitHub Actions](#record-a-run-in-github-actions)
- [Find the run's session](#find-the-runs-session)
- [Read the run on another machine](#read-the-run-on-another-machine)
- [When something fails](#when-something-fails)

## What Cortex does with no terminal

- **`install.sh --yes` does not ask.** It applies the changes that setup lists.
  `--no-service` runs the proxy as a background process, so the runner needs no
  launchd or systemd.
- **`cortex configure <agent> enable --yes` does not ask.** Without `--yes` and with no
  terminal, `enable` and `disable` change nothing. They print
  `Re-run with --yes to apply` and exit **3**. A script can branch on 3: it means
  "declined", not "failed". `status` never asks.
- **The archive records with no viewer open.** `cortex observe` does not have to run.
  The archive writes each session's events to disk once a second.
- **Each run is its own session.** A headless `claude -p` sends its own session id, so
  its tokens and cost stay apart from interactive work. When another agent session
  starts the run, the run's `parentSession` names that session
  ([session API](session-api.md)).

## Record a run in GitHub Actions

```yaml
steps:
  - name: Install Cortex
    run: |
      curl -fsSL https://www.rossoctl.dev/cortex/install.sh \
        | sh -s -- --ref=v0.11.0-rc.5 --yes --no-service --no-modify-path --claude-code
      echo "$HOME/.local/bin" >> "$GITHUB_PATH"

  - name: Run the agent
    run: claude -p "..."

  - name: Collect the recording
    if: always()
    run: |
      sleep 2   # the archive writes once a second
      mkdir -p cortex-out
      cortex export --with-tool-calls --gzip --out cortex-out/events.ndjson.gz
      cortex export-content --list > cortex-out/sessions.tsv
      tar -czf cortex-out/sessions.tgz -C ~/.cortex sessions
      cp ~/.cortex/proxy.log cortex-out/

  - uses: actions/upload-artifact@v4
    if: always()
    with:
      name: cortex-${{ github.run_id }}
      path: cortex-out/
```

- `--claude-code` writes Cortex's proxy and CA into `~/.claude/settings.json`, so a plain
  `claude` goes through Cortex. For another agent, run
  `cortex configure <agent> enable --yes` after the install. See the
  [agent guides](README.md#start-using-cortex).
- `if: always()` collects the recording when the agent step fails too. Those are the runs
  you most want to see.
- `cortex export` writes the events without their content
  ([session-export.md](session-export.md)). `cortex export-content --session ID` writes
  each model call with its prompt and reply, redacted by default
  ([content-export.md](content-export.md)). Add `--raw` for the content unredacted.
- `sessions.tgz` is the whole archive. It is the input for
  [Read the run on another machine](#read-the-run-on-another-machine).

**The archive holds raw prompts and completions.** So does `export-content --raw`.
Treat the uploaded artifact as sensitive, and set its retention to match.

**Check that the agent's traffic reaches Cortex.** An agent that ignores its settings
file, or a wrapper that sets its own, goes around Cortex. Then `sessions.tsv` has no row
for the run.

## Find the run's session

`cortex export-content --list` prints one row per archived session, with its project,
calls, tokens and labels. Then:

```sh
cortex export-content --session ID --out content.ndjson   # the model calls, redacted
cortex export --session ID                                 # the events, no content
```

The session's totals, `totalTokens` and `costMicros`, are on `GET /v1/sessions` of the
[session API](session-api.md). Add `?archived=true` to list sessions that are no longer
active.

## Read the run on another machine

Run a second Cortex that reads the downloaded archive. It must not use the archive
directory of your everyday Cortex. See
[A second Cortex keeps its own history](laptop-service.md#session-history-is-kept-in-cortexsessions).

1. Unpack `sessions.tgz` into an empty directory, for example `~/ci-run`.
2. Copy `~/.cortex/config.yaml` to `~/ci-run/config.yaml`. Change each `476xx` port to a
   free one, for example `477xx`.
3. In the copy, set the archive and the cost ledger to their own directories:

   ```yaml
   cost_ledger:
     dir: /home/you/ci-run/cost
   session:
     archive:
       dir: /home/you/ci-run/sessions
   ```

4. Start it: `cortex serve --config ~/ci-run/config.yaml`.
5. Read the run with `--endpoint`, for example
   `cortex export --endpoint http://127.0.0.1:47701 --session ID`.

## When something fails

- **Cortex's own log** is `~/.cortex/proxy.log`. Upload it with the recording, as the
  example does.
- **`cortex doctor`** names the reason when the proxy is down or the agent does not reach
  it.
- **Exit 3** from `configure` means it asked and nobody could answer. Add `--yes`.
- More cases: [Troubleshooting](troubleshooting.md).
