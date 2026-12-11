---
name: olorin-playbook
description: Write or change an Olorin playbook and its query catalogue (queries.yaml and playbooks/*.yaml, the operator's "knowledge") from a team's own alert rules, dashboards and runbooks, then check it with `olorin validate`. Use when someone asks for a new Olorin playbook, wants an alert covered by Olorin, wants a runbook turned into a playbook, or needs a knowledge directory that the operator refuses fixed.
license: Apache-2.0
compatibility: Needs the olorin binary of a release after 0.2.0 (the first with `olorin validate`), run from PATH, with Go, or with Docker.
---

# Writing an Olorin playbook

Olorin is a Kubernetes operator that turns a firing alert into an `Incident`
and investigates it without a model in the decision: it reads fixed queries,
checks a playbook's conditions in order and records one next step. You write
the playbook once, here; the operator then decides the same way every time.

A playbook covers **one alert for one service** and can propose **one change:
a Deployment's replica count, from one number to another**. Olorin records
the proposal and never executes it. If the remedy for this alert is something
else (a rollback, a restart, a configuration change), say so and stop: a
playbook cannot express it, and one written anyway would propose the wrong
thing.

The fields, their allowed values and every rule the loader enforces are in
[references/format.md](references/format.md). Read it before writing. A
complete, valid example is in [assets/example/](assets/example/): the
catalogue, one playbook and the configuration it agrees with.

## The rule that matters most

**Take every name and number from the team; make none up.** A playbook that
loads can still be wrong, and nothing checks these for you:

- metric and label names in `expr`
- the alert name and the service name
- the namespace and Deployment in `action.target`
- every `threshold`
- `action.from`, which must be the replica count the Deployment runs today

Each one must come from something you were given or read: an alert rule file,
a dashboard, the operator configuration, a manifest, a runbook, a live
Prometheus or cluster you were allowed to query, or the person's own answer.
When one is missing, ask for it. Do not fill it with a typical value.

When nobody can answer, keep the guard rail and leave its number out: write
the condition without `threshold`. Never drop the condition and never invent
the number. The directory then fails validation on exactly that field, which
is the honest state of an unfinished playbook: it cannot be loaded until a
person supplies the number. To check everything else, put a stand-in number
there, validate, and take it out again. Then validate once more and confirm
the run fails on that field and no other: a stand-in left behind is a guard
that never blocks, in a directory that reports itself valid. That last,
failing run is the one to report.

Wording is yours to choose: IDs, `description`, `impact.statement`, the
hypotheses, `unit` and the names under `verify.checks`.

## Steps

### 1. Collect what the playbook is built from

Find these, in the repository or by asking:

1. **The alert**: its name (the `alertname` label) and its expression.
2. **The service**: the value the alert carries in the label the operator
   configuration names as `serviceLabel`, and that service's `namespace` and
   `deployment` in the same configuration. If the operator configuration does
   not list the service yet, it needs an entry; write that down for the
   hand-over.
3. **The remedy and its guard rails**: from how many replicas to how many,
   what an on-call engineer checks before scaling, and what would make
   scaling useless or harmful (a saturated database, failing requests, a
   dependency that is down).
4. **The metrics that answer those checks**, as they exist in the team's
   Prometheus. Reuse the alert rule's and the dashboards' expressions.
5. **An existing knowledge directory**, if there is one. Add to its
   `queries.yaml` and reuse its query IDs; never write a second catalogue.

### 2. Write the catalogue entries

One entry in `queries.yaml` per measurement. Rules that most often go wrong:

- A scalar `expr` must return **exactly one series**. Aggregate until it
  does (`sum(...)`, `max(...)`, `histogram_quantile(..., sum by (le) (...))`).
- Start from the team's own expression and change as little as possible.
  Replace a literal with `{{namespace}}`, `{{service}}` or `{{deployment}}`
  only where the label holds that very thing (a `namespace` label, a `pod`
  matcher built from the Deployment name). Keep every other literal as it is,
  even when its value happens to equal the service name. These three are the
  only placeholders. A metric that carries only a namespace label is fine;
  say in the hand-over that it reads the whole namespace.
- `unit` is free text printed after the value; use the team's word.
- When the runbook's words and the available expression differ ("per
  consumer" against an average), use the expression you were given and name
  the difference in the hand-over.
- Never turn absence into zero (`or vector(0)`): a metric without a value
  must show as missing, so the playbook fails closed.
- For the same reason, write an expression that has a value when things are
  fine. A ratio whose numerator is filtered (`code=~"5.."`, `result="error"`)
  has no value when nothing matches the filter, so a healthy service would
  leave the evidence missing and the action would never be proposed. Measure
  the good share instead (`code!~"5.."` over the total, with `>=`).
- `description` is printed in the brief as the label of the value. It may
  contain no standalone number (`p95` is fine, `over 5 minutes` is not).
- The impact line needs two entries with the same `expr`: one with
  `aggregate: last` (the symptom) and one with `aggregate: first` (the
  baseline).
- Replica counts come from Kubernetes (`source: kubernetes`,
  `read: deployment.readyReplicas`), not from a metric.

### 3. Write the playbook

One file, `playbooks/<id>.yaml`. The name must end in `.yaml`; a `.yml` file
is ignored by the operator.

- `evidence` lists every scalar query the playbook reads. If any of them is
  missing at incident time, the action is not proposed.
- `conditions` are checked in order and the first that fails decides the
  next step, so order them from "is this still the situation the playbook was
  written for" to "is the remedy the right one":
  1. First, the state the action starts from: ready replicas `==`
     `action.from`, with no `otherwise`.
  2. Then each reason scaling would not help, each with an `otherwise` that
     names the query to read next and the hypothesis to print instead.
  3. Last, the signal that the workload is short of capacity.
- A condition states what must be true for the action to be proposed, so a
  value that is bad when high gets `<=` or `<`, and one that must be high
  gets `>=` or `>`.
- Follow the source's wording at the boundary: "do not scale above X" is
  `<=` X, "saturated above X" is `>` X.
- `action.from` taken from a document and not from the cluster or a manifest
  is unconfirmed; say so in the hand-over.
- Do not add a condition for the alert's own threshold: the alert firing
  already says so. The alert's measurement belongs under `evidence`, as the
  impact's symptom.
- For `otherwise.query`, prefer a table that breaks the failing measurement
  down (by route, client, partition). When the catalogue has none, name the
  condition's own query.
- `hypothesis` and each `otherwise.hypothesis` are printed in the brief as
  written. One plain sentence each, with no number in it.
- `verify.checks` are names you choose for what a person checks after the
  change, such as `api.four_replicas_ready`. Olorin prints them and does not
  evaluate them; they are not catalogue IDs.
- Write `requiresApproval: true`. Leave it out only when the team asks for
  that in so many words.

### 4. Validate

Run the validator on the whole knowledge directory, with the operator
configuration when you have it:

```sh
olorin validate --knowledge <dir> --config <operator-config.yaml>
```

If `olorin` is not on PATH, use the first of these that works:

```sh
go run github.com/meal/olorin/cmd/olorin@latest validate --knowledge <dir>
go run github.com/meal/olorin/cmd/olorin@main validate --knowledge <dir>
docker run --rm -v "$PWD/<dir>:/knowledge:ro" -v "$PWD/<operator-config.yaml>:/config.yaml:ro" \
  ghcr.io/meal/olorin:<version> validate --knowledge /knowledge --config /config.yaml
```

Release 0.2.0 and older have no `validate`: they answer with a usage message
that does not list it. Then use `@main` or a newer image. With Docker the
files must be readable by other users, as the image does not run as root.

Exit code 0 prints what was loaded; 1 prints one error naming the file and
the field. Only the first error is reported, so fix it and run again until it
passes. Do not hand over knowledge
that was not validated; if you could not run the validator, say so plainly.
The one exception is a condition you left without a threshold on purpose:
there the expected result is that single error, and you report it as such.

Then read the report and compare it with what you meant to write: the alert,
the service, the action line and, with `--config`, the line saying which
sources' incidents the playbook applies to. "applies to no incident" means
the service is missing from the configuration.

### 5. Check what the validator cannot

Where you were given a Prometheus address you may query, add it to the
validation run:

```sh
olorin validate --knowledge <dir> --config <operator-config.yaml> --prometheus <url>
```

It reads each of the playbook's Prometheus queries as the operator would and
prints one line per query: `available` with the value, `missing`, or `error`
with its class (`multiple_series`: aggregate the expression; `bad_query`: the
PromQL is wrong). Fix the catalogue until every query under `evidence` is
`available`, and check that each value is a sensible one for its unit. A
`missing` query is either a wrong metric name or an expression that has no
value when things are fine; do not hand it over as it is. Use only an address
the person gave you for this; do not go looking for one.

Where you were given none, list the expressions for the person to run.

### 6. Hand over

Finish with:

- the files you wrote or changed
- a table with one row per metric, threshold, target and replica count, and
  where each came from (file and line, dashboard, or "you told me")
- anything you could not verify, every question still open (with the
  condition left without a threshold because of it), and anything still
  needed in the operator configuration
- how to load it: the knowledge files are chart values, set with
  `--set-file knowledge.queries=<dir>/queries.yaml` and
  `--set-file 'knowledge.playbooks.<name>\.yaml=<dir>/playbooks/<name>.yaml'`;
  a changed file restarts the operator
