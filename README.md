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

**Stage 4: live investigation, an optional model assessment and delivery to
Slack.** Olorin
runs in a cluster as an operator. It receives Grafana and Alertmanager webhooks and keeps one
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
and hypotheses that cite the evidence, never a change to the decision. Also
optionally, a second process posts one [Slack](#slack-optional) message per
investigated incident and keeps it current; it only sends. The supervised
staging action and its approvals come in later stages.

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
- `make demo-e2e` is the acceptance run of the [demo](#demo): four scenarios
  against a live workload, Prometheus, recorded model answers and a fake of
  Slack's API, then a restart of the Slack process. It needs what `make e2e`
  needs, and `jq`.
- CI (`.github/workflows/ci.yml`) runs formatting, vet, lint, a check that
  generated files are current, `make chart-lint`, `make test-envtest`,
  `make replay`, `make e2e` and `make demo-e2e` on every push to `main` and
  every pull request.

## Install

Every release publishes the chart at `oci://ghcr.io/meal/charts/olorin` and the
image at `ghcr.io/meal/olorin`, for linux/amd64 and linux/arm64. A chart's
default image is the one of its own version, so an install names only the
chart:

```sh
kubectl create namespace olorin-system
kubectl -n olorin-system create secret generic olorin-tokens \
  --from-literal=grafana-example="$(openssl rand -hex 24)"
helm install olorin oci://ghcr.io/meal/charts/olorin --version 0.2.0 \
  --namespace olorin-system \
  --set tokens.existingSecret=olorin-tokens
```

The other commands in this README name the chart as `charts/olorin`, its path
in a checkout. With the published chart, write
`oci://ghcr.io/meal/charts/olorin --version 0.2.0` in its place.

To run a build of your own, build the image, load it into the cluster and
install the chart from the checkout with that image:

```sh
make image                                  # builds olorin:dev
kind load docker-image olorin:dev           # or your cluster's equivalent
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

For Alertmanager, give the source `type: alertmanager` (since 0.2.0) and add
a receiver with a webhook to the route that should reach
Olorin:

```yaml
receivers:
  - name: olorin
    webhook_configs:
      - url: http://olorin.olorin-system.svc:8080/v1/webhooks/alertmanager/<source>
        http_config:
          authorization:
            type: Bearer
            credentials_file: /etc/alertmanager/secrets/olorin-token
```

- The path names the source's type: a source of type `alertmanager` answers
  only under `/v1/webhooks/alertmanager/`, one of type `grafana` only under
  `/v1/webhooks/grafana/`. The other path answers 404.
- Leave `send_resolved` at its default, `true`: without the resolution an
  incident stays `Firing`.
- Leave `max_alerts` at its default, `0`, for the same reason as Grafana's
  Max alerts.
- Every alert must carry the source's `serviceLabel`, with the name of a
  configured service. An alert without it is skipped and counted. Add the
  label in the alert rule, or with `alert_relabel_configs` in Prometheus.
- To keep your present notifications, the alerts must reach both receivers.
  `continue: true` only passes an alert on to the routes after it, and the
  root receiver is used only when no route matched. With the Olorin route
  alone, your root receiver would get nothing, so end the list with a route
  to it:

  ```yaml
  route:
    receiver: pager              # your present receiver
    routes:
      - receiver: olorin
        continue: true
      # ... your present routes ...
      - receiver: pager          # what the root receiver caught before
  ```

  Check the result with `amtool config routes test` before you reload.

With knowledge set (see [Investigations](#investigations)), every namespace
named in `config.sources[].services[].namespace` must exist before
`helm install`: the chart creates a Role and a RoleBinding in each, and Helm
does not create the namespace. Without knowledge nothing is investigated, the
chart renders nothing in those namespaces, and they need not exist.

Inspect the result with `kubectl -n olorin-system get incidents`. The
`Decision` column shows the next step of a stored investigation.

The CRD ships in the chart's `crds/` directory. Helm installs it on the first
`helm install` but never upgrades or deletes it: after an upgrade that changes
the CRD, apply it yourself, from a checkout with
`kubectl apply --server-side -f charts/olorin/crds/`, or from the published
chart:

```sh
helm show crds oci://ghcr.io/meal/charts/olorin --version 0.2.0 |
  kubectl apply --server-side -f -
```

An installation made from a commit before 0.1.0 can hold a CRD without
`status.investigation` or `status.delivery`: apply the CRD before upgrading
the chart. With an old CRD
the API server silently drops the fields it does not know. The operator reads
each investigation back, and when it is missing logs an error naming that
command and retries; the Slack process posts nothing at all until the CRD
stores `status.delivery` (see [Slack](#slack-optional)). `helm uninstall` leaves
the CRD and every `Incident` in place; to remove them as well, run
`kubectl delete crd incidents.olorin.io`, which deletes all
`Incident` objects with it.

The API group is `olorin.io`. Before the first tagged release it was
`olorin.meal.github.io`. An installation made from a commit of that time keeps
its old CRD, which nothing reads any more: Incidents are not carried over, and
alerts that are still firing open new ones under the new group when
Alertmanager repeats them. Remove the old CRD and its objects with
`kubectl delete crd incidents.olorin.meal.github.io`.

## Configuration

The operator reads one YAML file; the chart builds it from `config` in
`charts/olorin/values.yaml`. Unknown fields are rejected and every error names
the file and the field.

```yaml
retention: 168h
maxOpenIncidents: 500
sources:
  - name: grafana-example
    type: grafana                      # or alertmanager; also the URL path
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

### `olorin validate`

```sh
olorin validate --knowledge my-knowledge --config my-config.yaml
```

Checks a knowledge directory the way the operator does at start-up, without a
cluster, and prints what it loaded: the catalogue's revision and size, and for
each playbook its version, revision, file, match and action. With `--config`
it also applies the start-up checks above and names, per playbook, the sources
whose incidents it applies to, or says that no source configures its service,
and says when the configuration has no Prometheus address.
It exits 0 with the report on stdout, or 1 with one line on stderr naming the
file and the field; a refused directory prints no report.

It is stricter than the operator in two places, where the operator starts and
investigates nothing: a directory without playbooks, and a file in `playbooks/`
whose name ends in `.yml` (only `*.yaml` is loaded).

Without `--prometheus` it cannot tell whether a metric exists or whether an
`expr` returns exactly one series. It can never tell whether a threshold or a
replica count is right.

```sh
kubectl -n monitoring port-forward svc/prometheus 9090 &
olorin validate --knowledge my-knowledge --config my-config.yaml --prometheus http://127.0.0.1:9090
```

With `--prometheus <url>` (and `--config`, which names the services) it also
reads the Prometheus queries of every playbook that applies to a configured
service: the queries under `evidence` and each `otherwise.query`, with the
placeholders filled in from that service. It reads them with the operator's
own reader, over the window of an investigation that starts now, so a result
is what the operator would record. The address is the one you pass, not
`evidence.prometheus.url`, which is usually reachable only inside the cluster;
`--prometheus-token-file` names a bearer token for it. Each query gets one
line:

```
playbook checkout.api-capacity, as namespace shop, service checkout-api, deployment checkout-api:
  http.latency_p95: available, 0.412 s
  http.success_ratio: missing: no sample in the window, or the newest is older than maxAge 2m0s; the playbook would propose nothing
  api.cpu_utilisation: error multiple_series: the query returned 4 series, want one; aggregate the expression to one series
  api.ready_replicas: not read, answered by Kubernetes
  http.latency_p95_by_route: available, 2 rows by route (/pay 0.9, /cart 0.2)
```

The run exits 1, after printing the report, when a query listed under
`evidence` is missing or any query fails: with such a query the playbook would
propose nothing. An `otherwise.query` that is empty now is reported and
accepted. When Prometheus does not answer the first query, the run stops with
one line and no report; when it stops answering later, or one query takes
longer than 5 s, the lines already read are kept and the remaining queries are
marked `not attempted`. The window ends at your machine's clock: if it differs
from Prometheus's by more than a query's `maxAge`, every query reads `missing`. Kubernetes queries are not read, and a
playbook whose service no source configures has no namespace to ask about.
The error text of a failed query is printed here, on your terminal; the
operator keeps only its class.

Release 0.2.0 does not have the command; it is in the releases after it and
on `main`. Without an installed binary:

```sh
go run ./cmd/olorin validate --knowledge examples/demo/knowledge        # in a checkout
go run github.com/meal/olorin/cmd/olorin@main validate --knowledge my-knowledge
docker run --rm -v "$PWD/my-knowledge:/knowledge:ro" -v "$PWD/my-config.yaml:/config.yaml:ro" \
  ghcr.io/meal/olorin:<version> validate --knowledge /knowledge --config /config.yaml
```

With Docker the files must be readable by other users: the image does not run
as root.

### Writing playbooks with Claude Code or Codex

`skills/olorin-playbook/` is an agent skill ([Agent Skills](https://agentskills.io)
format) that has a coding agent write a catalogue and a playbook from your
alert rules, dashboards and runbooks, and check them with `olorin validate`.
The model works when the playbook is written; the operator's decision stays
the playbook's. The skill tells the agent to take every metric, threshold,
target and replica count from your files or from you and to report where each
came from. Review that list: a playbook that loads can still be wrong. The
agent needs `olorin validate`, so until the next release it runs it from
`main` (the skill says how).

Copy the directory to where your agent looks for skills, for yourself or
inside the repository that holds your knowledge:

| Agent | For you | For one repository | Invoke by name |
| --- | --- | --- | --- |
| Claude Code | `~/.claude/skills/olorin-playbook/` | `.claude/skills/olorin-playbook/` | `/olorin-playbook` |
| Codex | `~/.agents/skills/olorin-playbook/` | `.agents/skills/olorin-playbook/` | type `$` and pick it, or `/skills` |

```sh
git clone https://github.com/meal/olorin
mkdir -p ~/.claude/skills ~/.agents/skills
cp -r olorin/skills/olorin-playbook ~/.claude/skills/
cp -r olorin/skills/olorin-playbook ~/.agents/skills/
```

Then ask for a playbook in your own words ("write an Olorin playbook for the
CheckoutLatencyHigh alert"); both agents also pick the skill up from its
description. The skill holds a field reference
(`references/format.md`) and a complete example (`assets/example/`); tests
load the example as the operator would and compare the reference with the
loader, so they stay true to this version of the code.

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

### Slack (optional)

With `slack.enabled` in the chart and a `slack` block in the configuration, a
second process, `olorin slack`, posts one message per investigated incident
to one Slack channel and keeps that message current. It only sends: no
buttons, no commands, and it reads nothing back from Slack.

- **Post:** once an incident's investigation is stored, while the incident is
  firing, and only if the investigation completed less than one hour ago.
  Switching delivery on does not fill the channel with a backlog; an incident
  investigated while the Slack process was down for longer than an hour is
  not posted. An incident that was never investigated is not posted: Olorin
  does not replace the alert notification.
- **Edit:** whenever what the message shows changes, for example when the
  model assessment arrives, or after a knowledge change while the incident is
  firing. A repeat delivery of the alert that changes nothing visible makes no
  call.
- **Close:** when the incident turns `Resolved` or `Superseded`, the message
  is edited once more (its headline changes) and, once that edit succeeded,
  one reply is posted in its thread, `Resolved at 10:42 UTC.` or
  `Superseded by a newer episode.`, not broadcast to the channel. Whether the
  reply notifies anyone depends on who follows the thread.
- **A closed message is final.** It is never edited or replied to again: not
  for an assessment written after the resolution, a knowledge change or an
  image upgrade. `olorin brief` shows the current state.
- **A message someone deleted** is not posted again. The next edit fails, and
  the incident is stored as `Failed`, class `rejected`, with `closed: true`:
  final, like any closed message.

The message has a header (`🔴 Firing`, `✅ Resolved` or `⚪ Superseded`, the
alert name, service and environment), then the impact, the facts with their
evidence IDs, the playbook's hypothesis, the model assessment with its "not
verified, may be wrong" label (or the "not available" line), the missing
evidence, the next step, and a line naming the procedure, the incident and
`olorin brief <incident>` for the full brief. The notification text is one
line: phase, alert name and service, sent with formatting off
(`mrkdwn=false`), so Slack neither formats it nor turns an address in it
into a link.

Set-up, in Slack: create an app from a manifest, install it in the workspace
and invite its bot to the channel (`/invite @olorin`); with only `chat:write`
the bot can post only where it is a member. The token to use is the app's
Bot User OAuth Token (`xoxb-…`); the channel is given by its ID (in the
channel's details), not its name.

```yaml
display_information:
  name: Olorin
features:
  bot_user:
    display_name: olorin
oauth_config:
  scopes:
    bot:
      - chat:write
```

In the configuration:

```yaml
slack:
  channel: C0123456789                # channel ID: C or G, then 8+ capitals or digits
  tokenFile: /etc/olorin/slack/token  # must lie under /etc/olorin/slack/
  apiURL: https://slack.com/api       # optional; the default
```

With the chart, set it as `config.slack` and put the token in a Secret of its
own, key `token`; the chart mounts that one key at `/etc/olorin/slack/token`,
so `tokenFile` must be exactly that path:

```sh
kubectl -n olorin-system create secret generic olorin-slack --from-file=token=./slack-bot-token
helm upgrade olorin charts/olorin --namespace olorin-system --reuse-values \
  --set slack.enabled=true --set slack.existingSecret=olorin-slack \
  --set config.slack.channel=C0123456789 --set config.slack.tokenFile=/etc/olorin/slack/token
```

`slack.enabled` needs the knowledge (the Slack process renders each brief
with it) and `config.slack`; without them `helm template` fails with a
message. The Slack process runs as a Deployment of its own, one replica with
leader election (Lease `olorin-slack`), under its own ServiceAccount. Its Role
lets it read Incidents and patch their status in the release namespace,
record events and hold its Lease; it has no access to the service namespaces,
does not mount the tokens Secret, and never talks to Prometheus or the model.
The operator never opens the token file and never calls Slack. Nothing
wrong inside the `slack` block stops it (an invalid value, an unknown key, a
key given twice, a block that is not a mapping): it logs the error once at
start and runs as without the block, while `olorin slack` refuses to start
with the same error. An unknown or repeated key elsewhere in the file, or a
YAML syntax error anywhere, still fails the whole file. The token is read on
every call, so a rotated Secret is picked up without a restart.

**What is sent.** To the configured API address, with every call: the bot
token (in the request body's form field `token`, as the slack-go library sends
it), the channel ID, and the message: its blocks and notification text, with
the message's `ts` for an edit, or, for the closing reply, the reply text and
the message's `ts`. The message
holds the alert name, service and environment, the impact, the facts with
their measured values, the hypotheses of the playbook and the model, the IDs,
query names and states of missing evidence, the next step (for a proposed
change, its target Deployment and replica counts), the procedure's name and
version and the incident's name. Not sent: the timeline (event text), the
evidence table with its source references, the alert's labels and
annotations, any address (Prometheus, the model), any other token, and error
text. Every text object is `plain_text`, never `mrkdwn`; in text that comes
from outside (alert name, service, environment, the playbook's and the
model's hypotheses) `<` and `>` become `‹` and `›`, so no mention, link or
command Slack would parse can occur, and the notification text also has `&`
escaped and is sent with `mrkdwn=false`. Link and media unfurling are off.
A header is cut at 150 characters and a section at 2,900 with
`… (cut; see olorin brief)`; a message has at most nine blocks.

**Slack stores what it receives.** A posted message stays in the workspace
under its retention settings, and anyone who can read the channel can read
it; deleting an `Incident` or uninstalling Olorin does not delete it.

The result is stored in `status.delivery`:

```yaml
delivery:
  channel: C0123456789
  ts: "1733400000.000100"   # the message's Slack timestamp
  hash: sha256:…            # of what the message last showed
  deliveredAt: <time>
  closed: true              # final: the closing reply was sent, or the message is gone
  state: Delivered          # or Failed
  errorClass: …             # when Failed
  attempts: 3               # consecutive failures, reset on success
```

Failures never delay or change an investigation or an assessment. Each call
times out after 10 s. `unreachable` (no connection, a 5xx, an answer that is
not Slack's) and `timeout` are retried with a backoff from 5 s to 5 min;
`rate_limited` (HTTP 429) after Slack's `Retry-After` (at most 5 min), and
calls to the channel are at least one second apart, so a burst of incidents
drains at Slack's pace. `auth` (`invalid_auth`, `not_authed`, `token_revoked`,
`token_expired`, `account_inactive`, `missing_scope`), `channel`
(`channel_not_found`, `not_in_channel`, `is_archived`) and `rejected` (any
other error) are retried every 5 min: they need a person. Slack's error text,
with the reason Slack gives (for a refused message, the block at fault), is
logged, cleaned and cut to 200 characters, and never stored. The process
serves `olorin_slack_posts_total`, `olorin_slack_edits_total`,
`olorin_slack_closes_total` and `olorin_slack_failures_total{class}`.

The stored record does not steer the bot, since anyone who may patch an
Incident's status can change it: a `ts` not in Slack's format, a `channel`
other than the configured one, or a `ts` that two Incidents hold means no
call at all for that incident. After the configured channel changes, the
messages in the old channel are no longer edited; new incidents go to the
new one. Setting `closed` back to `false` makes the bot edit that message
again and add another closing reply under it; the reply is sent only after
an edit of the same `ts` succeeded, and Slack refuses to edit a message that
is gone or not the bot's, so no reply lands under anyone else's message.
If another writer removes `status.delivery` (an older operator binary
during an upgrade), the Slack process writes back the record it last stored,
without calling Slack; after a restart of the Slack process that record is
no longer known, and a firing incident investigated less than an hour ago
is posted again.

**The duplicate window.** The order is post, then store the `ts`, and before
every post the Incident is read from the API server, so a restart or a new
leader does not post again what was stored, and a process told to stop
still stores what Slack accepted. A second message for one incident, or a
second closing reply, can still appear in two ways: the process crashes
between Slack's answer and the status write; or a post or reply times out
or gets a 5xx although Slack accepted it, and is retried. Closing that
window would need the bot to read the channel's history, which it may not.

**An old CRD.** After an upgrade whose CRD was not applied, the API server
would drop `status.delivery`, and every restart would post every firing
incident again. So before its first post, and every 5 minutes while the
answer is no, the Slack process checks with a server-side dry run that the
field is stored; until it is, nothing is posted and it logs an error naming
the chart's `crds/` directory.

**Verified against a fake only.** This stage was tested against a fake of
Slack's API (`internal/slack/fake`, also run by the demo as `demo-slack`),
written from Slack's documentation, not against a real workspace. The fake is
stricter than Slack on two points: it rejects any `<` in text, and any call
that does not send `mrkdwn=false` or that sends `parse`. Check on a first
real post:

- that hostile text stays literal: an alert named `<!channel> <@U123>` must
  show as `‹!channel› ‹@U123›` and notify no one;
- how the message looks: the header, the emoji, line breaks in the sections,
  the context line;
- who the closing thread reply notifies;
- that Slack's error names for a missing scope, a channel the bot is not in
  and a deleted message are the ones above, since they decide the class.

The [demo](#demo) can post to a real channel for this
(`SLACK_TOKEN_FILE` and `SLACK_CHANNEL`).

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
when it cannot, so the sender delivers the group again. Phases, set by the
controller:

- `Firing`: the alert is firing.
- `Resolved`: a resolution was received. A resolved incident never goes back
  to firing; a new `startsAt` for the same series is a new incident.
- `Superseded`: a firing incident for which a later episode of the same series
  exists, so its own resolution was never delivered. `Superseded` is final: it
  stays even if the later episode is deleted. If the resolution does arrive
  later, the incident becomes `Resolved`.

Alertmanager keeps one alert per label set, and the `startsAt` it reports for
a firing alert can change. It moves back when the second Prometheus of a pair
reports the same alert with an earlier start, and it can move forward when
Alertmanager restarts and hears first from the one with the later start. For
a source of type `alertmanager` both are the same episode. A delivery whose
`startsAt` matches no stored incident joins an incident of the same
fingerprint when that incident starts later, or when it is firing and a
delivery for it was received at or after the new `startsAt`. The incident
keeps the `startsAt` it was first stored with, and the receiver logs each
join. A Grafana source has no such rule.

When Alertmanager loses contact with Prometheus for longer than the alert's
`endsAt` allows, it reports the alert resolved, and when contact returns it
reports it firing again with the same `startsAt`. A resolved incident never
goes back to firing, so for a source of type `alertmanager` the alert
continues in a new incident with the same `startsAt`, which is investigated
like any other; later deliveries and the resolution go to that one. Olorin
cannot tell such a firing delivery from one that merely arrived late, after
the resolution: a late one opens an incident too, and it stays `Firing` until
the next episode supersedes it.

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
answers 500 if it still can, and the delivery converges over the sender's
re-sends, because storing is idempotent.

Each `Incident` carries the object labels `olorin.io/source`,
`olorin.io/fingerprint` and `olorin.io/state`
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
  connections when scaled to one replica; `demo-advisor`, which answers
  the operator's model requests with recorded answers of a real model (see
  below); and `demo-slack`, the fake of Slack's API (see
  [Slack](#slack-optional)) for a synthetic token and the channel
  `C0123456789`, which keeps the messages it receives in memory;
- in `demo-monitoring`: Prometheus v3.16.0, scraping the backend every 5 s.

It installs the chart with the demo knowledge (`examples/demo/knowledge/`),
`evidence.prometheus.url` pointing at that Prometheus and the Advisor
pointing at `demo-advisor` (model name `recorded`) and the Slack process
pointing at `demo-slack`, then posts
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

Then, polling `demo-slack`'s `GET /messages` (delivery is asynchronous), it
checks each scenario's Slack message: once `status.delivery.state` is
`Delivered` (a failure of class `auth`, `channel` or `rejected` fails the
run at once), the fake holds one message per scenario that has run, the
new one under the `ts` stored in `status.delivery` and showing what its
stored `hash` says; A's proposes the change and shows the model assessment;
B's shows the row `reporting 19` (the connections the reporting job is
configured to hold) and the read as the next step; C's lists the missing
evidence; D's says the assessment is not available. Once the next episode
resolves an incident, its message says Resolved, has been edited, and holds
exactly one thread reply. Whether the assessment is stored before or after
the first post, the checks hold either way. After the last scenario the
script waits until the fake's call count has stopped changing, deletes the
Slack pod, waits until the new one is ready and holds the Lease and the call
count has settled again, and checks that the new process made no call: the
call count, the messages, their edits and their replies are unchanged.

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
- No Slack workspace is used by default: `demo-slack` is the fake of Slack's
  API that the tests use. The Slack process, its calls and `status.delivery`
  are real.

```sh
make demo-e2e                  # builds both images, runs all four scenarios
KEEP_CLUSTER=1 make demo-e2e   # the same, and keeps the cluster for a look
```

Once the images are built, a run of all four scenarios, D included, and the
restart of the Slack process takes about three to three and a half minutes
on a laptop, most of it waiting for scenario A's symptom; the first run also
downloads the kind node image and Prometheus.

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
not start and A must fail on the assessment. `DEMO_E2E_BREAK=slack` starts
`demo-slack` with another token than the Slack process holds, so A must fail
on `status.delivery.state` (`Failed`, class `auth`).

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

To post to a real Slack channel instead of `demo-slack` (the bot invited to
it, see [Slack](#slack-optional)):

```sh
SLACK_TOKEN_FILE=./slack-bot-token SLACK_CHANNEL=C0123456789 make demo-e2e
```

Both must be set, or neither. The token goes into the cluster as a Secret
created from the file and is never printed; the channel ID is not printed
either, and is replaced by `[channel]` in the diagnostics of a failed run.
The kind node must reach Slack. Then only `status.delivery` is asserted
(`Delivered`, a `ts` in Slack's format, `closed` once resolved), and the
restart check, which counts the fake's messages, is skipped. It cannot be
combined with `DEMO_E2E_BREAK=slack`. Four messages are posted to the
channel, each closed by a reply except the last.

## Layout

```
api/v1alpha1/                 Incident resource types
charts/olorin/                Helm chart (CRD, Deployment, Roles, knowledge ConfigMap, Service)
cmd/olorin/                   operator binary (receiver, controller, brief, slack, validate)
cmd/replay/                   command-line entry point
cmd/demo/                     demo workload binary (backend, worker, producer, reporting)
Dockerfile                    operator image
Dockerfile.demo               demo workload image
hack/e2e.sh                   kind smoke test behind `make e2e`
hack/demo-e2e.sh              demo acceptance run behind `make demo-e2e`
hack/lib.sh                   functions shared by both scripts
hack/release-version.sh       version a release tag publishes; the Release workflow's gate
internal/config/              operator configuration, strictly parsed
internal/incident/            episode identity and the merge rule
internal/receiver/            webhook handler for Grafana and Alertmanager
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
internal/slack/               Slack message, client and delivery controller
internal/slack/fake/          strict fake of Slack's chat.postMessage and chat.update
internal/replay/              scenario loading and the pipeline
internal/demo/                demo backend and its clients
examples/demo/knowledge/      query catalogue and the demo playbook
examples/demo/manifests/      demo workload and Prometheus for kind
testdata/incidents/<name>/    one recorded incident
testdata/grafana/             captured Grafana webhook payloads
testdata/alertmanager/        captured Alertmanager webhook payloads
testdata/advisor/             advisor scenarios and recorded model answers
testdata/golden/              expected brief text per scenario
skills/olorin-playbook/       agent skill for writing playbooks with Claude Code or Codex
site/                         landing page for olorin.io; `make site` assembles it in `_site/`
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

## Releasing

A release is a tag `v<version>` on a commit of `main`. The
[Release workflow](.github/workflows/release.yml) runs the tests, then pushes
the image `ghcr.io/meal/olorin:<version>`, the chart
`oci://ghcr.io/meal/charts/olorin` at the same version, and a GitHub Release.

1. Set `version` and `appVersion` in `charts/olorin/Chart.yaml` to the new
   version, and the version in the [Install](#install) commands; `make test`
   fails while they disagree.
2. Tag a release candidate, `v<version>-rc.1`. It publishes a prerelease
   without needing the chart to carry that version. Install it and look.
3. Tag `v<version>` on the same commit. A final tag is refused unless it
   equals the chart's version.

## License

Apache License 2.0 – see [LICENSE](LICENSE). Copyright 2026 Mateusz Kozak.
