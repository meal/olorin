# Evidence collectors and live investigation (Stage 2) — design

Date: 2026-12-03 · Status: implemented (operator side)

## Intent

Today a brief can only be produced from recorded files (`make replay`), and a
live `Incident` is a record with a phase and nothing else. This stage makes
the operator investigate a firing incident by itself: it reads a small, fixed
set of measurements from Prometheus and from the Kubernetes API, decides the
next step with the existing playbook logic, and stores the result on the
`Incident`. A command prints the same brief the replay prints, now for a live
incident.

The next stage adds a model (the Advisor) that chooses reads from the query
catalogue and writes hypotheses. The collectors built here are the only way
that model will ever reach data, and the template brief built here is what it
falls back to and is measured against.

## Goals

- A firing `Incident` gets one investigation: evidence records, a decision and
  a short event timeline, stored in `status.investigation`.
- `olorin brief <incident>` renders the brief from that stored record.
- Every number in a brief comes from a stored evidence record; a source that
  cannot be read yields a record in state `error`, and the brief is partial.
- On kind, under real load, the brief tells two situations apart that fire the
  same alert: too few workers (scale-up proposed) and workers waiting for the
  database (no scale-up proposed). With Prometheus switched off the brief
  names the missing evidence and proposes no action.
- The operator reads workload state only in namespaces named in its
  configuration, with namespaced Roles.
- `make replay` keeps its output and still downloads one Go module.

## Non-goals (later stages)

The Advisor and any model call; Slack; logs (Loki, `pods/log`); multi-series
results; re-running an investigation (by a person or on a timer); extra reads
beyond the playbook's list; clickable graph links; Alertmanager as an alert
source; Grafana inside the demo cluster; actions and approvals; image
publishing.

## Anti-goals

- A number or identifier in a brief that cannot be traced to a stored record.
- A value shown as current when the source had stopped reporting it.
- A query whose text is built from anything the alert carries.
- A read in a namespace the configuration does not name.
- An action proposed while any evidence the playbook lists is missing.
- A model, a shell command or a free-form query anywhere in this stage.

## What Prometheus actually returns

Measured against Prometheus 3.16.0 (scrape interval 5 s); the unedited
responses are in `testdata/prometheus/`.

- `query_range` points are **evaluation times** on the step grid, not sample
  times. A value is carried between samples. (`range-healthy.json`)
- When a target stops, or a series disappears from a live target, Prometheus
  writes a staleness marker and the series **simply ends**: the response has
  no points after the last successful scrape, and no error.
  (`range-target-down.json`, `range-vanished.json`)
- No data at all is `status: success` with an empty `result`.
  (`range-empty.json`)
- A selector without aggregation returns one entry per series.
  (`range-multi.json`)
- A bad query is HTTP 400 with `errorType: bad_data`. More than 11,000 points
  per series is refused the same way. (`range-badquery.json`)

Consequences for the design: freshness is judged from the time of the last
point; a result must be exactly one series; "empty" and "failed" are
different states. Limits that remain and are documented: where no staleness
marker was written (for example Prometheus itself was down and came back),
Prometheus carries the last sample for up to its lookback (5 minutes by
default), so a point can be that much older than its timestamp says. And
freshness is judged on evaluation times: a query over a range
(`rate(x[1m])`) or an aggregation over several series keeps producing points
after one target dies, so a dead target can stay `available` for the range
plus `maxAge`. An https Prometheus whose certificate is signed by a private
CA is not supported yet (no CA bundle can be configured; it reads as
`unreachable`).

## Approaches

1. **Investigate in the controller, store evidence in `Incident.status`
   (chosen by the user).** One object holds the alert, its lifecycle and what
   was measured. The brief text is not stored; it is rendered from the record.
   Cost: status grows, so lists and texts are bounded.
2. **A separate `Investigation` resource.** Allows several investigations per
   incident and separate permissions. Cost: a second CRD, cleanup and
   cross-object consistency before anything needs them. Worth revisiting when
   the Advisor makes its own extra reads.
3. **Query on demand, store nothing.** Least code. The result depends on when
   it is asked for, nothing is left after the incident, and there is nothing
   to hand to Slack or to a model. Rejected.

Two assumptions the user confirmed: queries are templates in the catalogue,
filled only from trusted configuration; one investigation per episode, run
once when the incident is first seen firing, with a time limit.

## Design

### Query catalogue

`queries.yaml` gains fields; the file stays shared with the replay, which
ignores the new ones.

```yaml
queries:
  - id: queue.oldest_message_age
    description: Oldest message age          # required
    unit: s
    aggregate: last                          # first|last|min|max|avg
    source: prometheus                       # prometheus|kubernetes
    expr: max(demo_queue_oldest_message_age_seconds{namespace="{{namespace}}"})
    maxAge: 2m                               # optional, default 2m
  - id: worker.ready_replicas
    description: Ready worker replicas
    unit: replicas
    aggregate: last
    source: kubernetes
    read: deployment.readyReplicas
```

- Placeholders are exactly `{{namespace}}`, `{{service}}` and
  `{{deployment}}`, replaced as plain text. Their values come from the
  operator configuration and are validated there as DNS labels, so they cannot
  change the meaning of a query. Any other `{{…}}` fails loading, and so
  does any `{{` or `}}` that is not part of a known placeholder.
- Kubernetes reads are a closed list: `deployment.readyReplicas`,
  `deployment.desiredReplicas`, `deployment.updatedReplicas`,
  `deployment.unavailableReplicas`.
- The operator requires `source` on every entry, `expr` for Prometheus and
  `read` for Kubernetes. The replay requires neither.
- Knowledge text a brief prints is checked when the operator (or `olorin
  brief`) loads the knowledge: descriptions, the impact statement and the
  hypotheses may hold no standalone number (the renderer's own rule, with no
  measurement to reference), and no printed knowledge string may hold a
  non-printable character. The error names the file and the field.
- `description`, `source` and the placeholders are all the Advisor will need
  to choose from the catalogue; nothing else is added for it now.

### Where the target comes from

`Incident.spec` carries no namespace. A source's `services` list becomes a
list of objects:

```yaml
services:
  - name: demo-worker
    namespace: staging-demo
    deployment: demo-worker      # optional, defaults to name
```

`namespace` is required. This is a breaking configuration change; it touches
the chart values, the README, `hack/e2e.sh`, the configuration test data and
the receiver's service check. If the incident's service is no longer in the
configuration when the investigation runs, the investigation is recorded with
outcome `NoTarget` and no evidence.

### Evidence sources

A source answers catalogue queries for one target and one window and returns
one `Evidence` per query, never an error for a single query.

**Shared aggregation.** The code that turns timed samples into one value
(first, last, min, max, avg, and the freshness check) moves out of the fixture
source so the fixture and Prometheus sources share it, with today's rules
unchanged: the freshness check applies to every aggregate except `first` (a
baseline may be old); `ObservedAt` is the time of the point the value came
from. Freshness is judged first, and a non-finite newest point still counts
as a point for it. Then a non-finite value (NaN, ±Inf) is an `error`: for
`first` and `last` only the point the value comes from decides, so a quiet
minute earlier in the window (`histogram_quantile` over a `rate` is NaN
then) does not hide a current value; for `min`, `max` and `avg` any
non-finite point in the window does. The fixed two-minute limit becomes the
query's `maxAge`, default two minutes. Replay output must not change.

**Prometheus** (`query_range`):

- Address and an optional bearer-token file come from configuration. The
  operator never contacts an address taken from an alert.
- Window: end = the moment the investigation starts; start = the later of
  (alert start − 15 min) and (end − 1 h); both truncated to whole seconds.
  Step = the larger of 15 s and window ÷ 60. Prometheus evaluates at start,
  start + step, … ≤ end, so the request's start is
  `end − ⌊(end − start) ÷ step⌋ · step`: the last evaluation is exactly at the
  window's end, and a short `maxAge` cannot call a healthy series missing.
  Points are kept inside that requested range.
- Per query: 5 s timeout (also sent as the server-side `timeout`), response
  body capped at 1 MiB.
- Exactly one series that passes the shared freshness rule → `available`.
  `ObservedAt` is a point's time and is documented as an evaluation time.
- No series, or a last point older than `maxAge` (for aggregates other than
  `first`) → `missing`.
- Anything else → `error` with a class: `unreachable`, `timeout`,
  `bad_query`, `forbidden` (HTTP 401 or 403), `multiple_series`,
  `bad_response`, `not_a_number` (NaN or ±Inf), `source_disabled` (no
  Prometheus configured). The controller adds `not_attempted` for a query it
  did not send (see below).
- A source keeps the underlying error text in memory only; the controller
  logs one line per failed read (query ID, source, class, error text) and the
  error of a failed event list. Neither is stored nor rendered.
- Catalogue queries must not turn absence into zero (no `or vector(0)`); a
  metric that has no value yet is `missing` or `not_a_number`.

**Kubernetes:**

- Reads the target Deployment with an uncached reader (`get` only; the
  manager's cache stays limited to the operator namespace and no informer is
  started elsewhere).
- Value present → `available`, `ObservedAt` = read time. Deployment not found
  → `missing`. Forbidden or any other failure → `error` (`forbidden`,
  `unreachable`).
- Timeline: lists core events in the target namespace, 200 per page and at
  most 10 pages (2,000 events; when more remain the events found so far are
  used, and the cut is counted and recorded as `timelineState: Truncated`), keeps
  those about the Deployment or about ReplicaSets and Pods named
  `<deployment>-…` that fall inside the window, newest 10. An event's time is
  the latest of `eventTime`, `lastTimestamp`, `series.lastObservedTime` and
  `firstTimestamp`, so a recurring event is dated at its latest occurrence. Type, reason,
  object and message are stored; control characters in the message become
  spaces and it is cut to 256 bytes. Event text is untrusted and is rendered under the existing "not verified against
  evidence" heading. A failed event list leaves the timeline empty and is
  counted; it does not fail the investigation. When the run's deadline has
  already passed the list is not called (and nothing is counted).
  `timelineState` records `Complete`, `Truncated` or `Unavailable`, and the
  brief says under its timeline heading when the timeline could not be read
  or may be incomplete, so a missing timeline never reads as "none".

Evidence IDs are `E1`, `E2`, … in the playbook's order, so later stages can
append further records without renumbering.

### Running an investigation

A second controller in the same manager, with its own queue, so slow reads
never delay lifecycle status.

- Enqueued by an Incident's create event (which includes every existing
  Incident after a restart) and by spec changes. Its own status write does not
  re-trigger it.
- It investigates when `spec.state` is `firing`, the `Superseded` condition is
  not true, and `status.investigation` is absent. Otherwise it does nothing.
- At most 4 investigations run at once; each has a 30 s deadline. Queries of
  one investigation run one after another. A query still answering when the
  deadline passes is `error` / `timeout`; queries not yet sent then are not
  sent and are recorded as `error` / `not_attempted`.
  Each query gets at most 5 s, taken from what is left of the run's deadline.
  Once a source answers `unreachable` or `timeout`, its remaining queries in
  that run are not sent and are recorded as `error` / `not_attempted`, so one
  dead source cannot use up the deadline of the others.
- Result is written once, at the end, as a patch that touches only
  `status.investigation`. The lifecycle controller keeps writing the rest of
  the status with its existing conflict handling. Neither may erase the
  other's fields.
- If the write fails the run is retried with backoff; reads have no side
  effects, so a repeated run is safe. The Incident is read back after the
  write: an Incident CRD older than the operator prunes
  `status.investigation` while the write succeeds, so a missing field fails
  the run with an error naming the command that applies the CRD; the run is
  not counted and is retried. Nothing is persisted before the write,
  so a crash mid-run means a fresh run after restart.
- An incident that resolves or is superseded while its investigation runs
  still gets the result: it describes the system at alert time.
- No playbook matches → outcome `NoProcedure`, no queries are run. When
  several playbooks match, none is applied (the outcome is `NoProcedure`, the
  event is logged and counted with reason `ambiguous`), so which procedure
  applies never depends on file order.
- What knowledge and configuration alone decide is checked at start-up,
  before any cluster is contacted: the operator refuses to start when two
  playbooks are ambiguous (decided by the runtime matcher itself, run for
  every playbook's own match keys) or when a playbook's action target is the
  configured target of none of the services named like its `match.service`
  (it could never apply). A target that matches one source's service but not
  another source's service of the same name is logged and allowed; incidents
  from the other source get `NoProcedure` (`target_mismatch`) at run time. A
  playbook whose service no source configures is allowed. The runtime checks
  and their metric stay.
- A playbook whose action target is not the configured
  `<namespace>/<deployment>` of the incident's service does not apply: the
  outcome is `NoProcedure`, and the mismatch is logged and counted. Evidence
  is never collected from one workload to justify a change to another.
- The investigation controller runs only when `--knowledge` (or
  `$OLORIN_KNOWLEDGE`) is given. Without it the operator behaves as in Stage 1
  and writes no `status.investigation`.

### `status.investigation`

```yaml
investigation:
  outcome: Complete | Partial | NoProcedure | NoTarget
  startedAt: …
  completedAt: …
  window: {start: …, end: …}
  target: {namespace: staging-demo, deployment: demo-worker}
  playbook: {id: demo.worker-capacity, version: 1, revision: "sha256:…"}
  catalogRevision: "sha256:…"
  evidence:            # at most 32
    - id: E1
      queryID: queue.oldest_message_age
      source: prometheus
      state: available            # available|missing|error
      value: "240"                # decimal string, exact round trip
      unit: s
      observedAt: …
      errorClass: ""              # set only when state is error
  decision:
    kind: action | query | none
    actionID: demo.scale-worker
    queryID: ""
    hypothesis: …                 # playbook text, at most 512 characters
    missing: [E7]
    failedCondition: ""           # query ID of the condition that blocked
  timeline:            # at most 10
    - {time: …, type: Normal, object: Deployment/demo-worker,
       reason: ScalingReplicaSet, message: …}
  timelineState: Complete | Truncated | Unavailable   # absent without evidence
```

`Partial` means at least one evidence record is not `available`. Values are
strings because the CRD carries no floats and the renderer must print exactly
what was measured. Error text from a source is never stored, only its class.
A print column shows the decision kind.

### `olorin brief <incident>`

- Reads the Incident through the Kubernetes API and the knowledge directory
  from disk, and prints the brief with the existing renderer. The stored
  decision is what is printed. When the playbook and catalogue revisions on
  disk equal the recorded ones, the playbook is evaluated again on the
  recorded evidence only to cross-check it: a record whose decision does not
  follow from its evidence is refused.
- Runs in the operator pod (`kubectl exec deploy/olorin -- /olorin brief
  <name>`), where namespace and knowledge path default to the operator's own,
  or on a workstation with `--kubeconfig`, `--namespace` and `--knowledge`.
- If the playbook or catalogue revision on disk differs from the recorded
  one, or the playbook is gone, the brief starts with a line saying so and
  naming both revisions. It then shows the recorded measurements, the recorded
  decision kind, IDs and hypothesis, and **omits** the action's details and
  the verification list: a change is never printed from a procedure other
  than the one that was evaluated. Descriptions fall back to query IDs when
  the catalogue no longer has them.
- The brief's "received" time is the investigation window's end, so timeline
  events up to that moment are shown. The line that says a proposed change is
  not executed is worded for a live incident; the replay's wording and output
  stay as they are.
- No investigation yet → a one-line message and a non-zero exit.
- Evidence links have the form `prometheus:<queryID>` and
  `kubernetes:deployments/<namespace>/<name>`.

### Configuration, chart, permissions

- New configuration block: `evidence.prometheus.url` and optional
  `evidence.prometheus.tokenFile`. Absent block → Prometheus queries are
  recorded as `error` / `source_disabled`.
- New flag `--knowledge`, default `$OLORIN_KNOWLEDGE` (directory with
  `queries.yaml` and `playbooks/`). Knowledge is read once at start.
- Chart: values `knowledge.queries` (one string) and `knowledge.playbooks`
  (file name → string) hold the files' text verbatim, normally set with
  `--set-file`, and are rendered unchanged into a ConfigMap mounted
  read-only. Revisions are hashes of the file bytes, so the cluster and the
  repository agree. Each value is rendered as a JSON string (a YAML
  double-quoted scalar), so no byte changes; the ConfigMap is projected with
  `items` so the container sees `queries.yaml` and `playbooks/<name>`.
  `knowledge.queries` empty (the default) → no `--knowledge`, no
  investigations; `knowledge.playbooks` set while `knowledge.queries` is empty
  fails the render. A `checksum/knowledge` annotation restarts the pod
  when a file changes. For every distinct namespace in the configured services
  the chart renders, when `knowledge.queries` is set, a Role (`deployments`:
  get; `events`: list) and a RoleBinding (both named `<release>-target`) to
  the operator's ServiceAccount, which lives in the release namespace; the
  namespace value is quoted, so an all-digit name stays a string. Those
  namespaces must then exist before `helm install`; without knowledge nothing
  is rendered there. No ClusterRole.
- Metrics: `olorin_investigation_investigations_total{outcome}`,
  `…_duration_seconds`, `…_evidence_records_total{source,state}`,
  `…_event_list_failures_total`, `…_event_list_truncations_total` and
  `…_playbooks_not_applied_total{reason}`.

### Packages

`cmd/replay` and everything it imports stay free of the Kubernetes and
Prometheus client libraries. The collectors and the investigation controller
live in packages the replay does not import.

### The demo and the acceptance run

Built from this repository as a second image.

- **Namespace `staging-demo`:** `demo-backend` (an in-memory queue plus a
  connection pool with a fixed size that stands in for a database, with
  metrics), `demo-worker` (2 replicas; takes a message, holds a pool
  connection while processing), `demo-producer`, and `demo-reporting` (off by
  default; when on, holds most of the pool).
- **Prometheus 3.16.0** as a plain Deployment with a static scrape
  configuration, 5 s interval.
- **Knowledge:** the existing demo playbook; its catalogue gets `source`,
  `expr` and `read`. Ready replicas come from the Kubernetes source.
- **Run** (`make demo-e2e`, own kind cluster and kubeconfig, deleted on exit):
  1. A — producer faster than two workers, pool idle. Wait until Prometheus
     shows the symptom, post a firing alert, wait for the investigation, run
     `olorin brief`. Expect decision `action demo.scale-worker`.
  2. B — reporting job on. Same alert name, new episode. Expect decision
     `query database.pool_connections_by_client` and no proposed change.
  3. C — Prometheus scaled to zero. New episode. Expect outcome `Partial`,
     Prometheus evidence in `error`, ready replicas still `available`, no
     proposed change.
- The scenarios differ by wide margins and the run asserts on decisions and
  states, never on measured values. It becomes a third CI job.

### Versions

Prometheus v3.16.0; `prometheus/client_golang` v1.25.0 (from v1.24.0);
everything else as in Stage 1. Checked against upstream releases on
2026-12-03.

## Tests

- Catalogue: placeholders, unknown placeholder, missing `expr`/`read`,
  unknown read, bad `maxAge`; replay still loads the same file.
- Aggregation: existing fixture tests keep passing unchanged.
- Prometheus source against an HTTP server that replays the captured
  responses: each state and error class above, the query text after
  substitution, the timeout, the body cap, the bearer token.
- Kubernetes source against a real API server (envtest): each read, missing
  Deployment, forbidden (a client bound to a Role without the rule), the
  event filter and its bounds, long and non-UTF-8-safe messages.
- Investigation controller against a real API server: runs once; skips
  resolved and superseded; `NoProcedure`; `NoTarget`; deadline; retry after a
  failed write; restart with pending incidents; concurrent lifecycle and
  investigation writes keep each other's fields; resolve during a run.
- `olorin brief`: output for a complete and a partial record, the revision
  mismatch line, no investigation yet.
- Chart: Roles per namespace, knowledge ConfigMap, and that the rendered
  Roles are sufficient and no wider than listed.
- `make replay` output identical to before; its packages import no cluster
  client.
- `make demo-e2e` as described.

## Size and delivery

One design, two plans in sequence: (1) catalogue, sources, investigation
controller, status, `olorin brief`, chart — verified with envtest and the
captured responses; (2) the demo image and the kind acceptance run.

Scope verdict: about right. The second controller, the bounded status and the
error classes each answer a failure seen in measurement or in Stage 1's
reviews. Deliberately left out to avoid over-building: re-investigation,
multi-series evidence, graph links and a separate resource.

## Calls made by the author, not yet confirmed by the user

1. The acceptance run posts a constructed Grafana-shaped alert itself once
   Prometheus shows the symptom; Grafana is not installed in the demo
   cluster. Real Grafana delivery was measured in Stage 1; installing it here
   adds minutes of alert-pipeline delay to every CI run.
2. `services` becomes a list of objects with a required `namespace`
   (breaking).
3. A source that fails at alert time leaves the brief partial for good; there
   is no re-investigation in this stage.
4. A long-firing incident first seen late is investigated over the last hour
   at most.
5. Kubernetes event text (bounded) is stored in status.
6. Limits are constants, not configuration: 4 concurrent investigations,
   30 s per investigation, 5 s per query, 32 evidence records, 10 events.
7. After a knowledge change, older briefs still render but without the
   action's details (see `olorin brief`).
9. A playbook whose action target differs from the configured target is
   treated as not matching.
10. Without knowledge the operator runs exactly as Stage 1.
8. The demo is a second image built from this repository; the "database" is
   a connection pool inside `demo-backend`, not a real database.

## Left to the builder

Package names and layout within the rule above; whether the Prometheus source
uses the upstream API client or plain HTTP; metric names; the exact wording of
messages; how the demo services talk to each other; scenario rates and pool
sizes, as long as the margins are wide.
