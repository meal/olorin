# Advisor: a model that chooses reads and explains (Stage 3) — design

Status: implemented.

## Intent

After Stage 2 the operator measures a fixed list of things, evaluates a
playbook and stops. When the playbook does not reach an action its decision is
"read X next" — and nobody performs that read. When no playbook matches,
nothing is measured at all.

This stage adds an optional model, the Advisor. It looks at what was measured,
chooses a small number of further reads from the same query catalogue, and
writes a short assessment that cites the evidence it rests on. The operator
performs the reads and checks everything the model returns. A missing, slow or
wrong model costs nothing: the brief is the one Stage 2 already produces.

## Goals

- The model chooses reads only by catalogue ID; the operator runs them with
  the existing sources, limits and permissions.
- The model's text is stored and shown only if every reference resolves to an
  available evidence record and it contains no number that is not a cited
  measurement.
- The rule-based brief is available as soon as it is today; the assessment is
  added afterwards.
- One adapter works with any server that speaks the OpenAI chat-completions
  API with a JSON-schema response format (Ollama, llama.cpp, vLLM, hosted).
- The demo and CI run without a model server and without an account anywhere.

## Non-goals (later stages)

- The model suggesting or choosing an action. Actions come from playbooks
  only; this is revisited together with approvals.
- Sending event text or logs to the model.
- A filter that would make it safe to send evidence to an external provider.
  The endpoint is assumed private; the README says so.
- A command comparing models on replays; streaming; retries; more than one
  round of reads.

## Anti-goals

- A model failure delaying, changing or removing the rule-based brief.
- Model text presented as fact, or indistinguishable from what was measured.
- Query text, addresses or credentials derived from model output.
- A CI that needs a GPU, or tests that pass against a fake that never saw a
  real model.

## What a real model does (measured 2026-12-04)

Ollama 0.40.19, Qwen3.8 27B (Q4), through `/v1/chat/completions` with
`response_format: {type: json_schema, strict: true}`, temperature 0, one
synthetic incident shaped like the demo's scenario B.

| Step | `reasoning_effort` | Wall time | Completion tokens |
|---|---|---|---|
| choose reads | `none` | 2 s | 79 |
| choose reads | `low` | 15 s | 697 |
| hypotheses | `low` | 21 s | 815 |
| hypotheses | `medium` | 37 s | 1,765 |
| hypotheses | `high` | 58 s | 2,765 |
| both in one call | default | 65 s | 3,010 |

- The schema was honoured in every call: IDs came only from the `enum`s.
- Two identical requests gave identical answers.
- **The model's choice of reads is not dependable.** Offered twelve catalogue
  entries (the demo's plus plausible decoys) and a limit of two, for the
  pool-exhaustion case it chose "slow query rate" and "CPU throttled" with
  reasoning off (1 s), and "slow query rate" and "pool connections by client"
  at `low` (12 s). Both are defensible; only one includes the read the
  playbook names. So the playbook's read is performed by the operator, not
  left to the model (see "Reads").
- Given the table of connections by client, it named the right cause first at
  every reasoning level.
- Asked for a free-text reason, it once wrote "100% busy", a number that is in
  no evidence record. Told not to write digits, it did not. The operator
  checks regardless.
- Reasoning dominates latency, so its level is a setting per step.
- `reasoning_effort` sent to a model without a thinking mode (Gemma 3 12B) is
  rejected with HTTP 400. The field is therefore omitted unless configured.
- A model that had been unloaded answered in under 5 s instead of 1 s. A load
  from a cold disk will take longer; it comes out of the budget.

## Approaches

1. **Two steps of fixed shape (chosen).** Step one returns up to N catalogue
   IDs. The operator reads them. Step two returns up to three hypotheses, each
   with evidence references. Both answers are forced into a schema whose
   `enum`s are built for that incident. Predictable, easy to bound, identical
   on every backend.
2. **A free tool-calling loop.** More flexible; harder to bound in time and
   calls, and tool calling differs between servers and models.
3. **One call, no further reads.** Simplest, but the model then chooses
   nothing, which was the point.

The user chose 1, and chose that the model only reads and explains.

## Design

### Table evidence

The read the demo playbook points at (`database.pool_connections_by_client`)
returns one series per client, which today is the error `multiple_series`.

- A catalogue entry may set `shape: table` with `by: <label name>`
  (Prometheus source only). Default shape is `scalar`, unchanged.
- The source reduces each series with the entry's aggregate and freshness
  rule, exactly as a scalar; series that end up `missing` are left out. Each
  remaining series becomes a row `{label, value}` where `label` is the value
  of the `by` label, cleaned like event text and cut to 63 bytes.
- At most 10 rows are kept, largest value first; `truncated: true` records
  that more existed. A series without the `by` label, or two series with the
  same label value, is the error `bad_response`. No rows at all is `missing`.
- A table is never a playbook condition, impact or baseline: knowledge loading
  rejects a playbook that references one in `evidence` or `conditions`. It may
  be named as a condition's `otherwise.query`, as today.
- Status: `EvidenceRecord` gains `rows []{label, value}` (max 10) and
  `truncated`. A record has either `value` or `rows`.
- Brief: a table fact prints as `<description>: <label> <value>, … <unit>`;
  the number rule treats every row value as a citable measurement of that
  record.

### Configuration

```yaml
advisor:
  url: http://model.internal:11434/v1   # base URL of an OpenAI-compatible API
  model: qwen-27b                       # passed through as the request's model
  tokenFile: /etc/olorin/tokens/advisor  # optional bearer token
  budget: 90s                           # whole assessment; default 90s, 10s–300s
  reasoning:                            # sent as reasoning_effort; omitted when unset
    reads: low
    hypotheses: medium
```

`reasoning` has no default: a server rejects the field for a model that
cannot think, and the operator does not know the model. The README says that
a thinking model left at its own default may not fit the budget (the measured
one needed about 65 s for less work) and recommends the values above.

Without `advisor` the operator behaves exactly as in Stage 2. The URL is
validated like the Prometheus one (http or https, no user info, query or
fragment) and redirects are never followed. The Advisor needs knowledge; an
`advisor` block without `--knowledge` is a start-up error.

### When an assessment runs

A third controller, `advice`, handles an Incident when all hold: an Advisor is
configured; `status.investigation` exists; its outcome is `Complete`,
`Partial` or `NoProcedure` (so a target is known); `status.investigation.advice`
is absent; the incident is still `Firing`. The target of its reads is taken
from configuration, as for the investigation; a stored target that does not
match the configured one, or a stored window that is missing, inverted,
longer than an hour or ends in the future, is refused: nothing is read and
the model is not asked.

It runs once per episode. Whatever happens, it writes
`status.investigation.advice` with a state. It patches only that field.
At most 2 assessments run at once (a model server is usually one GPU).

The model is never called twice for one episode by one operator process: the
finished result is kept in memory, keyed by incident and episode, until its
write succeeds, and a retry repeats only the write. With an old CRD the field
is dropped on write; this is detected by the read-back Stage 2 already uses
and reported with the same message, and the in-memory result stops a re-run.
After an operator restart an episode without stored advice is assessed again.

**Stage 2 change.** An investigation with a known target now stores its
window and catalogue revision even when no playbook matched (today
`NoProcedure` returns before they are set), so that the Advisor's reads have
a window and `olorin brief` can show them.

### The two steps

Both requests: `temperature: 0`, `stream: false`, a system message with fixed
text, a user message built only from stored status and the catalogue, and a
`response_format` JSON schema. The request never contains event text, label
values other than table row labels, or anything from the alert except the
alert name, service and environment, cleaned to printable characters.

**The playbook's read.** When the stored decision is "read X next" and X has
not been read, the operator reads X first, before any model call. This does
not depend on the model and happens even if the model is unreachable. It
counts against neither the model's read limit nor, in practice, the budget
(one query, 5 s limit). The decision itself is not re-evaluated in this stage:
the brief still says which condition failed and shows X's result beside it.

**Step one — choose reads.** The model is given the stored decision in one
fixed-format line (kind and ID only), the evidence so far (ID,
description, state, value and unit, or error class), including the playbook's
read, and the catalogue entries not yet read for this incident (ID and
description, at most 32, in catalogue order). The schema allows `reads`: an
array of those IDs, at most 2 — at most 4 when no playbook matched, since
nothing has been measured yet — and no other field. An empty list is valid.
Step one is skipped when no unread entry remains.

**Reads.** The operator collects each chosen query with the existing sources,
over the investigation's stored window, with the existing per-query timeout
and per-source short-circuit. New records continue the investigation's ID
numbering. A read that fails is stored with its error class like any other.

**Step two — hypotheses.** The model is given all evidence including the new
records, and the playbook's hypothesis if a playbook matched. The schema
allows `hypotheses`: 1 to 3 objects `{text (≤ 300 characters), evidence
(1 or more IDs from an enum of the *available* records)}`. Step two is skipped,
and the state is `NoEvidence`, when no record is available.

### Checking the answer

The operator trusts nothing the server enforced. For each answer it checks:
the body is at most 64 KiB and is JSON of the expected shape; every read ID is
one it offered; every evidence ID is an available record; hypothesis text is
printable, at most 300 characters, and contains no standalone number at all
(`brief.Numbers` finds none; "p95" is a name, not a number). This is stricter
than the renderer's rule for playbook text, which allows a cited value:
measured values are often 0, 1 or 2, so "a cited value is allowed" would let
most invented small numbers through. The prompt tells the model to refer to
evidence by ID instead. One exception: before the number check, exact
occurrences of row labels of the table records that hypothesis cites are
removed, so a client called `worker-2` can be named. The renderer applies the
same exception to table facts and to assessment text. A hypothesis that fails
is dropped and counted. If
none survives, the state is `Rejected`.

### Time

The budget (default 90 s) covers both calls and the model's reads. Step one
gets at most a third of it, so that choosing reads cannot use up the time for
explaining; step two gets what is left. The reads keep their own 5 s limit.
Any failure of either call ends the assessment with state `Failed` and the
call's error class; there is no retry and no fallback from step one to step
two. Every read already made — the playbook's and the model's — is kept.

### `status.investigation.advice`

```yaml
advice:
  state: Complete        # Complete | Rejected | NoEvidence | Failed
  errorClass: ""         # Failed only: unreachable | timeout | bad_response | forbidden
  model: qwen-27b        # as configured
  promptRevision: sha256:…   # hash of the two system prompts and schema templates
  startedAt: …
  completedAt: …
  reads:                 # extra EvidenceRecords (0–5), each with
                         # requestedBy: playbook | model
    - {id: E9, requestedBy: playbook, queryID: database.pool_connections_by_client, state: available,
       rows: [{label: reporting, value: "19"}, {label: worker, value: "1"}], unit: connections}
  hypotheses:            # 0–3
    - text: The reporting client holds most pool connections, so workers wait for one.
      evidence: [E8, E9, E7]
  dropped: 0             # hypotheses that failed the checks
```

Error text from the server is logged, never stored. Token usage and durations
are metrics, not status.

### The brief

`olorin brief` gains, after the rule-based hypothesis:

```
Model assessment (qwen-27b; not verified, may be wrong):
- The reporting client holds most pool connections, so workers wait for one. [E8, E9, E7]
```

or `Model assessment: not available (timeout).`, or nothing when no Advisor
ran. Records the model asked for appear among the facts and the evidence list
like any other, marked `read because the playbook asked` or `requested by
the model`. When the playbook's read failed and no model answered, the brief
looks as it does today plus that one failed record. The next step and the
proposed change are unchanged by the assessment in every case.

The stored assessment gets the same treatment as the stored decision: the
command re-checks references and the no-number rule. Unlike a bad decision,
a bad assessment does not suppress the brief: the rule-based brief prints,
with `Model assessment: withheld (the stored record failed its checks).`
For `NoProcedure` the brief now lists the records the model asked for and
the assessment under the existing "no procedure" text. A catalogue or
playbook revision mismatch alone withholds nothing extra: the assessment
cites stored records, not current knowledge. But a stored advice read whose
query is no longer in the loaded catalogue withholds the assessment and its
reads.

### Adapter

`internal/advisor`: plain `net/http`, one `POST {url}/chat/completions` per
step, bearer token re-read per call, response capped at 64 KiB of message
content (1 MiB of body), no redirects. HTTP 401/403 → `forbidden`; other
non-2xx, bad JSON, an empty choice or `finish_reason` other than `stop` →
`bad_response`; connection errors → `unreachable`; deadline → `timeout`.
A reasoning field in the response is ignored and never stored.

### Chart

`advisor` values map to the configuration; the token is an existing Secret
key, mounted like the source tokens. No new permissions: the Advisor talks
only to the configured URL.

### Demo, CI and recordings

- `testdata/advisor/` holds unedited request/response pairs captured from a
  real model server for the demo's scenarios (the capture command is in the
  repository; the server's address is not).
- The demo binary gains a fifth role, `advisor-replay`: an HTTP server that
  answers `/chat/completions` from those recordings, choosing by step, by the
  decision line and by which IDs the request's schema offers (scenarios A and
  B offer the same IDs and differ in the decision). The live request's
  measured values differ slightly from the recorded one's; the answer is
  still a real model's answer to the same situation and passes the same
  checks. It refuses a request it has
  no recording for. Each recording stores the `promptRevision` it was made
  with; a test fails when that differs from the current one, so a prompt edit
  cannot leave the recordings behind unnoticed.
- The demo catalogue gains two or three further entries its metrics can
  answer, so that step one has something to choose from.
- `make demo-e2e` installs the operator with the Advisor pointed at that
  role, marks `database.pool_connections_by_client` as a table in the demo
  catalogue, and asserts for scenario B: advice `Complete`, the model's read
  is `database.pool_connections_by_client` and `available` with a row labelled
  `reporting`, at least one hypothesis cites that record, and the decision is
  what it was without the Advisor. Scenario C (Prometheus down) asserts the
  assessment did not invent evidence: every cited record is available.
- Scenario A (scale-up) has its own recordings and asserts: advice
  `Complete`, no playbook read, every cited record available, the action
  unchanged.
- Recordings are captured by the author during the build, from a private
  server, with a host-side command (`go run ./cmd/demo advisor-capture`)
  that builds its requests with the operator's own prompt code from stored
  investigation fixtures. Re-capturing after a prompt change needs any
  OpenAI-compatible server.
- In scenario B the read of `database.pool_connections_by_client` is asserted
  as `requestedBy: playbook`; a variant with the replay server stopped asserts
  the read still happens and the advice is `Failed`.
- `ADVISOR_URL=… ADVISOR_MODEL=… make demo-e2e` runs the same scenarios
  against a real server; then only structure is asserted, never text. The
  address must be reachable from inside the kind node (an IP address, not a
  name only the host can resolve).

### Versions

Ollama 0.40.19 (measured against), OpenAI chat-completions with
`response_format.json_schema`; no new Go modules.

## Tests

- Catalogue: `shape`/`by` validation; playbooks referencing a table rejected.
- Prometheus source: table from the captured multi-series response; duplicate
  and missing labels; more than 10 rows; all rows stale.
- Adapter against an HTTP server replaying the recordings: both steps; each
  error class; a hanging server; oversized body; redirect; token header.
- Checks: unknown read ID, unknown or unavailable evidence ID, any standalone
  number (including a cited value), control characters, over-long text, zero
  surviving hypotheses — each constructed and labelled as such,
  since a compliant server cannot produce them.
- Advice controller against a real API server: runs once; not without an
  Advisor; skips `NoTarget`, resolved and already-advised incidents; the
  playbook's read is made with the model unreachable, and not twice; budget
  exhaustion in each step; `NoProcedure` with four reads; concurrent
  lifecycle, investigation and advice writers keep each other's fields; an old
  CRD is reported.
- `olorin brief`: goldens with an assessment, with `not available`, with a
  table; tampered assessments refused.
- `make replay` output identical; `make demo-e2e` as above.

## Size and delivery

One plan, roughly seven tasks: table evidence; configuration and chart;
adapter and recordings; checks; advice controller and status; brief; demo and
acceptance run.

Scope verdict: about right. Table evidence is the one piece that is not
strictly "the model", but without it the model's most useful read is an error.
Left out to avoid over-building: action suggestions, a tool loop, event text,
retries, model comparison.

## Calls made by the author, not yet confirmed by the user

1. Up to 4 model reads when no playbook matched (2 otherwise).
2. No event text and no logs go to the model in this stage.
3. The alert name, service and environment do go to the model (cleaned).
4. One attempt per episode; a failed assessment is not retried.
5. At most 2 assessments at once; budget configurable 10 s–300 s.
6. CI and the default demo use recorded answers of a real model through a
   replay server; a live model is opt-in.
7. The assessment never changes the next step or the proposed change.
8. Reasoning levels are not sent unless configured; the README recommends
   `low` (reads) and `medium` (hypotheses) for thinking models.
9. The operator always performs the read the playbook points at; the model's
   reads come on top. The playbook is not re-evaluated with the new record.
10. Model text may contain no standalone number at all.
11. Budget 90 s by default (the user asked for 90 s instead of 60 s); step
    one gets at most a third.
12. A bad stored assessment is withheld; the rule-based brief still prints.
13. The model is not called again when only the status write failed.
14. `NoProcedure` investigations store a window and catalogue revision.
15. Row labels of cited tables are exempt from the no-number rule.
16. A table record's observation time is the latest among its rows; the
    64 KiB cap is on message content.

## Left to the builder

Prompt wording (kept in one file, hashed into `promptRevision`); package
layout within `internal/advisor`; metric names; exact brief wording; how the
replay server matches a request to a recording.
