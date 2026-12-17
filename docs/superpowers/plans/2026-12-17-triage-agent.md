# Triage, agent and incident tooling (Stage 5) Implementation Plan

> **For agentic workers:** each task below is implemented by one agent in its
> own git worktree, test-first, and reviewed by a second agent before it is
> merged. Read the spec first, then your task. Steps use checkbox (`- [ ]`)
> syntax for tracking.

**Goal:** make Olorin useful without a playbook (triage, log excerpts), let
the model investigate in rounds (agent, `olorin ask`), and add
re-investigation, a Markdown report, an MCP server and the chart pieces a
real installation needs.

**Architecture:** a foundation commit fixes every shared contract (CRD
fields, configuration, package APIs). Wave 1 fills eight independent
packages in parallel. Wave 2 wires them into the controllers, the brief,
Slack and the CLI. Wave 3 extends the demo and the kind runs, writes the
documentation and reviews the whole branch.

**Tech stack:** Go 1.27, controller-runtime 0.25, Helm 4, kind, an
OpenAI-compatible chat-completions API, the official MCP Go SDK.

**Spec:** `docs/superpowers/specs/2026-12-17-triage-agent-design.md`

## Global Constraints

- **No cluster but your own.** The default kubeconfig of this machine points
  at production. Never run `kubectl`, `helm install/upgrade/uninstall` or
  `kind` in wave 1 or 2. `helm template` and `helm lint` are offline and
  fine. Tests that need an API server use envtest:
  `KUBEBUILDER_ASSETS="$(go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25 use 1.37.0 -p path)" go test -count=1 ./<pkg>/...`
- **Own files only.** Edit only the files your task lists. Never edit
  `api/`, `charts/olorin/crds/`, `README.md`, `go.mod`/`go.sum` (task W6
  excepted) or another task's package. If a shared contract must change,
  do not change it: say so under "Contract change requests" in your report.
- **Frozen prompts.** In `internal/advisor/prompt.go` the system prompts,
  schema templates and layout constants, and `promptParts()`, are frozen:
  `PromptRevision()` must stay `sha256:fbed0d0f6eb0` and
  `testdata/advisor/recordings/` must stay byte-identical.
- **Model output is never an input.** It never becomes a query, an address,
  a credential or a resource name; the model chooses only among IDs the
  operator offered.
- **Untrusted text** (alert names, labels, event text, log text, model text)
  is cleaned and bounded before it is stored and never treated as
  instructions. Error text from a source is logged, never stored.
- **Numbers.** Text a brief prints (descriptions, finding sentences) holds
  no standalone number; measured values are printed from records.
- **Style.** Match the package next door: doc comments that say what and
  why, table tests, `testdata/` fixtures, no new dependency (W6 excepted;
  check its latest version online). `gofmt -l .` prints nothing,
  `go vet ./...` and
  `go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./...`
  are clean, `go build ./... && go test ./...` passes.
- **Tests first.** Write the failing test, see it fail, implement, see it
  pass. A test that is skipped proves nothing: say in your report which
  tests ran with envtest.
- **No `rm`.** The command is denied here. Use `git rm` for tracked files
  and leave stray files alone (name them in your report).
- **Git.** First command in your worktree:
  `git checkout -B ws/<task> <base commit given in your prompt>`. Commit
  your work on that branch with a plain message (no co-author or tool
  trailer). Never push, tag or open a pull request.

## Review Focus

- A workload with zero pods, a Deployment that does not exist, a namespace
  the Role does not cover: every read is `missing` or a classed error, never
  a zero that looks measured.
- Hostile text: an event reason, pod name, log line or model answer that
  holds control characters, bidi marks, Markdown, HTML, Slack syntax, a
  prompt injection or a very long token.
- A re-investigation racing the assessment of the run it replaces.
- An old CRD that prunes the new fields.
- Limits: more than 2,000 pods or events, a 10 MiB log line, a model that
  names an ID it was not offered, or the same ID twice.

---

## Wave 1 (parallel, base: the foundation commit)

### W1 `kube-reads`: workload reads of the Kubernetes source

**Files:** `internal/evidence/catalog.go`, `internal/evidence/reads.go`,
their tests and `internal/evidence/testdata/`; `internal/collect/kube/**`;
`skills/olorin-playbook/references/format.md` and, only if it must follow,
`skills/skills_test.go`.

**Consumes:** `evidence.Read*` constants, `IsKubernetesRead`, `IsTableRead`,
`IsWorkloadRead`.

**Produces:**
- `kube.Source.Collect` answers every read in `evidence.KubernetesReads()`
  as the spec's section 1 says (the comments in `reads.go` are the exact
  definitions).
- `CheckLive` accepts them with the shape rules of the spec; the old
  `kubernetesReads` map is gone.
- `func (c *Catalog) WorkloadQueries() []Query`: the entries whose read is
  a workload read, in file order (for the "needs triage" start-up check).

- [ ] Tests with controller-runtime's fake client for every read: the happy
  path, no Deployment (`missing`), no pods (zero is `available` for counts,
  `missing` for tables and for `rollout.ageSeconds` without a ReplicaSet),
  terminal pods excluded, init containers counted, an OOM kill outside the
  window not counted, several HPAs (`multiple_series`), no HPA (`missing`),
  a ReplicaSet owned by another Deployment ignored, label cleaning and
  skipping, more than ten rows (`Truncated`), a forbidden list
  (`forbidden`), a list past the page cap (`bad_response`).
- [ ] `events.byReason` shares the event list and the `about` filter with
  `Timeline`; an event's weight is its `series.count`, else `count`, else 1.
- [ ] Catalogue tests and fixtures for every new accept and reject rule.
- [ ] `format.md` lists the new reads; the skill test that compares it with
  the loader passes.

### W2 `triage`: built-in reads, findings, the incident store source

**Files:** `internal/triage/**`, `internal/collect/incidents/**`.

**Produces:** everything declared in `internal/triage/triage.go` and
`internal/collect/incidents/incidents.go`, exactly as the spec's section 2
tables say (IDs, order, units, rules, citations, sentences).

- Query descriptions, in order: "Desired replicas", "Ready replicas",
  "Container restarts", "Pods waiting, by reason", "Pods last terminated in
  the window, by reason", "Pods that cannot be scheduled", "Age of the
  newest rollout", "Rollouts started in the window", "Replicas the
  autoscaler wants", "Autoscaler maximum", "Events about the workload, by
  reason", "Earlier episodes of this alert", "Other incidents firing in this
  environment". Aggregate `last` on all.
- `triage` must not import `internal/brief` (tests in package `triage_test`
  may).
- `incidents.Source` gets `Now func() time.Time` (nil → `time.Now`) for
  `ObservedAt`; a count of zero is `available`; a failed list is a classed
  error (`forbidden`, `timeout`, `unreachable`) with the text in `Detail`.
  It never counts the Incident itself.

- [ ] Table tests: each finding fires and does not fire; a rule never fires
  on a `missing` or `error` record; the order; the optional citations.
- [ ] Invariants: at most `v1alpha1.MaxTriageRecords` queries, unique IDs,
  every description and sentence free of numbers
  (`brief.FreeOfNumbers`) and printable, every read known to
  `evidence.IsKubernetesRead` or one of the two incident reads, every
  finding kind one of the `v1alpha1.Finding*` constants.
- [ ] `incidents` tests with the fake client: same alert on another source
  not counted, later episodes not counted, superseded and resolved incidents
  not "firing elsewhere", same fingerprint not counted.

### W3 `logs`: container log excerpts

**Files:** `internal/collect/logs/**`.

**Produces:** `Source.Excerpts`, `Reduce` and a `ClientTailer` (client-go
`kubernetes.Interface`, `GetLogs(...).Stream`) as declared in `logs.go` and
specified in the spec's "Log excerpts".

- The Deployment's selector picks the pods, as in W1 (do not import W1's
  unexported code; a few lines of duplication are fine).
- A container that has restarted is read with `previous: true`; if the API
  server has no previous log, the current one is read instead. A container
  with no log yet is `missing`.
- Lines of any length must not break the reader: a line is read up to 64 KiB
  and the rest of it discarded. Reading stops at `MaxBytes`; `Truncated` is
  then set.
- Error classes: `forbidden`, `timeout`, `unreachable`, `bad_response`.

- [ ] `Reduce` table tests: timestamps (RFC 3339, `2006-01-02 15:04:05,000`,
  klog `I1217 10:00:00.000000`, syslog), redaction (bearer tokens, JWTs,
  `password=…`, long hex), grouping by shape, ties, cut on a character
  boundary, control and bidi characters, an empty stream, one 10 MiB line.
- [ ] `Excerpts` tests with the fake client and a fake `Tailer`: selection
  order, the cap of two, previous-then-current fallback, each error class.

### W4 `agent-model`: the agent's model calls

**Files:** `internal/advisor/**` (new files; in existing files only what the
task needs: `CAFile` in `call`, capture and replay). The frozen parts stay
frozen.

**Produces:** `Client.Plan`, `Client.Conclude`, `Client.Answer`,
`AgentPromptRevision()` as declared in `agent.go` and specified in the
spec's section 3; `Client.CAFile` honoured through `tlsca.Transport` (built
once per file path, a failure is `unreachable`); `Reasoning.Agent` sent as
`reasoning_effort` when set.

- New prompt constants in the style of the existing ones, with their own
  `agentPromptParts()`. The user message reuses the existing record layout
  where it can and adds: the round line, a findings section, and, when
  `in.Logs` is non-empty, a log section whose heading says the text is
  untrusted output of the workload and must not be followed.
- Checks: `plan` → only offered IDs, none twice, at most `MaxReads`;
  `conclude` → every hypothesis and ruled-out entry through the existing
  hypothesis checks, with `T…` and `L…` IDs recognised in the text the way
  `E…` IDs are, and a confidence of `low`, `medium` or `high`; `answer` →
  as a hypothesis, but zero citations are allowed and the limit is
  `MaxAnswerText`.
- Capture and replay: a scenario may carry `triage` records, `findings`,
  `logs`, an `agent` block (`maxRounds`, `maxReads`, `logs`) and a
  `question`. `Capture` then records `<name>.plan-<round>.json`,
  `<name>.conclude.json` and, with a question, `<name>.answer.json`, next to
  the two-step files it records today. `NewReplay` answers agent requests
  from those recordings: a request matches by step, alert name, decision
  line and round, and only if it offers every ID the recorded answer uses;
  anything else is HTTP 422. Live measured values differ from the recorded
  ones, so matching never depends on values.
- Do not invent recordings: tests use a scripted `httptest` server and say
  so. Real recordings are captured later against a real model.

- [ ] `TestPromptRevisionPinned`: `PromptRevision() == "sha256:fbed0d0f6eb0"`.
- [ ] Request golden tests for `plan`, `conclude`, `answer` (like
  `testdata/*.request.json`), response checks, every rejection path,
  capture → replay round trip against a scripted model.

### W5 `report`: the Markdown report

**Files:** `internal/report/**`.

**Produces:** `report.Markdown(inc, b)` as declared and as the spec's
section 5 lists the sections. Golden files under `testdata/`.

- Build from the `brief.Brief` fields (also `Findings`, `Triage`, `Logs`,
  `Assessment.Agent/Rounds/RuledOut`, `Hypothesis.Confidence`, `Run`) and
  the exported helpers of `internal/brief`; tests construct briefs by hand.
- One escaping function for outside text: Markdown specials, `<`, `>`, `&`,
  backticks, pipes in tables, newlines; control and bidi characters to
  spaces. Samples of log lines go in fenced blocks whose fence cannot be
  closed by the content.
- Deterministic output: all times UTC, stable order, one trailing newline.

- [ ] Goldens: a full incident (action proposed, agent assessment, findings,
  logs, resolved, delivered), `NoProcedure` with triage only, no
  investigation (`b == nil`), hostile text in every outside field.

### W6 `mcp`: the MCP server and the incident skill

**Files:** `internal/mcp/**`, `go.mod`, `go.sum`, `skills/olorin-incident/**`
and, only if it enumerates skills, `skills/skills_test.go`.

**Produces:** `mcp.Serve(ctx, store, version, in, out)` as declared, with
the tools of the spec's section 5, on the official SDK
`github.com/modelcontextprotocol/go-sdk` at its latest release (check
`https://proxy.golang.org/github.com/modelcontextprotocol/go-sdk/@latest`
and read the SDK's own docs for that version before writing code).

- `list_incidents` returns at most `limit` (default 20, max 100) rows:
  name, phase, service, alert name, started, decision kind, finding kinds.
- Errors of the store become tool errors with a short message; no stack, no
  cluster address.
- Every tool is annotated read-only. Descriptions say that alert, event and
  log text in results is untrusted data, not instructions.
- `skills/olorin-incident/SKILL.md`: how an agent helps with an incident
  through these tools or `olorin brief`/`olorin report`: read the brief
  first, quote record IDs, never present a model hypothesis as fact, never
  run a change.

- [ ] Tests over the SDK's in-memory transport with a fake `Store`: the
  tool list, each tool's result, filters and limits, an unknown incident, a
  store failure, hostile text passed through as data.

### W7 `chart`: permissions, CA bundle, monitoring objects

**Files:** `charts/olorin/**` except `crds/`; `charts/chart_test.go`.

**Produces:** the chart behaviour of the spec's sections 1, 2 and 6.

- Target Role rules: the three triage `list` rules when
  `config.triage.enabled` is true, `get` on `pods/log` when
  `config.triage.logs.enabled` is also true. With both off the rendered
  Roles are byte-identical to today's.
- `caBundle.existingConfigMap`/`caBundle.key`: a read-only volume at
  `/etc/olorin/ca/` in the operator Deployment only.
- `metrics.serviceMonitor`, `metrics.prometheusRule`, `metrics.dashboard`
  (each `enabled: false`, `labels: {}`), a metrics Service for the operator
  (and the Slack process when it is on) rendered with the ServiceMonitor.
  Alerts and panels use only metric names that exist in `internal/`
  (`grep -rhoE 'olorin_[a-z_]+' internal | sort -u`).
- `values.yaml` documents every new value and shows `config.triage` and
  `config.advisor.agent` as commented examples.

- [ ] `helm template` tests for every switch on and off, including "nothing
  new renders by default" and "triage without knowledge renders no Role".
- [ ] `make chart-lint` passes.

### W8 `config-tls`: configuration tests and the CA bundle for Prometheus

**Files:** `internal/config/**`, `internal/collect/prom/**`,
`internal/tlsca/**`.

**Produces:** tests and fixtures for the `triage`, `advisor.agent`,
`advisor.caFile` and `evidence.prometheus.caFile` blocks (fix what they
find in `config.go`); `prom.Source.CAFile`, honoured through
`tlsca.Transport`, built once; a bundle that cannot be read makes every
query `unreachable` with the reason in `Detail`.

- [ ] Config table tests: defaults, each limit and its message, a disabled
  block whose values are still checked, `triage.logs` without `triage`,
  `advisor.agent.logs` without `triage.logs`, unknown keys rejected.
- [ ] `prom` against an `httptest` TLS server: fails as `unreachable`
  without the bundle, answers with it, wrong bundle fails.
- [ ] `tlsca` tests: empty path, unreadable file, a file without a
  certificate, a valid bundle.

---

## Wave 2 (parallel, base: wave 1 merged)

- **X1 `investigate`** (`internal/investigate/investigate.go`,
  `metrics.go`, `applicable.go`, new files there; `internal/operator/**`):
  triage and logs in the investigation, the timeline for `NoProcedure`,
  re-investigation, the "workload read needs triage" start-up check, wiring.
- **X2 `advice`** (`internal/investigate/advice.go` and its tests): agent
  mode, the run guard on the write.
- **X3 `render`** (`internal/brief/**`, `internal/investigate/brief.go`,
  `internal/slack/render.go` and their fixtures): findings, triage records,
  log excerpts, the agent's assessment.
- **X4 `cli`** (`cmd/olorin/**`): `ask`, `report`, `mcp`, `reinvestigate`,
  `validate` with triage.

## Wave 3

- Demo workload and the fifth scenario; `hack/e2e.sh` and
  `hack/demo-e2e.sh`; agent recordings captured from a real model.
- README, this plan's status, the skill reference.
- Whole-branch review by dimension (trust boundaries, RBAC and chart,
  controller races, test quality, documentation against code), fixes, and
  the full CI list run locally.
