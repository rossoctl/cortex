#!/bin/sh
# Static checks for the central metrics stack. Needs docker or podman; uses kubectl or oc for the
# Kustomize render when one is installed, else a Kustomize container (that render also needs
# network access to github.com: components/events/kustomization.yaml reads context-guru's own
# kustomize base by a remote `?ref=` URL, context-guru#1887/CX-2). Uses a kubeconform binary on
# PATH when there is one, else the kubeconform container.
#
#   sh deploy/central/check.sh
#
# Checks, in order: the Prometheus rules parse; the rule and dashboard-query unit tests pass; the
# collector config is valid (both the metrics collector and, when present, components/events/'s
# own collector config); the Alertmanager config is valid; the committed dashboards match
# gen_dashboards.py; the generator's own tests pass; the OpenShift overlay renders and every
# object passes kubeconform; (events only) the remote base's `?ref=` is a release tag, not a SHA.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
base="$here/base"
events="$here/components/events"
overlay="$here/overlays/openshift"

PROM_IMAGE="${PROM_IMAGE:-docker.io/prom/prometheus:v3.16.0}"
ALERTMANAGER_IMAGE="${ALERTMANAGER_IMAGE:-docker.io/prom/alertmanager:v0.28.1}"
OTELCOL_IMAGE="${OTELCOL_IMAGE:-docker.io/otel/opentelemetry-collector-contrib:0.165.0}"
KUBECONFORM_IMAGE="${KUBECONFORM_IMAGE:-ghcr.io/yannh/kubeconform:v0.6.7}"
KUSTOMIZE_IMAGE="${KUSTOMIZE_IMAGE:-registry.k8s.io/kustomize/kustomize:v5.6.0}"

if command -v docker >/dev/null 2>&1; then run=docker
elif command -v podman >/dev/null 2>&1; then run=podman
else echo "check.sh: needs docker or podman" >&2; exit 2
fi

step() { printf '\n== %s\n' "$1"; }

step "promtool check rules"
$run run --rm -v "$base/prometheus:/p:ro" --entrypoint promtool "$PROM_IMAGE" \
  check rules /p/rules/recording.yml /p/rules/alerts.yml

step "promtool test rules"
$run run --rm -v "$base/prometheus:/p:ro" -w /p/tests --entrypoint promtool "$PROM_IMAGE" \
  test rules alerts_test.yml dashboards_test.yml

step "amtool check-config"
# slack_configs' api_url_file is read lazily, at send time, not at parse time (context-guru#1854
# item 9), so check-config passes with no file mounted -- this only validates the YAML shape.
$run run --rm -v "$base/alertmanager:/a:ro" --entrypoint amtool "$ALERTMANAGER_IMAGE" \
  check-config /a/alertmanager.yml

step "otelcol-contrib validate"
# The token file is read by the context-guru bearertokenauth extension; validate gets a placeholder.
tokens=$(mktemp -d)
trap 'rm -rf "$tokens"' EXIT
echo placeholder > "$tokens/context-guru.txt"
chmod 0644 "$tokens"/*.txt
chmod 0755 "$tokens"
$run run --rm -v "$base/otel-collector/otel-collector.yml:/etc/otelcol/config.yml:ro" \
  -v "$tokens:/etc/otelcol/tokens:ro" "$OTELCOL_IMAGE" validate --config=/etc/otelcol/config.yml
echo "collector config valid"

if [ -f "$events/otel-collector/config.yml" ]; then
  step "otelcol-contrib validate (events)"
  # events.txt: the dormant bearertokenauth/events extension (components/events/otel-collector/
  # config.yml's own header comment). CLICKHOUSE_COLLECTOR_PASSWORD: the clickhouse exporter's
  # ${env:...} expansion -- a real value comes from the events-clickhouse-collector-credentials
  # Secret at deploy time (README.md), never from this file.
  echo placeholder > "$tokens/events.txt"
  chmod 0644 "$tokens/events.txt"
  $run run --rm -v "$events/otel-collector/config.yml:/etc/otelcol/config.yml:ro" \
    -v "$tokens:/etc/otelcol/tokens:ro" -e CLICKHOUSE_COLLECTOR_PASSWORD=placeholder \
    "$OTELCOL_IMAGE" validate --config=/etc/otelcol/config.yml
  echo "events collector config valid"
elif [ -f "$events/kustomization.yaml" ] && grep -q '^\s*- https://github.com/rossoctl/context-guru//' "$events/kustomization.yaml"; then
  # context-guru#1887, CX-2: config.yml no longer lives in this repo -- it comes from
  # context-guru's own kustomize base, pinned by kustomization.yaml's `?ref=`. Fetch that exact
  # ref's copy and validate it directly: same coverage as the file-based check above, now against
  # the real upstream file instead of a second copy that could drift from it.
  step "otelcol-contrib validate (events, fetched from context-guru's pinned ref)"
  ref=$(grep -v '^[[:space:]]*#' "$events/kustomization.yaml" | grep -o '?ref=[^[:space:]`]*' | head -1 | cut -d= -f2)
  evcfg=$(mktemp)
  evqueue=$(mktemp -d)
  trap 'rm -rf "$tokens" "$evcfg" "$evqueue"' EXIT
  if curl -fsSL "https://raw.githubusercontent.com/rossoctl/context-guru/$ref/deploy/events-collector/otel-collector.yml" -o "$evcfg"; then
    echo placeholder > "$tokens/events.txt"
    chmod 0644 "$tokens/events.txt"
    # The collector image runs as a non-root user (uid 10001); mktemp's default modes (0600 for
    # evcfg, 0700 for evqueue) block that user from reading/writing them, so loosen both.
    chmod 0644 "$evcfg"
    chmod 0777 "$evqueue"
    # #1856's file_storage/events_queue extension insists its directory already exists; the real
    # Deployment gives it the queue PVC (otel-collector/pvc.yaml) -- here, just an empty scratch
    # dir, enough for `validate` to check the config, not to run the pipeline.
    $run run --rm -v "$evcfg:/etc/otelcol/config.yml:ro" \
      -v "$tokens:/etc/otelcol/tokens:ro" -v "$evqueue:/var/lib/otelcol/file_storage" \
      -e CLICKHOUSE_COLLECTOR_PASSWORD=placeholder -e CLICKHOUSE_HOST=events-clickhouse \
      "$OTELCOL_IMAGE" validate --config=/etc/otelcol/config.yml
    echo "events collector config (from context-guru@$ref) valid"
  else
    echo "could not fetch context-guru's otel-collector.yml at $ref" >&2
    # The kustomize render below already needs network access to github.com, so a fetch failure
    # here is never an offline run worth tolerating -- it is either a transient GitHub/
    # raw.githubusercontent.com outage or a bumped '?ref=' whose path moved. Either way, this is
    # the only validation of the events collector config left once config.yml stops living in
    # this repo, so fail CI instead of silently skipping it.
    exit 1
  fi
fi

if [ -f "$events/kustomization.yaml" ] && grep -q '^\s*- https://github.com/rossoctl/context-guru//' "$events/kustomization.yaml"; then
  step "events remote base '?ref=' is a release tag (context-guru#1887, CX-2)"
  # context-guru#1888 is released (v0.7.28), so `?ref=` must now be a release tag, never a moving
  # branch or a PR head SHA (kustomization.yaml's own header comment). Fail CI on a non-tag ref so
  # a future bump cannot silently repin a moving branch/SHA again.
  ref=$(grep -v '^[[:space:]]*#' "$events/kustomization.yaml" | grep -o '?ref=[^[:space:]`]*' | head -1 | cut -d= -f2)
  case "$ref" in
    v[0-9]*.[0-9]*.[0-9]*) echo "ok: $ref looks like a release tag" ;;
    *) echo "events remote base '?ref=$ref' is not a release tag (expected vX.Y.Z)" >&2; exit 1 ;;
  esac
fi

chconfig="$events/clickhouse/config"
if [ -d "$chconfig" ]; then
  step "clickhouse config XML is well-formed"
  # ClickHouse's own config parser is XML too; a malformed file here (e.g. a `--` inside a
  # comment) only surfaces as a crash loop on a live cluster, not at kustomize render time
  # (context-guru#1887, CX-2). Catch it here instead.
  for f in "$chconfig"/*.xml; do
    if command -v xmllint >/dev/null 2>&1; then
      xmllint --noout "$f"
    else
      python3 -c 'import sys, xml.dom.minidom; xml.dom.minidom.parse(sys.argv[1])' "$f"
    fi
    echo "ok: $f"
  done
fi

step "dashboards up to date"
python3 "$base/grafana/gen_dashboards.py" --check

step "dashboard generator tests"
python3 -m unittest discover -s "$base/grafana" -p 'test_*.py'

if [ ! -f "$overlay/kustomization.yaml" ]; then
  echo "no overlay yet: skipping render and kubeconform"
  exit 0
fi

step "kustomize render + kubeconform"
rendered=$(mktemp)
trap 'rm -rf "$tokens" "$rendered"' EXIT
if command -v kubectl >/dev/null 2>&1; then kubectl kustomize "$overlay" > "$rendered"
elif command -v oc >/dev/null 2>&1; then oc kustomize "$overlay" > "$rendered"
else $run run --rm -v "$here:/c:ro" "$KUSTOMIZE_IMAGE" build /c/overlays/openshift > "$rendered"
fi
# Route is a built-in OpenShift API, not a CRD, so no public schema exists for it. kubeconform skips
# it; `oc apply -k ... --server-side --dry-run=server` checks the Routes against the cluster (README.md).
if command -v kubeconform >/dev/null 2>&1; then kc=kubeconform; else kc="$run run --rm -i $KUBECONFORM_IMAGE"; fi
$kc -strict -summary -skip Route - < "$rendered"

step "generated ConfigMaps carry a content hash"
# configMapGenerator appends -<hash> so a config edit rolls the pods. A name without it means the
# generator was bypassed.
bad=$(awk '/^kind: ConfigMap/{cm=1} cm && /^  name: /{print $2; cm=0}' "$rendered" | grep -v -E -- '-[a-z0-9]{10}$' || true)
if [ -n "$bad" ]; then echo "ConfigMaps without a hash suffix: $bad" >&2; exit 1; fi
echo "ok"

echo
echo "all checks passed"
