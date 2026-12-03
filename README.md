# Olorin

Olorin is an open-source Kubernetes operator for incident handling: after an
alert, the on-call engineer gets one brief with the service impact, the
measurements behind it, the right procedure and a single next step. Every
number in a brief points to the evidence it came from.

## Status

**Stage 1: incident lifecycle.** Olorin now runs in a cluster as an operator.
It receives Grafana webhooks and keeps one `Incident` object per alert episode,
with a phase that follows the alert from firing to resolved. It still builds no
brief from live data, and nothing is ever executed: the briefs below come from
the Stage 0 replay of recorded, fully synthetic incidents. Collectors, the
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
  cluster, installs the chart, posts captured Grafana payloads, restarts the
  pod and checks the Incidents. It needs Docker, `helm`, `kubectl`, `curl` and
  `go`, and downloads kind (through `go run`) and a kind node image. It uses
  its own cluster and its own temporary kubeconfig, never `~/.kube/config`,
  and deletes the cluster when it ends, also on failure; if that delete fails
  it prints a warning naming the cluster.
- CI (`.github/workflows/ci.yml`) runs formatting, vet, lint, a check that
  generated files are current, `make chart-lint`, `make test-envtest`,
  `make replay` and `make e2e` on every push to `main` and every pull request.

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
permissions: a Role for `Incident`s, leases and events, and no ClusterRole.

In Grafana, add a contact point of type **Webhook**:

- URL: `http://<service>.<namespace>.svc:8080/v1/webhooks/grafana/<source>`,
  for example `http://olorin.olorin-system.svc:8080/v1/webhooks/grafana/grafana-example`.
- Authorization header: scheme `Bearer`, credentials the token from the Secret.
- **Max alerts: 0** (no limit). With a limit, Grafana sends only the first N
  alerts of a group and drops the rest, including their resolutions, so those
  incidents would stay `Firing` forever. Olorin logs and counts such
  deliveries but has nothing to attach them to.

Inspect the result with `kubectl -n olorin-system get incidents`.

The CRD ships in the chart's `crds/` directory. Helm installs it on the first
`helm install` but never upgrades or deletes it: after an upgrade that changes
the CRD, apply it yourself with
`kubectl apply --server-side -f charts/olorin/crds/`. `helm uninstall` leaves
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
user info, query string or fragment. Without an `evidence` block no Prometheus
address is configured.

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

## Layout

```
api/v1alpha1/                 Incident resource types
charts/olorin/                Helm chart (CRD, Deployment, Role, Service)
cmd/olorin/                   operator binary (receiver and controller)
cmd/replay/                   command-line entry point
Dockerfile                    operator image
hack/e2e.sh                   kind smoke test behind `make e2e`
internal/config/              operator configuration, strictly parsed
internal/incident/            episode identity and the merge rule
internal/receiver/            Grafana webhook handler
internal/controller/          phase, superseded episodes, retention
internal/operator/            wiring of receiver, controller, health, metrics
internal/testenv/             envtest helper for the tests
internal/evidence/            evidence record, query catalogue, fixture source
internal/playbook/            playbook loading, matching, fail-closed decision
internal/brief/               brief model, validation, text renderer
internal/replay/              scenario loading and the pipeline
examples/demo/knowledge/      query catalogue and the demo playbook
testdata/incidents/<name>/    one recorded incident
testdata/grafana/             captured Grafana webhook payloads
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
