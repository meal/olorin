# Replay Baseline (Stage 0) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `make replay` prints two deterministic, evidence-backed briefs for the same alert, recommending scaling in scenario A and a database pool read in scenario B, offline from a clean checkout.

**Architecture:** A fixture-backed evidence source answers catalogue queries for a bounded window. A playbook matched by explicit keys evaluates its conditions against that evidence and fails closed to a read-only next step. A brief is built as a structured object and rendered by a template renderer that takes every number from evidence.

**Tech Stack:** Go 1.27 (`go 1.27` in go.mod, toolchain 1.27.4), `go.yaml.in/yaml/v4` v4.0.0, standard library `testing`, GNU make. No other dependencies.

**Spec:** `docs/superpowers/specs/2026-11-26-replay-baseline-design.md`

## Global Constraints

- Module path `github.com/meal/olorin`. Layout `cmd/`, `internal/`; `api/` is not created in this plan.
- All code, comments, README, fixtures and brief output in English.
- All fixture data is synthetic. No production names, values or identifiers.
- Tests run end to end on real files under `testdata/` and `examples/`. No stubs, no mocks.
- YAML decoding is strict: unknown fields are an error (`KnownFields(true)`).
- Every loader error names the file path it came from.
- No network access in code or tests.
- Commit messages carry no co-author or attribution lines.
- Out of scope: Kubebuilder, CRDs, Helm, collectors, Slack, model Advisor, any execution of the recommended action.

## Review Focus

1. Malformed YAML or an unknown field in a fixture → error naming the file, non-zero exit, no partial brief. (Task 1, Task 4)
2. Playbook or condition references a query ID absent from the catalogue → load error naming the ID. (Task 2)
3. Alert matches no playbook → a brief is still produced, says there is no matching procedure, next step is none, never an action. (Task 2, Task 3)
4. Samples listed out of time order in a fixture → aggregates use timestamps, not file order. (Task 1)
5. Unknown scenario name on the command line → non-zero exit, message lists available scenarios. (Task 4)

---

## File Structure

```
go.mod, go.sum, Makefile, README.md
cmd/replay/main.go                         CLI: flags, exit codes
internal/evidence/evidence.go              Evidence, State, Window
internal/evidence/catalog.go               Query, Catalog, LoadCatalog
internal/evidence/fixture.go               FixtureSource (reads measurements.yaml)
internal/playbook/playbook.go              Playbook types, Load, Match
internal/playbook/decide.go                Evaluate → Decision
internal/brief/brief.go                    Brief types, Build
internal/brief/render.go                   Validate, Render
internal/replay/replay.go                  Scenario loading, Run
examples/demo/knowledge/queries.yaml       query catalogue
examples/demo/knowledge/playbooks/demo.worker-capacity.yaml
testdata/incidents/worker-capacity/{alert,timeline,measurements,expected}.yaml
testdata/incidents/db-saturation/{alert,timeline,measurements,expected}.yaml
testdata/golden/{worker-capacity,db-saturation}.txt
```

## Shared Data Decisions

**Times.** Both scenarios: alert `startsAt: 2026-01-15T10:05:00Z`, `receivedAt: 2026-01-15T10:05:30Z`. Evaluation time is `receivedAt`. Window is `[startsAt − 15m, receivedAt]`. Both `measurements.yaml` files also contain samples after `receivedAt` (up to 10:15) that contradict the pre-alert picture, so leaking future data changes the output.

**`alert.yaml`:** `alertname` (`OldestMessageAgeHigh` in both), `service: demo-worker`, `environment: staging-demo`, `namespace: staging-demo`, `fingerprint`, `status: firing`, `startsAt`, `receivedAt`.

**`measurements.yaml`:** `series:` list of `{queryID, error?, samples: [{t, v}]}`. A series with `error` set gives state `error`. A series absent, or with no samples inside the window, gives state `missing`.

**`timeline.yaml`:** `events:` list of `{t, kind, object, message}`.

**`expected.yaml`** (tests only): `nextStep: {kind, id}`, `forbiddenActionIDs: [..]`, `facts: [{queryID, value, unit}]`.

**Query catalogue** (`queries.yaml`): `queries:` list of `{id, unit, aggregate, description}`; `aggregate` is one of `first`, `last`, `min`, `max`, `avg`.

| id | unit | aggregate |
| --- | --- | --- |
| `queue.oldest_message_age` | `s` | last |
| `queue.oldest_message_age_window_start` | `s` | first (reads the series of `queue.oldest_message_age` via `series:` field) |
| `queue.enqueue_rate` | `msg/s` | avg |
| `queue.dequeue_rate` | `msg/s` | avg |
| `worker.ready_replicas` | `replicas` | last |
| `worker.busy_ratio` | `ratio` | last |
| `database.connection_wait_p95` | `ms` | last |
| `database.connection_headroom` | `connections` | last |
| `database.pool_connections_by_client` | `connections` | last (never collected in Stage 0; exists as a next-step target) |

A query may set `series: <other id>` to read another query's samples; default is its own id.

**Synthetic values in window (last unless noted):**

| query | A worker-capacity | B db-saturation |
| --- | --- | --- |
| oldest_message_age first → last | 20 → 240 | 20 → 240 |
| enqueue_rate avg / dequeue_rate avg | 12 / 8 | 12 / 3 |
| ready_replicas | 2 | 2 |
| busy_ratio | 0.97 | 0.35 |
| connection_wait_p95 | 12 | 850 |
| connection_headroom | 14 | 0 |

**Playbook** (`demo.worker-capacity.yaml`): the RFC §5 contract (`id`, `version: 1`, `match`, `evidence`, `action`, `verify`) plus:

```yaml
impact:
  statement: Messages are waiting to be processed.
  symptom: queue.oldest_message_age
  baseline: queue.oldest_message_age_window_start
hypothesis: Producers add messages faster than the workers consume them and the database has headroom.
conditions:
  - {evidence: worker.ready_replicas,          op: "==", threshold: 2}
  - {evidence: worker.busy_ratio,              op: ">=", threshold: 0.9,
     otherwise: {query: database.pool_connections_by_client, hypothesis: Workers are not saturated; they are likely waiting on a dependency.}}
  - {evidence: database.connection_wait_p95,   op: "<=", threshold: 50,
     otherwise: {query: database.pool_connections_by_client, hypothesis: Workers are waiting for database connections; adding workers would add contention.}}
  - {evidence: database.connection_headroom,   op: ">=", threshold: 5,
     otherwise: {query: database.pool_connections_by_client, hypothesis: The database connection pool has no headroom for another worker.}}
action:
  id: demo.scale-worker
  type: SetDeploymentReplicas
  target: staging-demo/demo-worker
  from: 2
  to: 3
  requiresApproval: true
```

`evidence:` lists the eight collected query IDs in the table order above (not `pool_connections_by_client`). A condition without `otherwise` falls back to re-reading its own evidence query.

**Revision.** The procedure reference is the playbook file path plus `sha256:` and the first 12 hex characters of the file's content digest. (Stage 0 call: the Git SHA of a mounted snapshot replaces this in the controller round.)

**Evidence IDs** are `E1..En` in playbook `evidence` order. **Evidence link** is `<measurements.yaml path>#<series id>`, path relative to the repository root.

---

### Task 1: Module scaffold and evidence collection

**Files:**
- Create: `go.mod`, `Makefile` (targets `test`: `go test ./...`; `replay` added in Task 4), `internal/evidence/evidence.go`, `internal/evidence/catalog.go`, `internal/evidence/fixture.go`, `examples/demo/knowledge/queries.yaml`, `testdata/incidents/worker-capacity/measurements.yaml`, `testdata/incidents/db-saturation/measurements.yaml`
- Test: `internal/evidence/evidence_test.go`, plus small fixtures under `internal/evidence/testdata/`

**Interfaces:**
- Produces:
  ```go
  type State string // StateAvailable="available", StateMissing="missing", StateError="error"
  type Window struct{ Start, End time.Time }
  type Evidence struct {
      ID, Source, QueryID string
      Start, End, ObservedAt time.Time
      Value float64
      Unit  string
      State State
      Link  string
      Detail string // error text when State==StateError, else ""
  }
  type Query struct{ ID, Unit, Aggregate, Series, Description string }
  type Catalog struct{ /* unexported */ }
  func LoadCatalog(path string) (*Catalog, error)
  func (c *Catalog) Query(id string) (Query, bool)
  type FixtureSource struct{ /* unexported */ }
  func NewFixtureSource(measurementsPath, linkBase string, cat *Catalog) (*FixtureSource, error)
  // Collect returns one Evidence per query ID, in order, IDs E1..En.
  // Samples outside [w.Start, w.End] are ignored. Unknown query ID is an error.
  func (s *FixtureSource) Collect(queryIDs []string, w Window) ([]Evidence, error)
  ```
  `ObservedAt` is the timestamp of the last sample used; zero for missing/error. `Source` is `"fixture"`.

- [ ] **Step 1: Write the failing tests** in `internal/evidence/evidence_test.go`, using the real scenario fixtures and the real catalogue:
  - `TestCollectWorkerCapacity`: window 09:50:00–10:05:30; asserts values from the table for all eight queries, units, `State==StateAvailable`, IDs `E1..E8`, link `testdata/incidents/worker-capacity/measurements.yaml#queue.oldest_message_age` for E1.
  - `TestMissingZeroErrorAreDistinct`: fixture `internal/evidence/testdata/states.yaml` with one series whose only in-window sample is `0`, one series with samples only outside the window, one absent series, one series with `error: "prometheus: 503"`. Asserts `available`/value 0, `missing`, `missing`, `error` with `Detail=="prometheus: 503"`.
  - `TestIgnoresSamplesAfterWindowEnd`: db-saturation; `queue.oldest_message_age` is 240, not the post-10:05:30 value in the file.
  - `TestAggregatesUseTimestampsNotFileOrder`: fixture with samples in shuffled order; `first` and `last` follow time.
  - `TestUnknownQueryIDIsError`.
  - `TestLoadErrorsNameTheFile`: malformed YAML and an unknown field each return an error containing the path.
- [ ] **Step 2: Run** `go test ./internal/evidence/...` — expected: FAIL (package does not compile).
- [ ] **Step 3: Implement** `go mod init github.com/meal/olorin`, `go get go.yaml.in/yaml/v4@v4.0.0`, the catalogue, the two scenario `measurements.yaml` files per the data tables (samples every 60 s from 09:50 to 10:15), and the three Go files to the signatures above.
- [ ] **Step 4: Run** `go test ./internal/evidence/...` and `go vet ./...` — expected: PASS, no vet output.
- [ ] **Step 5: Commit** `git add -A && git commit -m "Add evidence model, query catalogue and fixture source"`

### Task 2: Playbook loading, matching and the fail-closed decision

**Files:**
- Create: `internal/playbook/playbook.go`, `internal/playbook/decide.go`, `examples/demo/knowledge/playbooks/demo.worker-capacity.yaml`
- Test: `internal/playbook/playbook_test.go`

**Interfaces:**
- Consumes: `evidence.Catalog`, `evidence.Evidence`, `evidence.State*`, `evidence.FixtureSource.Collect`.
- Produces:
  ```go
  type Playbook struct {
      ID string; Version int
      Match struct{ Alert, Service string }
      Evidence []string
      Impact struct{ Statement, Symptom, Baseline string }
      Hypothesis string
      Conditions []Condition
      Action Action
      Verify struct{ Within string; Checks []string }
      Path, Revision string // set by Load; Revision = "sha256:<12 hex>"
  }
  type Condition struct {
      Evidence, Op string; Threshold float64
      Otherwise *struct{ Query, Hypothesis string }
  }
  type Action struct{ ID, Type, Target string; From, To int; RequiresApproval bool }
  func Load(path string, cat *evidence.Catalog) (*Playbook, error)
  func LoadDir(dir string, cat *evidence.Catalog) ([]*Playbook, error)
  func Match(pbs []*Playbook, alertname, service string) *Playbook // nil if none

  type StepKind string // StepAction="action", StepQuery="query", StepNone="none"
  type Decision struct {
      Kind StepKind
      ActionID, QueryID string
      Hypothesis string        // text chosen for the outcome
      Missing []string         // evidence IDs (E..) with state missing or error
      FailedCondition *Condition
  }
  func Evaluate(pb *Playbook, ev []evidence.Evidence) Decision
  ```
- `Evaluate` rule, in order: (1) any evidence named by a condition is not `available` → `StepQuery` with `QueryID` = that evidence's query ID (first such condition), `Missing` lists all non-available evidence IDs, hypothesis `"Not enough evidence to choose between hypotheses."`; (2) first condition that does not hold → `StepQuery` with its `Otherwise.Query` (or its own evidence query) and `Otherwise.Hypothesis`; (3) all hold → `StepAction` with `pb.Action.ID` and `pb.Hypothesis`. Allowed ops: `==`, `>=`, `<=`, `>`, `<`.
- `Load` validates: every ID in `evidence`, `impact`, `conditions[].evidence` and `otherwise.query` exists in the catalogue; every condition's evidence is listed in `evidence`; op is allowed; `action.id` non-empty.

- [ ] **Step 1: Write the failing tests** in `internal/playbook/playbook_test.go`:
  - `TestLoadDemoPlaybook`: id `demo.worker-capacity`, version 1, revision matches `^sha256:[0-9a-f]{12}$`, action `2 → 3` on `staging-demo/demo-worker`.
  - `TestMatchByAlertAndService`: matches `OldestMessageAgeHigh`/`demo-worker`; returns nil for another service and for another alertname.
  - `TestEvaluateWorkerCapacityRecommendsAction`: real A evidence → `StepAction`, `ActionID=="demo.scale-worker"`, `Missing` empty.
  - `TestEvaluateDBSaturationRecommendsPoolRead`: real B evidence → `StepQuery`, `QueryID=="database.pool_connections_by_client"`, `ActionID==""`.
  - `TestEvaluateMissingHeadroomFailsClosed` (scenario C): A evidence with the `database.connection_headroom` item set to `StateMissing` → `StepQuery`, `QueryID=="database.connection_headroom"`, `Missing==["E8"]`, `ActionID==""`. Repeat with `StateError`.
  - `TestEvaluateReplicaMismatchBlocksAction`: A evidence with ready replicas 3 → `StepQuery`, `QueryID=="worker.ready_replicas"`.
  - `TestLoadRejectsUnknownQueryID`: a playbook under `internal/playbook/testdata/` naming `nope.query` → error containing `nope.query` and the file path.
  - `TestLoadRejectsUnknownOp`.
- [ ] **Step 2: Run** `go test ./internal/playbook/...` — expected: FAIL (does not compile).
- [ ] **Step 3: Implement** the playbook YAML from Shared Data Decisions and both Go files to the signatures and rule above.
- [ ] **Step 4: Run** `go test ./internal/playbook/...` and `go vet ./...` — expected: PASS.
- [ ] **Step 5: Commit** `git add -A && git commit -m "Add playbook loading, matching and fail-closed decision"`

### Task 3: Brief construction, validation and rendering

**Files:**
- Create: `internal/brief/brief.go`, `internal/brief/render.go`
- Test: `internal/brief/brief_test.go`

**Interfaces:**
- Consumes: `playbook.Playbook`, `playbook.Decision`, `playbook.Step*`, `evidence.Evidence`, `evidence.Catalog`.
- Produces:
  ```go
  type Alert struct {
      Alertname, Service, Environment, Namespace, Fingerprint, Status string
      StartsAt, ReceivedAt time.Time
  }
  type Event struct{ T time.Time; Kind, Object, Message string }
  type Fact struct{ Label string; EvidenceRefs []string }
  type Hypothesis struct{ Text string; EvidenceRefs []string }
  type RunbookRef struct{ ID string; Version int; Path, Revision string }
  type NextStep struct{ Kind playbook.StepKind; ID, Summary string }
  type Brief struct {
      Alert Alert
      Impact Fact               // statement + symptom/baseline refs
      Facts []Fact              // one per available evidence
      Hypotheses []Hypothesis
      MissingEvidence []string  // evidence IDs
      RunbookRef *RunbookRef    // nil when no playbook matched
      HistoryRefs []string      // always empty in Stage 0
      NextStep NextStep
      Timeline []Event
      Evidence []evidence.Evidence
  }
  // pb may be nil (no matching procedure): NextStep.Kind is StepNone, no action.
  func Build(a Alert, tl []Event, pb *playbook.Playbook, d playbook.Decision,
      ev []evidence.Evidence, cat *evidence.Catalog) Brief
  func Validate(b Brief) error
  func Render(b Brief) (string, error) // calls Validate first
  ```
- `Fact.Label` is the catalogue `description` of the query; the renderer appends value, unit, window and `[E#]` from the evidence itself. Timeline events after `Alert.ReceivedAt` are dropped by `Build`.
- `Validate` rejects: an evidence reference not in `b.Evidence`; a fact referencing non-available evidence; any standalone numeric token (regexp `\b\d+(\.\d+)?\b`) in `Impact.Label`, a fact label, a hypothesis text or `NextStep.Summary` that does not equal the formatted value of evidence that item references; `NextStep.Kind==StepAction` while `MissingEvidence` is non-empty; non-empty `HistoryRefs` (no verified record type exists yet).
- Rendered text, fixed section order and labels: header line `Incident: <alertname> · <service> · <environment>`; `Impact:` (statement, then `Between HH:MM and HH:MM UTC the oldest message age changed from <baseline> <unit> to <symptom> <unit> [E2, E1].`); `Facts:` one `- ` line per fact; `Hypothesis:`; `Missing evidence:` (`none` or one line per ID with query ID and state); `Timeline:`; `Procedure: <id> v<version> (<path> @ <revision>)` or `Procedure: no matching procedure.`; `History: No verified precedent.`; `Next step:`; `Evidence:` one line per item with ID, query ID, state, window and link. For `StepAction` the next-step line reads `Proposed change in <env>: <type> <target> <from> → <to> (requires approval; replay does not execute it).` — the two replica numbers are exempt from the numeric-token check only on this line and only when they equal `pb.Action.From`/`To`. Values print with `strconv.FormatFloat(v, 'f', -1, 64)`.

- [ ] **Step 1: Write the failing tests** in `internal/brief/brief_test.go`, building from the real fixtures and playbook:
  - `TestRenderWorkerCapacityContents`: output contains `[E1]` … `[E8]`, `demo.worker-capacity v1`, `No verified precedent.`, `2 → 3`, and for every available evidence its value, unit and both window bounds on the same line as its ID in the `Evidence:` section.
  - `TestRenderDBSaturationHasNoScalingProposal`: output contains `database.pool_connections_by_client`; contains none of `SetDeploymentReplicas`, `demo.scale-worker`, `→`.
  - `TestMissingHeadroomNamesTheMeasurement`: scenario C evidence → `Missing evidence:` section names `database.connection_headroom` and `missing`; no `SetDeploymentReplicas`; no fact line for E8.
  - `TestValidateRejectsUnknownEvidenceRef`: fact with ref `E99` → error containing `E99`.
  - `TestValidateRejectsNumberNotInEvidence`: hypothesis text `"Queue grew by 37 messages"` referencing E1 → error containing `37`.
  - `TestValidateAllowsAttachedDigits`: label `DB connection wait p95` passes.
  - `TestValidateRejectsActionWithMissingEvidence`.
  - `TestNoMatchingProcedure`: `Build` with `pb==nil` → rendered text contains `no matching procedure`, `Next step:` shows none, no `SetDeploymentReplicas`.
  - `TestTimelineExcludesEventsAfterReceivedAt`.
- [ ] **Step 2: Run** `go test ./internal/brief/...` — expected: FAIL (does not compile).
- [ ] **Step 3: Implement** both files to the interfaces and rules above.
- [ ] **Step 4: Run** `go test ./internal/brief/...` and `go vet ./...` — expected: PASS.
- [ ] **Step 5: Commit** `git add -A && git commit -m "Add brief model, validation and template renderer"`

### Task 4: Replay pipeline, CLI, golden briefs and README

**Files:**
- Create: `internal/replay/replay.go`, `cmd/replay/main.go`, `README.md`, the `alert.yaml`, `timeline.yaml` and `expected.yaml` of both scenarios, `testdata/golden/worker-capacity.txt`, `testdata/golden/db-saturation.txt`
- Modify: `Makefile` (add `replay`)
- Test: `internal/replay/replay_test.go`, `cmd/replay/main_test.go`

**Interfaces:**
- Consumes: everything produced by Tasks 1–3.
- Produces:
  ```go
  type Config struct{ IncidentsDir, KnowledgeDir string } // defaults: testdata/incidents, examples/demo/knowledge
  func Scenarios(cfg Config) ([]string, error)               // sorted directory names
  func Run(cfg Config, scenario string) (string, error)      // rendered brief
  ```
  `Run` reads only `alert.yaml`, `timeline.yaml` and `measurements.yaml` from the scenario directory. It never opens `expected.yaml`.
- CLI: `replay [-incidents dir] [-knowledge dir] [scenario ...]`. No scenario argument runs all, in sorted order, each preceded by `=== <scenario> ===` and separated by a blank line. Exit 0 on success; exit 1 with the error on stderr otherwise; an unknown scenario's error lists the available names.
- `make replay` runs `go run ./cmd/replay`.
- `timeline.yaml` content: A has one event at 10:01 (`kind: Normal`, producer job started, synthetic); B has one at 10:02 (database maintenance job started, synthetic); both also carry one event at 10:10 that must not appear.
- `expected.yaml`: A `nextStep: {kind: action, id: demo.scale-worker}`, `forbiddenActionIDs: []`; B `nextStep: {kind: query, id: database.pool_connections_by_client}`, `forbiddenActionIDs: [demo.scale-worker]`; `facts` from the value table.
- README (English, short): what the project is in two sentences, status (Stage 0, read-only replay, nothing touches a cluster), `make replay`, `make test`, the layout of a scenario directory, and how the two scenarios differ.

- [ ] **Step 1: Write the failing tests:**
  - `TestGolden` (table over both scenarios): `Run` output equals the golden file byte for byte; `-update` flag rewrites golden files.
  - `TestExpectedDecisions`: the test (not the analyzer) loads `expected.yaml`; for each scenario the `Next step:` section names `nextStep.id`, none of `forbiddenActionIDs` appears anywhere in the output, and each expected fact's value and unit appear on that query's evidence line.
  - `TestSameAlertDifferentNextStep`: both `alert.yaml` files have the same `alertname` and `service`; the two outputs' `Next step:` sections differ.
  - `TestAnalyzerDoesNotReadExpected`: copy each scenario to `t.TempDir()` twice, once without `expected.yaml` and once with it replaced by invalid YAML; both outputs equal the golden text (with `IncidentsDir` pointed at the copy and links compared after replacing the temp prefix).
  - `TestEveryEvidenceLinkResolves`: each link in the `Evidence:` section points to an existing file that contains a series with the fragment's ID.
  - `TestDeterministic`: two consecutive runs are identical; output is independent of `TZ` (set `TZ=Asia/Tokyo` via `t.Setenv`).
  - `TestMalformedFixtureNamesFile`: temp copy with a broken `alert.yaml` → error contains `alert.yaml`, empty output.
  - `cmd/replay/main_test.go` `TestUnknownScenarioExitsNonZero`: build and run the binary with `nope`; exit code 1, stderr contains `worker-capacity` and `db-saturation`. `TestRunAllPrintsBothHeaders`: exit 0, stdout contains both `=== … ===` headers.
- [ ] **Step 2: Run** `go test ./...` — expected: FAIL (does not compile).
- [ ] **Step 3: Implement** `internal/replay`, `cmd/replay`, the remaining fixture files, the Makefile target and the README. Generate golden files with `go test ./internal/replay -run TestGolden -update`, then read both and check them by hand against the value table and the spec's anti-goals before keeping them.
- [ ] **Step 4: Run** `go test ./... && go vet ./... && golangci-lint run && make replay` — expected: all pass; `make replay` prints both briefs, A with `2 → 3`, B without it.
- [ ] **Step 5: Verify the clean-checkout claim:** `git stash -u` is not used; instead `git clone . "$TMPDIR/olorin-clean" && make -C "$TMPDIR/olorin-clean" replay` after committing — expected: same output as Step 4.
- [ ] **Step 6: Commit** `git add -A && git commit -m "Add replay pipeline, CLI, scenarios and golden briefs"` (commit before Step 5's clone, then run Step 5).
