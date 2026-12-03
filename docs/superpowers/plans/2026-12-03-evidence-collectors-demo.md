# Evidence Collectors — Demo and Acceptance Run Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A small demo workload and a real Prometheus in a throw-away kind cluster, and one command (`make demo-e2e`) that proves the operator reaches three different, correct conclusions from live measurements.

**Architecture:** One extra binary, `cmd/demo`, runs in four roles: `backend` (an in-memory queue and a fixed-size connection pool standing in for a database; the only process that exports metrics), `worker`, `producer` and `reporting`, which talk to the backend over HTTP. Prometheus 3.16.0 scrapes the backend from a static configuration. The acceptance script drives three scenarios, posts a Grafana-shaped alert for each and asserts on the stored decision and on `olorin brief`.

**Tech Stack:** Go 1.27.4, `prometheus/client_golang` v1.25.0 (already a dependency), Prometheus v3.16.0 (`quay.io/prometheus/prometheus:v3.16.0`), kind v0.33.0 via `go run`, Helm v4.3.2, bash.

**Spec:** `docs/superpowers/specs/2026-12-03-evidence-collectors-design.md` — section "The demo and the acceptance run". This is plan 2 of 2; plan 1 (`2026-12-03-evidence-collectors-operator.md`) is implemented on the branch this one starts from.

## Global Constraints

- No new Go module dependencies. `cmd/replay` and what it imports stay free of `k8s.io`, `sigs.k8s.io` and `prometheus` packages (`TestReplayImportsNoClusterClients`); `cmd/demo` and `internal/demo` are not imported by the operator or the replay.
- `make replay` output stays byte-identical. Files in `testdata/prometheus/` are unedited captures.
- Metric names and labels are exactly those in `internal/investigate/testdata/knowledge/queries.yaml`: `demo_queue_oldest_message_age_seconds`, `demo_queue_enqueued_total`, `demo_queue_dequeued_total`, `demo_worker_busy{service}`, `demo_pool_wait_milliseconds` (histogram), `demo_pool_connections_free`, `demo_pool_connections_in_use{client}`. The `namespace` label comes from the Prometheus scrape configuration, not from the process.
- The acceptance run asserts on outcomes, decisions, evidence states and brief lines — never on a measured value. Scenario margins are wide (stated per scenario below).
- The script uses its own kind cluster name (`olorin-demo`) and its own temporary kubeconfig, never reads or writes `~/.kube/config`, deletes the cluster on every exit path, and prints diagnostics on failure. `kind` only through `go run sigs.k8s.io/kind@v0.33.0`. Unrelated Docker containers on the machine are never touched.
- Every Go test that could load a client configuration sets `KUBECONFIG` to a missing file; envtest environments set `UseExistingCluster` to false.
- Everything in tracked files is synthetic and public-safe; do not open `kubernetes-incident-operator-rfc.md`.
- Commits: no co-author or "generated with" trailer; stage by path.
- Verification before reporting a task done: `make test`, `make test-envtest` (nothing skipped), `make replay`, `go vet ./...`, `gofmt -l .`, `go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run` (0 issues); Task 4 also `make e2e` and `make demo-e2e`.

## Review Focus

1. **A quiet histogram is NaN.** `histogram_quantile` over a minute with no pool acquisitions is NaN, which makes `database.connection_wait_p95` an error and blocks the action in scenario A. Expected: the script waits until the p95 query returns a finite value before posting the alert (Task 4), and the worker acquires a connection for every message (Task 2 test).
2. **The one-minute rate window remembers the previous scenario.** Right after switching from A to B, `rate(...[1m])` still holds A's fast acquisitions. Expected: the script waits on the measured symptom of the new scenario (p95 above the threshold by a wide margin), not on a fixed sleep (Task 4).
3. **A worker pod that dies while holding a connection or a message.** Expected: the backend releases a lease that is not renewed within its time-to-live and stops reporting that worker as busy, so the pool cannot leak shut and the busy ratio is not stuck (Task 1 tests).
4. **Same alert, three episodes.** Scenarios B and C must create new Incidents, not update A's. Expected: each alert carries the same fingerprint and a new `startsAt`; the script resolves the previous episode first and asserts the count and phases of Incidents (Task 4).
5. **Failure leaves things behind.** Expected: on any failure or Ctrl-C the kind cluster and port-forwards are gone and the exit code is non-zero (Task 4, checked by running the script with a forced failure).

---

### Task 1: Demo backend — queue, pool, metrics, HTTP API

**Files:**
- Create: `internal/demo/backend.go`, `internal/demo/backend_test.go`

**Interfaces:**
- Produces:
  - `demo.NewBackend(opts demo.Options) *demo.Backend`; `Options{PoolSize int; LeaseTTL time.Duration; MaxQueue int; Now func() time.Time}` with defaults 20, 10 s, 100000, `time.Now`.
  - `(*Backend).Handler() http.Handler` serving:
    - `POST /enqueue` → 204, or 429 when the queue holds `MaxQueue` messages.
    - `POST /dequeue?worker=<id>&wait=<duration ≤ 30s>` → 200 `{"id":"<message id>"}` when a message is available within `wait`, else 204. While a worker holds a message it is busy; a worker seen within `LeaseTTL` and holding none is idle.
    - `POST /ack?worker=<id>&id=<message id>` → 204 (404 for an unknown pair).
    - `POST /pool/acquire?client=<name>&holder=<id>&wait=<duration ≤ 30s>` → 200 when a connection was granted (the wait in milliseconds is observed into the histogram), 409 when none became free within `wait`.
    - `POST /pool/renew?holder=<id>` → 204 (404 when unknown), extending every lease of that holder by `LeaseTTL`.
    - `POST /pool/release?holder=<id>` → 204, releasing one connection of that holder.
    - `GET /metrics` — the Prometheus text exposition of a private registry; `GET /healthz` → 200.
  - Metrics exactly as in Global Constraints. `demo_queue_oldest_message_age_seconds` is 0 for an empty queue. `demo_worker_busy{service="demo-worker",worker="<id>"}` is 1 or 0 per worker seen within `LeaseTTL`; a worker not seen for longer has no series. `demo_pool_wait_milliseconds` buckets: 1, 5, 10, 25, 50, 100, 250, 500, 1000, 2500.
  - A connection or message lease not renewed (by `renew`, or for a message by any call of that worker) within `LeaseTTL` is released; an expired message returns to the front of the queue.

- [ ] **Step 1: Write the failing tests** in `internal/demo/backend_test.go`, each through `httptest.NewServer(b.Handler())` and a fake clock passed as `Options.Now`:
  - `TestQueueOrderAndAge`: enqueue three messages one second apart; the age metric equals the first one's age; dequeue returns them in order; after acking all three the age is 0 and enqueued/dequeued counters are 3.
  - `TestDequeueWaits`: a dequeue with `wait=2s` on an empty queue returns 200 as soon as another goroutine enqueues, and 204 after the wait otherwise.
  - `TestQueueFull`: with `MaxQueue: 2` the third enqueue is 429.
  - `TestPoolGrantsUpToSize`: with `PoolSize: 3`, three acquires succeed, `demo_pool_connections_free` is 0, `demo_pool_connections_in_use{client="worker"}` is 3, a fourth with `wait=50ms` is 409.
  - `TestPoolWaitIsObserved`: with `PoolSize: 1`, a second acquire blocks until the first releases after 200 ms (real time); the histogram's count is 2 and its sum is at least 150.
  - `TestLeaseExpiryFreesConnection`: acquire, advance the fake clock past `LeaseTTL`; free connections are back to the pool size; a renewed lease survives the same advance.
  - `TestDeadWorkerIsNotBusy`: a worker dequeues a message and is never seen again; after `LeaseTTL` its `demo_worker_busy` series is gone and the message is delivered to the next dequeue.
  - `TestWorkerBusyGauge`: an idle worker waiting in dequeue reports 0; after it receives a message, 1; after ack and the next dequeue call, 0.
  - `TestMetricNames`: gather the registry and assert the set of family names equals the seven in Global Constraints (plus nothing else — no Go runtime collectors).
  - `TestBadRequests`: missing `worker`/`holder`/`client`, a `wait` above 30 s, a non-POST method → 400/405.
- [ ] **Step 2: Run** `go test ./internal/demo/` — expected: FAIL (package does not compile).
- [ ] **Step 3: Implement `internal/demo/backend.go`.** One mutex-guarded state; waiting is done with a condition or channels so a blocked dequeue/acquire wakes on enqueue/release and on its deadline; expiry is checked lazily on every call and when metrics are gathered (a custom `prometheus.Collector` for the gauges, so they are computed from live state at scrape time).
- [ ] **Step 4: Run** `go test -race -count=1 ./internal/demo/` — expected: PASS.
- [ ] **Step 5: Commit** `internal/demo/` — "Add the demo backend: a queue and a connection pool with metrics".

### Task 2: `cmd/demo` roles and the demo image

**Files:**
- Create: `internal/demo/roles.go`, `internal/demo/roles_test.go`, `cmd/demo/main.go`, `cmd/demo/main_test.go`, `Dockerfile.demo`
- Modify: `Makefile` (target `demo-image`, `.PHONY`)

**Interfaces:**
- Consumes: Task 1's HTTP API.
- Produces:
  - `demo.RunWorker(ctx, WorkerOptions{Backend string; ID string; Work time.Duration; Client *http.Client}) error` — loop: dequeue (wait 5 s) → acquire a pool connection as client `worker` (wait 30 s, retry on 409) → renew while sleeping `Work` → release → ack. Default `Work` 200 ms.
  - `demo.RunProducer(ctx, ProducerOptions{Backend string; Rate float64; Client *http.Client}) error` — enqueues `Rate` messages per second (default 20); a 429 is counted and skipped.
  - `demo.RunReporting(ctx, ReportingOptions{Backend string; Connections int; ID string; Client *http.Client}) error` — acquires `Connections` pool connections as client `reporting` (default 19), renews them every third of the lease time until the context ends, then releases them.
  - Each returns `nil` when the context is cancelled and retries transport errors with a one-second pause (the backend may start later than its clients).
  - `cmd/demo`: `demo <backend|worker|producer|reporting>` with flags `--listen` (backend, default `:8080`), `--backend` (others, default `$DEMO_BACKEND`), `--id` (default `$HOSTNAME`), `--rate`, `--work`, `--connections`, `--pool-size`; exit 2 with usage on a bad command or flag; SIGTERM cancels the context and the backend shuts down within 5 s.
  - `Dockerfile.demo`: same two stages as `Dockerfile`, building `./cmd/demo` to `/demo`, `USER 65532:65532`, `ENTRYPOINT ["/demo"]`. `make demo-image` builds `olorin-demo:dev`.

- [ ] **Step 1: Write the failing tests.**
  - `internal/demo/roles_test.go`, all against a real `Backend` behind `httptest.NewServer`, real time, bounded by `context.WithTimeout`:
    - `TestWorkerProcessesMessages`: enqueue 5, run one worker with `Work: 20ms`; within 2 s the dequeued counter is 5, the queue age is 0, the pool is fully free again and the wait histogram's count is 5 (one acquisition per message — Review Focus 1).
    - `TestProducerRate`: `Rate: 50` for one second enqueues between 30 and 70 messages.
    - `TestReportingHoldsAndReleases`: with `PoolSize: 20`, `Connections: 19` → free is 1 while running and 20 after cancel.
    - `TestWorkersContendBehindReporting`: reporting holds 19 of 20, two workers with `Work: 100ms` and a steady producer for 2 s → the histogram has observations in a bucket above 50 ms (the scenario B mechanism); without reporting, the same run puts every observation at or below the 25 ms bucket (scenario A).
    - `TestClientsSurviveLateBackend`: start a worker against a listener address that only begins serving after 1.5 s; it processes a message afterwards.
  - `cmd/demo/main_test.go`: `run(args, stderr)` exit codes and usage for no command, unknown command, unknown flag, a non-backend role without `--backend`.
- [ ] **Step 2: Run** `go test ./internal/demo/ ./cmd/demo/` — expected: FAIL.
- [ ] **Step 3: Implement** `roles.go`, `cmd/demo/main.go`, `Dockerfile.demo`, the Makefile target.
- [ ] **Step 4: Run** `go test -race -count=1 ./internal/demo/ ./cmd/demo/` and `make demo-image` — expected: PASS; image `olorin-demo:dev` exists.
- [ ] **Step 5: Commit** — "Add the demo roles and their image".

### Task 3: Live demo knowledge

**Files:**
- Modify: `examples/demo/knowledge/queries.yaml` (add `source`, `expr`, `read`)
- Create: `examples/demo/knowledge_test.go` (package `demo_test`)
- Modify: `README.md` (the sentence at "do not yet carry the fields a live…")

**Interfaces:**
- Consumes: `investigate.LoadKnowledge`, `investigate.CheckApplicable` (plan 1), `demo.NewBackend` (Task 1).
- Produces: `examples/demo/knowledge/` loadable as live knowledge. The added fields are, per query ID, the same `source`/`expr`/`read` as in `internal/investigate/testdata/knowledge/queries.yaml`; comments at the top of the file say which queries Prometheus answers and which the Kubernetes API answers. The playbook file is not edited (its revision, printed by the replay, must not change).

- [ ] **Step 1: Write the failing tests** in `examples/demo/knowledge_test.go`:
  - `TestDemoKnowledgeIsLive`: `investigate.LoadKnowledge("knowledge")` succeeds and `CheckApplicable` passes with a configuration mapping `demo-worker` to `staging-demo/demo-worker`.
  - `TestDemoQueriesUseExportedMetrics`: every token matching `demo_[a-z_]+` in every `expr` of the demo catalogue, with a trailing `_bucket` removed, is a metric family that a fresh `demo.NewBackend` registry exports (after one enqueue, one dequeue and one acquire so every family has a sample); and every exported family is used by at least one query.
  - `TestDemoAndTestCataloguesAgree`: for every query ID present in both catalogues, `source`, `expr`, `read`, `unit` and `aggregate` are equal.
- [ ] **Step 2: Run** `go test ./examples/...` — expected: FAIL (`source` missing).
- [ ] **Step 3: Edit `queries.yaml`**, update the README sentence.
- [ ] **Step 4: Run** `go test ./examples/... ./internal/replay/ ./cmd/replay/ ./internal/playbook/ ./internal/evidence/ ./internal/brief/` and `make replay` — expected: PASS, replay output unchanged (compare with `git stash`-free means: the golden tests pin it).
- [ ] **Step 5: Commit** — "Make the demo knowledge usable against a live cluster".

### Task 4: Manifests, acceptance run, CI, README

**Files:**
- Create: `examples/demo/manifests/demo.yaml` (namespace `staging-demo`: Deployments `demo-backend` ×1 with a Service on 8080, `demo-worker` ×2, `demo-producer` ×1, `demo-reporting` ×0; image `olorin-demo:dev`, `imagePullPolicy: IfNotPresent`, non-root, read-only root filesystem, small resource requests/limits, readiness probe on the backend)
- Create: `examples/demo/manifests/prometheus.yaml` (namespace `demo-monitoring`: ConfigMap with `scrape_interval: 5s`, `evaluation_interval: 5s` and one static job targeting `demo-backend.staging-demo.svc:8080` with label `namespace: staging-demo`; Deployment `prometheus` ×1 of `quay.io/prometheus/prometheus:v3.16.0` with `--storage.tsdb.retention.time=1h` on an `emptyDir`; Service on 9090)
- Create: `hack/lib.sh` (functions shared by both scripts, moved from `hack/e2e.sh` without behaviour change: `kind`, `fail`, `ok`, `wait_for`, port-forward start/stop, cleanup trap, tool checks, cluster creation and image loading), `hack/demo-e2e.sh`
- Modify: `hack/e2e.sh` (source `hack/lib.sh`), `Makefile` (`demo-e2e: image demo-image`), `.github/workflows/ci.yml` (third job `demo-e2e`, 30-minute timeout, same setup steps as `e2e`), `README.md` (section "Demo": what runs, the three scenarios, how to run it, how long it takes, how to keep the cluster for a look with `KEEP_CLUSTER=1`)
- Modify: `docs/superpowers/specs/2026-12-03-evidence-collectors-design.md` (status line: implemented; correct anything the demo contradicts)

**Interfaces:**
- Consumes: both images, the chart (`knowledge.queries`, `knowledge.playbooks`, `config` values, `evidence.prometheus.url`), `olorin brief`, the demo knowledge (Task 3).
- Produces: `make demo-e2e` exits 0 only if all three scenarios pass.

**The run (`hack/demo-e2e.sh`):**

1. Create the cluster, load both images, create namespaces `staging-demo`, `demo-monitoring`, `olorin-system`; apply both manifests; install the chart with `--set-file` for the demo knowledge, one source whose service is `{name: demo-worker, namespace: staging-demo, deployment: demo-worker}` and `evidence.prometheus.url=http://prometheus.demo-monitoring.svc:9090`. Wait for every rollout.
2. Helper `prom QUERY`: runs an instant query inside the Prometheus pod (`kubectl exec … wget -qO-` against `localhost:9090`) and prints the first sample value, or nothing. Helper `alert STATUS STARTS_AT`: writes a Grafana-shaped payload (same structure as `testdata/grafana/firing.json`; labels `alertname=OldestMessageAgeHigh`, `service=demo-worker`, `environment=staging`; one fixed fingerprint; the given `startsAt`, and `endsAt` for resolved) into the work directory and posts it. Helper `investigation FIELD`: jsonpath on the firing Incident's `status.investigation`.
3. **Scenario A — workers are the bottleneck.** Defaults: producer 20 msg/s, two workers at 200 ms per message (10 msg/s), pool 20, reporting off. Wait (≤ 240 s) until: oldest message age > 30; the p95 query returns a finite value; the dequeue-rate query returns a value > 0. Post firing with `startsAt` = now. Wait (≤ 90 s) for `status.investigation`. Assert: outcome `Complete`; decision kind `action`, action `demo.scale-worker`; all eight evidence records `available`; `timelineState` `Complete`; `olorin brief` exits 0 and contains `Proposed change`, the target `staging-demo/demo-worker` and no `Notice:` line.
4. **Scenario B — the database is the bottleneck.** Post resolved for A's episode. Scale `demo-reporting` to 1 (holds 19 of 20 connections). Wait (≤ 240 s) until the p95 query returns a value > 100 (threshold in the playbook is 50). Post firing with a new `startsAt`. Wait for the new Incident's investigation. Assert: two Incidents (one Resolved, one Firing); outcome `Complete`; decision kind `query`, query `database.pool_connections_by_client`; `olorin brief` exits 0, contains the query's description on the `Next step:` line and does not contain `Proposed change`.
5. **Scenario C — Prometheus is down.** Post resolved for B's episode. Scale `prometheus` to 0 and wait until its pod is gone. Post firing with a new `startsAt`. Assert: three Incidents; outcome `Partial`; `worker.ready_replicas` `available`; every Prometheus record in state `error` with class `unreachable`, `timeout` or `not_attempted`, and at least one of them `unreachable` or `timeout`; decision kind not `action`; `olorin brief` exits 0, lists the Prometheus records under `Missing evidence:` and does not contain `Proposed change`.
6. Print each brief in the log (indented) so a CI run shows what a person would read.

- [ ] **Step 1: Move the shared functions to `hack/lib.sh`** and source it from `hack/e2e.sh`; run `bash -n` on both and `make e2e` — expected: passes as before (this is the regression check for the move).
- [ ] **Step 2: Write `hack/demo-e2e.sh` with scenario A's assertions only, and the manifests.** Run `make demo-e2e` — expected: the first run may fail on timing or expression details; fix the cause (never loosen an assertion to a measured value), until A passes.
- [ ] **Step 3: Add scenarios B and C.** Run `make demo-e2e` — expected: PASS three times in a row (paste the three durations in the report; this is the flakiness check).
- [ ] **Step 4: Prove the checks can fail (Review Focus 5 and vacuous checks).** Run once with `DEMO_E2E_BREAK=action` (an environment switch read only by the script that scales `demo-reporting` to 1 *before* scenario A): expected: scenario A fails with a message naming the decision it got, exit code non-zero, no kind cluster and no port-forward left (`go run sigs.k8s.io/kind@v0.33.0 get clusters`, `pgrep -fl port-forward`), and `docker ps` shows the same unrelated containers as before.
- [ ] **Step 5: CI job, Makefile, README, design status.** Run the full verification list from Global Constraints.
- [ ] **Step 6: Commit** — "Add the demo workload and the acceptance run on kind".
