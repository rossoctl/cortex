# Events component

Adds ClickHouse, a separate collector, and the download service for the accountant's structural
events (rossoctl/accountant PR #86, `docs/events/events.md`). Taken by the `overlays/openshift`
overlay via `components: [../../components/events]` (../../README.md).

This component commits what was already running in `cortex-central` (deployed by hand, `oc apply`
from files that were never checked in anywhere), not a fresh design. The files under
`clickhouse/*.sql`, `clickhouse/config/*.xml`, `otel-collector/config.yml`,
`download/download-event.py` and `grafana/dashboards/*.json` were copied from
`rossoctl/context-guru` `deploy/events-collector/` at commit
`eb21433300efcb482f502454ba7d80a1a91589dd`. As with `base/` (../../README.md), this directory is
their source of truth from here on.

Also adds, to what §5.4 described: three Routes (`events-clickhouse`, direct SQL-over-HTTP for a
researcher's own client; `collector-events`, sharing `base/otel-collector/`'s Routes' host, split
by path; `events-download`), three matching NetworkPolicies (same `allow-router-to-*` pattern as
`../../overlays/openshift/networkpolicy.yaml`), and a strategic-merge patch (`grafana/patch.yaml`)
that layers an `events-clickhouse` Grafana data source and three dashboards onto `base/grafana/`'s
own Deployment. None of this is in the design doc; all of it was already running.

## Deviations from the design doc

`docs/superpowers/specs/2026-11-18-central-collector-openshift-design.md` §5.4 planned this
component differently from what is actually running. Rather than migrate a live, 20Gi ClickHouse
volume to match the design, this PR commits the live shape and notes the differences:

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
value), not just a migration note. Add `--force-conflicts` for the first apply only:

```sh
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

**One addition over what was already running:** the live `events-clickhouse-init` Secret only had
the collector and Grafana statements (`010_test_collector_account.sql`,
`011_grafana_account.sql`); `events_download`'s account had been created by hand, outside the
init mechanism, and would be missing from a from-scratch rebuild. `012_download_account.sql`
below adds it, so all three accounts the running system actually uses are created the same way.

```sh
umask 077; mkdir -p ~/.config/cortex-central; cd ~/.config/cortex-central

# events-clickhouse-init: account-creation statements the init container copies alongside the
# DDL. Keys are file names under /docker-entrypoint-initdb.d, so they must sort after the 001-007
# DDL files (ClickHouse runs init scripts in name order).
for f in events-collector-password events-grafana-password events-download-password; do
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
oc -n cortex-central create secret generic events-clickhouse-init \
  --from-file=010_test_collector_account.sql --from-file=011_grafana_account.sql \
  --from-file=012_download_account.sql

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

## What is stored, and who can read it

Same design as the VM stack (`rossoctl/context-guru` `deploy/events-collector/README.md`,
`docs/events/events.md`): raw request/ping/signal/stats events land in `otel_logs` and four typed
tables, each with a 7-day TTL. A researcher or Grafana account gets `SELECT` on the curated views
in `006_curated_views.sql` only — never the typed tables or `otel_logs` directly
(`007_access.sql`). Creating a named researcher account is an operator step
(`events-clickhouse-init`'s pattern above, one `CREATE USER ... GRANT events_researcher TO
<name>`), not committed here, for the same reason the two account-creation statements above are a
Secret and not a ConfigMap.

## Not built yet

- Backups: the PV's reclaim policy and a `VolumeSnapshot` schedule for `events-clickhouse-data`
  (rossoctl/context-guru#1854 item 4). Tracked as a follow-up to this PR.
- Tokens for the collector's `logs/events` receiver (the dormant `bearertokenauth/events`
  extension) and for `download-event.py`.
