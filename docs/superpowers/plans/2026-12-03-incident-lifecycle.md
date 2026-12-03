# Incident Lifecycle (Stage 1) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A Grafana webhook delivery becomes durable `Incident` objects before the receiver answers 2xx, and every delivery order and restart ends in one well-defined state.

**Architecture:** One process (`olorin controller`) runs an `net/http` receiver and a controller-runtime manager. The receiver is the only writer of `Incident.spec`; the controller is the only writer of `Incident.status`. A pure merge function decides every spec change; CEL rules on the CRD enforce the invariants in the API server. Helm is the only install path.

**Tech Stack:** Go 1.27.4 · controller-runtime v0.25.3 · `k8s.io/*` v0.37.x · controller-gen v0.23.0 (`go run`, pinned) · envtest binaries for Kubernetes 1.37.0 (`setup-envtest@release-0.25`) · Helm 4 · kind v0.33.0 (`go run`, pinned) · `golang:1.27.4` and `gcr.io/distroless/static:nonroot` images.

**Spec:** `docs/superpowers/specs/2026-11-30-incident-lifecycle-design.md`

## Global Constraints

- Work on branch `stage1-incident-lifecycle`, never on `main`.
- No commit co-author lines.
- API group `olorin.meal.github.io`, version `v1alpha1`, kind `Incident`, namespaced.
- Tests against a real API server (envtest); no fake clients, no mocks. The only fault injection allowed is controller-runtime's `interceptor` around a real client.
- TDD: every test is written and seen failing before the code that satisfies it.
- `make test` and `make replay` must keep working with no cluster binaries and no Docker. envtest suites call `testenv.Start`, which skips with a message naming `make test-envtest` when `KUBEBUILDER_ASSETS` is unset.
- `make test-envtest` must run every suite with nothing skipped.
- Namespaced permissions only: no ClusterRole, manager cache limited to its own namespace.
- Identity (cluster, environment) comes from configuration, never from the alert. No URL from a payload is stored or followed. Annotations and `values` are not stored.
- All fixtures synthetic. Nothing from `kubernetes-incident-operator-rfc.md` (names, hardware, pilot) appears in any tracked file.
- Repository text in English.
- `metav1.Time` serialises to whole seconds: tests that expect a timestamp to advance step the injected clock by at least one second.
- Limits: request body 1 MiB (no per-request alert cap; the 200-alert cap was removed in the final-review fix wave), 5 conflict retries per alert.

## Review Focus

Each line has a test in the task named in brackets.

1. The same episode appears twice in one payload, once firing and once resolved → one object, `resolved`. [Task 3]
2. `startsAt` with a non-UTC offset or sub-second digits names the same object as its UTC whole-second form. [Task 2]
3. A missing, unreadable or empty token file rejects every request for that source with 401; an empty bearer token never matches. [Task 3]
4. A fingerprint that is not a valid Kubernetes label value is skipped and counted, not answered with 500 (which would make Grafana re-send forever). Stored label values and the alert name are free text: they are never skipped, and a value longer than 256 bytes is cut on a UTF-8 boundary and counted. [Task 3; corrected in the final-review fix wave]
5. Deliveries received while the controller is not running are stored, and get their status once it starts. [Task 4]

## Shared decisions

- Object labels: `olorin.meal.github.io/source`, `olorin.meal.github.io/fingerprint`.
- Condition types: `Resolved`, `Superseded`. Phases: `Firing`, `Resolved`, `Superseded`.
- Skip reasons (metric label values): `missing_field`, `bad_starts_at`, `bad_status`, `unknown_service`, `bad_label_value` (fingerprint only), `malformed` (added in the fix wave).
- Fixtures: `testdata/grafana/{firing,firing-repeat,resolved,refire,truncated-firing,truncated-resolved}.json` are unedited captures. Tests build other payloads from them in code and name them `constructed…`.
- Test source configuration everywhere: name `grafana-staging`, cluster `demo`, environment `staging`, `serviceLabel: service`, `services: [demo-worker]`, `storedLabels: [alertname, service, shard]`, token `test-token`.

---

### Task 1: API types, CRD and the envtest harness

**Files:**
- Create: `api/v1alpha1/groupversion_info.go`, `api/v1alpha1/incident_types.go`
- Generated: `api/v1alpha1/zz_generated.deepcopy.go`, `charts/olorin/crds/olorin.meal.github.io_incidents.yaml`
- Create: `internal/testenv/testenv.go`
- Test: `api/v1alpha1/incident_test.go`
- Modify: `Makefile`, `go.mod`

**Interfaces:**
- Produces:
  ```go
  // api/v1alpha1
  const (LabelSource = "olorin.meal.github.io/source"; LabelFingerprint = "olorin.meal.github.io/fingerprint")
  type IncidentState string // StateFiring = "firing", StateResolved = "resolved"
  type IncidentPhase string // PhaseFiring = "Firing", PhaseResolved = "Resolved", PhaseSuperseded = "Superseded"
  const (ConditionResolved = "Resolved"; ConditionSuperseded = "Superseded")
  type IncidentSpec struct {
      Source, Cluster, Environment, AlertName, Service, Fingerprint string
      StartsAt        metav1.Time
      Labels          map[string]string // optional
      State           IncidentState
      EndsAt          *metav1.Time      // optional
      FirstReceivedAt metav1.Time
      LastReceivedAt  metav1.Time
  }
  type IncidentStatus struct {
      Phase              IncidentPhase
      Conditions         []metav1.Condition
      ObservedGeneration int64
  }
  type Incident struct{ metav1.TypeMeta; metav1.ObjectMeta; Spec IncidentSpec; Status IncidentStatus }
  type IncidentList struct{ ... }
  var GroupVersion schema.GroupVersion; func AddToScheme(*runtime.Scheme) error

  // internal/testenv
  // Start runs an API server with the chart's CRD installed and returns a
  // rest config and a client that knows Incident. Skips t when
  // KUBEBUILDER_ASSETS is unset. Stops the server in t.Cleanup.
  func Start(t *testing.T) (*envtest.Environment, *rest.Config, client.Client)
  // Namespace creates a uniquely named namespace and returns its name.
  func Namespace(t *testing.T, c client.Client) string
  ```
- JSON field names are the lowerCamelCase of the Go names. `status` is a subresource. Printer columns: phase, service, alertName, startsAt.
- Makefile targets produced: `generate` (deepcopy + CRD into `charts/olorin/crds`), `envtest-assets` (prints the assets path for 1.37.0), `test-envtest` (`KUBEBUILDER_ASSETS=$(…) go test ./...`). `test` and `replay` unchanged.

- [ ] **Step 1: Write the failing tests** in `api/v1alpha1/incident_test.go`, each starting with `testenv.Start(t)`:
  - `TestIncidentRoundTrip`: create a firing Incident with every spec field; read it back; fields equal.
  - `TestIdentityIsImmutable`: table over `source`, `cluster`, `environment`, `alertName`, `service`, `fingerprint`, `startsAt`, `labels`; updating each is rejected with a 422 (`apierrors.IsInvalid`).
  - `TestResolvedNeverReturnsToFiring`: update `firing → resolved` succeeds; then `resolved → firing` is rejected with 422.
  - `TestStateMustBeKnown`: creating with `state: "paused"` is rejected.
  - `TestRequiredFields`: creating without `fingerprint` (and, separately, without `startsAt`) is rejected.
  - `TestStatusIsASubresource`: a plain update that changes `status.phase` leaves it unchanged; `Status().Update` changes it.
- [ ] **Step 2: Run** `make test-envtest` — Expected: FAIL to compile (`api/v1alpha1` and `internal/testenv` do not exist).
- [ ] **Step 3: Add dependencies and Makefile targets.** `go get sigs.k8s.io/controller-runtime@v0.25.3`; keep `k8s.io/api`, `apimachinery`, `client-go` on v0.37.x. controller-gen: `go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.23.0`. Assets: `go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25 use 1.37.0 -p path`.
- [ ] **Step 4: Write the types** with kubebuilder markers: required fields, `state` enum, and `XValidation` rules on `spec` for identity immutability (including `labels`, which must also be rejected when added to an object that had none) and for `oldSelf.state != 'resolved' || self.state == 'resolved'`. Run `make generate`.
- [ ] **Step 5: Write `internal/testenv`.** CRD directory is resolved relative to the repository root (walk up from the test's working directory to `go.mod`).
- [ ] **Step 6: Run** `make test-envtest` — Expected: PASS, no test skipped. Run `make test` with `KUBEBUILDER_ASSETS` unset — Expected: PASS, the six tests reported as skipped. Run `make replay` — Expected: output identical to `testdata/golden/*`.
- [ ] **Step 7: Commit** — `Add Incident v1alpha1 API, generated CRD and envtest harness`.

---

### Task 2: Configuration, episode name and the merge rule

**Files:**
- Create: `internal/config/config.go`, `internal/incident/incident.go`
- Test: `internal/config/config_test.go` (+ `internal/config/testdata/*.yaml`), `internal/incident/incident_test.go`

**Interfaces:**
- Consumes: `yamlfile.Load(path string, out any) error`; `v1alpha1.IncidentSpec`.
- Produces:
  ```go
  // internal/config
  type Config struct {
      Retention        time.Duration // yaml "retention", Go duration string, > 0
      MaxOpenIncidents int           // yaml "maxOpenIncidents", >= 1
      Sources          []Source
  }
  type Source struct {
      Name, Type, TokenFile, Cluster, Environment, ServiceLabel string
      Services, StoredLabels []string
  }
  func Load(path string) (*Config, error)
  func (c *Config) Source(name string) (*Source, bool)
  func (s *Source) AllowsService(service string) bool

  // internal/incident
  type Identity struct {
      Source, Cluster, Environment, AlertName, Service, Fingerprint string
      StartsAt time.Time
      Labels   map[string]string
  }
  type Observation struct {
      State      v1alpha1.IncidentState
      EndsAt     time.Time // zero when not resolved
      ReceivedAt time.Time
  }
  func Name(source, fingerprint string, startsAt time.Time) string // "inc-" + 20 hex
  func New(id Identity, obs Observation) v1alpha1.IncidentSpec
  func Merge(existing v1alpha1.IncidentSpec, obs Observation) (merged v1alpha1.IncidentSpec, changed bool)
  ```
- Validation in `Load` (error names the file and the field): at least one source; source `name` a DNS label, unique; `type` must be `grafana`; `tokenFile`, `cluster`, `environment`, `serviceLabel` non-empty; `services` non-empty; at most 16 `storedLabels`; unknown YAML fields rejected.
- `Name` hashes `source + "\x00" + fingerprint + "\x00" + startsAt.UTC().Truncate(time.Second).Format(time.RFC3339)` with SHA-256.

- [ ] **Step 1: Write the failing tests.**
  - `TestLoadValid`: the design's example file loads; `Retention == 168*time.Hour`; `Source("grafana-staging")` found; `AllowsService("demo-worker")` true, `"other"` false.
  - `TestLoadRejects`: table of fixture files, each with the substring the error must contain: unknown field, no sources, duplicate source name, source name `Bad_Name`, type `alertmanager`, empty `tokenFile`, empty `services`, `retention: 0s`, `retention: soon`, `maxOpenIncidents: 0`, 17 stored labels.
  - `TestNameIsStableAndValid`: same inputs → same name; matches `^inc-[0-9a-f]{20}$`; differs when source, fingerprint or startsAt differs.
  - `TestNameIgnoresOffsetAndSubSeconds`: `2026-11-30T12:30:30Z`, `2026-11-30T13:30:30+01:00` and `2026-11-30T12:30:30.4Z` give one name. *(Review Focus 2)*
  - `TestNewFiring` / `TestNewResolved`: `New` sets state, `EndsAt` only when resolved, both received times to `ReceivedAt`, identity copied.
  - `TestMerge`: the design's table — firing+firing, firing+resolved, resolved+firing, resolved+resolved — asserting state, `EndsAt`, `LastReceivedAt` and `changed`; the first `EndsAt` survives a second resolved with a different `EndsAt`.
  - `TestMergeNeverMovesTimeBackwards`: an observation older than `LastReceivedAt` leaves it and returns `changed == false` when nothing else differs; `firing → resolved` with an older `ReceivedAt` still resolves.
  - `TestMergeLeavesIdentityAlone`: identity fields and `FirstReceivedAt` equal before and after in every row.
- [ ] **Step 2: Run** `go test ./internal/config ./internal/incident` — Expected: FAIL to compile.
- [ ] **Step 3: Implement `internal/config`.**
- [ ] **Step 4: Implement `internal/incident`.**
- [ ] **Step 5: Run** `make test` — Expected: PASS.
- [ ] **Step 6: Commit** — `Add operator configuration, episode naming and the merge rule`.

---

### Task 3: Webhook receiver

**Files:**
- Create: `internal/receiver/grafana.go` (payload types, per-alert validation), `internal/receiver/receiver.go` (HTTP handler, store), `internal/receiver/metrics.go`
- Test: `internal/receiver/receiver_test.go`

**Interfaces:**
- Consumes: Task 1 types and `testenv`; Task 2 `config`, `incident.Name/New/Merge`.
- Produces:
  ```go
  type Metrics struct{ /* counters: received, stored, skipped{reason}, truncated, truncatedValues, writeFailures, limitRefusals (fix wave: dropped removed, truncatedValues added) */ }
  func NewMetrics(reg prometheus.Registerer) *Metrics
  type Receiver struct {
      Client    client.Client   // must not be cache-backed
      Namespace string
      Config    *config.Config
      Now       func() time.Time
      Metrics   *Metrics
  }
  func (r *Receiver) ServeHTTP(w http.ResponseWriter, req *http.Request)
  const (MaxBodyBytes = 1 << 20; ConflictRetries = 5) // fix wave: MaxAlerts removed
  ```
- Route handled: `POST /v1/webhooks/grafana/{source}`. Status codes: 404 unknown source or path, 405 other methods, 401 bad or missing token, 413 body over limit, 400 malformed JSON, 500 any failed write or refused create, 200 otherwise.
- The token file is read on every request (so a rotated Secret takes effect) and compared with `subtle.ConstantTimeCompare`.
- Per alert: stored labels are the source's `storedLabels` keys present on the alert; `spec.service` is the value of `serviceLabel`; `spec.alertName` is the `alertname` label. The fingerprint must be a valid Kubernetes label value, else reason `bad_label_value`; the alert name and stored label values are free text, cut to at most 256 bytes on a UTF-8 boundary and counted (corrected in the fix wave).
- Store: `Create`; on `AlreadyExists` → `Get`, `incident.Merge`, `Update` when changed; on conflict repeat up to `ConflictRetries`. Before creating a *firing* incident, list the namespace and count `spec.state == firing`; at `MaxOpenIncidents` refuse.

- [ ] **Step 1: Write the failing tests**, all through `httptest` against `testenv.Start`, with a stepping clock:
  - `TestFiringCreatesIncident` (`firing.json`): 200; one Incident named `incident.Name(...)`, `state: firing`, cluster `demo`, environment `staging`, service `demo-worker`, labels exactly the three stored keys, both object labels set, no annotation or URL anywhere in the object.
  - `TestRepeatAdvancesLastReceived` (`firing`, `firing-repeat`): still one object; `lastReceivedAt` later; `firstReceivedAt` unchanged.
  - `TestResolvedClosesIncident` (`firing`, `resolved`): `state: resolved`, `endsAt` = payload value.
  - `TestRefireCreatesSecondIncident` (`firing`, `resolved`, `refire`): two objects, first resolved, second firing.
  - `TestLateFiringDoesNotReopen` (`firing`, `resolved`, `firing-repeat`): still resolved; `lastReceivedAt` advanced.
  - `TestResolvedFirst` (`resolved` only): one object, resolved.
  - `TestTruncatedPayload` (`truncated-firing`): 200; two objects; truncated counter is 1; no third object.
  - `TestConstructedMixedPayload`: one firing and one resolved alert in one body → one firing, one resolved object.
  - `TestConstructedSameEpisodeTwice`: firing then resolved entry for one episode in one body → one object, resolved. *(Review Focus 1)*
  - `TestConstructedInvalidEntries`: table (missing fingerprint, missing `alertname`, zero `startsAt`, unparseable `startsAt`, status `pending`, service `other`, fingerprint `"not a label!"`, fingerprint 64 characters long; fix wave: the former "stored label value 64 characters long" case is gone, stored values are free text) each beside one valid alert → 200, only the valid one stored, the matching skip counter is 1. *(Review Focus 4)*
  - `TestConstructedManyAlertsAreAllStored` (was `TestConstructedTooManyAlerts`; fix wave): 201 valid alerts → 200, 201 objects; there is no alert cap.
  - `TestAuth`: wrong token, no header, `Basic` scheme, empty bearer → 401 and nothing stored.
  - `TestTokenFileProblems`: token file missing; token file empty → 401 for any bearer value, including an empty one. *(Review Focus 3)*
  - `TestTokenRotation`: rewrite the token file between two requests; old token then fails, new one succeeds.
  - `TestRouting`: unknown source → 404; `GET` → 405; body of 1 MiB + 1 byte → 413; `{` → 400.
  - `TestOpenIncidentLimit` (`maxOpenIncidents: 2`): a third distinct firing → 500 and limit counter 1; a repeat of the first → 200; a resolved-first for a new episode → 200; resolving one then re-sending the third → 200.
  - `TestConcurrentDeliveries`: 20 goroutines, half posting `firing`, half `resolved`, for one episode → all 200, one object, resolved.
  - `TestWriteFailureAnswers500`: client wrapped with `interceptor.NewClient` failing `Create` → 500, write-failure counter 1; then with the plain client the same payload → 200 and the object exists.
  - `TestPartialFailureIsSafeToRepeat`: interceptor fails the second create of a two-alert payload → 500 with one object stored; repeat without the fault → 200, two objects.
- [ ] **Step 2: Run** `make test-envtest` — Expected: FAIL to compile.
- [ ] **Step 3: Implement payload parsing and per-alert validation** (`grafana.go`). Unknown JSON fields ignored; top-level `status` unused.
- [ ] **Step 4: Implement metrics and the handler** (`metrics.go`, `receiver.go`).
- [ ] **Step 5: Run** `make test-envtest` — Expected: PASS, nothing skipped. `make test` — Expected: PASS.
- [ ] **Step 6: Commit** — `Add Grafana webhook receiver with idempotent incident storage`.

---

### Task 4: Controller

**Files:**
- Create: `internal/controller/incident_controller.go`
- Test: `internal/controller/incident_controller_test.go`

**Interfaces:**
- Consumes: Task 1 types and `testenv`; Task 3 `Receiver` (tests drive state through it).
- Produces:
  ```go
  type IncidentReconciler struct {
      Client    client.Client
      Retention time.Duration
      Now       func() time.Time
  }
  func (r *IncidentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error)
  func (r *IncidentReconciler) SetupWithManager(mgr ctrl.Manager) error
  ```
- Rules: `spec.state == resolved` → phase `Resolved`, condition `Resolved=True`. Otherwise, if another Incident with the same two object labels has a later `spec.startsAt` → phase `Superseded`, `Superseded=True`. Otherwise `Firing`. Resolved always wins over Superseded. `observedGeneration` set on every status write; no status write when nothing changes.
- A change to any Incident enqueues every Incident sharing its source and fingerprint labels.
- Retention: an incident whose terminal condition (`Resolved` or `Superseded`) has been true for `Retention` or longer is deleted; otherwise requeue after the remainder.

- [ ] **Step 1: Write the failing tests.** A helper starts a manager on `testenv` restricted to the test namespace and returns a stop function; assertions poll with a deadline.
  - `TestPhaseFollowsSpec`: firing → `Firing`, `Resolved=False`; after `resolved` → `Resolved`, `Resolved=True`, `observedGeneration` = generation.
  - `TestSupersededByLaterEpisode`: post `firing`, then `refire` (no resolved) → first `Superseded`, second `Firing`.
  - `TestLateFiringOfOlderEpisodeIsSuperseded`: post `refire`, then `firing` → the older episode ends `Superseded`.
  - `TestResolutionAfterSupersededWins`: as above, then post `resolved` → that incident ends `Resolved`.
  - `TestOtherSeriesDoNotSupersede`: `truncated-firing` (two fingerprints) → both `Firing`.
  - `TestRetentionDeletesTerminalIncidents`: retention 2s with an injected clock; a resolved and a superseded incident disappear after the clock passes retention; a firing one stays.
  - `TestRestartMidSequence`: post `firing`; stop the manager; post `firing-repeat`, `resolved`, `refire`; start a new manager → first `Resolved`, second `Firing`, exactly two objects.
  - `TestStoredWhileControllerDown`: with no manager running, post `firing` → 200 and the object exists with empty phase; start the manager → `Firing`. *(Review Focus 5)*
  - `TestNoStatusChurn`: after the phase settles, `resourceVersion` is unchanged across a 2-second window.
- [ ] **Step 2: Run** `make test-envtest` — Expected: FAIL to compile.
- [ ] **Step 3: Implement the reconciler.**
- [ ] **Step 4: Run** `make test-envtest` — Expected: PASS, nothing skipped.
- [ ] **Step 5: Commit** — `Add incident controller: phase, superseded episodes, retention`.

---

### Task 5: Process, image and chart

**Files:**
- Create: `internal/operator/operator.go`, `cmd/olorin/main.go`, `Dockerfile`, `.dockerignore`
- Create: `charts/olorin/Chart.yaml`, `values.yaml`, `templates/{_helpers.tpl,serviceaccount.yaml,role.yaml,rolebinding.yaml,configmap.yaml,deployment.yaml,service.yaml}`
- Test: `internal/operator/operator_test.go`, `charts/chart_test.go`
- Modify: `Makefile` (`image`, `chart-lint`)

**Interfaces:**
- Consumes: everything above.
- Produces:
  ```go
  // internal/operator
  type Options struct {
      Namespace   string
      Config      *config.Config
      Listener    net.Listener // webhook; nil → listen on WebhookAddr
      WebhookAddr string       // default ":8080"
      MetricsAddr string       // default ":8081"; "0" disables
      HealthAddr  string       // default ":8082"; "" disables
      LeaderElect bool
      Now         func() time.Time // nil → time.Now
  }
  // New builds a manager that runs the controller (leader-elected) and the
  // receiver (on every replica, with an uncached client).
  func New(restCfg *rest.Config, opts Options) (ctrl.Manager, error)
  ```
- `olorin controller --config <file> [--namespace] [--webhook-addr] [--metrics-addr] [--health-addr] [--leader-elect]`; namespace defaults to `$POD_NAMESPACE`; no subcommand or an unknown one prints usage and exits 2; a bad config exits 1 naming the field.
- Chart values: `image.repository`, `image.tag`, `image.pullPolicy`, `config` (rendered verbatim into the ConfigMap as the operator config), `tokens.existingSecret` (required; mounted at `/etc/olorin/tokens`), `resources`. Role verbs: incidents `get,list,watch,create,update,delete`; incidents/status `get,update,patch`; leases `get,list,watch,create,update`; events `create,patch`. Deployment: one replica, non-root, read-only root filesystem, `POD_NAMESPACE` from the downward API, liveness `/healthz`, readiness `/readyz`.

- [ ] **Step 1: Write the failing tests.**
  - `internal/operator`: `TestOperatorEndToEnd` — `New` on `testenv` with a local listener; post `firing`, `resolved` over real HTTP → incident reaches phase `Resolved`. `TestReceiverServesWithoutLeadership` — two managers with `LeaderElect: true`; both listeners answer 200.
  - `charts/chart_test.go` (skips with a message when `helm` is not on `PATH`): `TestChartLints` (`helm lint` exits 0). `TestChartHasNoClusterScopedRBAC` — rendered output contains no `ClusterRole` or `ClusterRoleBinding`. `TestRenderedObjectsAreAccepted` — every rendered object applies to envtest. `TestRoleIsSufficient` — apply the rendered ServiceAccount, Role and RoleBinding; obtain a rest config for `system:serviceaccount:<ns>:<name>` with `env.AddUser`; run `operator.New` with that config and `LeaderElect: true`; the firing → resolved → refire sequence reaches the expected phases and retention deletes a terminal incident. `TestRoleIsMinimal` — the same user is forbidden to list Secrets and to list Incidents in another namespace. `TestMissingSecretValueFailsRender` — `helm template` without `tokens.existingSecret` fails with a message naming it.
- [ ] **Step 2: Run** `make test-envtest` — Expected: FAIL to compile.
- [ ] **Step 3: Implement `internal/operator` and `cmd/olorin`.** Cache limited to `opts.Namespace`.
- [ ] **Step 4: Write the chart and the Dockerfile** (multi-stage, `CGO_ENABLED=0`, final image `gcr.io/distroless/static:nonroot`).
- [ ] **Step 5: Run** `make test-envtest` — Expected: PASS, nothing skipped. `make chart-lint` — Expected: `0 chart(s) failed`. `make image` — Expected: image built; `docker run --rm <image>` prints usage and exits 2.
- [ ] **Step 6: Commit** — `Add operator binary, image and Helm chart`.

---

### Task 6: Cluster smoke test and documentation

**Files:**
- Create: `hack/e2e.sh`
- Modify: `Makefile` (`e2e`), `README.md`, `docs/superpowers/specs/2026-11-30-incident-lifecycle-design.md` (status → implemented)

**Interfaces:**
- Consumes: the image, the chart, `testdata/grafana/*.json`.
- `make e2e` requires Docker, `helm`, `kubectl`; it is not part of `make test` or `make test-envtest`. kind runs as `go run sigs.k8s.io/kind@v0.33.0`. The script uses its own cluster name, its own kubeconfig file under a temp directory (it never touches the user's kubeconfig), and deletes the cluster on exit, including on failure.

- [ ] **Step 1: Write `hack/e2e.sh`** with these assertions, each failing the script with a message:
  1. Operator pod becomes Ready after `helm install` into namespace `olorin-system` with a generated token Secret.
  2. `firing.json` posted through a port-forward to the Service with the wrong token → HTTP 401; with the right token → 200, one Incident, phase `Firing`.
  3. Delete the operator pod; while it is restarting, the Incident still exists; after Ready, post `resolved.json` → phase `Resolved`.
  4. Post `refire.json` → two Incidents: `Resolved` and `Firing`.
  5. The ServiceAccount cannot list Secrets (`kubectl auth can-i` → `no`).
- [ ] **Step 2: Run** `make e2e` — Expected: every assertion prints `ok`, final line `e2e: passed`, the kind cluster is gone afterwards (`go run sigs.k8s.io/kind@v0.33.0 get clusters` does not list it).
- [ ] **Step 3: Update `README.md`:** status (Stage 1: incident lifecycle; still no brief from live data, nothing executed), the new layout entries, `make test-envtest` and `make e2e` with what each downloads, a short install section (`helm install`, token Secret, Grafana contact point with `Authorization` scheme `Bearer`), the instruction to set **Max alerts** to 0 with the reason, the known limit (a firing incident whose resolution never arrives stays `Firing`), and the three phases. Keep the Stage 0 sections accurate.
- [ ] **Step 4: Run** `make test`, `make test-envtest`, `make replay`, `go vet ./...`, `golangci-lint run` — Expected: all pass, replay output identical to the goldens, 0 lint issues.
- [ ] **Step 5: Commit** — `Add kind smoke test and document incident lifecycle`.
