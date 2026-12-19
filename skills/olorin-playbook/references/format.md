# Knowledge format

Contents:

- [The directory](#the-directory)
- [queries.yaml](#queriesyaml)
- [A playbook](#a-playbook)
- [How the decision is made](#how-the-decision-is-made)
- [Agreement with the operator configuration](#agreement-with-the-operator-configuration)
- [What the validator cannot see](#what-the-validator-cannot-see)
- [Errors and what they mean](#errors-and-what-they-mean)

Every file is loaded strictly: an unknown or misspelled key is an error, and
every error names the file.

## The directory

```
<knowledge>/
  queries.yaml          the catalogue: every measurement a playbook may read
  playbooks/
    <id>.yaml           one playbook per file; the name must end in .yaml
```

The operator reads the directory once at start. A changed file means a new
revision and a restart.

## queries.yaml

A top-level `queries` list. Each entry:

| Key | Required | Meaning |
| --- | --- | --- |
| `id` | yes | Unique name, by convention `<area>.<measurement>` such as `http.latency_p95`. |
| `unit` | yes | Free text printed after the value, such as `s`, `ms`, `ratio`, `replicas`, `req/s`. |
| `aggregate` | yes | How the window's points become one value: `first`, `last`, `min`, `max` or `avg`. |
| `description` | yes | The label of the value in a brief. No standalone number. |
| `source` | yes | `prometheus` or `kubernetes`. |
| `expr` | for `prometheus` | PromQL. May use `{{namespace}}`, `{{service}}` and `{{deployment}}`, and no other `{{...}}`. |
| `read` | for `kubernetes` | One of the reads listed under "Kubernetes reads" below, such as `deployment.readyReplicas` or `pods.restarts`. |
| `maxAge` | no | How old the newest point may be before the value counts as missing. A duration; default `2m`. |
| `shape` | no | `scalar` (default) or `table`. |
| `by` | for a `prometheus` `table` | The label whose values name the table's rows. A `kubernetes` table takes none: its read names the rows. |
| `series` | no | Only for the offline replay's recorded fixtures. Leave it out. |

An entry has `expr` or `read`, never both.

**Scalar queries** must return exactly one series. More than one is recorded
as the error `multiple_series` at incident time, and the playbook then
proposes nothing.

**Table queries** (`shape: table`) return rows. A `prometheus` table has one
row per value of its `by` label. A `kubernetes` table is one of the four reads
that yield rows (below); it needs `shape: table` and takes no `by`, and no
other `kubernetes` read may have `shape: table`. A table keeps its ten largest
rows. A table has no single number, so it cannot be listed under a playbook's
`evidence`, used in a condition or used as impact evidence. Its one use is as
an `otherwise.query`: the thing to read next when a condition fails.

### Kubernetes reads

Every read is about the service's `deployment` in its `namespace`, as it is at
the time of the read; `aggregate` and `maxAge` do not apply. The pods of the
Deployment are the pods its selector matches that have not finished (phase
neither `Succeeded` nor `Failed`). "In the window" means inside the time span
the incident is investigated over. Without the Deployment every read is
missing.

| `read` | Value |
| --- | --- |
| `deployment.readyReplicas` | The Deployment's ready replicas. |
| `deployment.desiredReplicas` | The replicas its spec asks for. |
| `deployment.updatedReplicas` | The replicas already on the newest revision. |
| `deployment.unavailableReplicas` | The replicas that are not available. |
| `pods.total` | The number of pods. |
| `pods.ready` | Pods whose `Ready` condition is true. |
| `pods.notReady` | Pods whose `Ready` condition is not true. |
| `pods.pending` | Pods in phase `Pending`. |
| `pods.unschedulable` | Pods the scheduler could not place. |
| `pods.restarts` | Container restarts, summed over the pods; init containers included. |
| `pods.crashLooping` | Pods with a container waiting in `CrashLoopBackOff`, or in the restart back-off (see below). |
| `pods.imagePullFailing` | Pods with a container waiting because its image cannot be pulled. |
| `pods.oomKilled` | Pods with a container that was `OOMKilled` in the window. |
| `rollout.ageSeconds` | Seconds from the creation of the Deployment's newest ReplicaSet to the end of the window; one created after the window does not count. Missing without a ReplicaSet. |
| `rollout.revisionsInWindow` | ReplicaSets of the Deployment created in the window. |
| `hpa.currentReplicas` | Current replicas of the autoscaler that scales the Deployment. |
| `hpa.desiredReplicas` | The replicas that autoscaler wants. |
| `hpa.maxReplicas` | The most replicas that autoscaler allows. |
| `pods.waitingByReason` | Table: waiting reason, and the pods with a container waiting for it. A container in the restart back-off counts under `CrashLoopBackOff` (see below). |
| `pods.terminatedByReason` | Table: termination reason, and the pods with a container that ended for it in the window. |
| `pods.restartsByPod` | Table: pod name, and its restarts, for the pods that have any. |
| `events.byReason` | Table: event reason, and how often it occurred, for the events about the Deployment, its ReplicaSets and its pods in the window. An event first seen in the window counts as often as it says it occurred; one first seen before the window counts once, because its count covers every occurrence since the first. |

A count of nothing is a measured zero. What cannot be counted is missing: a
table without rows, the `hpa.` reads without an autoscaler. Several
autoscalers for one Deployment are the error `multiple_series`. A namespace
with more objects than the operator pages through (two thousand of a kind) is
the error `bad_response`, never a count of a part.

A container counts as waiting in `CrashLoopBackOff` when the kubelet says so,
and also while it is in the kubelet's restart back-off without being named so
yet: its pod is not being deleted, the container is terminated now, has been
restarted before and will be started again (restart policy `Always`, or
`OnFailure` after a non-zero exit; an init container only after a non-zero
exit). The kubelet reports the waiting state only late in the back-off, so
without this rule a crash loop would be seen only by luck. Each pod is counted
once, and the container's termination still counts in
`pods.terminatedByReason`.

The `pods.`, `rollout.` and `hpa.` reads need triage (`triage.enabled` in the
operator configuration): the chart grants the permission to list pods,
ReplicaSets and autoscalers only with it. A catalogue that uses one of them
without triage stops the operator at start and fails `olorin validate`. The
`deployment.` reads and `events.byReason` need nothing more.

**Placeholders** are replaced as plain text with the service's `name`,
`namespace` and `deployment` from the operator configuration. Nothing from
the alert enters a query.

**Absence must stay absence.** Do not write `or vector(0)` or anything else
that invents a value when the metric is missing.

**Windows.** Each query is evaluated as a range query from 15 minutes before
the alert started (at most one hour back) to the start of the investigation.
`aggregate` picks the value: `last` for "now", `first` for "before it
started", `avg`, `min` or `max` over the window.

## A playbook

| Key | Required | Meaning |
| --- | --- | --- |
| `id` | yes | Unique across the directory. By convention also the file name. |
| `version` | yes | Whole number from 1. Raise it when the procedure changes. |
| `match.alert` | yes | The alert's `alertname`, exactly. |
| `match.service` | yes | The service name, exactly as in the operator configuration. |
| `evidence` | yes | IDs of scalar catalogue queries, each once. At most 32. |
| `impact.statement` | yes | One sentence on what users notice. No standalone number. |
| `impact.symptom` | yes | A query listed under `evidence`: the value now. |
| `impact.baseline` | yes | A query listed under `evidence`: the value before. |
| `hypothesis` | yes | One sentence, printed when every condition holds. No standalone number; at most 512 characters. |
| `conditions` | yes | At least one. Checked in order. |
| `conditions[].evidence` | yes | A query listed under `evidence`. |
| `conditions[].op` | yes | `==`, `>=`, `<=`, `>` or `<`. Quote it. |
| `conditions[].threshold` | yes | A number. There is no default: a condition without one is refused, never read as zero. |
| `conditions[].otherwise.query` | no | Any catalogue query, also a table: what to read when this condition fails. |
| `conditions[].otherwise.hypothesis` | no | The sentence printed when this condition fails. No standalone number. |
| `action.id` | yes | Name of the change, such as `checkout.scale-api`. |
| `action.type` | yes | `SetDeploymentReplicas`. |
| `action.target` | yes | `<namespace>/<deployment>` of the service. |
| `action.from`, `action.to` | yes | Replica counts. Both written out, different, not negative. |
| `action.requiresApproval` | no | `true` prints "requires approval" with the proposal. |
| `verify.within` | no | How long after the change the checks should hold, such as `10m`. |
| `verify.checks` | no | Free names of what a person checks afterwards. Printed, not evaluated, not catalogue IDs; digits are allowed. |

"No standalone number" means no digits standing alone as a word: `p95` and
`http2` are fine; `5 minutes`, `80` and `0.8` are not. A brief prints numbers
only from measurements, so the loader refuses any in fixed text. No printed
text may contain a non-printable character.

## How the decision is made

For an incident whose alert and service match the playbook:

1. Every query under `evidence` is read. If any is missing, stale or failed,
   the next step is to read the first such query, and the action is not
   proposed.
2. The conditions are checked in order. At the first one that does not hold,
   the next step is its `otherwise.query` with its `otherwise.hypothesis`;
   without an `otherwise`, the next step is to read the condition's own query
   again, with the fixed text "The current state does not match the state the
   procedure expects."
3. Only when all evidence is available and every condition holds is the
   action proposed, with the playbook's `hypothesis`.

So a condition without `otherwise` is a statement about the starting state
(ready replicas `==` `action.from`), and a condition with one separates two
explanations of the same alert.

Exactly one playbook may match an alert and service. Two are refused at
start-up, because neither would ever be applied.

## Agreement with the operator configuration

The operator configuration lists, per alert source, the services it accepts:

```yaml
sources:
  - name: alertmanager-production
    serviceLabel: service        # the alert label that carries the service name
    services:
      - name: checkout-api       # = match.service
        namespace: shop          # action.target = shop/checkout-api
        deployment: checkout-api # optional, defaults to name
```

- `match.service` must be a service `name` of a source, or the playbook is
  never applied.
- `action.target` must be that service's `<namespace>/<deployment>`. If the
  service is configured and no source gives it this target, the operator
  refuses to start. If two sources give the same service different targets
  (staging and production), the playbook applies only to the source whose
  target it names; write one playbook per target if both need one, with
  different service names.
- A Prometheus query is answered only when the configuration has an
  `evidence.prometheus.url`.

With `--prometheus <url>` as well, it reads each playbook's Prometheus
queries from that address, filled in for the configured service, and reports
each as `available` with its value, `missing`, or `error` with a class.

`olorin validate --knowledge <dir> --config <file>` refuses a target that
can never apply, prints per playbook the sources whose incidents it applies
to (or that no source configures its service), and says when the
configuration has no Prometheus address.

## What the validator cannot see

- whether a metric or label in an `expr` exists (only with `--prometheus`)
- whether an `expr` returns exactly one series (only with `--prometheus`)
- whether a threshold is the right one
- whether `action.from` is the replica count the Deployment really runs
- whether the alert carries the service label

Each of these has to be traced to a source or checked against the live
system.

## Errors and what they mean

| Message contains | Cause |
| --- | --- |
| `field requireApproval not found in type playbook.Action` | A misspelled or unknown key; the message names it. |
| `is not in the catalogue` | A playbook names a query ID that `queries.yaml` does not define. |
| `is not listed under evidence` | `impact` or a condition uses a query missing from the playbook's `evidence`. |
| `is a table and cannot be listed under evidence` | A `shape: table` query used as evidence. Use a scalar query, or move it to `otherwise.query`. |
| `action needs explicit from and to` | `from` or `to` left out. |
| `needs at least one condition` | No `conditions`. |
| `has no threshold` | A condition without `threshold`. |
| `which a brief may only print as a measurement` | A standalone number in a description, statement or hypothesis. |
| `unknown placeholder` or `is not part of {{namespace}}` | Braces in an `expr` other than the three placeholders. |
| `source prometheus needs expr`, `source kubernetes needs read`, `no source` | The entry does not say where it is answered from. |
| `unknown read` | `read` is not one of the Kubernetes reads. |
| `yields rows and needs shape: table` | One of the four table reads without `shape: table`. |
| `needs a read that yields rows` | `shape: table` on a `kubernetes` read that is one number. |
| `names its own rows and takes no by` | `by` on a `kubernetes` table. Remove it. |
| `matches both playbook` | Two playbooks for the same alert and service. |
| `can never be applied` | `action.target` is not the configured target of the service. |
| `would be ignored` | A playbook file named `.yml`. Rename it to `.yaml`. |
| `no playbooks in` | The `playbooks` directory is empty or missing. |
