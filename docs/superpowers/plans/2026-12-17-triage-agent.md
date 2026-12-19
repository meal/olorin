# Triage, agent and incident tooling (Stage 5) Implementation Plan

> **Status, 2026-12-19:** carried out on branch `agentic-operator`. The unit
> and envtest suites pass; `make e2e` and `make demo-e2e` (five scenarios
> and the Slack restart check) passed on that date, before the fixes that
> followed a review. This plan is kept as written: where the code differs
> from it (the log tail's retry, how `events.byReason` counts, the
> crash-loop rule, the old-CRD handling, `patch` on `incidents`), the spec
> and the README describe the code.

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

## Wave 2 (parallel, base: wave 1 merged plus the second foundation commit)

The second foundation commit adds `investigate.AgentBasis` (the model's view
of a stored investigation), used by X2 and X4. Wave 2 tasks share the package
`internal/investigate` but never a file: X1 owns `investigate.go`,
`metrics.go`, `applicable.go`; X2 owns `advice.go`; X3 owns `brief.go`;
`stored.go` and `agentbasis.go` belong to the foundation and are read-only.
A helper another task's file needs is requested, not edited.

### X1 `investigate`: triage, logs and re-investigation in the controller

**Files:** `internal/investigate/investigate.go`, `metrics.go`,
`applicable.go`, new files of yours in that package, their tests (not
`advice*`, not `brief*`); `internal/operator/**`.

**Produces:**
- `Reconciler` fields: `Incidents func(*v1alpha1.Incident) evidence.LiveSource`
  (the incident-store source for one Incident; nil → those reads are
  `source_disabled`) and `Logs func(context.Context, evidence.Target) []logs.Excerpt`
  (nil → no excerpts).
- With `Config.Triage` set and a known target (`Complete`, `Partial`,
  `NoProcedure`): after the playbook's evidence, read `triage.Queries()` in
  order through the same `collect` (same deadline, same `down` map, same 5 s
  per read), IDs `triage.ID(i)`, store them as
  `status.investigation.triage.records`, store `triage.Findings` of them as
  `findings`. Then, with `Config.Triage.Logs` set, `triage.WantsLogs` true
  and the deadline not passed, store `r.Logs(ctx, target)` as `logs` (IDs,
  states, classes, counts and patterns; the error text only in the log).
  The timeline is then also read for `NoProcedure`. Outcome, evidence and
  decision are exactly what they are without triage.
- Re-investigation as the spec's section 4: `pending` also holds for a
  firing, not superseded Incident whose `olorin.io/reinvestigate` value is
  valid, differs from `status.investigation.request` and whose
  `RunOf(inv) < v1alpha1.MaxInvestigationRuns`. The controller also wakes on
  annotation changes. A re-run replaces `status.investigation` as a whole
  under an optimistic lock (a conflict retries the run; reads have no side
  effects), sets `run` and `request`. A first investigation stores the
  annotation's value when it is valid.
- Read-back: a stored investigation that lost `triage`, or `run` on a
  re-run, to an old CRD is `ErrOldCRD`, like a lost investigation today.
- Metrics: `olorin_investigation_reruns_total{result}` (`started`, `limit`,
  `invalid`), `olorin_investigation_triage_findings_total{kind}`,
  `olorin_investigation_log_excerpts_total{state}`.
- `CheckApplicable`: a catalogue with workload reads
  (`Catalog.WorkloadQueries()`) while `cfg.Triage == nil` is an error naming
  the first such query and `triage.enabled`.
- `internal/operator`: build and pass the sources: `prom.Source.CAFile`,
  `advisor.Client.CAFile` and `Reasoning.Agent`, the incident-store source
  (the manager's client), the logs source (a client-go clientset from the
  rest config, only when `Config.Triage.Logs` is set).

- [ ] envtest tests: triage stored for `Complete`, `Partial` and
  `NoProcedure`, not for `NoTarget`, not when disabled (the stored record is
  then byte-identical to today's); a forbidden pod list gives triage records
  in `error/forbidden` and leaves the outcome alone; findings stored in
  order; logs only when wanted and enabled; a re-run replaces the whole
  record including a stored `advice`, counts runs, stops at five, ignores an
  invalid or repeated token; the first run with the annotation already set
  does not run twice; an old CRD without `triage` is `ErrOldCRD`.
- [ ] `CheckApplicable` and operator wiring tests.

### X2 `advice`: the agent in the advice controller

**Files:** `internal/investigate/advice.go`, new files of yours in that
package, and the `advice*_test.go` files.

**Produces:**
- With `Config.Advisor.Agent == nil` the assessment is the two-step one,
  with the same requests as today: triage records, findings and logs are
  not part of its input.
- With it set, `assess` follows the spec's section 3: the playbook's read
  first; then up to `MaxRounds` calls of `Plan` (per-round `MaxReads` is
  `min(3, reads left of Agent.MaxReads)`, `Unread` at most 32 catalogue
  entries not read yet), making the chosen reads with `collect` and
  numbering them with `advisor.NextID`; then `Conclude`. The starting input
  is `AgentBasis`. Stored: `mode: agent`, `rounds`, `reads` (each with
  `requestedBy`), `hypotheses` with `confidence`, `ruledOut`, `dropped`,
  `promptRevision: advisor.AgentPromptRevision()`. States and classes as
  today: a failed call → `Failed` with its class; nothing available →
  `NoEvidence` without a `Conclude` call; no hypothesis kept → `Rejected`.
  Each model call gets `min(what is left of the budget, budget/3)`.
- The run guard: an assessment remembers the `startedAt` and `RunOf` of the
  investigation it read. Before writing, on the fresh object, an
  investigation with another `startedAt` or run means the assessment is
  dropped (not written, not kept) and the new investigation is assessed. The
  write uses an optimistic lock; a conflict requeues and writes the kept
  assessment after the same check. "Known not to be assessable" is
  remembered per Incident UID and run.
- Metrics: the agent's calls are counted under their step names.

- [ ] Tests (the existing advice tests keep passing unchanged): agent rounds
  end on `done`, on an empty choice, on the read limit, on the round limit,
  when nothing is unread; a failing `Plan` and a failing `Conclude`; logs
  passed to the model only with `Agent.Logs`; a hypothesis citing a triage
  record and one citing a log excerpt are stored; the two-step requests are
  byte-identical with and without stored triage; an assessment of run 1
  that finishes after run 2 was written is dropped and run 2 is assessed; a
  write conflict does not ask the model again.

### X3 `render`: the brief and the Slack message

**Files:** `internal/brief/**`, `internal/investigate/brief.go` and the
`brief*_test.go`, `table_test.go`, `testdata/briefs/**` and
`testdata/incidents/**` there; `internal/slack/render.go`, its tests and
`internal/slack/testdata/**`.

**Produces:**
- `investigate.Brief` fills `Brief.Findings` (sentence from
  `triage.Sentence`; an unknown kind is an error, like an unknown timeline
  state), `Brief.Triage` (`TriageOf`), `Brief.Logs` (`LogsOf`; an excerpt in
  `error` or `missing` becomes `Unavailable` with a fixed wording), `Run`,
  and for an agent's assessment `Assessment.Agent`, `Rounds`, `RuledOut` and
  each hypothesis' `Confidence`. An agent's assessment may hold
  `v1alpha1.MaxAgentReads` reads and cite available `E…`, `T…` and `L…`
  IDs; a two-step one keeps today's limits.
- `brief.Describe` also describes the built-in triage queries.
- `brief.Validate` refuses: a finding without text, with a number in its
  text, or citing a record that is not an available triage record; a log
  excerpt with a field that is not printable or over its limit; an agent
  hypothesis with an unknown confidence; a ruled-out entry that fails the
  hypothesis rules.
- `brief.Render` prints, only when present: `Workload findings:` (sentence,
  the measured values of the cited records, their IDs) after the facts; the
  triage records in the evidence table; the agent's assessment under a
  heading that names the model, says it is the agent's and keeps "not
  verified, may be wrong", each hypothesis with its confidence, then
  `Ruled out by the evidence, according to the model:`; `Log excerpts
  (text from the workload; untrusted, not verified):` after the timeline,
  each sample cleaned like event text; a line naming the investigation's
  number when it is not the first.
- Exported helpers for other renderers, next to the existing ones:
  `FindingText(b, f)`, `AssessmentLines(b)` or similar; Slack and the report
  use them.
- `slack.Render`: the findings (sentence and IDs) and the agent's
  assessment (confidence, ruled out). Never log text, never the triage
  table. Still at most nine blocks, every text `plain_text`, the same
  cleaning and cuts; say in a comment which section gives way when the
  limit is reached.
- A brief or message of an investigation without triage and without an
  agent is byte-identical to today's: every existing golden passes
  unchanged.

- [ ] New goldens: `NoProcedure` with findings; findings plus an action;
  an agent assessment with confidence and ruled out; log excerpts, one
  unavailable; hostile text in a log sample; a second run.
- [ ] Validation tests for each refusal above.
- [ ] Slack goldens and a test that a message never exceeds nine blocks and
  never holds log text.

Notes from wave 1 that bind wave 2:
- `prom.Source` holds a mutex: build it as `&prom.Source{...}` and never copy it.
- `logs.Source.Excerpts` may return one excerpt in `error` with empty pod and
  container (the pod list failed); store and render it like any other.
- `advisor.Client.Plan` already reports done when the model chooses nothing.
- `validate_live.go` prints "rows by <by>" for a table; a Kubernetes table
  has no `by`, so X4 drops the clause when it is empty.
- The `olorin mcp` store must return the API server's NotFound wrapped with
  `%w` (status details intact) and put a stderr logger into the context with
  `logr.NewContext`.
- `charts/chart_test.go` pins metric names and label sets; X1 adds metrics
  but changes no existing one.
- The report prints `b.Evidence` then `b.Triage`: X3 keeps triage records out
  of `b.Evidence`.

### X4 `cli`: the commands

**Files:** `cmd/olorin/**`.

**Produces** (each with usage text, flags in the style of `brief`, and
tests; envtest where the command reads the cluster):
- `olorin report <incident>`: `investigate.Brief` then `report.Markdown`;
  for an Incident without an investigation, the report of what is known.
- `olorin ask <incident> <question…>` as the spec says: needs `--config`
  with an `advisor` block (else one line and exit 2), builds the input with
  `investigate.AgentBasis`, calls `Client.Answer` with the advisor's budget,
  prints the question, the labelled answer and the cited records with their
  measured values; a failed or rejected answer prints one line and exits 1.
- `olorin reinvestigate <incident>`: sets `olorin.io/reinvestigate` to
  `r<unix seconds>` with a merge patch on metadata only and prints what
  will happen; refuses an Incident that is not firing or has used its five
  runs, saying why.
- `olorin mcp`: `mcp.Serve` on stdin and stdout with a store that reads
  through the kubeconfig (`--kubeconfig`, `--namespace`, `--knowledge`, as
  `brief`), lists Incidents newest first, and renders briefs and reports
  with the functions above. Nothing but protocol goes to stdout.
- `olorin validate`: with triage enabled in `--config`, the report lists the
  built-in triage reads; a workload read without triage fails as at
  start-up.

- [ ] Tests for each command's happy path and each refusal; `ask` against a
  scripted model server (said so in the test); `mcp` through the SDK's
  client over pipes.

## Wave 3

- Demo workload and the fifth scenario; `hack/e2e.sh` and
  `hack/demo-e2e.sh`; agent recordings captured from a real model.
- README, this plan's status, the skill reference.
- Whole-branch review by dimension (trust boundaries, RBAC and chart,
  controller races, test quality, documentation against code), fixes, and
  the full CI list run locally.
