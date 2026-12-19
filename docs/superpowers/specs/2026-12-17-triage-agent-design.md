# Triage, an investigating agent and incident tooling (Stage 5) — design

Status: implemented on branch `agentic-operator`; unit and envtest suites pass. On 2026-12-19 the cluster runs (`make e2e`, and `make demo-e2e` with all five scenarios and the Slack restart check) passed on the code as it was before the fixes that followed a review; those fixes are covered by the unit and envtest suites. Where the code differs from this document, the README describes the code.

## Intent

After Stage 4 Olorin is useful only where someone has written a playbook. An
alert without one gets `NoProcedure` and an empty brief; the model, where
configured, picks a few catalogue reads once and explains. The on-call
engineer still opens `kubectl` to learn that the pods are crash-looping, that
a rollout went out ten minutes ago, or that this alert fired three times this
week. And an investigation happens once: a Prometheus that was down at alert
time leaves the brief partial for good.

This stage makes Olorin useful from the first alert and gives the model room
to investigate, without giving up any of the earlier promises:

1. **Triage.** On every investigation the operator reads the state of the
   target workload itself (pods, rollout history, autoscaler, event reasons,
   its own incident history) and states what it found from a fixed
   vocabulary. No playbook, no model.
2. **Log excerpts** (opt-in). When triage shows trouble, the operator reads
   the tail of the affected containers' logs and keeps a few line patterns.
3. **Agent** (opt-in). The model investigates in several rounds: it chooses
   reads, sees the results, chooses again, then explains with a confidence
   and says what the evidence rules out. `olorin ask` puts a person's
   question to the model over a stored incident.
4. **Re-investigation on request**, **`olorin report`** (a Markdown incident
   report), **`olorin mcp`** (incidents for Claude Code, Codex and other MCP
   clients), and the chart pieces a real installation needs: a CA bundle for
   https sources, ServiceMonitor, PrometheusRule and a dashboard.

## Goals

- An incident with no playbook still gets a brief that says something true
  and useful about the workload, every number traceable to a stored record.
- Everything new is off by default and additive: an installation that changes
  nothing behaves as 0.3.0, with the same permissions but for one verb. The
  operator's Role in its own namespace also allows `patch` on `incidents`,
  whatever is switched on: `olorin reinvestigate`, run in the operator pod,
  sets its annotation with a merge patch. It allows no write that `update`
  did not.
- The model still only chooses among IDs the operator offers. Nothing it
  returns becomes a query, an address, a credential or a resource name.
- New permissions are exact verbs in the service namespaces, rendered only
  when the feature that needs them is on. Still no ClusterRole.
- CRD changes are optional fields and one raised limit (`advice.reads` takes
  13 items, not 5); an old CRD is detected as today: by reading back what
  was stored, by a dry run before a stored investigation or a mode-less
  agent's assessment is replaced, and, for an agent's assessment with more
  than 5 reads, by the API server's refusal that names `advice.reads`.
- The demo and CI run without a model server, GPU or account. Model answers
  used in tests are unedited recordings of a real model.

## Non-goals (later stages)

- Executing anything. A proposed change stays a line in a brief. Approvals,
  buttons and Socket Mode stay for the action stage.
- Free PromQL, free `kubectl`, or any tool whose arguments are model text.
- Loki, traces, node-level reads (they need a ClusterRole).
- Configuration through CRDs; a web UI; more than one Slack channel.
- A filter that makes it safe to send evidence to an outside provider. The
  model endpoint is still assumed private.
- Automatic re-investigation on a timer.

## Anti-goals

- A triage, log or model failure delaying, changing or removing the
  rule-based brief or the playbook's decision.
- Log text or event text treated as instructions, shown as fact, or sent to
  Slack.
- A number in a brief that no stored record carries.
- Changing the two-step assessment's prompts: `PromptRevision` and the
  committed recordings must stay valid byte for byte.
- Hand-written "recordings". A scripted server is called scripted.

## Evidence IDs

| Prefix | What | Where stored |
|---|---|---|
| `E…` | playbook evidence, then the reads made for the assessment | `status.investigation.evidence`, `.advice.reads` |
| `T…` | triage records, in the fixed order of `triage.Queries()` | `status.investigation.triage.records` |
| `L…` | log excerpts (`L1`, `L2`) | `status.investigation.triage.logs` |

A hypothesis may cite available `E…` and `T…` records and, when the model was
shown logs, available `L…` excerpts.

## 1. Workload reads (Kubernetes source)

The catalogue's `read` gains the values in `internal/evidence/reads.go`
(their exact meaning is in the comments there):

- scalars: `pods.total`, `pods.ready`, `pods.notReady`, `pods.pending`,
  `pods.unschedulable`, `pods.restarts`, `pods.crashLooping`,
  `pods.imagePullFailing`, `pods.oomKilled`, `rollout.ageSeconds`,
  `rollout.revisionsInWindow`, `hpa.currentReplicas`, `hpa.desiredReplicas`,
  `hpa.maxReplicas`;
- tables (`shape: table`, no `by`): `pods.waitingByReason`,
  `pods.terminatedByReason`, `pods.restartsByPod`, `events.byReason`.

Rules:

- The pods of a target are the pods in the configured namespace matched by
  the Deployment's `spec.selector`, phase neither `Succeeded` nor `Failed`.
  The Deployment is read first; without it every workload read is `missing`.
- A table row label is cleaned with `evidence.CleanLabel`; a label that
  cannot be made valid is skipped. A table keeps the `evidence.MaxRows`
  largest rows (ties: label order) and sets `Truncated` when more existed. A
  table without rows is `missing`.
- `ObservedAt` is the time of the read. The aggregate does not apply.
- The crash-loop rule. A container counts as waiting in `CrashLoopBackOff`
  when the kubelet says so, and also while it is in the kubelet's restart
  back-off without being named so yet: the pod is not being deleted, the
  container is terminated now, has been restarted before and will be
  started again (restart policy `Always`, or `OnFailure` after a non-zero
  exit; an init container only after a non-zero exit). The kubelet writes
  the waiting status only late in the back-off, so a read that waited for
  it would find a crash loop only by luck. `pods.crashLooping` and the
  `CrashLoopBackOff` row of `pods.waitingByReason` follow this rule, each
  pod counted once; the termination is still counted by
  `pods.terminatedByReason`.
- `events.byReason` counts the events about the target in the window, the
  ones the timeline is built from. An event whose first occurrence (the
  earliest of `eventTime`, `firstTimestamp`, `lastTimestamp` and
  `series.lastObservedTime` that is set) lies in the window counts with its
  series count, else its count, else one; an event first seen before the
  window counts once, since its count is of all its occurrences.
- Lists are paged (200 per page, at most 10 pages); more is an error of class
  `bad_response` (never a silently wrong count).
- `CheckLive` accepts the new reads; a table read needs `shape: table` and
  rejects `by`; a scalar read rejects `shape: table`. Shape `table` stays
  refused for any other Kubernetes read.
- A catalogue that uses a workload read (`evidence.IsWorkloadRead`) while
  triage is disabled stops the operator at start-up and fails
  `olorin validate`, naming the query: the chart grants those reads only with
  triage.
- Permissions (chart, per service namespace, only when
  `config.triage.enabled`): `list` on `pods`, `list` on `apps/replicasets`,
  `list` on `autoscaling/horizontalpodautoscalers`. `get` on
  `apps/deployments` and `list` on `events` stay as they are.

## 2. Triage

Configuration:

```yaml
triage:
  enabled: true
  logs:                 # optional
    enabled: true
    tailLines: 200      # 10–1000, default 200
```

With `triage.enabled`, every investigation with a known target (outcomes
`Complete`, `Partial` and `NoProcedure`) also reads the built-in set, after
the playbook's evidence and the event timeline (the events are listed
before triage's reads and the logs, so that those cannot use up the
deadline before them) and inside the same 30 s deadline, with the same
per-source "down" rule and 5 s per read:

| ID | Query ID | Source / read | Unit |
|---|---|---|---|
| T1 | `triage.replicas_desired` | kubernetes `deployment.desiredReplicas` | replicas |
| T2 | `triage.replicas_ready` | kubernetes `deployment.readyReplicas` | replicas |
| T3 | `triage.pods_restarts` | kubernetes `pods.restarts` | restarts |
| T4 | `triage.pods_waiting` | kubernetes `pods.waitingByReason` (table) | pods |
| T5 | `triage.pods_terminated` | kubernetes `pods.terminatedByReason` (table) | pods |
| T6 | `triage.pods_unschedulable` | kubernetes `pods.unschedulable` | pods |
| T7 | `triage.rollout_age` | kubernetes `rollout.ageSeconds` | s |
| T8 | `triage.rollout_revisions` | kubernetes `rollout.revisionsInWindow` | revisions |
| T9 | `triage.hpa_desired` | kubernetes `hpa.desiredReplicas` | replicas |
| T10 | `triage.hpa_max` | kubernetes `hpa.maxReplicas` | replicas |
| T11 | `triage.events` | kubernetes `events.byReason` (table) | events |
| T12 | `triage.earlier_episodes` | olorin `incidents.earlierEpisodes` | episodes |
| T13 | `triage.firing_elsewhere` | olorin `incidents.firingElsewhere` | incidents |

Findings, by fixed rules over available records, stored in this order:

| Kind | Rule | Cites | Sentence |
|---|---|---|---|
| `CrashLoop` | T4 has a row `CrashLoopBackOff` | T4, and T3 when available | Containers are restarting in a crash loop. |
| `ImagePull` | T4 has a row `ErrImagePull`, `ImagePullBackOff`, `InvalidImageName` or `ErrImageNeverPull` | T4 | Pods cannot pull their image. |
| `OOMKilled` | T5 has a row `OOMKilled` | T5 | Containers were killed for running out of memory. |
| `Unschedulable` | T6 > 0 | T6 | Pods cannot be scheduled onto a node. |
| `ReplicasNotReady` | T2 < T1 | T1, T2 | Fewer replicas are ready than desired. |
| `RolloutInWindow` | T8 > 0 | T8, and T7 when available | A rollout started during the evidence window. |
| `AutoscalerAtMax` | T9 ≥ T10 | T9, T10 | The autoscaler is at its maximum. |
| `Recurring` | T12 > 0 | T12 | This alert has fired for this service before. |
| `ConcurrentIncidents` | T13 > 0 | T13 | Other incidents are firing in the same cluster and environment. |

- Triage never changes `outcome`, `evidence` or `decision`. A triage record
  in `error` or `missing` is stored as such and is not listed as the
  playbook's missing evidence.
- With triage enabled the event timeline is read whenever the target is
  known, also for `NoProcedure`.
- `incidents.earlierEpisodes`: stored Incidents in the operator's namespace
  with the same `spec.source`, `spec.alertName` and `spec.service` whose
  `spec.startsAt` is earlier. `incidents.firingElsewhere`: other Incidents
  with the same `spec.cluster` and `spec.environment`, `spec.state` firing,
  not superseded, and another fingerprint.
- The brief prints findings under `Workload findings:` with their record IDs
  and the measured values from the records; Slack shows the finding
  sentences with IDs. The triage records are listed in the evidence table.

### Log excerpts

With `triage.logs.enabled` (permission: `get` on `pods/log` in the service
namespaces, rendered only then), and only when the triage records show
trouble (`T3 > 0`, or `T2 < T1`), the operator reads at most two containers,
the most restarted first (ties: pod name, container name). Of each it reads
the log of the last instance that ended: the previous instance while the
container has restarted and runs or waits, the current one while it is
terminated or has never restarted. Where the API server has no previous
log, or the kubelet answers in its place that it cannot retrieve it, the
current log is read instead; the kubelet's own "unable to retrieve
container logs" line is never kept as a log, the excerpt is then `missing`.
Per container at most `tailLines` lines and 256 KiB, 5 s for all its reads.
The kubelet sends a tail from its oldest line on and stops at the byte
limit, so a tail larger than 256 KiB is asked for again with half as many
lines until it fits or is one line: the newest lines are kept and the
excerpt is marked truncated. A read that fails on the way makes the excerpt
an error; a halved read that holds only blank lines keeps what the larger
read showed.

Reduction (`logs.Reduce`):

1. each line: invalid UTF-8 removed, non-printable characters to spaces, a
   leading timestamp dropped, trimmed; an empty line is skipped;
2. redaction, best effort, to `[redacted]`: the value of an `Authorization`
   header and the token after `bearer`; the value after `password=`,
   `token=` and `secret=` (also as the end of a longer key, and as a quoted
   key with a colon; case-insensitive); the password of a URL up to the last
   `@` before the next `/` or space (one that holds a `/` is not
   recognised); any run of 24 or more characters from `[A-Za-z0-9+/=_-]`
   that holds both a letter and a digit;
3. the line's shape is the line with every run of digits, and every hex or
   UUID-like token, replaced by `#`;
4. lines are grouped by shape; the five largest groups are kept (ties: the
   group seen last first), each with its count and its newest line cut to
   200 bytes on a character boundary.

Log text is untrusted and may hold personal data or secrets the redaction
misses. It is stored in the Incident, printed by `olorin brief` and
`olorin report` under a heading that says it is unverified, never sent to
Slack, and sent to the model only with `advisor.agent.logs: true`. "Never
sent to Slack" covers the excerpts and verbatim runs of them: a text of the
agent that repeats five or more consecutive words of a stored log sample
(`advisor.EchoWords`; words are runs of letters compared without case,
digits and punctuation separate them) is dropped before it is stored, and a
stored agent's assessment that holds one is withheld from the brief and
from Slack. A shorter phrase or a paraphrase can still appear in the
model's text under the unverified label when the model is shown logs.

## 3. Agent

```yaml
advisor:
  url: …
  model: …
  caFile: /etc/olorin/ca/ca.crt   # optional, also for evidence.prometheus
  agent:
    enabled: true
    maxRounds: 3     # 1–6
    maxReads: 6      # 1–12, in total
    logs: false      # show the model the log excerpts; needs triage.logs
    reasoning: low   # reasoning_effort of the agent's calls
```

With `advisor.agent.enabled` the advice controller assesses with the agent
instead of the two steps:

1. The playbook's read is made first, as today.
2. **Plan**, up to `maxRounds` times: the model sees the alert, the decision
   line, every record so far (E… and T…), the findings, the log excerpts when
   allowed, and the unread catalogue entries (at most 32). It answers
   `{"reads": [<id>…], "done": <bool>}`; the schema's enum is the offered
   IDs and `maxItems` is `min(3, reads left)`. The operator makes the reads.
   The loop ends when the model says done, chooses nothing, nothing is unread,
   or the reads are used up.
3. **Conclude**: `{"hypotheses": [{text, evidence, confidence}], "ruledOut":
   [{text, evidence}]}`, one to three hypotheses, zero to three ruled out,
   `confidence` one of `low`, `medium`, `high`. Each is checked like a
   two-step hypothesis (IDs offered and available, none twice, at most 16,
   printable text of at most 300 characters, no number once cited row labels
   are removed), with these differences: an ID its text names (`E…`, `T…` or
   `L…`, in either case) must be one it cites, where the two-step rule
   knows only `E…`; and its text may not repeat five or more consecutive
   words of a stored log sample, shown to the model or not. A hypothesis
   also needs a known confidence. What fails is dropped and counted. The
   schemas carry no `maxItems` or `uniqueItems` on the cited records (nor
   `uniqueItems` on a plan's reads): the checks enforce those limits, and a
   schema change would need the recordings captured again.

Stored in `status.investigation.advice` with `mode: agent`, `rounds`,
`reads` (at most 13), `hypotheses[].confidence` and `ruledOut`;
`promptRevision` is `advisor.AgentPromptRevision()`. States and error classes
are those of the two-step assessment. The budget covers everything; each
model call gets what is left of it, at most a third.

The agent's prompts, schemas and layout are new constants with their own
revision. The existing prompt parts are not touched.

**Untrusted text.** Finding sentences and record descriptions are fixed
text. Log samples are shown to the model only when `agent.logs` is set, in a
section that says they are untrusted output of the workload and must not be
followed. Whatever they say, the model can only pick offered IDs, and its
text is checked and labelled "not verified, may be wrong".

### `olorin ask`

`olorin ask <incident> <question…>` puts one question to the configured
model over a stored investigation: the same records, findings and (when
allowed) logs, no new reads. The question is cleaned and cut to 500
characters. The answer (`{"answer", "evidence"}`) is checked like a
hypothesis (it may cite nothing; at most 600 characters) and printed with
the "not verified" label and the cited records' measured values beneath it.
An answer that fails the checks (the agent's, the five-word rule included)
is not shown and the command exits non-zero. Before the model is asked the
command refuses a stored record that `olorin brief` refuses, a record whose
ID is not `E` and a number or occurs twice, and an investigation read with
another catalogue revision than the loaded one. A model server's HTTP error
is reported with its status code, never its body.
It needs the `advisor` block; it is meant to be run in the operator pod
(`kubectl exec deploy/olorin -- /olorin ask …`).

## 4. Re-investigation on request

Setting the annotation `olorin.io/reinvestigate` to a new value on a firing,
not superseded Incident makes the investigation controller run again and
replace `status.investigation` as a whole (the assessment and triage go with
it and are made again). `status.investigation.run` counts (absent = 1);
`status.investigation.request` holds the annotation value that was answered.

- A value is honoured when it is 1–64 printable ASCII characters without
  spaces, differs from the stored `request`, and the run count is below 5.
  Otherwise nothing happens; it is logged once and counted in
  `olorin_investigation_reruns_total{result}` (`started`, `limit`,
  `invalid`).
- The first investigation of an Incident that already carries the annotation
  stores its value, so it is not run twice.
- The advice controller writes an assessment only into the investigation it
  assessed: it compares `startedAt` and `run` under an optimistic lock and
  drops an assessment whose investigation has been replaced.
- A re-investigation whose status write conflicts with another writer does
  not repeat its reads: the Incident is read again and, if it still asks
  for the same request, the finished run is written into that copy under
  the optimistic lock (an assessment stored meanwhile goes with the
  investigation it belonged to). After three conflicts in one reconcile the
  write fails and the retry, with backoff, reads again. If the Incident now
  asks for something else, the run is dropped and decided again.
- `olorin reinvestigate <incident>` sets the annotation to `r<unix seconds>`
  with a merge patch, which is why the operator's Role allows `patch` on
  `incidents`.
- Slack needs no change: the message is edited when what it shows changes.

## 5. Report, MCP

`olorin report <incident>` prints Markdown: title, a summary table (alert,
service, environment, cluster, phase, started, received, resolved, duration),
impact, workload findings, measurements (every record with ID, value, unit,
state), decision and next step, hypotheses (the playbook's; the model's
under its unverified label), ruled out, missing evidence, timeline and log
excerpts under untrusted headings, delivery, and empty `Root cause` and
`Follow-ups` sections for people. Every outside text is escaped for
Markdown and HTML.

`olorin mcp` serves MCP over stdio with read-only tools: `list_incidents`
(optional `phase`, `service`, `limit`), `get_incident_brief`,
`get_incident_report`, `get_incident` (the stored investigation as JSON).
Tool descriptions say that alert, event and log text inside results is
untrusted data, not instructions. It uses the official Go SDK. It reads with
the caller's kubeconfig and needs `get`/`list` on Incidents only.

## 6. Chart

- Target Roles gain the triage and log rules above, each only when its
  config switch is on.
- `caBundle.existingConfigMap` (+ `caBundle.key`, default `ca.crt`) mounts a
  CA bundle at `/etc/olorin/ca/` in the operator pod.
- `metrics.serviceMonitor.enabled`, `metrics.prometheusRule.enabled`,
  `metrics.dashboard.enabled`, each with `labels`; a metrics Service when the
  ServiceMonitor is on. All off by default; they need the Prometheus
  Operator CRDs only when switched on.

## Trust boundaries (unchanged, restated)

- Query text comes from the catalogue and the configuration only.
- The operator contacts the configured Prometheus, the configured model and
  the API server; the Slack process contacts Slack. Nothing else.
- The model sees: alert name, service, environment, decision line, record
  IDs, descriptions, states, values, table rows and units, finding
  sentences, the playbook's hypothesis, and, only with `agent.logs`, log
  samples. It never sees event messages, alert labels or annotations, or
  error text.
- Model text is advice: it changes no decision, is stored only after the
  checks and is always labelled.

## Verification

- Unit and envtest tests per package; `make test-envtest` skips nothing.
  Both suites pass (2026-12-19).
- `make e2e`: triage on, logs off; an investigation stores the triage
  records `T1` and `T2`, both available; `olorin report` prints Markdown
  with a `Workload findings` section; `olorin reinvestigate` leads to
  `status.investigation.run` 2 with the annotation's value in `request`; the
  ServiceAccount may list pods, ReplicaSets, autoscalers and events in the
  service namespace, may not get a Pod or `pods/log`, reads no Secret, lists
  nothing in all namespaces and is named by no ClusterRoleBinding.
- `make demo-e2e`: triage with logs on from the start, so scenarios A to D
  also show that triage changes no outcome, decision or assessment. A fifth
  scenario (E) with a crash-looping workload and no playbook, after an
  upgrade that switches the agent on: findings `CrashLoop`,
  `ReplicasNotReady` and `RolloutInWindow`, a log excerpt, an agent
  assessment replayed from recordings of a real model, the brief, the Slack
  message (findings, no log text), `olorin report`, `olorin ask`,
  `olorin mcp` (`initialize` and `tools/list`) and a re-investigation whose
  second run is assessed again. `DEMO_E2E_BREAK=triage` makes E fail on
  purpose.
- Agent recordings are captured from a real model with
  `cmd/demo advisor-capture --agent-only` and committed unedited: Qwen3.8
  27B, reasoning `low`, for the scenario file `e-crashloop.json`.
- Both cluster runs above passed on 2026-12-19 (`make demo-e2e`: all five
  scenarios and the Slack restart check), on the code before the fixes that
  followed a review; those fixes are covered by the unit and envtest
  suites.
- Not done: the monitoring objects are checked by rendering only, and the
  agent is recorded for one situation, in which the model chose no further
  read.
