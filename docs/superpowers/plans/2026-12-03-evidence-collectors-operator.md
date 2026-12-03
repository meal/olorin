# Evidence Collectors — Operator Side (Stage 2, plan 1 of 2) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A firing `Incident` gets one investigation — evidence from Prometheus and the Kubernetes API, a decision, a short event timeline — stored in `status.investigation`, and `olorin brief <incident>` prints the brief from it.

**Architecture:** The query catalogue gains a source and a query template per entry. Two live sources (Prometheus `query_range`, Kubernetes Deployment reads) implement one small interface and share the replay's aggregation rules. A second controller in the existing manager runs the investigation once per firing episode and patches only `status.investigation`. A CLI subcommand renders the stored record with the existing renderer. The demo application and the kind acceptance run are plan 2.

**Tech Stack:** as Stage 1 (Go 1.27.4, controller-runtime v0.25.3, `k8s.io/*` v0.37.x, controller-gen v0.23.0, envtest for Kubernetes 1.37.0, Helm 4, kind v0.33.0) · `prometheus/client_golang` v1.25.0 · responses captured from Prometheus v3.16.0.

**Spec:** `docs/superpowers/specs/2026-12-03-evidence-collectors-design.md`

## Global Constraints

- Work on branch `stage2-evidence-collectors`, never on `main`. No commit co-author or attribution lines. Stage files by path.
- Never read or commit `kubernetes-incident-operator-rfc.md`. All fixtures synthetic. Repository text in English.
- TDD: every test is written and seen failing before the code that satisfies it.
- Tests that need Kubernetes run against a real API server (envtest via `internal/testenv`); no fake clients, no mocks. The only fault injection allowed is controller-runtime's `interceptor` around a real client.
- Prometheus is tested against an `httptest` server that replays the files in `testdata/prometheus/` **unedited**. A response the captures do not cover is built in test code and the test is named `constructed…`.
- `make replay` output must stay byte-identical and its first run must still download one Go module: nothing that `cmd/replay` imports (directly or not) may import `k8s.io/…`, `sigs.k8s.io/…` or `github.com/prometheus/…`.
- `make test` works without cluster binaries; `make test-envtest` runs everything with nothing skipped. `go vet`, `gofmt -l .` and `go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run` stay clean.
- Namespaced permissions only: no ClusterRole; the manager cache stays limited to the operator namespace; reads in other namespaces use an uncached reader with `get`/`list` only.
- Query text is built only from the catalogue template and configuration values. Nothing from an alert (labels, annotations, URLs) enters a query or an address.
- No float fields in the CRD. Source error text is never stored; only an error class.
- `metav1.Time` serialises to whole seconds: tests step injected clocks by at least one second.
- Limits (constants): 4 concurrent investigations; 30 s per investigation; 5 s per query; 1 MiB per Prometheus response; 32 evidence records; 10 timeline events; event message 256 bytes; hypothesis 512 characters; look-back 15 min; window at most 1 h; step = max(15 s, window ÷ 60); default `maxAge` 2 min.

## Review Focus

Each line has a test in the task named in brackets.

1. A series whose last point is older than `maxAge`: `aggregate: last` → `missing`; `aggregate: first` → `available` (a baseline may be old). Same result from the fixture source and the Prometheus source. [Task 1, Task 3]
2. A configured namespace, deployment or service name containing `"`, `{`, `}` or whitespace is rejected at load, so no placeholder value can change a query. [Task 2]
3. The lifecycle controller and the investigation controller write status for the same Incident at the same time: afterwards phase, conditions and `investigation` are all present. [Task 5]
4. A Kubernetes event message with newlines, other control characters, invalid UTF-8 or 5,000 bytes is stored cleaned and cut, and `olorin brief` renders it. [Task 4, Task 6]
5. Prometheus accepts the connection and never answers: the investigation still completes within its deadline, Prometheus evidence is `error`/`timeout`, Kubernetes evidence is `available`, and no action is proposed. [Task 5]

## Shared decisions

- Sources: `prometheus`, `kubernetes`. Kubernetes reads: `deployment.readyReplicas`, `deployment.desiredReplicas`, `deployment.updatedReplicas`, `deployment.unavailableReplicas`.
- Placeholders: `{{namespace}}`, `{{service}}`, `{{deployment}}`.
- Error classes: `unreachable`, `timeout`, `bad_query`, `multiple_series`, `bad_response`, `not_a_number`, `source_disabled`, `forbidden`.
- Outcomes: `Complete`, `Partial`, `NoProcedure`, `NoTarget`.
- Evidence links: `prometheus:<queryID>`, `kubernetes:deployments/<namespace>/<name>`.
- Stored values: `strconv.FormatFloat(v, 'g', -1, 64)`; read back with `strconv.ParseFloat`.
- Test knowledge lives in `internal/investigate/testdata/knowledge/` (`queries.yaml`, `playbooks/test.worker-capacity.yaml`): a copy of the demo playbook's logic with ID `test.worker-capacity`, action target `staging-demo/demo-worker`, `worker.ready_replicas` read from Kubernetes and the rest from Prometheus. `examples/demo/knowledge/` is **not** changed in this plan.
- Test configuration: source `grafana-staging`, cluster `demo`, environment `staging`, `serviceLabel: service`, `services: [{name: demo-worker, namespace: <test namespace>}]`, token `test-token`.

---

### Task 1: Catalogue fields and shared aggregation

**Files:**
- Modify: `internal/evidence/catalog.go`, `internal/evidence/evidence.go`, `internal/evidence/fixture.go`
- Create: `internal/evidence/reduce.go`, `internal/evidence/live.go`
- Test: `internal/evidence/evidence_test.go`, `internal/evidence/catalog_test.go`, `internal/evidence/testdata/*.yaml`, `internal/replay/replay_test.go` (import check)

**Interfaces — Produces:**

```go
// catalog.go
const (SourcePrometheus = "prometheus"; SourceKubernetes = "kubernetes")
const DefaultMaxAge = 2 * time.Minute            // MaxSampleAge is removed
type Query struct {
    ID, Unit, Aggregate, Series, Description string // as today
    Source string        `yaml:"source"`
    Expr   string        `yaml:"expr"`
    Read   string        `yaml:"read"`
    MaxAge time.Duration `yaml:"-"`                  // from `maxAge`, default DefaultMaxAge
}
func (c *Catalog) Revision() string                  // "sha256:" + first 12 hex of the file bytes
func (c *Catalog) CheckLive() error                  // operator-only rules, error names the query ID
func (q Query) Expand(t Target) string               // plain-text placeholder replacement

// live.go
type Target struct{ Namespace, Service, Deployment string }
type LiveSource interface {
    // Collect never fails: an unreadable source is Evidence in StateError
    // with ErrorClass set. ID is left empty; Source, QueryID, Unit, Start,
    // End and Link are filled.
    Collect(ctx context.Context, q Query, t Target, w Window) Evidence
}
type DisabledSource struct{ Name string }            // always StateError / ClassSourceDisabled
const (ClassUnreachable = "unreachable"; ClassTimeout = "timeout"; ClassBadQuery = "bad_query";
       ClassMultipleSeries = "multiple_series"; ClassBadResponse = "bad_response";
       ClassNotANumber = "not_a_number"; ClassSourceDisabled = "source_disabled"; ClassForbidden = "forbidden")

// evidence.go — Evidence gains:
ErrorClass string

// reduce.go
type Sample struct{ T time.Time; V float64 }
// Reduce applies q's aggregate to time-ordered samples that already lie inside
// the window ending at end. It returns StateMissing for no samples or (for
// aggregates other than "first") a last sample older than q.MaxAge; nonFinite
// reports a NaN or ±Inf sample, which the caller turns into an error.
func Reduce(q Query, in []Sample, end time.Time) (state State, value float64, observedAt time.Time, nonFinite bool)
```

- [ ] **Step 1: Failing tests.** `TestReduce` (table): each aggregate's value and `observedAt` (first → first sample's time; min/max → contributing sample; avg/last → last sample); empty → missing; stale last sample with `last` → missing, with `first` → available; custom `MaxAge` 30 s honoured; NaN and +Inf → `nonFinite`. `TestCatalogLiveFields`: `maxAge: 90s` parsed, absent → 2 min, `maxAge: soon` → load error naming the query. `TestCheckLive` (testdata files): missing `source`; `prometheus` without `expr`; `kubernetes` without `read`; unknown read; `{{pod}}` placeholder; both `expr` and `read`; a valid file passes. `TestExpand`: all three placeholders replaced, repeated placeholders, text without placeholders unchanged. `TestRevision`: stable for the same bytes, differs after one byte changes. `TestDisabledSource`. `TestReplayImportsNoClusterClients`: `go list -deps ./cmd/replay` lists no path starting with `k8s.io/`, `sigs.k8s.io/` or `github.com/prometheus/`.
- [ ] **Step 2:** Run `go test ./internal/evidence/ ./internal/replay/` — the new tests fail to compile or fail.
- [ ] **Step 3: Implement.** `LoadCatalog` stays lenient about the new fields (the replay loads catalogues without them). The fixture source calls `Reduce`; its behaviour, including error text in `Detail`, is unchanged.
- [ ] **Step 4:** `go test ./...` and `make replay` — all pass; replay golden tests untouched.
- [ ] **Step 5: Commit** — `Add live query fields to the catalogue and share the aggregation rules`.

---

### Task 2: Configuration — service targets and the Prometheus address

**Files:**
- Modify: `internal/config/config.go`, `internal/config/config_test.go`, `internal/config/testdata/*.yaml`, `internal/receiver/*_test.go` (test configuration), `internal/operator/*_test.go`, `cmd/olorin/main_test.go`, `charts/olorin/values.yaml`, `charts/chart_test.go`, `hack/e2e.sh`, `README.md`

**Interfaces — Produces:**

```go
type Service struct {
    Name       string `yaml:"name"`
    Namespace  string `yaml:"namespace"`
    Deployment string `yaml:"deployment"` // defaults to Name
}
type Source struct { /* as today, but */ Services []Service `yaml:"services"` }
func (s *Source) Service(name string) (Service, bool)   // Deployment already defaulted
func (s *Source) AllowsService(name string) bool         // unchanged meaning

type Prometheus struct {
    URL       string `yaml:"url"`
    TokenFile string `yaml:"tokenFile"` // optional
}
type Config struct { /* as today, plus */ Prometheus *Prometheus } // file key: evidence.prometheus
```

- [ ] **Step 1: Failing tests** (`config_test.go`, one testdata file each): services as objects load; `Service("demo-worker")` returns namespace and defaulted deployment; old string-list form → error naming `sources[0].services`; missing `namespace`; namespace or deployment not a DNS-1123 label (`Staging`, `a"b`, `a b`, `a{b}`); service name outside `^[A-Za-z0-9]([A-Za-z0-9_.-]{0,61}[A-Za-z0-9])?$` (`a"b`, `a b`, `x{}`, empty); duplicate service name in one source; `evidence.prometheus.url` valid (`http://prometheus.monitoring:9090`); URL without scheme, with scheme `ftp`, without host, with user info, with query string → error naming the field; no `evidence` block → `Config.Prometheus == nil`.
- [ ] **Step 2:** Run `go test ./internal/config/` — fails.
- [ ] **Step 3: Implement**, then update every caller and fixture of the old form: receiver/operator/cmd tests, `charts/olorin/values.yaml` (`services: [{name: example-service, namespace: example}]`), chart tests, `hack/e2e.sh` values, README configuration section (say the change is breaking and show the new form).
- [ ] **Step 4:** `go test ./...`, `make test-envtest`, `make chart-lint` — pass.
- [ ] **Step 5: Commit** — `Configure a namespace and workload per service and the Prometheus address`.

---

### Task 3: Prometheus source

**Files:**
- Create: `internal/collect/prom/prom.go`
- Test: `internal/collect/prom/prom_test.go` (reads `testdata/prometheus/*.json` from the repository root)
- Modify: `go.mod` (`prometheus/client_golang` v1.25.0)

**Interfaces — Consumes:** `evidence.LiveSource`, `evidence.Reduce`, `evidence.Query.Expand`, class constants. **Produces:**

```go
package prom
type Source struct {
    URL          string        // base address, from configuration
    TokenFile    string        // optional; read on every query
    Client       *http.Client  // nil → a client with sane dial/TLS timeouts
    QueryTimeout time.Duration // 0 → 5s
}
func (s *Source) Collect(ctx context.Context, q evidence.Query, t evidence.Target, w evidence.Window) evidence.Evidence
func Step(w evidence.Window) time.Duration // max(15s, window/60), whole seconds
```

- [ ] **Step 1: Failing tests** against `httptest.Server`:
  - `TestHealthy` (`range-healthy.json`, window end = last point's time): `available`, value per aggregate (`last` → 109, `first` → 49, `max` → 109, `avg` → mean of the five), `ObservedAt` per `Reduce`, `Source == "prometheus"`, `Link == "prometheus:<id>"`, unit from the query.
  - `TestRequest`: path `/api/v1/query_range`; `query` equals the expanded template for target `{staging-demo, demo-worker, demo-worker}`; `start`, `end`, `step` match the window and `Step`; `timeout=5s`; `Authorization: Bearer <file content, trimmed>` when a token file is set, absent otherwise; an unreadable token file → `error`/`unreachable` and no request sent.
  - `TestSeriesEnded` (`range-target-down.json`, `range-vanished.json`) with window end 3 min after the last point: `last` → `missing`; `first` → `available`.
  - `TestEmpty` (`range-empty.json`) → `missing`.
  - `TestMultipleSeries` (`range-multi.json`) → `error`/`multiple_series`.
  - `TestBadQuery` (`range-badquery.json`, HTTP 400) → `error`/`bad_query`.
  - `TestConstructedFailures`: HTTP 500 → `bad_response`; body not JSON → `bad_response`; `resultType: vector` → `bad_response`; a point with value `"NaN"` and one with `"+Inf"` → `not_a_number`; body larger than 1 MiB → `bad_response`; server closed (connection refused) → `unreachable`; handler that sleeps past `QueryTimeout` (set to 50 ms) → `timeout`; caller's context already cancelled → `timeout`.
  - `TestNoErrorTextStored`: for every failure above `Detail` is empty and `ErrorClass` is one of the constants.
  - `TestStep`: 15 min 30 s → 15 s; 1 h → 60 s; 10 s → 15 s.
- [ ] **Step 2:** Run `go test ./internal/collect/prom/` — fails.
- [ ] **Step 3: Implement.** The upstream API client or plain `net/http` — builder's choice; either way the body cap and per-query timeout hold, and points outside the window are dropped before `Reduce`.
- [ ] **Step 4:** `go test ./...`, `make replay`, lint — pass. `TestReplayImportsNoClusterClients` still passes.
- [ ] **Step 5: Commit** — `Add the Prometheus evidence source`.

---

### Task 4: Kubernetes source and event timeline

**Files:**
- Create: `internal/collect/kube/kube.go`
- Test: `internal/collect/kube/kube_test.go`, `internal/collect/kube/main_test.go` (`testenv.Main`)

**Interfaces — Produces:**

```go
package kube
type Source struct {
    Reader client.Reader     // uncached
    Now    func() time.Time  // nil → time.Now
}
func (s *Source) Collect(ctx context.Context, q evidence.Query, t evidence.Target, w evidence.Window) evidence.Evidence

type Event struct {
    Time                            time.Time
    Type, Object, Reason, Message   string // Object is "<Kind>/<name>"
}
// Timeline returns at most 10 events about the target Deployment, or about
// ReplicaSets and Pods named "<deployment>-…", whose time lies in w, oldest
// first. Messages have control characters replaced by spaces, invalid UTF-8
// removed, and are cut to 256 bytes on a rune boundary.
func (s *Source) Timeline(ctx context.Context, t evidence.Target, w evidence.Window) ([]Event, error)
```

- [ ] **Step 1: Failing tests** (envtest; create a Deployment and set its status through the status subresource; create `corev1.Event` objects directly):
  - `TestReads`: each of the four reads returns the status/spec number as `available`, `ObservedAt` = injected now, `Link == "kubernetes:deployments/<ns>/<name>"`; `desiredReplicas` reads `spec.replicas`; a status field that is zero is `available` with value 0.
  - `TestDeploymentMissing` → `missing`.
  - `TestForbidden`: a client for a ServiceAccount bound to a Role without `deployments` → `error`/`forbidden`. `TestUnreachable`: interceptor returning a server-timeout error → `error`/`unreachable`. No error text in `Detail`.
  - `TestUnknownRead` (query with a read outside the list) → `error`/`bad_query`.
  - `TestTimelineFilter`: events for the Deployment, for ReplicaSet `demo-worker-abc`, for Pod `demo-worker-abc-xyz`, for Pod `other-1`, for Deployment `demo-worker-2` (must not match `demo-worker`'s own-name rule: only ReplicaSets and Pods match by prefix), one before and one after the window → exactly the three in-window matching ones, oldest first. Event time is `eventTime`, else `lastTimestamp`, else `firstTimestamp`.
  - `TestTimelineBounds`: 15 matching events → the newest 10, oldest first. Messages: `"a\nb\tc"` → `"a b c"`; 5,000 bytes → ≤ 256 bytes, valid UTF-8 when the cut falls inside a multi-byte rune; invalid UTF-8 bytes removed.
  - `TestTimelineListFails` (interceptor) → error returned, no events.
  - `TestTimelineReadsOnlyTargetNamespace`: an interceptor records every List; its namespace is the target's and its limit is 200.
- [ ] **Step 2:** Run with `KUBEBUILDER_ASSETS=$(make -s envtest-assets) go test -count=1 ./internal/collect/kube/` — fails.
- [ ] **Step 3: Implement.**
- [ ] **Step 4:** `make test-envtest`, lint — pass.
- [ ] **Step 5: Commit** — `Add the Kubernetes evidence source and event timeline`.

---

### Task 5: `status.investigation` and the investigation controller

**Files:**
- Modify: `api/v1alpha1/incident_types.go`, `api/v1alpha1/incident_test.go`; generated: deepcopy, `charts/olorin/crds/olorin.meal.github.io_incidents.yaml`
- Create: `internal/investigate/knowledge.go`, `internal/investigate/investigate.go`, `internal/investigate/metrics.go`, `internal/investigate/testdata/knowledge/…`
- Test: `internal/investigate/investigate_test.go`, `internal/investigate/main_test.go`
- Modify: `internal/operator/operator.go` (+ test), `cmd/olorin/main.go` (+ test)

**Interfaces — Consumes:** Tasks 1–4. **Produces:**

```go
// api/v1alpha1 — IncidentStatus gains: Investigation *Investigation `json:"investigation,omitempty"`
type InvestigationOutcome string // Complete | Partial | NoProcedure | NoTarget (enum)
type Investigation struct {
    Outcome         InvestigationOutcome  `json:"outcome"`
    StartedAt       metav1.Time           `json:"startedAt"`
    CompletedAt     metav1.Time           `json:"completedAt"`
    Window          *TimeWindow           `json:"window,omitempty"`   // {start, end}
    Target          *InvestigationTarget  `json:"target,omitempty"`   // {namespace, deployment}
    Playbook        *PlaybookRef          `json:"playbook,omitempty"` // {id, version int32, revision}
    CatalogRevision string                `json:"catalogRevision,omitempty"`
    Evidence        []EvidenceRecord      `json:"evidence,omitempty"` // maxItems 32, listType=map key id
    Decision        *DecisionRecord       `json:"decision,omitempty"`
    Timeline        []TimelineEvent       `json:"timeline,omitempty"` // maxItems 10
}
type EvidenceRecord struct { ID, QueryID, Source string; State string /* enum available|missing|error */;
    Value string /* maxLength 32 */; Unit string; ObservedAt *metav1.Time; ErrorClass string }
type DecisionRecord struct { Kind string /* enum action|query|none */; ActionID, QueryID string;
    Hypothesis string /* maxLength 512 */; Missing []string; FailedCondition string }
type TimelineEvent struct { Time metav1.Time; Type, Object, Reason string; Message string /* maxLength 256 */ }
// print column "Decision" = .status.investigation.decision.kind

// internal/investigate
type Knowledge struct { Dir string; Catalog *evidence.Catalog; Playbooks []*playbook.Playbook }
func LoadKnowledge(dir string) (*Knowledge, error) // queries.yaml + playbooks/; runs Catalog.CheckLive

type Reconciler struct {
    Client    client.Client
    Config    *config.Config
    Knowledge *Knowledge
    Sources   map[string]evidence.LiveSource // keyed by evidence.SourcePrometheus / SourceKubernetes
    Timeline  func(context.Context, evidence.Target, evidence.Window) ([]kube.Event, error)
    Now       func() time.Time
    Deadline  time.Duration // 0 → 30s
    Metrics   *Metrics
}
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error // name "investigation", MaxConcurrentReconciles 4
func NewMetrics(reg prometheus.Registerer) *Metrics
func Window(startsAt, now time.Time) evidence.Window // [max(startsAt-15m, now-1h), now]

// internal/operator — Options gains: Knowledge *investigate.Knowledge (nil → no investigation controller)
// cmd/olorin controller — new flag --knowledge <dir> (default $OLORIN_KNOWLEDGE; empty → none)
```

`internal/investigate` must not be imported by `cmd/replay`.

- [ ] **Step 1: API tests** (`incident_test.go`, envtest): a status with a full `investigation` round-trips; 33 evidence records, 11 timeline events, a 257-character message, a 513-character hypothesis, an unknown outcome/state/kind are each rejected by the API server. Run — fails; add the types; `make generate`; passes.
- [ ] **Step 2: Failing controller tests** (envtest; the reconciler runs in a manager started by the test, with stub `LiveSource` values defined in the test — these are test doubles for *sources*, not for the API server — and the lifecycle controller running alongside):
  - `TestInvestigatesOnce`: a firing Incident gets `investigation` with outcome `Complete`, IDs `E1…En` in playbook order, window = `Window(startsAt, now)`, target, playbook ref, catalogue revision, decision `action`/`test.scale-worker`, values as `'g'` strings. Source call counts do not grow after a later spec change (a repeat delivery bumping `lastReceivedAt`).
  - `TestPartial`: Prometheus source returns errors → outcome `Partial`, those records `error` with their class, Kubernetes record `available`, decision `query`, `missing` lists the failed IDs, no `actionID`.
  - `TestConditionFails`: database wait above threshold → decision `query database.pool_connections_by_client`, hypothesis from the playbook's `otherwise`, `failedCondition` set.
  - `TestSkips`: an Incident created resolved; one whose `Superseded` condition is true; one that already has `investigation` → sources never called.
  - `TestNoProcedure`: alert name without a playbook → outcome `NoProcedure`, no evidence, sources never called. `TestTargetMismatch`: configuration maps the service to another deployment than the playbook's action target → `NoProcedure`, mismatch counter 1.
  - `TestNoTarget`: service absent from configuration → outcome `NoTarget`.
  - `TestDeadline` (Review Focus 5): Prometheus stub blocks until its context ends, `Deadline` 300 ms → result written within ~1 s, Prometheus records `error`/`timeout`, Kubernetes record `available`, decision not `action`.
  - `TestTimelineStored` and `TestTimelineFailureIsNotFatal` (counter 1, empty timeline, outcome unaffected).
  - `TestWriteFailureRetries`: interceptor fails the first status patch → the investigation is written on retry.
  - `TestRestartPicksUpPending`: Incidents created while no manager runs get investigated once one starts.
  - `TestStatusWritersDoNotEraseEachOther` (Review Focus 3): with both controllers running, create 20 firing Incidents and resolve half of them immediately; in the end every one has phase + conditions, and every one that was investigated still has `investigation` after the lifecycle controller's later writes; `TestNoStatusChurn`-style check that `resourceVersion` settles.
  - `TestResolvedDuringRun`: the Incident resolves while the stub source blocks → `investigation` is still written, phase `Resolved`.
  - `TestConcurrencyLimit`: 10 firing Incidents, stub records concurrent calls → never more than 4 investigations in flight.
  - `TestWindow`: start 15 min before `startsAt`; an incident that started 5 h ago → last hour.
  - `TestMetrics`: investigations by outcome, investigation duration observed once per run, evidence by source and state.
- [ ] **Step 3:** Run — fails.
- [ ] **Step 4: Implement.** Event sources for the controller: Incident creates and generation changes. Write with `Status().Patch(ctx, inc, client.MergeFrom(base))` touching only `investigation`. Queries run sequentially; once the deadline has passed, remaining queries are recorded as `error`/`timeout` without being sent. `Partial` = any record not `available`.
- [ ] **Step 5: Wiring tests** (`operator_test.go`, `main_test.go`): with `Knowledge` set, an Incident posted through the webhook ends with `investigation` (Prometheus absent from configuration → `source_disabled`, Kubernetes read real → `Partial`); without it, no `investigation` ever appears; `--knowledge` pointing at a directory with an invalid catalogue → exit code 1 naming the file. The Kubernetes source and timeline get the manager's API reader, not its cache. Implement.
- [ ] **Step 6:** `make generate` (clean diff afterwards), `make test`, `make test-envtest`, `KUBEBUILDER_ASSETS=$(make -s envtest-assets) go test -race -count=3 ./internal/investigate/ ./internal/controller/`, lint, `make replay` — pass.
- [ ] **Step 7: Commit** — `Investigate firing incidents and store the result in status`.

---

### Task 6: `olorin brief`

**Files:**
- Modify: `internal/brief/brief.go`, `internal/brief/render.go`, `internal/brief/brief_test.go`
- Create: `internal/investigate/brief.go`, `internal/investigate/brief_test.go`, `internal/investigate/testdata/briefs/*.txt` (golden)
- Modify: `cmd/olorin/main.go`, `cmd/olorin/main_test.go`

**Interfaces — Produces:**

```go
// internal/brief — Brief gains:
Notice        string // printed as the first line when set
ExecutionNote string // "" → "replay does not execute it" (replay output unchanged)

// internal/investigate
var ErrNoInvestigation = errors.New("incident has no investigation yet")
// Brief rebuilds the brief from the stored record. The stored decision is
// used as recorded and never evaluated again.
func Brief(inc *v1alpha1.Incident, k *Knowledge) (brief.Brief, error)
const LiveExecutionNote = "Olorin does not execute it"

// cmd/olorin
// olorin brief <incident> [--namespace <ns>] [--knowledge <dir>] [--kubeconfig <file>]
// defaults: $POD_NAMESPACE, $OLORIN_KNOWLEDGE, in-cluster or default kubeconfig.
// Exit 0 printed; 1 not found / no investigation / render error; 2 usage.
```

- [ ] **Step 1: Failing tests.**
  - `internal/brief`: `Notice` is rendered first and is subject to the control-character check; `ExecutionNote` replaces the default phrase; replay golden files still match.
  - `investigate.Brief` (pure, Incidents built in test code, golden files): complete record → brief with the action, verification list, facts with exact stored values (a value `"0.97"` prints `0.97`; `"1e+06"` prints `1000000`), alert line from spec, "received" time = window end, evidence lines with links per Shared decisions; partial record → missing evidence listed, no proposed change; `NoProcedure` → impact "not assessed", no evidence; `NoTarget` → notice naming the service; timeline with a cleaned event message (Review Focus 4) renders under the "not verified" heading.
  - Revision mismatch: playbook file changed (different revision), catalogue changed, playbook gone → first line names recorded and current revisions (or "no longer present"); recorded measurements and decision kind/IDs/hypothesis shown; **no** action type/target/replica numbers and no verification list anywhere in the output; a query missing from the current catalogue is described by its ID.
  - Tampered record: evidence value that is not a number; a decision `action` while a record is `missing`; `missing` naming an unknown ID → `Brief` or `Render` returns an error, nothing is printed.
  - No `investigation` → `ErrNoInvestigation`.
  - `cmd/olorin` (envtest): `brief <name>` prints the same text as the golden file for an Incident whose status was written by the test; unknown incident → exit 1 with its name; no investigation → exit 1 with a one-line message; missing argument, extra argument, missing knowledge directory → exit 2/1 with usage or the path; usage text lists the new command.
- [ ] **Step 2:** Run — fails.
- [ ] **Step 3: Implement.** Hypothesis evidence references come from the current playbook's conditions only when revisions match; on mismatch the hypothesis carries no references.
- [ ] **Step 4:** `make test`, `make test-envtest`, `make replay` (identical), lint — pass.
- [ ] **Step 5: Commit** — `Add olorin brief to render a stored investigation`.

---

### Task 7: Chart, cluster smoke test, documentation

**Files:**
- Modify: `charts/olorin/values.yaml`, `charts/olorin/templates/deployment.yaml`, `charts/olorin/templates/role.yaml`; create `templates/knowledge-configmap.yaml`, `templates/target-roles.yaml`
- Modify: `charts/chart_test.go`, `hack/e2e.sh`, `README.md`, `docs/superpowers/specs/2026-12-03-evidence-collectors-design.md` (status line, anything implementation changed)

**Interfaces — Consumes:** flag `--knowledge`, env `OLORIN_KNOWLEDGE`, `olorin brief`. **Produces:** values

```yaml
knowledge:
  queries: ""        # text of queries.yaml, verbatim (use --set-file)
  playbooks: {}      # file name -> text, verbatim
```

- [ ] **Step 1: Failing chart tests** (`helm template` + envtest, existing style):
  - Defaults: no knowledge ConfigMap, no `--knowledge` argument, no `OLORIN_KNOWLEDGE`, and one Role + RoleBinding in namespace `example` (from the default service) granting exactly `apps/deployments: get` and `events: list`.
  - With knowledge set from the test knowledge files: the ConfigMap holds the files byte-for-byte (compare SHA-256 with the source files); it is mounted read-only at `/etc/olorin/knowledge` with `queries.yaml` and `playbooks/<name>`; the container gets `--knowledge=/etc/olorin/knowledge` and `OLORIN_KNOWLEDGE`; a `checksum/knowledge` annotation changes when a file changes.
  - Services in two namespaces across two sources → exactly two target Roles and RoleBindings, no duplicates, none in the release namespace unless a service lives there; still no ClusterRole or ClusterRoleBinding.
  - `TestTargetRoleIsSufficientAndNoWider` (envtest, impersonating the ServiceAccount): can `get` a Deployment and `list` events in a target namespace; cannot list Deployments, get Secrets, or read anything in a namespace not configured.
  - `playbooks` set but `queries` empty → `helm template` fails with a message naming `knowledge.queries`.
- [ ] **Step 2:** Run `make test-envtest` — fails. **Step 3: Implement.**
- [ ] **Step 4: Extend `hack/e2e.sh`.** Install with the test knowledge and a service mapped to a namespace `staging-demo` holding a one-replica `demo-worker` Deployment (image `registry.k8s.io/pause`, loaded like the operator image or pulled by kind); no Prometheus configured. After the existing checks: the firing Incident has `status.investigation.outcome == Partial`; its Kubernetes record is `available`; its Prometheus records are `error`/`source_disabled`; `kubectl exec deploy/<release> -- /olorin brief <incident>` exits 0 and its output contains the ready-replicas fact, the missing-evidence list and no `Proposed change`; the ServiceAccount still cannot list Secrets anywhere. The script keeps its own cluster name, its own kubeconfig and its cleanup trap.
- [ ] **Step 5: README.** Configuration (services as objects — breaking; `evidence.prometheus`), knowledge values with `--set-file`, the catalogue fields and placeholders, what the operator reads and where, `olorin brief` usage, the status fields, limits, that every configured service namespace must exist before `helm install` (the chart creates a Role in each), and known limits: one investigation per episode with no re-run; a source down at alert time leaves the brief partial; values can be up to Prometheus's look-back older than their timestamp when no staleness marker was written; after a knowledge change older briefs omit action details.
- [ ] **Step 6:** `make chart-lint`, `make test-envtest`, `make e2e`, `make replay`, lint — pass; no kind cluster or port-forward left behind.
- [ ] **Step 7: Commit** — `Ship knowledge and target Roles in the chart; smoke-test a live investigation`.
