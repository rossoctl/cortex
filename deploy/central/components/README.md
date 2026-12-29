# Optional components

Kustomize components that add to the central stack.

| Component | Adds | Status |
|---|---|---|
| `events/` | ClickHouse, a separate collector for the `logs` pipeline, and the download service, for the accountant's structural events (rossoctl/accountant PR #86, `docs/events/events.md`) | built; see `events/README.md` for what it deviates from the design doc |

An overlay takes a component with `components: [../../components/<name>]`. The collector's config
stays one file in one generated ConfigMap, so a component can add its pipeline as a second file and a
second `--config` argument.
