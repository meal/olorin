# Replay baseline (Stage 0) — design

Date: 2026-11-26 · Status: approved · Scope: RFC §12 rows 1–2 (first pull request)

## Intent

Olorin is an open-source Kubernetes operator that, after an alert, gives the
on-call engineer one brief with service impact, measurements, the right
procedure and a single next step. The product's main test is whether that next
step is correct, not how fast text is produced.

Stage 0 proves the core claim without a cluster, Slack or a model: the same
alert rule leads to two different, evidence-backed next steps.

## Goals

- `make replay` on a clean checkout prints two briefs for the same alert
  `OldestMessageAgeHigh`. It uses no network at run time; the first build
  downloads one Go module (`go.yaml.in/yaml/v4`):
  - **A, worker-capacity:** workers busy, database has headroom → recommend
    action `SetDeploymentReplicas` 2 → 3 on `staging-demo/demo-worker`.
  - **B, db-saturation:** workers wait for database connections → recommend a
    read of the connection pool; no scaling proposal.
- Every number in a brief carries an evidence ID, a unit and a measurement
  window, and resolves to a fixture path (PRD R2, R3).
- The procedure is cited by id and version; without a verified postmortem the
  brief states that there is no verified precedent (PRD R4).
- Works with no LLM (PRD R6): the brief is a deterministic template.

## Non-goals (later rounds, designed separately)

Kubebuilder scaffold, `Incident` CRD, webhook, Helm chart, Prometheus/Kubernetes/Loki
collectors, Slack adapter, Advisor (model) interface, `ActionProposal`,
executor, any execution path for the recommended action.

## Anti-goals

- A brief that contains a number not taken from evidence.
- A scaling recommendation when database headroom is missing, errored or
  outside the threshold.
- A "helped before" sentence without a verified outcome record.
- Expected answers leaking into the analyzer input.
- Production values or identifiers in the public repository.

## Constraints

- Go, single module `github.com/meal/olorin`. Layout `cmd/`, `internal/`,
  `api/` (the last left empty for the CRD round).
- Repository, README and brief output in English (RFC §10).
- All fixtures are synthetic.
- Tests run end to end on the real fixtures, no stubs.
- No commit co-author lines.

## Approaches

1. **Offline replay over fixtures, rule-based template brief (chosen).** This is
   RFC §12 rows 1–2. Smallest piece that tests the product thesis; its packages
   move unchanged into the controller later.
2. **Start with the Kubebuilder scaffold and CRD, add replay inside it.** Rejected
   for this round: it adds cluster machinery before the decision logic is proven
   and makes the first demo depend on kind.
3. **Start with a model-backed brief.** Rejected: contradicts R6 and the RFC
   decision that the template brief is the baseline every model is compared to.

## Design

### Fixtures — `testdata/incidents/<scenario>/`

- `alert.yaml` — the alert as received (same `alertname` in A and B).
- `timeline.yaml` — bounded list of Kubernetes/deploy events.
- `measurements.yaml` — series samples keyed by query ID, with unit and timestamps.
- `expected.yaml` — expected facts and the list of acceptable next steps.
  Read only by tests. The analyzer never opens it; a test enforces this.

### `internal/evidence`

`Evidence` follows the RFC §11 contract: `id`, `source`, `queryID`, `start`,
`end`, `observedAt`, `value`, `unit`, `state` (`available` / `missing` /
`error`), `link`. A zero value is `available` with value 0 and is distinct from
`missing` (no sample) and `error` (fetch failed). A fixture-backed source
answers catalogue queries by query ID and never returns samples after the
evaluation time (RFC §5.6).

### `internal/playbook`

Loads the YAML contract from RFC §5 (`id`, `version`, `match`, `evidence`,
`action`, `verify`). Matching is by explicit keys: alert and service. History
references require a verified postmortem record; none exists in the demo, so
the result is an explicit "no verified precedent".

### `internal/brief`

`Brief` has `impact`, `facts` with `evidenceRefs`, `hypotheses` with reasons,
`historyRefs`, `runbookRef`, `missingEvidence`, `nextStep`. `nextStep` is either
a `queryID` or an allowed `actionID`, as a recommendation only. The renderer
takes numbers directly from evidence and rejects unknown references.

### Decision rule (fail closed)

Scaling is recommended only when all playbook evidence is `available`, workers
are saturated, and database headroom is within the playbook threshold.
Otherwise the next step is the read that distinguishes the hypotheses. Scenario
C (database measurement missing) is covered by a unit test, not a third public
fixture.

### `cmd/replay`

Runs one or all scenarios with an injected clock set from the fixture, prints
the brief to stdout. `make replay` runs both.

## Tests

- Golden-file tests for both briefs, end to end from fixtures.
- A and B: same alertname, different evidence, different next step; B contains
  no scaling action.
- Missing vs zero vs error give three distinguishable results.
- Missing database headroom → no action, the brief names the missing measurement.
- Renderer rejects an unknown evidence reference and a number not present in evidence.
- No data after evaluation time reaches the analyzer.
- The analyzer does not read `expected.yaml`.

## Left to the builder

Exact YAML field names in fixtures, threshold values in the synthetic data,
brief wording, the YAML library and Go version (pick current, maintained
releases), internal function boundaries.
