# Olorin

Olorin is an open-source Kubernetes operator for incident handling: after an
alert, the on-call engineer gets one brief with the service impact, the
measurements behind it, the right procedure and a single next step. Every
number in a brief points to the evidence it came from.

![Terminal recording of the demo: one alert, four episodes, the next step of two of them, the facts of a brief with their evidence records, and the model assessment](docs/demo.gif)

The recording shows real commands against the [demo](#demo) in a kind cluster;
`make demo-video` records it again (it needs what `make demo-e2e` needs, and
[vhs](https://github.com/charmbracelet/vhs)).

## Status

**Stage 3: live investigation with an optional model assessment.** Olorin
runs in a cluster as an operator. It receives Grafana webhooks and keeps one
`Incident` object per alert episode, with a phase that follows the alert from
firing to resolved. Given a
query catalogue and playbooks (the *knowledge*), it also investigates each
firing incident once: it reads a fixed set of measurements from Prometheus and
from the Kubernetes API, decides the next step with the playbook, and stores
the result in `status.investigation`. `olorin brief <incident>` prints the brief
of a stored investigation. Nothing is ever executed: a proposed change is only
a line in a brief. The replay below still works from recorded, fully synthetic
incidents, and the [demo](#demo) runs the same alert against a live workload and
a real Prometheus inside kind. Optionally, a language model you run adds an
[assessment](#model-assessment-optional) to each investigation: further reads
and hypotheses that cite the evidence, never a change to the decision. The
Slack thread and the supervised staging action come in later stages.

## Try the replay

Requires Go 1.27.4 or newer. No cluster, GPU, Slack account or API key. The
first `make replay` downloads one Go module; the replay itself uses no
network. The first `make test` also downloads the operator's Go dependencies.

```sh
make replay   # print the briefs for both scenarios
make test     # run the test suite (no cluster binaries, no Docker)
```

Replay a single scenario with `go run ./cmd/replay worker-capacity`.

## Tests

- `make test` runs the tests that need nothing else. Tests that need an API
  server skip with a message naming `make test-envtest`.
- `make test-envtest` runs everything, skipping nothing. It needs `helm` (the
  chart tests use it) and stops with a message if it is missing. First use
  downloads the envtest API server binaries (kube-apiserver and etcd for
  Kubernetes 1.37.0) and the Go modules.
- `make e2e` builds the image (`olorin:dev`), creates a throw-away kind
  cluster, installs the chart with the test knowledge and a one-replica
  `demo-worker` Deployment in a namespace `staging-demo`, posts captured
  Grafana payloads, restarts the pod and checks the Incidents. It also checks
  the first incident's investigation (outcome `Partial`, because no Prometheus
  is configured; ready replicas measured; no change proposed), runs
  `olorin brief` in the operator pod and checks what the ServiceAccount may
  read. It needs Docker, `helm`, `kubectl`, `curl` and
  `go`, and downloads kind (through `go run`), a kind node image and the
  `registry.k8s.io/pause` image. It uses its own cluster and its own
  temporary kubeconfig, never `~/.kube/config`, and deletes the cluster when
  it ends, also on failure; if that delete fails it prints a warning with the
  command that deletes it, and keeps the kubeconfig that command needs.
- `make demo-e2e` is the acceptance run of the [demo](#demo). It needs what
  `make e2e` needs, and `jq`.
- CI (`.github/workflows/ci.yml`) runs formatting, vet, lint, a check that
  generated files are current, `make chart-lint`, `make test-envtest`,
  `make replay`, `make e2e` and `make demo-e2e` on every push to `main` and
  every pull request.

## Install

The chart is in `charts/olorin`. Its default image tag is the chart's
`appVersion`, and no image is published yet, so a local install builds the
image, loads it into the cluster and sets the tag:

```sh
make image                                  # builds olorin:dev
kind load docker-image olorin:dev           # or your cluster's equivalent
kubectl create namespace olorin-system
kubectl -n olorin-system create secret generic olorin-tokens \
  --from-literal=grafana-example="$(openssl rand -hex 24)"
helm install olorin charts/olorin --namespace olorin-system \
  --set tokens.existingSecret=olorin-tokens \
  --set image.repository=olorin --set image.tag=dev --set image.pullPolicy=Never
```

The chart never creates the token Secret. It holds one key per source; the key
is the file name in the source's `tokenFile` (see `charts/olorin/values.yaml`,
which also holds the source configuration: cluster, environment, the allowed
services, each with its namespace, and the label keys to store; see
[Configuration](#configuration)). The operator needs only namespaced
permissions: a Role for `Incident`s, leases and events in its own namespace,
one small Role per service namespace when investigations are enabled (see
[Investigations](#investigations)), and no ClusterRole.

In Grafana, add a contact point of type **Webhook**:

- URL: `http://<service>.<namespace>.svc:8080/v1/webhooks/grafana/<source>`,
  for example `http://olorin.olorin-system.svc:8080/v1/webhooks/grafana/grafana-example`.
- Authorization header: scheme `Bearer`, credentials the token from the Secret.
- **Max alerts: 0** (no limit). With a limit, Grafana sends only the first N
  alerts of a group and drops the rest, including their resolutions, so those
  incidents would stay `Firing` forever. Olorin logs and counts such
  deliveries but has nothing to attach them to.

With knowledge set (see [Investigations](#investigations)), every namespace
named in `config.sources[].services[].namespace` must exist before
`helm install`: the chart creates a Role and a RoleBinding in each, and Helm
does not create the namespace. Without knowledge nothing is investigated, the
chart renders nothing in those namespaces, and they need not exist.

Inspect the result with `kubectl -n olorin-system get incidents`. The
`Decision` column shows the next step of a stored investigation.

The CRD ships in the chart's `crds/` directory. Helm installs it on the first
`helm install` but never upgrades or deletes it: after an upgrade that changes
the CRD, apply it yourself with
`kubectl apply --server-side -f charts/olorin/crds/`. **This release changes
the CRD** (it adds `status.investigation`): apply it before upgrading the
chart. With the old CRD the API server silently drops every investigation;
the operator reads each write back, and when the investigation is missing it
logs an error naming that command and retries. `helm uninstall` leaves
the CRD and every `Incident` in place; to remove them as well, run
`kubectl delete crd incidents.olorin.meal.github.io`, which deletes all
`Incident` objects with it.

## Configuration

The operator reads one YAML file; the chart builds it from `config` in
`charts/olorin/values.yaml`. Unknown fields are rejected and every error names
the file and the field.

```yaml
retention: 168h
maxOpenIncidents: 500
sources:
  - name: grafana-example
    type: grafana
    tokenFile: /etc/olorin/tokens/grafana-example
    cluster: example
    environment: staging
    serviceLabel: service
    services:
      - name: example-service
        namespace: example
        deployment: example-service   # optional, defaults to name
    storedLabels: [alertname, service]
evidence:                              # optional
  prometheus:
    url: http://prometheus.monitoring:9090
    tokenFile: /etc/olorin/tokens/prometheus   # optional
```

**Breaking change:** a source's `services` used to be a list of names
(`services: [example-service]`). It is now a list of objects, each with the
service `name`, the `namespace` it runs in and, optionally, the `deployment`
name. An old-style file is refused at start-up with an error naming
`sources[N].services`. Rewrite each entry as `{name: ..., namespace: ...}`.

The service name, namespace and deployment are later substituted as plain text
into metric queries, so they are restricted when the file is loaded: `namespace`
and `deployment` must be DNS labels (lowercase letters, digits and `-`, at most
63 characters) and `name` must match `^[A-Za-z0-9]([A-Za-z0-9_.-]{0,61}[A-Za-z0-9])?$`.
Quotes, braces and whitespace are rejected. A service name appears once per
source.

`evidence.prometheus.url` must be an `http` or `https` URL with a host and no
user info, query string or fragment. `tokenFile` is an optional bearer token;
with the chart, put it under `/etc/olorin/tokens/` like the source tokens.
Without an `evidence` block no Prometheus address is configured: every
Prometheus query is then recorded as an error of class `source_disabled`. The
operator contacts only this address, never one taken from an alert.

## Investigations

The investigation controller starts only when the operator gets a knowledge
directory (`--knowledge <dir>` or `$OLORIN_KNOWLEDGE`). Without it the operator
behaves as in Stage 1 and writes no `status.investigation`.

### Knowledge

The directory holds `queries.yaml` (the catalogue) and `playbooks/*.yaml`. It is
read once at start. With the chart, set the files' text as values; they are
written to a ConfigMap unchanged and mounted read-only at
`/etc/olorin/knowledge`. Use `--set-file` so no byte changes, including the last
newline; revisions are hashes of the file bytes, and a changed file restarts the
pod:

```sh
helm install olorin charts/olorin --namespace olorin-system \
  --set tokens.existingSecret=olorin-tokens \
  --set-file knowledge.queries=my-knowledge/queries.yaml \
  --set-file 'knowledge.playbooks.my-playbook\.yaml=my-knowledge/playbooks/my-playbook.yaml'
```

`knowledge.playbooks` maps a file name (dots escaped in `--set-file`) to its
text. Both values empty (the default) means no investigations. Setting
`knowledge.playbooks` without `knowledge.queries` fails `helm template` with a
message naming `knowledge.queries`. The files in
`examples/demo/knowledge/` are the replay's and also carry the fields a live
catalogue needs (`source`, and `expr` or `read`), so they load as live
knowledge; `internal/investigate/testdata/knowledge/` is a second complete
example.

Each catalogue entry has:

| Field | Meaning |
| --- | --- |
| `id`, `description`, `unit` | Identity, text for the brief, unit of the value. `description` is required. |
| `aggregate` | `first`, `last`, `min`, `max` or `avg` over the window. |
| `source` | `prometheus` or `kubernetes` (required for a live catalogue). |
| `expr` | The PromQL text (Prometheus entries). |
| `read` | One of `deployment.readyReplicas`, `deployment.desiredReplicas`, `deployment.updatedReplicas`, `deployment.unavailableReplicas` (Kubernetes entries). |
| `maxAge` | How old the newest point may be; default `2m`. |

`expr` may use exactly `{{namespace}}`, `{{service}}` and `{{deployment}}`,
replaced as plain text with the values from the configuration (validated there,
see above). Any other `{{...}}`, and any `{{` or `}}` that is not part of one of
the three (such as `{{pod}` or `{{namespace}}}`), fails loading. Query text is built from the
catalogue and the configuration only; nothing from an alert enters a query. A
catalogue query must not turn absence into zero (no `or vector(0)`): a metric
without a value must show as missing.

Knowledge text that a brief prints is checked when the knowledge is loaded,
so a brief never fails on it during an incident. A catalogue `description`, a
playbook's `impact.statement`, its `hypothesis` and every
`conditions[].otherwise.hypothesis` may hold no standalone number (a brief
prints numbers only from measurements; digits inside a word, as in `p95`, are
fine), and no printed knowledge text (also IDs, units, the action's `id`,
`type` and `target`, and `verify`) may contain a non-printable character. The
error names the file and the field.

A playbook applies when its `match` (`alert` and `service`) fits the incident.
A playbook whose action target is not the configured
`<namespace>/<deployment>` of the incident's service is not applied (outcome
`NoProcedure`, counted as `target_mismatch`): evidence is never collected from
one workload to justify a change to another.

What knowledge and configuration alone decide is checked at start-up, and the
operator refuses to start, naming the playbook file, when:

- two playbooks match the same alert and service (none of them would ever
  apply), or
- a playbook's action target is the configured target of none of the services
  named like its `match.service`, in any source (it could never apply).

When two sources configure the same service name with different targets (for
example staging and production), the playbook applies only to incidents from
the source whose target it names; start-up logs one line for each other
source, and those incidents get `NoProcedure` at run time. A playbook whose
service no source configures is allowed. Start-up logs how many playbooks were
loaded.

### What the operator reads, and where

- **Prometheus**: `query_range` at the configured address, one query at a time.
  The window ends when the investigation starts and begins at the later of
  15 minutes before the alert started and one hour before the end, both in
  whole seconds; the step is the larger of 15 s and window / 60. The start sent
  to Prometheus is moved forward by less than one step so that the window is a
  whole number of steps: Prometheus evaluates at start, start + step, …, so the
  last evaluation falls exactly at the window's end. A result must be exactly
  one series.
  A response larger than 1 MiB is a `bad_response` error.
- **Kubernetes**: the target Deployment (`get`) and the events of the target's
  namespace (`list`), in the namespace of the service named in the
  configuration. The operator's cache stays limited to its own namespace; these
  reads go straight to the API server. The chart renders, for every distinct
  service namespace, a Role and RoleBinding (to the operator's ServiceAccount)
  that allow exactly `get` on `apps/deployments` and `list` on `events`, and
  nothing else. There is no ClusterRole.
- **Timeline**: the newest 10 events about the Deployment, or about the
  ReplicaSets and Pods named `<deployment>-...`, inside the window. An event
  is dated at the latest time it carries (`eventTime`, `lastTimestamp`,
  `series.lastObservedTime`, `firstTimestamp`), so a recurring event shows
  when it last happened. Type,
  reason, object and message are stored cleaned (control characters become
  spaces, invalid UTF-8 is removed) and cut (message 256 bytes). Event text is
  untrusted; the brief prints it under a heading that says it is not verified
  against evidence. The event list is read 200 at a time and at most 2,000
  events per namespace; if more remain, the timeline holds what was found among
  those and the cut is counted in `olorin_investigation_event_list_truncations_total`.
  A failed list leaves the timeline empty and is counted in
  `olorin_investigation_event_list_failures_total`; the investigation still
  completes. When the run's deadline has passed before the events are read,
  they are not read at all (and no failure is counted). `timelineState`
  records which of these happened, and the brief says so under its timeline
  heading: an unreadable timeline is never shown as "none".

### Running an investigation

An Incident is investigated once, when it is firing, not superseded and has no
`status.investigation`. At most 4 investigations run at once and each has a 30 s
deadline; the queries of one run go one after another. Each query has 5 s, taken
from what is left of the run's deadline. After a source answers `unreachable` or
`timeout` once, its remaining queries in that investigation are not sent, so one
dead source cannot use up the time of the others. A query that is answering when
the deadline passes is recorded as `timeout`; queries not sent, for either
reason, are recorded as `not_attempted`.
Only `status.investigation` is written, once, at the end; the lifecycle
controller keeps writing the rest of the status. A failed write is retried with
backoff. An incident that resolves while it is investigated still gets the
result, which describes the system at alert time.

`status.investigation` holds:

- `outcome`: `Complete` (every evidence record available), `Partial`, `NoProcedure`
  (no playbook applies) or `NoTarget` (the service is no longer in the
  configuration), with `startedAt`, `completedAt`, `window` and `target`.
- `playbook` (ID, version, revision) and `catalogRevision`, the digests of the
  files used.
- `evidence`: at most 32 records `E1`, `E2`, ... in the playbook's order, each
  with `queryID`, `source`, `state` (`available`, `missing` or `error`),
  `value` (a decimal string, exactly what was measured), `unit`, `observedAt`
  and, for an error, `errorClass`: `unreachable`, `timeout`, `bad_query`,
  `multiple_series`, `bad_response`, `not_a_number`, `source_disabled`,
  `forbidden` or `not_attempted`. Error text from a source is never stored.
- `decision`: `kind` (`action`, `query` or `none`), the action or query ID, the
  playbook's hypothesis (at most 512 characters), the IDs of evidence that was
  not available and the condition that blocked an action. An action is
  proposed only when all of the playbook's evidence is available and every
  condition holds.
- `timeline`: see above, and `timelineState`: `Complete` (every event in the
  namespace was listed), `Truncated` (more than 2,000 events; the timeline
  holds those found and may be incomplete) or `Unavailable` (the list failed,
  or the deadline had passed). Set whenever evidence was read; absent for
  `NoProcedure` and `NoTarget`. A record written before this field existed
  renders as `Complete`; `olorin brief` refuses an unknown state.

A value is current only if its newest point is not older than `maxAge`; an
older series is `missing`, except for `aggregate: first`, which may be old.
A NaN or infinite value is an error of class `not_a_number`: for `first` and
`last` only when the point the value comes from is not a number (a quiet
minute earlier in the window, where a quantile over a rate is NaN, does not
matter), for `min`, `max` and `avg` when any point in the window is not.

Metrics, served with the others on the metrics address:
`olorin_investigation_investigations_total{outcome}`,
`olorin_investigation_duration_seconds`,
`olorin_investigation_evidence_records_total{source,state}`,
`olorin_investigation_event_list_failures_total`,
`olorin_investigation_event_list_truncations_total` and
`olorin_investigation_playbooks_not_applied_total{reason}` (`target_mismatch` or
`ambiguous`).

### Diagnosing evidence in `error`

A record in state `error` keeps only its class; the underlying error text is
never stored and never printed in a brief. It is in the operator's log
(`kubectl -n olorin-system logs deploy/olorin`): one line
`evidence read failed` per failed read, with `queryID`, `source`, `class` and
`detail` (the error text), and one line `event list failed`, with the error,
when the Kubernetes event list fails. The classes:

- `unreachable`: no answer: connection refused, DNS or TLS failure (an https
  Prometheus whose certificate the operator does not trust), or a token file
  that cannot be read or is empty.
- `timeout`: no answer within the query's 5 s or the run's deadline.
- `forbidden`: Prometheus answered HTTP 401 or 403 (check `tokenFile`), or
  Kubernetes refused the read (check the chart's Role in the service's
  namespace).
- `bad_query`: Prometheus answered HTTP 400 or 422; the catalogue's `expr` is
  wrong.
- `bad_response`: any other HTTP status (404 usually means a wrong `url`
  path), a redirect, a body over 1 MiB, or a body that is not a
  `query_range` matrix.
- `multiple_series`: the query returned more than one series; aggregate it.
- `not_a_number`: the value is NaN or infinite.
- `source_disabled`: no `evidence.prometheus` block is configured.
- `not_attempted`: the query was not sent, because an earlier query to the
  same source in this investigation was `unreachable` or timed out, or because
  the run's deadline had passed. Look at the first record of that source.

### `olorin brief`

```sh
kubectl -n olorin-system exec deploy/olorin -- /olorin brief <incident>
olorin brief <incident> --kubeconfig ~/.kube/config --namespace olorin-system --knowledge my-knowledge
```

In the operator pod the namespace and the knowledge path default to the
operator's own (`$POD_NAMESPACE`, `$OLORIN_KNOWLEDGE`). The command reads the
Incident (it needs `get` on `incidents`, which the operator's Role has) and the
knowledge directory, and prints the same brief the replay prints, built from the
stored evidence. The stored decision is what is printed; when the playbook and
catalogue on disk are the revisions the investigation used, the playbook is
evaluated again on the stored evidence only to cross-check that decision.
It exits non-zero, with one line, when the incident has no investigation yet or
does not exist. Text that came with the alert (alert name, service,
environment) is printed with control, line-separator and bidi characters
replaced by spaces, as event text is. A resolved incident's alert line says
when it fired and when it resolved.

- If the playbook or catalogue on disk is not the revision the investigation
  used, or the playbook is gone, the brief starts with a notice naming both
  revisions. It shows the recorded measurements and the recorded decision kind,
  IDs and hypothesis, but omits the action's details and the verification
  list: a change is never printed from a procedure other than the one that was
  evaluated.
- A stored record whose decision does not follow from its stored evidence (an
  action while evidence is missing, a missing-evidence list that names
  available evidence, and similar) is refused with an error instead of printed.

### Model assessment (optional)

With an `advisor` block in the configuration, a language model adds an
assessment to each investigation of a firing incident, once per episode,
after the rule-based investigation is stored:

- When the playbook's next step is a read, the operator makes that read
  itself first, whatever the model does.
- The model may choose up to two further catalogue queries to read (four when
  no playbook matched); the operator runs them with its own sources.
- The model then writes one to three hypotheses, each citing the available
  records it rests on. The operator checks every answer: only IDs it offered,
  only available records cited, each at most once and at most 16 of them,
  printable text of at most 300 characters, and no standalone number in the
  text once the row labels of the tables it cites are removed (so a
  hypothesis may name a row `worker-2`, but not say `3 workers` or `1_000`).
  A hypothesis that fails is dropped.

The result is stored in `status.investigation.advice` (state `Complete`,
`Rejected`, `NoEvidence` or `Failed` with an error class) and `olorin brief`
prints it after the rule-based hypothesis, as `Model assessment (<model>; not
verified, may be wrong):` or `Model assessment: not available (<class>).`

What it never does: change the decision, the next step or the proposed
change; delay or remove the rule-based brief (a model that is slow, down or
wrong leaves the brief as it was); put anything from the model's answer into
a query, an address or a credential; or see event text, alert labels and
annotations, or error details. The request holds the alert name, service and
environment, the decision line, the evidence (ID, description, state, value or
table rows and unit, or error class), the unread catalogue entries and the
playbook's hypothesis.

```yaml
advisor:
  url: http://model.internal:11434/v1    # base URL of an OpenAI-compatible API
  model: qwen-27b                        # passed through as the request's model
  tokenFile: /etc/olorin/tokens/advisor  # optional bearer token
  budget: 90s                            # whole assessment; default 90s, 10s–300s
  reasoning:                             # sent as reasoning_effort; omitted when unset
    reads: low
    hypotheses: medium
```

With the chart, set this as `config.advisor`; the token is key `advisor` of
the tokens Secret. The Advisor needs knowledge: an `advisor` block without it
stops the operator at start-up. `url` is checked like the Prometheus one, and
redirects are never followed. The server must speak `/chat/completions` with
`response_format` of type `json_schema`.

**Use a private endpoint.** Measurements from your cluster, with the names of
your service, alert and queries, are sent to this address, and nothing
filters them for an outside provider. Point it at a model server you run.

Timings measured with Ollama 0.40.19 and Qwen3.8 27B (Q4), one incident
shaped like the demo's scenario B:

| Step | `reasoning_effort` | Wall time | Completion tokens |
|---|---|---|---|
| choose reads | `none` | 2 s | 79 |
| choose reads | `low` | 15 s | 697 |
| hypotheses | `low` | 21 s | 815 |
| hypotheses | `medium` | 37 s | 1,765 |
| hypotheses | `high` | 58 s | 2,765 |
| both in one call | default | 65 s | 3,010 |

`reasoning` has no default, because a server rejects `reasoning_effort` for a
model that cannot think (HTTP 400, the assessment then fails as
`bad_response`). For a thinking model set it: left at the model's own
default, both steps may not fit the budget. `reads: low` and
`hypotheses: medium` (about 50 s in the measurement above) are recommended.
A model that has to be loaded first takes that time out of the budget.

### Known limits

- One investigation per episode, with no re-run. A source that is down at alert
  time leaves the brief partial for good.
- Prometheus writes a staleness marker when a target stops, so a series then
  simply ends. Where no marker was written (for example Prometheus itself was
  down and came back), it carries the last sample for up to its look-back
  (5 minutes by default), so a value can be that much older than its timestamp.
- After a knowledge change, older briefs omit the action's details (see
  above).
- A long-firing incident that is first seen late is investigated over the last
  hour at most.
- Freshness is judged on Prometheus's evaluation times, not on sample times.
  With a range query such as `rate(x[1m])`, or an aggregation over several
  series, a target that died keeps producing points for the length of the
  range (or for as long as other series answer), so it can stay `available`
  for the range plus `maxAge`.
- An https Prometheus whose certificate is signed by a private CA is not
  supported yet: no CA bundle can be configured, and the reads fail as
  `unreachable`.

## Incidents

One `Incident` is one alert episode: the same sender fingerprint and `startsAt`.
Cluster and environment come from the source configuration, never from the
alert. The receiver stores a delivery before it answers 200, and answers 500
when it cannot, so Grafana sends the group again. Phases, set by the
controller:

- `Firing`: the alert is firing.
- `Resolved`: a resolution was received. A resolved incident never goes back
  to firing; a new `startsAt` for the same series is a new incident.
- `Superseded`: a firing incident for which a later episode of the same series
  exists, so its own resolution was never delivered. `Superseded` is final: it
  stays even if the later episode is deleted. If the resolution does arrive
  later, the incident becomes `Resolved`.

The alert name and the stored labels (the keys listed in `storedLabels`) are
free text, so a rule named `CPU > 90%` or a label `instance=10.0.0.1:9100` is
stored as sent. A value longer than 256 bytes is cut to at most 256 bytes on a
character boundary and counted in `olorin_receiver_values_truncated_total`; the
alert is still stored. A source stores at most 16 label keys. Only the
fingerprint must be a valid Kubernetes label value, because it becomes an
object label; an alert with another fingerprint is skipped and counted. An
entry of `alerts` that is not a readable alert object is skipped (reason
`malformed`); a body that is not a JSON object with an `alerts` array is
answered 400.

There is no per-request alert cap: a request is bounded by the 1 MiB body
limit, and every valid alert of an accepted body is stored before the 200.
New firing incidents are bounded by the per-source open-incident limit; once
it refuses one in a request, the request's other new firing alerts are refused
without counting again (updates and already-resolved alerts still go through).
Skipped and cut alerts are logged one by one only for the first five of a
request, then summarised in one line per request; the counters stay exact. A
very large delivery may time out: the receiver stops at the end of the request,
answers 500 if it still can, and the delivery converges over Grafana's
re-sends, because storing is idempotent.

Each `Incident` carries the object labels `olorin.meal.github.io/source`,
`olorin.meal.github.io/fingerprint` and `olorin.meal.github.io/state`
(`firing` or `resolved`, following `spec.state`). The receiver repairs a
missing or wrong state label whenever it handles the incident, and the
open-incident count treats an incident without the label as open until its
spec says otherwise.

Resolved and superseded incidents are deleted after `retention` (default
168h). `maxOpenIncidents` limits the firing incidents per source, not across
sources; the count is exact within one process (the chart runs one replica).
At the limit a new firing incident is refused with 500 until one resolves or is
deleted; updates and incidents that arrive already resolved still go through.

Known limits:

- A firing incident whose resolution never arrives and that never re-fires
  stays `Firing`. Olorin reports when it last heard from the alert and does
  not guess.
- A late firing for an old episode that arrives after the later episode was
  already deleted by retention is recorded as `Firing`: there is no later
  episode left to supersede it.
- Removing a service from a source's `services`, or removing a source, leaves
  its firing incidents `Firing`, because their resolutions are no longer
  accepted. Delete them by hand.

`/readyz` reports ready only once the webhook listener is bound.

## The two scenarios

Both start from the **same alert**, `OldestMessageAgeHigh` for `demo-worker`,
and differ only in the measurements:

| Scenario | What the evidence shows | Next step in the brief |
| --- | --- | --- |
| `worker-capacity` | Workers are busy, the database has headroom. | Propose scaling `demo-worker` from 2 to 3 replicas (requires approval; not executed). |
| `db-saturation` | Workers wait for database connections. | Read the connection pool. No scaling proposal. |

The action is proposed only when all of the playbook's evidence is available
and every condition holds. A missing or failed measurement is reported as
such and leads to a read, never to a change. A measured value of zero, a
missing sample and a failed read are three different results. A series whose
newest sample is more than two minutes older than the evaluation time counts
as missing, and a NaN or infinite value counts as a failed read.

## Demo

The demo runs the alert of the two scenarios above against a live workload,
and the operator measures everything itself. `make demo-e2e` builds the
operator image and the demo image (`olorin-demo:dev`, from `cmd/demo`),
creates a throw-away kind cluster `olorin-demo` and runs, from
`examples/demo/manifests/`:

- in `staging-demo`: `demo-backend`, an in-memory queue and a pool of 20
  connections that stands in for a database, with metrics; `demo-worker`
  (2 replicas, 200 ms per message, one pool connection per message);
  `demo-producer` (14 messages per second: more than the two workers' 10,
  less than the 15 that three would manage, so the proposed change would
  keep up); `demo-reporting`, off by default, which holds 19 of the 20
  connections when scaled to one replica; and `demo-advisor`, which answers
  the operator's model requests with recorded answers of a real model (see
  below);
- in `demo-monitoring`: Prometheus v3.16.0, scraping the backend every 5 s.

It installs the chart with the demo knowledge (`examples/demo/knowledge/`),
`evidence.prometheus.url` pointing at that Prometheus and the Advisor
pointing at `demo-advisor` (model name `recorded`), then posts
`OldestMessageAgeHigh` for `demo-worker` four times, each a new episode
after the previous one was resolved:

| Scenario | What runs | Expected conclusion | Model assessment |
| --- | --- | --- | --- |
| A, workers are the bottleneck | Producer faster than two workers, pool idle. | Outcome `Complete`, decision `action demo.scale-worker`: the brief proposes scaling `staging-demo/demo-worker` from 2 to 3. | `Complete`, no playbook read; the brief shows the assessment and still proposes the change. |
| B, the database is the bottleneck | Reporting on: the workers wait for the one free connection. | Outcome `Complete`, decision `query database.pool_connections_by_client`, no proposed change. | `Complete`; the operator reads the pool's connections by client (a table with a row `reporting`) and a hypothesis cites it. |
| C, Prometheus is down | Prometheus scaled to zero. | Outcome `Partial`: ready replicas measured, every Prometheus record in `error`, no proposed change. | `Complete` or `NoEvidence`; every cited record is available. |
| D, the model server is down | Prometheus back, reporting on, `demo-advisor` scaled to zero. | As in B. | `Failed` (`unreachable` or `timeout`); the playbook's read is still made and stored; the brief says the assessment is not available. |

Before each alert the script waits until Prometheus measures that scenario's
situation on two consecutive polls (for A: the oldest message older than 30 s,
messages being taken, and every playbook condition met: connection-wait p95
at most 50 ms, at least 5 free connections, busy ratio at least 0.9; for B: a
p95 above 100 ms, twice the playbook's threshold), never for a fixed time, and
fails naming the query, its expression and its last value when that does not
happen in time. It then checks the stored investigation, waits for the stored assessment,
checks it and `olorin brief`, and prints each brief. It asserts on outcomes,
decisions, evidence states, the assessment's state, reads and cited records,
and brief lines, never on a measured value. With the recorded answers it also
checks that the stored hypotheses are exactly the recorded ones.

`demo-advisor` is the demo binary's `advisor-replay` role. It serves
`/chat/completions` from `testdata/advisor/recordings/`: unedited requests
and answers of a real model (Qwen3.8 27B, reasoning `low` and `medium`),
captured for the demo's scenarios and baked into the demo image. It answers only a request whose step and
decision line match a recording and that offers every ID the recorded answer
uses, and refuses anything else (HTTP 422), so the assessment then fails as
`bad_response`. The live measurements differ slightly from the recorded
ones; the answer is still a real model's answer to the same situation and
passes the same checks.

What is simulated:

- The "database" is a connection pool inside `demo-backend`; no database runs.
- No Grafana and no alert rule run. The script builds and posts the webhook
  that Grafana would send in a real installation.
- The Prometheus manifest (no authentication, an `emptyDir`, one hour of
  retention, one static target) is for the demo only, not a recommendation.
- A brief taken a few minutes after the start shows average rates below the
  configured ones, because its fifteen-minute window includes the start-up.
- No model runs in the default demo: `demo-advisor` replays recorded answers
  of a real model. The operator's requests, checks and storage are real.

```sh
make demo-e2e                  # builds both images, runs all four scenarios
KEEP_CLUSTER=1 make demo-e2e   # the same, and keeps the cluster for a look
```

Once the images are built, a run of all four scenarios, D included, takes
about two and a half to three minutes on a laptop, most of it waiting for
scenario A's symptom; the first run also downloads the kind node image and
Prometheus.

With `KEEP_CLUSTER=1` the cluster is kept, also after a failure. The run
then scales Prometheus and `demo-advisor` back to one replica and
`demo-reporting` to zero (the scenarios leave them the other way round), and
prints the commands that
list the Incidents and run `olorin brief <incident>` in the operator pod, an
`export KUBECONFIG=…` line for its own kubeconfig, and the command that
deletes the cluster and the run's temporary directory, which also holds the
posted alert payloads and the Helm values file. The next run deletes a kept
`olorin-demo` cluster before it starts. Otherwise the cluster is deleted when
the run ends, also on failure and on Ctrl-C. Like `make e2e` it never reads
or writes `~/.kube/config`. `DEMO_E2E_BREAK=action` turns the reporting job
on before scenario A, so A must fail: it shows the checks can fail.
`DEMO_E2E_BREAK=advice` starts `demo-advisor` with no recordings, so it does
not start and A must fail on the assessment.

To run the demo against a live model instead of the recordings:

```sh
ADVISOR_URL=http://model.internal:11434/v1 ADVISOR_MODEL=qwen-27b \
  ADVISOR_REASONING_READS=low ADVISOR_REASONING_HYPOTHESES=medium make demo-e2e
```

The address must be reachable from inside the kind node: an IP address the
node can route to, not a name only your host resolves (`localhost` is the
node itself). Docker Desktop on macOS may not reach other machines on the
local network from the node; a forwarder on the host is then needed. The
live path passes no bearer token, so the server must accept requests
without one. The two reasoning variables are optional. Then only states,
cited records and that a `Complete` assessment holds a hypothesis are
asserted, never the model's text or the number of its hypotheses, and
scenario D, which stops `demo-advisor`, is skipped.

After a change to the prompts the recordings no longer match
(`TestRecordings` fails by design). Re-capture them from any
OpenAI-compatible server with

```sh
go run ./cmd/demo advisor-capture --url http://model.internal:11434/v1 --model qwen-27b \
  --reasoning-reads low --reasoning-hypotheses medium \
  --scenarios testdata/advisor/scenarios --out testdata/advisor/recordings
```

and commit them unedited; `make demo-image` bakes them into the image.

## Layout

```
api/v1alpha1/                 Incident resource types
charts/olorin/                Helm chart (CRD, Deployment, Roles, knowledge ConfigMap, Service)
cmd/olorin/                   operator binary (receiver and controller)
cmd/replay/                   command-line entry point
cmd/demo/                     demo workload binary (backend, worker, producer, reporting)
Dockerfile                    operator image
Dockerfile.demo               demo workload image
hack/e2e.sh                   kind smoke test behind `make e2e`
hack/demo-e2e.sh              demo acceptance run behind `make demo-e2e`
hack/lib.sh                   functions shared by both scripts
internal/config/              operator configuration, strictly parsed
internal/incident/            episode identity and the merge rule
internal/receiver/            Grafana webhook handler
internal/controller/          phase, superseded episodes, retention
internal/operator/            wiring of receiver, controller, health, metrics
internal/testenv/             envtest helper for the tests
internal/evidence/            evidence record, query catalogue, fixture source
internal/collect/prom/        Prometheus evidence source
internal/collect/kube/        Kubernetes evidence source and event timeline
internal/investigate/         investigation controller, stored brief
internal/playbook/            playbook loading, matching, fail-closed decision
internal/brief/               brief model, validation, text renderer
internal/advisor/             model client, prompts, answer checks, replay
internal/replay/              scenario loading and the pipeline
internal/demo/                demo backend and its clients
examples/demo/knowledge/      query catalogue and the demo playbook
examples/demo/manifests/      demo workload and Prometheus for kind
testdata/incidents/<name>/    one recorded incident
testdata/grafana/             captured Grafana webhook payloads
testdata/advisor/             advisor scenarios and recorded model answers
testdata/golden/              expected brief text per scenario
```

A scenario directory holds:

- `alert.yaml` – the alert, with `startsAt` and `receivedAt`. The brief is
  evaluated at `receivedAt`; evidence covers the 15 minutes before `startsAt`
  up to that moment. Later samples and events are ignored.
- `timeline.yaml` – Kubernetes and deploy events around the incident.
- `measurements.yaml` – time series keyed by query ID.
- `expected.yaml` – the expected decision. Only the tests read it; the
  analyzer never does.

Evidence links in a brief have the form `<measurements file>#<series>` and
resolve inside this repository.

## License

Apache License 2.0 – see [LICENSE](LICENSE). Copyright 2026 Mateusz Kozak.
