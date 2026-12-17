# Incident report: WorkerPodsNotReady · demo-worker · staging-demo

## Summary

| Field | Value |
|---|---|
| Incident | inc-2b6a90d3 |
| Alert | WorkerPodsNotReady |
| Service | demo-worker |
| Environment | staging-demo |
| Cluster | demo |
| Phase | Firing |
| Started | 2026-01-15T10:05:00Z |
| Received | 2026-01-15T10:05:10Z |
| Resolved | not resolved |
| Duration | not resolved |

## Impact

No procedure matches this alert, so its impact has not been assessed.

## Workload findings

- Containers are restarting in a crash loop. \[T4, T3\]
  - T4 triage.pods\_waiting: CrashLoopBackOff 1 pods
  - T3 triage.pods\_restarts: 14 restarts
- Fewer replicas are ready than desired. \[T1, T2\]
  - T1 triage.replicas\_desired: 2 replicas
  - T2 triage.replicas\_ready: 1 replicas

## Measurements

Each record covers the window 2026-01-15T09:50:00Z to 2026-01-15T10:05:30Z.

| ID | Record | Value | Unit | State | Observed |
|---|---|---|---|---|---|
| T1 | triage.replicas\_desired | 2 | replicas | available | 2026-01-15T10:05:30Z |
| T2 | triage.replicas\_ready | 1 | replicas | available | 2026-01-15T10:05:30Z |
| T3 | triage.pods\_restarts | 14 | restarts | available | 2026-01-15T10:05:30Z |
| T4 | triage.pods\_waiting | CrashLoopBackOff 1 | pods | available | 2026-01-15T10:05:30Z |
| T5 | triage.pods\_terminated | Error 1 | pods | available | 2026-01-15T10:05:30Z |
| T6 | triage.pods\_unschedulable | 0 | pods | available | 2026-01-15T10:05:30Z |
| T7 | triage.rollout\_age | 438 | s | available | 2026-01-15T10:05:30Z |
| T8 | triage.rollout\_revisions | 1 | revisions | available | 2026-01-15T10:05:30Z |
| T9 | triage.hpa\_desired | – | replicas | missing | – |
| T10 | triage.hpa\_max | – | replicas | missing | – |
| T11 | triage.events | BackOff 9, Unhealthy 4, ScalingReplicaSet 1 | events | available | 2026-01-15T10:05:30Z |
| T12 | triage.earlier\_episodes | 2 | episodes | available | 2026-01-15T10:05:30Z |
| T13 | triage.firing\_elsewhere | – | incidents | error (forbidden) | – |

## Decision and next step

- Procedure: no matching procedure.
- Decision: none
- Next step: none.

## Hypotheses

None from a playbook.

## Ruled out

None.

## Missing evidence

None.

## Timeline (recorded event text, not verified against evidence)

The timeline may be incomplete: the namespace held more than 2,000 events; the events found are shown.

| Time | Type | Object | Event |
|---|---|---|---|
| 2026-01-15T09:57:42Z | Normal | Deployment/demo-worker | ScalingReplicaSet: Scaled up replica set demo-worker-6d5f7c9b8 from 0 to 1 |
| 2026-01-15T10:01:40Z | Warning | Pod/demo-worker-6d5f7c9b8-x2x4q | BackOff: Back-off restarting failed container worker in pod demo-worker-6d5f7c9b8-x2x4q\_staging-demo(0f1e2d3c) |

## Log excerpts (untrusted output of the workload, not verified)

None.

## Delivery

- Slack message: the last attempt failed (rate\_limited).
- Channel: C0123456789
- Failed attempts in a row: 3

## Root cause

To be written by the people who handled the incident. Olorin does not state a root cause.

## Follow-ups

To be written by the people who handled the incident.
