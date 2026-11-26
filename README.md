# Olorin

Olorin is an open-source Kubernetes operator for incident handling: after an
alert, the on-call engineer gets one brief with the service impact, the
measurements behind it, the right procedure and a single next step. Every
number in a brief points to the evidence it came from.

## Status

**Stage 0: offline replay.** This repository currently contains the decision
core and two recorded, fully synthetic incidents. Nothing here connects to a
cluster, to Slack or to a model, and nothing is ever executed: a recommended
action is printed, not applied. The controller, collectors, Slack thread and
the supervised staging action come in later stages.

## Try it

Requires Go 1.27.4 or newer. No cluster, GPU, Slack account or API key. The
first build downloads one Go module; the replay itself uses no network.

```sh
make replay   # print the briefs for both scenarios
make test     # run the test suite
```

Replay a single scenario with `go run ./cmd/replay worker-capacity`.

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
cmd/replay/                   command-line entry point
internal/evidence/            evidence record, query catalogue, fixture source
internal/playbook/            playbook loading, matching, fail-closed decision
internal/brief/               brief model, validation, text renderer
internal/replay/              scenario loading and the pipeline
examples/demo/knowledge/      query catalogue and the demo playbook
testdata/incidents/<name>/    one recorded incident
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
