# Events component

Adds ClickHouse, a separate collector, and the download service for the accountant's structural
events (rossoctl/accountant PR #86, `docs/events/events.md`). Taken by the `overlays/openshift`
overlay via `components: [../../components/events]` (../../README.md).

This component commits what was already running in `cortex-central` (deployed by hand, `oc apply`
from files that were never checked in anywhere), not a fresh design.

## Context-guru kustomize base (context-guru#1887, CX-2)

The ClickHouse schema (`clickhouse/*.sql`), the two config-only ClickHouse XMLs every host shares
(`system-logs.xml`, `no-query-profiler.xml`), the collector config (`otel-collector/config.yml`),
the download script (`download/download-event.py`) and the 3 Grafana dashboards are no longer a
hand-made second copy in this repo. `kustomization.yaml` lists `rossoctl/context-guru`'s own
kustomize base, `deploy/events-collector`, under `resources:` by a remote, pinned URL:

```yaml
resources:
  - https://github.com/rossoctl/context-guru//deploy/events-collector?ref=<tag>
```

This replaces the earlier hand-copy-and-compare setup (`CONTEXT_GURU_REF`, `check-shared.sh`,
#2627/CX-1): there is only ever one copy of these files now, so nothing can drift.

**Needs network access to github.com.** `oc apply -k` and `kubectl kustomize` both fetch the
remote base over `git` at apply/render time, not just in CI. If the deploy host cannot reach
`github.com`, the apply fails before it touches the cluster, with an error like:

```
error: accumulating resources: accumulation err='accumulating resources from
'https://github.com/rossoctl/context-guru//deploy/events-collector?ref=<tag>':
Get "https://...": dial tcp: ...': failed to run '.../git fetch --depth=1
https://github.com/rossoctl/context-guru <ref>': fatal: unable to access
'https://github.com/rossoctl/context-guru/': Could not resolve host / Connection refused
: exit status 128
```

If the deploy host has no path to `github.com`, this component cannot be applied as-is; the fix
is to vendor the base into this repo at the pinned ref (copy `deploy/events-collector` from
context-guru at that commit into a local directory and point `resources:` at it instead of the
remote URL), trading the single-copy guarantee above for something that works offline.

**Still copied here, each for a reason that has no context-guru analog:**

| File | Why it stays here |
|---|---|
| `clickhouse/config/restrict-default.xml` | This cluster's own fix for ClickHouse's unauthenticated `default` account (README.md, "Secrets"). context-guru's VM install has no equivalent. |
| `clickhouse/config/download-url.xml` | This cluster's own `events_download_url` ClickHouse macro value (the `events-download` Route's URL) — see "Dashboard download link", below. Merged into the base's `events-clickhouse-config` ConfigMap with `behavior: merge`. |
| `grafana/datasource.yml`, `grafana/dashboard-provider.yml` | This cluster's own Grafana provisioning (its own data source UID, its own dashboard-provider path). context-guru has no concept of either. |

**Bumping the pinned ref.** `?ref=` is pinned the same way the Go module version is pinned (CX-2
plan, "Facts") — one database serves both hosts, so the schema must follow the newest sender:

1. Raise `?ref=` in `kustomization.yaml` to the new tag, as a normal PR, reviewed and merged the
   same way as any other change here.
2. Dry-run it first, the same way `../../README.md`'s own check table does:
   `oc apply -k deploy/central/overlays/openshift --server-side --dry-run=server` -- the cluster
   must accept every object before anything changes live. Then apply it for real:
   `oc apply -k deploy/central/overlays/openshift --server-side`. The DDL files' own
   `CREATE ... IF NOT EXISTS` make this safe on an already-running cluster — a re-apply only adds
   what is missing; it never alters an existing table or materialized view.
3. Run `./upgrade-sql.sh` (`rossoctl/context-guru` `deploy/events-collector/README.md`, "Upgrade a
   running server") against the LIVE ClickHouse database. Step 2's apply only builds a new,
   empty database correctly from `CREATE ... IF NOT EXISTS`; it does not alter an existing table
   or view, so a schema change needs this step on every bump that touches `clickhouse/`, the same
   as on a VM upgrade. context-guru's own release notes list each schema change by file
   (`RELEASING.md` there), so this step is never missed.

**A bad bump cannot be rolled back by lowering `?ref=` alone.** Step 3's `upgrade-sql.sh` runs
DDL that is `CREATE ... IF NOT EXISTS` only; it adds tables, views and columns, never drops or
alters one. Reverting `?ref=` to an older tag and re-applying only reverts the ConfigMaps and
the collector/dashboard config back to that older version -- it does not undo any schema change
`upgrade-sql.sh` already ran against the live database. Undoing a bad schema change needs a
manual, reviewed `ALTER`/`DROP` against the live ClickHouse server, the same as any other
production schema fix; there is no automatic rollback path for it.

**What a bump touches live, even when file content is unchanged.** The first apply after CX-2
merges, and every apply after that changes `events-clickhouse-config` or
`events-otel-collector-config`'s hash:

- `events-clickhouse` restarts once (`strategy: Recreate`) — expected, the same as any ConfigMap
  content change today.
- `events-otel-collector` also restarts once (`strategy: RollingUpdate` with
  `maxSurge: 0, maxUnavailable: 1`, not `Recreate` -- a server-side apply on the live Deployment
  rejects `Recreate` once the API server has already defaulted `rollingUpdate`; see
  `otel-collector/deployment.yaml`'s own comment), and now mounts a new PVC
  (`events-otel-collector-queue`, `otel-collector/pvc.yaml`) at `/var/lib/otelcol/file_storage`
  for the base's disk-backed `sending_queue`. This is a real behavior change on this cluster, not
  just a config diff: before CX-2, a ClickHouse outage only had a 300s in-memory retry window; the
  base's `config.yml` raises that to a 3600s disk-backed one (queued batches now survive a
  collector restart, not only a live retry loop). A fresh cluster install picks this up with no
  extra step; an existing one needs the PVC to exist before/at the same apply that raises `?ref=`
  past the commit that added it (kustomization.yaml already lists `otel-collector/pvc.yaml`
  unconditionally, so a normal `oc apply -k` creates it together with the Deployment change).

**The ref must be a release tag.** `check.sh`'s `events remote base '?ref=' is a release tag`
step checks that `?ref=` is a `vX.Y.Z` tag, not a SHA or a branch, and fails CI otherwise
(context-guru#1887, CX-2; context-guru#1888 shipped in v0.7.28). A future bump must raise
`?ref=` to a new release tag, never a moving branch or a PR head SHA.

**History, before CX-2.** This component used to carry its own hand-made copy of the files above,
first made from `rossoctl/context-guru` commit `eb21433300efcb482f502454ba7d80a1a91589dd`, then
updated by hand for the `accountant.call` schema (context-guru#1876, #1844 Phase 4, commit
`4af1b4dcff114516b63cc28558a23535346523e9`), then checked against context-guru with
`CONTEXT_GURU_REF`/`check-shared.sh` (#2627/CX-1) as a stopgap before this section's remote base.
None of that copy-and-compare machinery is needed anymore; see "Bumping the pinned ref", above,
for how a schema change reaches this cluster now.

### Dashboard download link

The 3 Grafana dashboards (from the base) now carry the SAME "Download this event" link on every
host: a hidden templating variable, `download_url`, reads a ClickHouse server macro
(`SELECT getMacro('events_download_url')`) instead of a hardcoded URL (context-guru#1887;
`rossoctl/context-guru` `deploy/events-collector/README.md`, "Dashboard and event download"). Each
host sets that macro's value in its own ClickHouse `config.d`: context-guru's VM install renders
`clickhouse-config/download-url.xml` with its own `EVENTS_DOWNLOAD_PORT`; this cluster carries its
own `clickhouse/config/download-url.xml`, the `events-download` Route's own URL, merged into the
base's `events-clickhouse-config` ConfigMap with `behavior: merge` and mounted by
`clickhouse/deployment.yaml` at `config.d/download-url.xml`. Before CX-2, this cluster's own copy
of `events-overview.json` hardcoded this same URL directly into the dashboard JSON; the macro
replaces that, so the dashboard JSON itself is now identical on every host.

Also adds, to what §5.4 described: three Routes (`events-clickhouse`, direct SQL-over-HTTP for a
researcher's own client; `collector-events`, sharing `base/otel-collector/`'s Routes' host, split
by path; `events-download`), three matching NetworkPolicies (same `allow-router-to-*` pattern as
`../../overlays/openshift/networkpolicy.yaml`), and a strategic-merge patch (`grafana/patch.yaml`)
that layers an `events-clickhouse` Grafana data source and three dashboards onto `base/grafana/`'s
own Deployment. None of this is in the design doc; all of it was already running.

## Deviations from the original design

The original design planned this component differently from what is actually running.
Rather than migrate a live, 20Gi ClickHouse volume to match the design, this PR commits the
live shape and notes the differences:

- **A `Deployment`, not a `StatefulSet`.** One replica, one PVC, `strategy: Recreate` — the same
  pattern `base/prometheus/` and `base/grafana/` already use. A `StatefulSet` buys stable network
  identity and ordered scaling, neither of which matters at one replica.
- **No schema `Job`.** The DDL (`clickhouse/*.sql`) and the two account-creation statements (a
  Secret, so their embedded passwords never sit in a ConfigMap) are copied by an `initContainer`
  into `/docker-entrypoint-initdb.d`, which ClickHouse's own entrypoint runs once, on first start
  against an empty data directory. A later schema change goes through `upgrade-sql.sh` against
  the running server (`rossoctl/context-guru` `deploy/events-collector/README.md`), the same as
  the VM stack — not a redeploy of this ConfigMap, which only matters for a from-scratch rebuild.
- **A separate `events-otel-collector` Deployment, not a strategic-merge patch on the metrics
  collector.** `base/otel-collector/` keeps serving `v1/metrics` only. This component's collector
  has its own image config (the `logs/events` pipeline), its own port range (4320, 13134, 8889 —
  chosen to not collide with `base/otel-collector/`'s 4318/4319, 13133, 8888), and its own
  rollout, so an events-only release does not restart the metrics path and vice versa.

## Found while writing this PR: the live DDL ConfigMap was stale

The live `events-clickhouse-ddl` ConfigMap (before this PR) was missing `machine_traffic_mix`,
`component_mix`, and a Grafana-quota fix that `clickhouse/006_curated_views.sql` and
`007_access.sql` already have at the pinned commit above. The live database already has those
views — someone ran `upgrade-sql.sh` directly against it — but the ConfigMap used for a
from-scratch reinstall did not match, so a disaster-recovery rebuild today would come up on an
older schema. `oc apply -k` after this PR fixes the ConfigMap; it does not change the running
database (see "No schema `Job`" above) — `upgrade-sql.sh` is still the way to move an existing
database forward.

## First apply: one field-ownership conflict to force

Every object this component manages was already live, created by `oc apply`/`oc set volume` with
no `--server-side`. `../../README.md`'s own deploy steps already use `--server-side`, which prints
non-fatal `last-applied-configuration` migration warnings for most of them — expected, and safe to
ignore. One object needs more than that: `events-clickhouse`'s `clickhouse-config` volume was
last set by `oc set volume` (field manager `kubectl-patch`) to the plain ConfigMap name
`events-clickhouse-config`; this component's `configMapGenerator` manages a hashed name instead
(`events-clickhouse-config-<hash>`, same convention as every other ConfigMap in `base/`). A plain
`--server-side` apply reports this one as a real conflict (a different manager holds a different
value), not just a migration note. Add `--force-conflicts` for the first apply only. Dry-run it first, the same way
`../../README.md`'s own check table does -- the cluster must accept every object before anything
changes live:

```sh
oc apply -k deploy/central/overlays/openshift --server-side --force-conflicts --dry-run=server
oc apply -k deploy/central/overlays/openshift --server-side --force-conflicts
```

After that one apply, this component owns the field and future applies need no flag.

## Secrets (not created here)

Referenced by name only; nothing here holds a value. The operator creates all five before
deploy, the same way `../../README.md` already does for `collector-tokens`/`grafana-admin`. The
three `CREATE USER` statements below are exactly `rossoctl/context-guru`
`deploy/events-collector/install.sh`'s own `create_collector_account`, `create_grafana_account`
and `create_download_account` -- not re-derived here, so a password-handling or grant mistake is
fixed once, in one place.

**Two additions over what was already running:**

1. The live `events-clickhouse-init` Secret only had the collector and Grafana statements
   (`010_test_collector_account.sql`, `011_grafana_account.sql`); `events_download`'s account
   had been created by hand, outside the init mechanism, and would be missing from a
   from-scratch rebuild. `012_download_account.sql` below adds it, so all three accounts the
   running system actually uses are created the same way.
2. **Found during this PR's review, confirmed live: ClickHouse's built-in `default` account had
   no password and was reachable from any network, including through the public
   `events-clickhouse` Route** — confirmed from outside the cluster, unauthenticated
   `SELECT`/`INSERT`/`DROP`/`CREATE USER` access. `clickhouse/config/restrict-default.xml`
   restricts `default` to loopback only (its own header comment has the detail); this Secret
   carries two forms of the same password for that account: the plaintext, under
   `default-password` (read by the `clickhouse` container's `CLICKHOUSE_USER`/
   `CLICKHOUSE_PASSWORD` env vars, so the entrypoint's own init client can authenticate as
   `default` on a from-scratch data directory and run `clickhouse/*.sql`), and its SHA-256 hash,
   under `default-password-sha256-hex` (read by `restrict-default.xml`'s own `from_env`, the
   server's side of the same credential). Nothing authenticates as `default` from outside the
   pod, day to day; `default` only ever answers on loopback, so this password is only usable by
   the init client and by an operator who has already `oc exec`'d into the pod.

```sh
umask 077; mkdir -p ~/.config/cortex-central; cd ~/.config/cortex-central

# events-clickhouse-init: account-creation statements the init container copies alongside the
# DDL. Keys are file names under /docker-entrypoint-initdb.d, so they must sort after the 001-007
# DDL files (ClickHouse runs init scripts in name order).
for f in events-collector-password events-grafana-password events-download-password events-default-password; do
  [ -s "$f" ] || openssl rand -hex 32 | tr -d '\n' > "$f"
done
cat > 010_test_collector_account.sql <<EOF
CREATE USER IF NOT EXISTS events_collector IDENTIFIED WITH sha256_password BY '$(cat events-collector-password)';
GRANT INSERT ON default.otel_logs TO events_collector;
GRANT SELECT ON default.otel_logs TO events_collector;
EOF
cat > 011_grafana_account.sql <<EOF
CREATE USER IF NOT EXISTS \`grafana\` IDENTIFIED WITH sha256_password BY '$(cat events-grafana-password)' SETTINGS PROFILE events_grafana_profile;
GRANT events_grafana TO \`grafana\`;
EOF
cat > 012_download_account.sql <<EOF
CREATE USER IF NOT EXISTS events_download IDENTIFIED WITH sha256_password BY '$(cat events-download-password)' SETTINGS PROFILE events_download_profile;
GRANT SELECT ON default.otel_logs TO events_download;
ALTER QUOTA events_download_quota TO events_download;
EOF
printf '%s' "$(cat events-default-password)" | shasum -a 256 | cut -d' ' -f1 | tr -d '\n' > default-password-sha256-hex
oc -n cortex-central create secret generic events-clickhouse-init \
  --from-file=010_test_collector_account.sql --from-file=011_grafana_account.sql \
  --from-file=012_download_account.sql --from-file=default-password-sha256-hex \
  --from-file=default-password=events-default-password

# events-clickhouse-collector-credentials: the otel-collector clickhouse exporter's password,
# the SAME value as events-collector-password above.
oc -n cortex-central create secret generic events-clickhouse-collector-credentials \
  --from-literal=CLICKHOUSE_COLLECTOR_PASSWORD="$(cat events-collector-password)"

# events-clickhouse-grafana-credentials: Grafana's ClickHouse data source password, the SAME
# value as events-grafana-password above. The Grafana account's username is literally `grafana`
# (install.sh's own choice), not `events_grafana` -- that is the ROLE 011 grants it.
oc -n cortex-central create secret generic events-clickhouse-grafana-credentials \
  --from-literal=EVENTS_GRAFANA_PASSWORD="$(cat events-grafana-password)"

# events-collector-token: the dormant bearertokenauth/events extension's token file
# (otel-collector/config.yml's own header comment -- not read until that extension is turned on).
[ -s events-token.txt ] || openssl rand -hex 32 | tr -d '\n' > events-token.txt
oc -n cortex-central create secret generic events-collector-token --from-file=events.txt=events-token.txt

# events-download-credentials: download-event.py's own ClickHouse account password, the SAME
# value as events-download-password above.
oc -n cortex-central create secret generic events-download-credentials \
  --from-literal=password="$(cat events-download-password)"
```

## Creating or rotating a ClickHouse account later

`default` keeps admin rights, but only over loopback (`clickhouse/config/restrict-default.xml`'s
`<networks>` block, `access_management: 1`): it is still refused from the `events-clickhouse`
Route and from any other pod in the namespace, exactly as before. To add or rotate an account on
a running server, `oc exec` into the pod and connect as `default` from there:

1. `oc -n cortex-central exec -it deployment/events-clickhouse -- clickhouse-client --password <value in ~/.config/cortex-central/events-default-password>`
2. Run the `CREATE USER`/`GRANT`/`ALTER QUOTA` statements for the account you are adding or
   rotating directly at that prompt -- no config edit, no restart, and no separate `events_admin`
   account is needed just for this. (If `events_admin` already exists on this cluster from before
   this change, it is a normal, separately-created account; leave it alone -- this section no
   longer depends on it.)

## What is stored, and who can read it

Same design as the VM stack (`rossoctl/context-guru` `deploy/events-collector/README.md`,
`docs/events/events.md`): raw request/ping/signal/stats events land in `otel_logs` (a 7-day TTL,
`clickhouse/001_otel_logs.sql`) and five typed tables, call events too (a 180-day TTL by default,
`REQUEST_EVENTS_RETENTION_DAYS` and its four siblings in `clickhouse/00{2,3,4,5}_*.sql` --
`install.sh`'s own install-time knob in the VM stack; here, a fixed 180 days, since this
component has no install-time templating). A researcher or Grafana account gets `SELECT` on the
curated views
in `006_curated_views.sql` only — never the typed tables or `otel_logs` directly
(`007_access.sql`). Creating a named researcher account is an operator step
(`events-clickhouse-init`'s pattern above, one `CREATE USER ... GRANT events_researcher TO
<name>`), not committed here, for the same reason the two account-creation statements above are a
Secret and not a ConfigMap.

## Alerts (context-guru#1854 item 3)

`clickhouse/config/prometheus.xml` turns on ClickHouse's own Prometheus endpoint (port 9363).
`../../base/prometheus/prometheus.yml` scrapes it (`events-clickhouse` job), plus the events
collector's own metrics (`events-otel-collector` job, port 8889 -- `otel-collector/service.yaml`
now forwards it). Four alerts in `../../base/prometheus/rules/alerts.yml`:

- **`ClickHouseMemoryHigh`** (`warning`): RSS above 70% of the pod's 8Gi memory limit for 10
  minutes. Last incident, this would have fired 5 days before the server actually hit its limit
  (`rossoctl/context-guru` `deploy/events-collector/clickhouse-config/system-logs.xml`'s own
  header comment, pinned by `kustomization.yaml`'s `?ref=`).
- **`ClickHouseMemoryLimitExceeded`** (`critical`): a query was killed with
  `MEMORY_LIMIT_EXCEEDED` in the last 15 minutes. A query already lost, not a warning sign.
- **`ClickHouseInsertFailing`** (`warning`): an `INSERT` failed in the last 15 minutes. The
  collector's own `retry_on_failure` may already have succeeded on a later attempt, so this is
  not confirmed data loss -- the alert's `description` says so.
- **`EventsPipelineSilent`** (`warning`): no log record sent to ClickHouse in 30 minutes. Reads
  the events collector's own `otelcol_exporter_sent_log_records{exporter="clickhouse"}`
  (there is no per-table "last insert" metric on the ClickHouse side). No `_total` suffix: this
  collector build (0.165.0) exposes its own counters without one, the same as
  `base/otel-collector`'s `CollectorRefusingData` alert already relies on. The `exporter` label
  value matches the `clickhouse:` key in `rossoctl/context-guru`
  `deploy/events-collector/otel-collector.yml`'s own `exporters:` block (pinned by
  `kustomization.yaml`'s `?ref=`), the same convention `CollectorRefusingData`'s test case uses.

## Alert delivery (context-guru#1854 item 9)

`../../base/alertmanager/alertmanager.yml`'s one receiver posts every alert to a Slack Workflow
webhook (`webhook_configs`). The webhook URL is never in this repo (it is public): Alertmanager
reads it from a file, `url_file: /etc/alertmanager-secrets/webhook-url`, mounted from a Secret
(`../../base/alertmanager/deployment.yaml`'s `slack-webhook` volume). That volume is
`optional: true`, so a deploy before the Secret exists still starts Alertmanager; it only fails to
send until the Secret is there.

### Why a Workflow webhook, not a Slack app

A normal Slack incoming webhook (`hooks.slack.com/services/...`) needs a Slack app, and a Slack
app needs workspace admin approval. If your workspace grants that approval, use a classic
incoming webhook instead: point `url_file` at that URL and switch the receiver back to
`slack_configs` (it expects the Slack-formatted payload, which `webhook_configs` does not send).

Without that approval, use Slack's Workflow Builder instead. It needs no app and no admin
approval, and Alertmanager's plain webhook payload (`webhook_configs`) can trigger it directly.

### 1. Create the Slack workflow

1. In Slack, open Workflow Builder and start a new workflow.
2. Choose "From a webhook" as the trigger.
3. Add 4 variables to the trigger, all type Text: `status`, `title`, `details`, `count`. Use these
   exact names: they are the top-level fields of `alertmanager.yml`'s `payload`
   (`../../base/alertmanager/alertmanager.yml`), the whole webhook body for this receiver.
   Alertmanager's own default body (which has a field called `externalURL`) is not sent at all:
   `payload` replaces it.
4. Add a step: "Send a message to a channel". Pick the channel.
5. Write the message. Insert each variable with the step's "Insert a variable" picker --
   do not type `{status}` as literal text, Slack does not expand that. For example:

   ```text
   *{title}*

   {details}

   Details: https://<GRAFANA_HOST>/alerting/groups?alertmanager=central-alertmanager
   ```

   `*{title}*` bolds the title line in Slack. `{title}` is a short one-line summary, for example
   "FIRING - ClickHouseMemoryHigh (warning)". `{details}` lists each alert's summary (and
   description, if set) on its own line, up to 10 lines, then "... and N more". `{count}` is the
   number of alerts, as text; add it to the message if you want it. `{status}` alone is
   "firing" or "resolved" (`{title}` already starts with it, in upper case).

   `<GRAFANA_HOST>` is fixed text, typed in directly (`cluster.env`'s `GRAFANA_HOST`), not a
   variable, and `?alertmanager=central-alertmanager` jumps straight to this stack's alert groups
   in Grafana > Alerting, which reads them from the `central-alertmanager` data source
   (`../../base/grafana/provisioning/datasources/central.yml`). Look there for which alerts
   fired, their labels, and any silence, behind the Grafana login.
6. Publish the workflow. Copy its webhook URL (Workflow Builder shows it after publish).

### 2. Create the Secret

Copy the webhook URL to the clipboard first, then:

```sh
pbpaste > /tmp/webhook-url                       # Linux: xclip -o -selection clipboard, or wl-paste
cut -c1-33 /tmp/webhook-url   # check it starts with https://hooks.slack.com/triggers/
oc create secret generic alertmanager-slack -n cortex-central \
  --from-file=webhook-url=/tmp/webhook-url
rm /tmp/webhook-url
```

Piping through a file, not a shell argument, keeps the URL out of shell history.

### 3. Roll Alertmanager

Alertmanager does not watch the volume for changes, so it needs a restart to pick up a new or
changed Secret:

```sh
oc rollout restart deployment/alertmanager -n cortex-central
oc rollout status deployment/alertmanager -n cortex-central
```

### 4. Send a test alert and confirm it reaches Slack

```sh
oc -n cortex-central port-forward svc/alertmanager 9093:9093 &
amtool alert add --alertmanager.url=http://localhost:9093 \
  'alertname="ManualTest"' 'severity="warning"' \
  --annotation=summary="manual test of alert delivery"
```

Look for the message in the Slack channel the workflow posts to, within 1 minute
(`group_wait: 30s`).

Silencing the alert does not produce a resolved message: a silence hides the alert, it does not
end it. To see the `send_resolved: true` follow-up, re-send the same alert with an `--end` in the
past, so Alertmanager sees it as over:

```sh
amtool alert add --alertmanager.url=http://localhost:9093 \
  --end="$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  'alertname="ManualTest"' 'severity="warning"' \
  --annotation=summary="manual test of alert delivery"
```

With an explicit `--end`, the alert resolves at once -- it drops out of
`GET /api/v2/alerts` right away. The resolved message itself is not immediate, though: it goes
out on the group's next `group_interval` flush (5m), up to about 5 minutes after the `--end`,
verified with the v0.35.1 image.

To rotate the webhook URL, repeat step 2 with `oc create secret ... --dry-run=client -o yaml | oc
apply -f -` instead of a plain `create`, then step 3.

### Owner

The owner of the events ClickHouse server is whoever reads the Slack channel that the
`alertmanager-slack` webhook posts to. This file does not name a person, since the repo is public
(context-guru#1854 item 9) -- see the Secret above for where that channel is set.

## Backups (context-guru#1854 item 4)

`events-clickhouse-data` is the only thing here with no copy anywhere else, so it is the only
PVC in this component with a backup. Two independent halves: a `VolumeSnapshot` schedule
(namespace-scoped, applies with ordinary edit rights, part of `kustomization.yaml`) and the PV's
own reclaim policy (cluster-scoped, a patch file is committed but a cluster-admin must run it by
hand -- see below).

### Restoring from a snapshot

`clickhouse/backup/cronjob.yaml` takes a `VolumeSnapshot` of `events-clickhouse-data` daily at
03:00, and keeps the newest 3 (`backup.cortex-central/for: events-clickhouse-data`,
`app.kubernetes.io/name: events-clickhouse-backup`) -- a 2-to-3-day recovery window, not a
long-term archive. Each snapshot is a full point-in-time copy of the whole volume, including
whatever `clickhouse/00{1..5}_*.sql`'s own TTLs ("What is stored", above) had not yet expired at
that moment -- not an incremental diff since the last one.

To restore:

1. `oc get volumesnapshot -n cortex-central -l app.kubernetes.io/name=events-clickhouse-backup` --
   pick one.
2. Create a new PVC with that snapshot as its `dataSource`:
   ```yaml
   apiVersion: v1
   kind: PersistentVolumeClaim
   metadata:
     name: events-clickhouse-data-restored
   spec:
     accessModes: [ReadWriteOnce]
     resources:
       requests:
         storage: 20Gi
     dataSource:
       name: <snapshot name from step 1>
       kind: VolumeSnapshot
       apiGroup: snapshot.storage.k8s.io
   ```
3. Scale `events-clickhouse` to 0 (`oc scale deployment/events-clickhouse --replicas=0`), swap
   `clickhouse/pvc.yaml`'s `claimName` to `events-clickhouse-data-restored` (or delete the old
   PVC and rename the new one, if nothing else references the old name), scale back to 1.
4. Data restored is only as fresh as the snapshot -- anything written between it and the restore
   is gone, by design (that is what makes this a backup and not replication).

### The PV's reclaim policy

The storage class this PVC uses (`ocs-storagecluster-ceph-rbd`, `clickhouse/pvc.yaml`) has
`reclaimPolicy: Delete`: deleting the PVC deletes the underlying volume, snapshots or not
surviving that (a `VolumeSnapshot`'s own data is independent of its source PVC once taken, but a
deleted PV cannot be un-deleted to recreate one from scratch the same way; the snapshot still
restores fine per above -- the risk `Retain` guards against is a stray deletion mid-investigation
losing the volume before anyone thinks to check for a snapshot). Changing a `StorageClass`'s
`reclaimPolicy` is cluster-scoped (`oc auth can-i patch persistentvolumes` -- this component's own
namespace-edit rights say no) and does not retroactively change an already-bound PV's policy
either way. `overlays/openshift/cluster-admin/pv-retain.yaml` holds the merge patch; it is not
referenced by any `kustomization.yaml`, because a `PersistentVolume` is cluster-scoped and a plain
`oc apply -k` run with this component's own rights would get `Forbidden` on it. The one-time fix,
for whoever has cluster-admin:

Run from the cortex repo root.

```sh
pv=$(oc get pvc events-clickhouse-data -n cortex-central -o jsonpath='{.spec.volumeName}')
oc patch pv "$pv" --type=merge --patch-file deploy/central/overlays/openshift/cluster-admin/pv-retain.yaml
oc get pv "$pv" -o jsonpath='{.spec.persistentVolumeReclaimPolicy}'
```

The last command must print `Retain`. No new `StorageClass`, no PVC recreation, no downtime -- a
PV's `persistentVolumeReclaimPolicy` is mutable in place even though the `StorageClass` field that
set it originally is not. Re-run after any future recreation of this PVC (a fresh PV from the same
`StorageClass` starts at `Delete` again).

## Restart and upgrade (context-guru#1854 item 9)

`events-clickhouse` is a Deployment with `strategy: Recreate` (`clickhouse/deployment.yaml`): the
old pod stops fully before the new one starts, so there is never a "two pods, one PVC" conflict.
This section is for a manual restart (e.g. after a config change that needs a restart but does
not change the ConfigMap hash) or an image-tag upgrade. For a schema upgrade, see "Bumping the
pinned ref" above; for a disaster restore, see "Restoring from a snapshot" above -- this section
does not repeat either.

### Restart

1. `oc rollout restart deployment/events-clickhouse -n cortex-central`
2. `oc rollout status deployment/events-clickhouse -n cortex-central` -- wait for it to report
   the rollout is complete.
3. Check the pod is healthy:
   - `oc get pods -n cortex-central -l app.kubernetes.io/name=events-clickhouse` -- must show
     `1/1 Running`.
   - `oc -n cortex-central exec deployment/events-clickhouse -c clickhouse -- sh -c
     'clickhouse-client --user "$CLICKHOUSE_USER" --password "$CLICKHOUSE_PASSWORD" --query
     "SELECT 1"'` -- must print `1` (loopback, as `default`, using the env vars already set on
     the container; see "Creating or rotating a ClickHouse account later"). Reading the
     password from `$CLICKHOUSE_PASSWORD` inside the container, instead of passing it on the
     `oc exec` command line, keeps it out of shell history and `ps`.
   - Prometheus target `events-clickhouse` is `up` (`oc -n cortex-central port-forward
     svc/prometheus 9090`, then check Status > Targets).

A restart loses no events: the events collector's `sending_queue` is disk-backed
(`otel-collector/pvc.yaml`, `otel-collector/deployment.yaml`'s own comment,
`max_elapsed_time: 3600s`). It queues batches on its own PVC while ClickHouse is unreachable and
sends them once it is back. If ClickHouse stays down longer than that 3600s ceiling, the queued
events are dropped.

`events-otel-collector` itself now waits for ClickHouse before it starts
(`otel-collector/deployment.yaml`'s `wait-for-clickhouse` init container): a restart of the
collector blocks until ClickHouse answers a query, instead of starting against a ClickHouse that
is not there yet. See "Why the collector now waits for ClickHouse", below, for why this matters.

### After any events restart: check `EventName` is still set

otelcol-contrib 0.165.0's ClickHouse exporter detects whether the `otel_logs` table has an
`EventName` column once, when the collector container starts (`detectSchemaFeatures`,
open-telemetry/opentelemetry-collector-contrib#55172). If that one check ever fails, every row
the collector sends gets `EventName = ''` for the rest of that container's life, silently: the
`request_events`, `ping_events` and `call_events` materialized views all select by `EventName`,
so they stop filling, with no error anywhere. This is exactly what happened on 2026-12-31 (see
"Why the collector now waits for ClickHouse", below).

After any restart that touches `events-otel-collector` or `events-clickhouse` -- a manual
restart, an upgrade, a node drain, anything -- run this against ClickHouse once the collector has
sent a few minutes of data:

```sh
oc -n cortex-central exec deployment/events-clickhouse -c clickhouse -- clickhouse-client \
  --user "$CLICKHOUSE_USER" --password "$CLICKHOUSE_PASSWORD" --query \
  "SELECT countIf(EventName != ''), count() FROM otel_logs WHERE Timestamp > now() - INTERVAL 10 MINUTE"
```

Two numbers print, `countIf(EventName != '')` then `count()`. If the first number is 0 and the
second is not, every recent row has an empty `EventName`: restart only the collector (`oc -n
cortex-central rollout restart deployment/events-otel-collector`) -- it is the collector's schema
detection that is stuck, not ClickHouse's data. Do not restart `events-clickhouse` for this: a
ClickHouse-only restart does not change a collector that is already connected (see below).

### Why the collector now waits for ClickHouse

Three cases, now that `wait-for-clickhouse` gates the collector's start:

1. **ClickHouse restarts, the collector does not.** The collector keeps the schema it already
   detected when it last started, so `EventName` keeps working through a ClickHouse restart.
   Nothing to do.
2. **The collector restarts while ClickHouse is down.** `wait-for-clickhouse` holds the new pod
   at the init container until ClickHouse answers the check below, so the new collector
   container never starts against a ClickHouse that is not there. With `maxSurge: 0,
   maxUnavailable: 1`, the old pod is already gone by then, so `events-otel-collector` has no
   ready pod until ClickHouse comes back -- senders queue locally (their own retry) or, once the
   collector is up, the collector's own disk-backed `sending_queue` absorbs what arrives right
   after.
3. **Could the exporter's own schema-detection query still fail even after the init container
   passes?** This is why the init container does not settle for a plain `SELECT 1` or a TCP
   probe: neither proves `otel_logs.EventName` exists, only that something is listening.
   ClickHouse's own docker-entrypoint does run the DDL init scripts (`otel_logs` and its
   `EventName` column included) through a server bound to loopback only -- unreachable from
   another pod over the Service (`clickhouse/deployment.yaml`'s own `initdb` init container) --
   but relying on that ordering alone, across every entrypoint version and config, is not as
   solid as checking the exact fact the exporter needs. So `wait-for-clickhouse` instead runs
   `SELECT count() FROM system.columns WHERE database = 'default' AND table = 'otel_logs' AND
   name = 'EventName'` over the Service, with the `events_collector` account, and loops until it
   returns `1`. A brand-new or still-bootstrapping database answers `0`, not an error, so the
   loop keeps waiting instead of racing ahead on a query that merely succeeded. This also proves
   `events_collector` itself can authenticate before the exporter tries.

   `events_collector` is only granted `INSERT`/`SELECT` on `default.otel_logs`
   (`010_test_collector_account.sql`), not a blanket grant on `system.columns` -- that is enough:
   ClickHouse shows a `system.columns`/`system.tables` row for a table once a user has any
   privilege on it, an implicit `SHOW` that comes bundled with `SELECT`/`INSERT`, so
   `events_collector` sees its own `otel_logs` row and nothing else. If a future ClickHouse
   version or a tighter `access_management` setting ever hides it regardless, the fallback noted
   in `otel-collector/deployment.yaml`'s own comment is `EXISTS TABLE otel_logs` -- plain table
   existence, weaker (it does not confirm the `EventName` column specifically) but within what
   this account is already granted to read either way.

   The one case this does not cover: a DDL ConfigMap that is out of date with a separate
   CI/manual rebuild of `otel_logs` mid-flight. That is an existing risk of any fresh install,
   not specific to this fix, and "Bumping the pinned ref" above already covers keeping the
   ConfigMap and the live schema in step.

### Upgrade

1. Take a snapshot first, instead of waiting for the next 03:00 run (see "Backups", above, for
   what this retains): `oc create job --from=cronjob/events-clickhouse-backup
   events-clickhouse-backup-manual-$(date -u +%Y%m%d-%H%M%S) -n cortex-central`, then `oc get
   volumesnapshot -n cortex-central -l app.kubernetes.io/name=events-clickhouse-backup` to
   confirm the new one appears.
2. Change the image tag in `clickhouse/deployment.yaml` (both the init container and the
   `clickhouse` container use the same tag) and open a PR, reviewed like any other change here.
3. Apply it (`oc apply -k deploy/central/overlays/openshift --server-side` -- dry-run first per
   "Bumping the pinned ref", above) and run the same three checks as "Restart", above.
4. If the new version needs a schema change, that is a separate step -- see "Bumping the pinned
   ref" and `upgrade-sql.sh`; an image bump alone does not run any DDL.

## Not built yet

- Tokens for the collector's `logs/events` receiver (the dormant `bearertokenauth/events`
  extension) and for `download-event.py`.
