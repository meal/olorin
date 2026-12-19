# Incident report: OldestMessageAgeHigh · demo-worker · staging-demo

## Summary

| Field | Value |
|---|---|
| Incident | inc-7c9f2e41 |
| Alert | OldestMessageAgeHigh |
| Service | demo-worker |
| Environment | staging-demo |
| Cluster | demo |
| Phase | Resolved |
| Started | 2026-01-15T10:05:00Z |
| Received | 2026-01-15T10:05:10Z |
| Resolved | 2026-01-15T10:42:10Z |
| Duration | 37m10s |
| Label severity | page |
| Label team | payments |
| Investigation run | 2 |

## Impact

Messages are waiting to be processed. Between 09:50 and 10:05 UTC oldest message age changed from 20 s to 240 s \[E2, E1\].

## Workload findings

- Containers are restarting in a crash loop. \[T4, T3\]
  - T4 Pods waiting, by reason: CrashLoopBackOff 1 pods
  - T3 Container restarts: 14 restarts
- Fewer replicas are ready than desired. \[T1, T2\]
  - T1 Desired replicas: 2 replicas
  - T2 Ready replicas: 1 replicas
- A rollout started during the evidence window. \[T8, T7\]
  - T8 Rollouts started in the window: 1 revisions
  - T7 Age of the newest rollout: 438 s
- This alert has fired for this service before. \[T12\]
  - T12 Earlier episodes of this alert: 2 episodes

## Measurements

Each record covers the window 2026-01-15T09:50:00Z to 2026-01-15T10:05:30Z.

| ID | Record | Value | Unit | State | Observed |
|---|---|---|---|---|---|
| E1 | Oldest message age (queue.oldest\_message\_age) | 240 | s | available | 2026-01-15T10:05:00Z |
| E2 | Oldest message age at the start of the window (queue.oldest\_message\_age\_window\_start) | 20 | s | available | 2026-01-15T09:50:00Z |
| E3 | Ready worker replicas (worker.ready\_replicas) | 1 | replicas | available | 2026-01-15T10:05:30Z |
| E4 | Share of workers busy (worker.busy\_ratio) | 0.97 | ratio | available | 2026-01-15T10:05:00Z |
| E5 | Database connection wait p95 (database.connection\_wait\_p95) | 12 | ms | available | 2026-01-15T10:05:00Z |
| E6 | Database pool connections by client (database.pool\_connections\_by\_client); read because the playbook asked | worker-2 31, api 0.5 (more not shown) | connections | available | 2026-01-15T10:05:20Z |
| E7 | worker.cpu\_throttling; requested by the model | – | ratio | error (timeout) | – |
| T1 | Desired replicas (triage.replicas\_desired) | 2 | replicas | available | 2026-01-15T10:05:30Z |
| T2 | Ready replicas (triage.replicas\_ready) | 1 | replicas | available | 2026-01-15T10:05:30Z |
| T3 | Container restarts (triage.pods\_restarts) | 14 | restarts | available | 2026-01-15T10:05:30Z |
| T4 | Pods waiting, by reason (triage.pods\_waiting) | CrashLoopBackOff 1 | pods | available | 2026-01-15T10:05:30Z |
| T5 | Pods last terminated in the window, by reason (triage.pods\_terminated) | Error 1 | pods | available | 2026-01-15T10:05:30Z |
| T6 | Pods that cannot be scheduled (triage.pods\_unschedulable) | 0 | pods | available | 2026-01-15T10:05:30Z |
| T7 | Age of the newest rollout (triage.rollout\_age) | 438 | s | available | 2026-01-15T10:05:30Z |
| T8 | Rollouts started in the window (triage.rollout\_revisions) | 1 | revisions | available | 2026-01-15T10:05:30Z |
| T9 | Replicas the autoscaler wants (triage.hpa\_desired) | – | replicas | missing | – |
| T10 | Autoscaler maximum (triage.hpa\_max) | – | replicas | missing | – |
| T11 | Events about the workload, by reason (triage.events) | BackOff 9, Unhealthy 4, ScalingReplicaSet 1 | events | available | 2026-01-15T10:05:30Z |
| T12 | Earlier episodes of this alert (triage.earlier\_episodes) | 2 | episodes | available | 2026-01-15T10:05:30Z |
| T13 | Other incidents firing in this environment (triage.firing\_elsewhere) | – | incidents | error (forbidden) | – |

## Decision and next step

- Procedure: demo.worker-capacity v1 (playbooks/demo.worker-capacity.yaml @ sha256:728a932f86f5)
- Decision: action demo.scale-worker
- Next step: Proposed change: SetDeploymentReplicas staging-demo/demo-worker 2 → 3 (action demo.scale-worker; requires approval; Olorin does not execute it).
- Verify within 5m: worker.three\_replicas\_ready, queue.oldest\_message\_age\_falling.

## Hypotheses

From the playbook:

- Producers add messages faster than the workers consume them and the database has headroom. \[E3, E5, E4\]

Model assessment (qwen3-27b; not verified, may be wrong):

The model worked as an agent: it chose records to read, saw them and chose again. Rounds of reads: 2.

- The rollout that started in the window brought a version that crashes at start, so fewer workers consume the queue. \[T8, T4, L1, E1\] (confidence: medium)
- The workers that still run are saturated. \[E4\] (confidence: low)

## Ruled out

The model says the evidence speaks against these explanations (qwen3-27b; not verified, may be wrong):

- The database is the bottleneck. \[E5, E6\]

## Missing evidence

- E7 worker.cpu\_throttling: error (timeout) (requested by the model)

## Timeline (recorded event text, not verified against evidence)

| Time | Type | Object | Event |
|---|---|---|---|
| 2026-01-15T09:57:42Z | Normal | Deployment/demo-worker | ScalingReplicaSet: Scaled up replica set demo-worker-6d5f7c9b8 from 0 to 1 |
| 2026-01-15T10:01:40Z | Warning | Pod/demo-worker-6d5f7c9b8-x2x4q | BackOff: Back-off restarting failed container worker in pod demo-worker-6d5f7c9b8-x2x4q\_staging-demo(0f1e2d3c) |
| 2026-01-15T10:03:02Z | Warning | Pod/demo-worker-6d5f7c9b8-x2x4q | Unhealthy: Readiness probe failed: HTTP probe failed with statuscode: 503 |

## Log excerpts (untrusted output of the workload, not verified)

### L1: pod demo-worker-6d5f7c9b8-x2x4q, container worker (previous instance)

Lines read: 200; the tail was cut at the size limit, so fewer lines than asked for were read. Each line below is one group of similar lines: how many there were, then the newest of them.

```text
41×  panic: runtime error: invalid memory address or nil pointer dereference
41×  goroutine 1 [running]:
 3×  level=error msg="connect to queue" err="dial tcp 10.96.14.7:5672: connect: connection refused" token=[redacted]
```

### L2: pod demo-worker-6d5f7c9b8-9k2lw, container worker

Not available (forbidden).

## Delivery

- Slack message: delivered.
- Channel: C0123456789
- Message timestamp: 1768471545.000200
- Last delivered: 2026-01-15T10:42:25Z
- The message is closed and is not edited again.

## Root cause

To be written by the people who handled the incident. Olorin does not state a root cause.

## Follow-ups

To be written by the people who handled the incident.
