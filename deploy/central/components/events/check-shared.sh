#!/bin/sh
# Compares the events component's copied files against rossoctl/context-guru at the ref pinned in
# CONTEXT_GURU_REF, and fails with the file name on any difference. Catches drift before CX-2
# (context-guru#1887) switches this component to a remote Kustomize base.
#
#   sh deploy/central/components/events/check-shared.sh
#
# Needs curl, python3 and network access to raw.githubusercontent.com and api.github.com
# (context-guru is public, so neither call needs a token; api.github.com accepts one anyway,
# through GITHUB_TOKEN, to raise its 60-per-hour anonymous rate limit to 1000 per hour on CI
# runners, which share IP ranges).
#
# Not compared, with the reason:
#   - grafana/dashboards/events-overview.json: its download links point at this cluster's Route;
#     context-guru's point at a local VM port (README.md's "source of truth" note).
#   - otel-collector/config.yml: the ClickHouse host name differs (events-clickhouse here,
#     clickhouse there), and context-guru carries #1856's disk-backed sending queue, which this
#     component does not have yet (CX-2 adds it).
set -eu

here=$(cd "$(dirname "$0")" && pwd)
ref=$(tr -d ' \t\r\n' < "$here/CONTEXT_GURU_REF")
raw="https://raw.githubusercontent.com/rossoctl/context-guru/$ref/deploy/events-collector"
api="https://api.github.com/repos/rossoctl/context-guru/contents/deploy/events-collector/clickhouse?ref=$ref"

# Retried, time-bounded curl flags shared by every call below. A transient network hiccup should
# not fail the whole central-stack job. Left unquoted at each call site on purpose, to split into
# separate words (shellcheck SC2086, disabled at each call site below).
curl_opts="--max-time 30 --retry 3 --retry-delay 2 --retry-all-errors"

# api.github.com's anonymous rate limit is 60 requests/hour per IP, which CI runners share.
# A GITHUB_TOKEN raises that to 1000/hour; it is never required, so local runs work without one.
auth_header=""
if [ -n "${GITHUB_TOKEN:-}" ]; then
  auth_header="Authorization: Bearer $GITHUB_TOKEN"
fi

fail=0

# Fetches context-guru's $1 at $ref and compares it with this component's $2. Reports $2 on a
# fetch failure or a content difference.
check() {
  cg_path=$1
  cortex_path=$2
  tmp=$(mktemp)
  # shellcheck disable=SC2086
  if ! curl -fsSL $curl_opts "$raw/$cg_path" -o "$tmp" 2>/dev/null; then
    echo "check-shared.sh: could not fetch context-guru's $cg_path at $ref" >&2
    fail=1
    rm -f "$tmp"
    return
  fi
  if ! diff -q "$tmp" "$here/$cortex_path" >/dev/null 2>&1; then
    echo "check-shared.sh: $cortex_path differs from context-guru's $cg_path at $ref" >&2
    fail=1
  fi
  rm -f "$tmp"
}

# clickhouse/*.sql: 8 files today, same name on both sides.
for f in 001_otel_logs 002_request_events 003_ping_events 004_signal_events \
         005_call_events 005_stats_events 006_curated_views 007_access; do
  check "clickhouse/$f.sql" "clickhouse/$f.sql"
done

# Grafana dashboards, minus events-overview.json (see header comment).
check grafana/dashboards/sessions.json grafana/dashboards/sessions.json
check grafana/dashboards/traffic-mix.json grafana/dashboards/traffic-mix.json

# clickhouse-config/*.xml (context-guru) -> clickhouse/config/*.xml (here).
check clickhouse-config/system-logs.xml clickhouse/config/system-logs.xml
check clickhouse-config/no-query-profiler.xml clickhouse/config/no-query-profiler.xml

# The download script.
check download-event.py download/download-event.py

# A new top-level clickhouse/*.sql at context-guru that this component has no copy of yet.
if [ -n "$auth_header" ]; then
  # shellcheck disable=SC2086
  listing=$(curl -fsSL $curl_opts -H "$auth_header" "$api" 2>/dev/null) || {
    echo "check-shared.sh: could not list context-guru's clickhouse/ at $ref" >&2
    fail=1
    listing=
  }
else
  # shellcheck disable=SC2086
  listing=$(curl -fsSL $curl_opts "$api" 2>/dev/null) || {
    echo "check-shared.sh: could not list context-guru's clickhouse/ at $ref" >&2
    fail=1
    listing=
  }
fi
if [ -n "$listing" ]; then
  cg_sql=$(printf '%s' "$listing" | python3 -c '
import json, sys
for e in json.load(sys.stdin):
    if e.get("type") == "file" and e.get("name", "").endswith(".sql"):
        print(e["name"])
')
  for name in $cg_sql; do
    if [ ! -f "$here/clickhouse/$name" ]; then
      echo "check-shared.sh: context-guru has clickhouse/$name at $ref; this component has no copy of it" >&2
      fail=1
    fi
  done
fi

if [ "$fail" -ne 0 ]; then
  exit 1
fi
echo "check-shared.sh: no drift from context-guru at $ref"
