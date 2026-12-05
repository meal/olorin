#!/usr/bin/env bash
# Acceptance run of the demo (run through `make demo-e2e`, which builds both
# images first). Creates a throw-away kind cluster with its own kubeconfig,
# runs the demo workload, a real Prometheus and demo-advisor (a server that
# answers with the recorded answers of a real model) in it, installs the chart
# with the demo knowledge and the Advisor pointed at demo-advisor and, for four
# situations measured live, posts the same alert as a new episode and checks
# what the operator concluded and what the model assessment added:
#   A  workers are the bottleneck      -> propose scaling demo-worker
#   B  the database is the bottleneck  -> read the pool's connections, no change
#   C  Prometheus is down              -> Partial, no change
#   D  the model server is down        -> as B; the assessment Failed
# Before each alert it waits until Prometheus measures that scenario's
# symptom, never for a fixed time. Assertions are on outcomes, decisions,
# evidence states, the stored assessment and brief lines, never on measured
# values (B's Slack message is checked for the 19 connections the reporting
# job is configured to hold).
#
# The chart also runs the Slack process (`olorin slack`) against demo-slack, a
# fake of Slack's API in the cluster that keeps what it receives in memory.
# Each scenario checks, by polling, the message the fake holds for its
# incident: one message per incident, under the ts stored in
# status.delivery, kept current, and closed (Resolved, one thread reply) once
# the next scenario resolves the incident. After the last scenario the Slack
# pod is deleted; its successor must post and reply nothing again.
# With SLACK_TOKEN_FILE and SLACK_CHANNEL set (both or neither) the Slack
# process posts to that channel of a real workspace instead; the token goes
# into a Secret from the file and is never printed, the channel is not
# printed, and only status.delivery is asserted (Delivered, a well-formed ts,
# closed once resolved); the restart check is skipped.
#
# With ADVISOR_URL and ADVISOR_MODEL set (and optionally
# ADVISOR_REASONING_READS and ADVISOR_REASONING_HYPOTHESES) the Advisor uses
# that OpenAI-compatible server instead; it must be reachable from inside the
# kind node. Then only states, cited records and that a Complete assessment
# holds a hypothesis are asserted, never the model's text or the number of
# its hypotheses, and scenario D is skipped.
#
# The cluster is deleted on exit, also on failure and on Ctrl-C; with
# KEEP_CLUSTER=1 it is kept and the commands to use and delete it are printed.
# DEMO_E2E_BREAK=action turns the reporting job on before scenario A, so A
# must fail; DEMO_E2E_BREAK=advice starts demo-advisor with no recordings, so
# A must fail on the assessment; DEMO_E2E_BREAK=slack starts demo-slack with
# another token than the Slack process holds, so A must fail on
# status.delivery.state (all three prove the checks can fail).
# DEMO_E2E_THEN names a program that is run once every scenario has passed,
# with the cluster's kubeconfig and before the cluster is deleted
# (`make demo-video` records the README's terminal recording with it).
# ~/.kube/config is never read or written.
set -euo pipefail

NAME=demo-e2e
CLUSTER=olorin-demo
NAMESPACE=olorin-system
DEMO_NAMESPACE=staging-demo
MONITORING_NAMESPACE=demo-monitoring
SERVICE=demo-worker
DEPLOYMENT=demo-worker
RELEASE=olorin
SOURCE=grafana-demo
TOKEN=demo-token-$RANDOM$RANDOM
IMAGE=olorin:dev
DEMO_IMAGE=olorin-demo:dev
PLAYBOOK=demo.worker-capacity.yaml
FINGERPRINT=d3e0a5c0ffee0001
KIND_VERSION=v0.33.0

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
KNOWLEDGE="$ROOT/examples/demo/knowledge"
MANIFESTS="$ROOT/examples/demo/manifests"
RECORDINGS="$ROOT/testdata/advisor/recordings"
WORK="$(mktemp -d)"
export KUBECONFIG="$WORK/kubeconfig"
PF_PID=""
CLUSTER_CREATED=""
PF_LOG="$WORK/port-forward.log"
PORT=""
KEEP_ON_EXIT=""
[ "${KEEP_CLUSTER:-}" = 1 ] && KEEP_ON_EXIT=1
BREAK="${DEMO_E2E_BREAK:-}"

# shellcheck source=hack/lib.sh
. "$ROOT/hack/lib.sh"
install_cleanup

case "$BREAK" in
"" | action | advice | slack) ;;
*) echo "$NAME: DEMO_E2E_BREAK must be empty, 'action', 'advice' or 'slack', got '$BREAK'" >&2; exit 2 ;;
esac

# Slack: demo-slack, or a real workspace. The channel's value is never
# printed, not even in an error.
SLACK_REAL=""
if [ -n "${SLACK_TOKEN_FILE:-}${SLACK_CHANNEL:-}" ]; then
  [ -n "${SLACK_TOKEN_FILE:-}" ] && [ -n "${SLACK_CHANNEL:-}" ] ||
    { echo "$NAME: set both SLACK_TOKEN_FILE and SLACK_CHANNEL, or neither" >&2; exit 2; }
  [ "$BREAK" != slack ] ||
    { echo "$NAME: DEMO_E2E_BREAK=slack breaks demo-slack, which SLACK_TOKEN_FILE and SLACK_CHANNEL replace" >&2; exit 2; }
  [ -f "$SLACK_TOKEN_FILE" ] && [ -r "$SLACK_TOKEN_FILE" ] && [ -s "$SLACK_TOKEN_FILE" ] ||
    { echo "$NAME: SLACK_TOKEN_FILE is not a readable, non-empty file" >&2; exit 2; }
  [[ "$SLACK_CHANNEL" =~ ^[CG][A-Z0-9]{8,}$ ]] ||
    { echo "$NAME: SLACK_CHANNEL is not a channel ID (C or G, then at least 8 capitals or digits)" >&2; exit 2; }
  SLACK_REAL=1
fi
SLACK_SECRET=olorin-slack
SLACK_SELECTOR="app.kubernetes.io/name=olorin-slack,app.kubernetes.io/instance=$RELEASE"
SLACK_LEASE=olorin-slack
# The fake is read through the API server's service proxy, not a second
# port-forward: lib.sh's cleanup stops only the operator's port-forward.
SLACK_MESSAGES="/api/v1/namespaces/$DEMO_NAMESPACE/services/demo-slack:http/proxy/messages"

# The Advisor: demo-advisor's recorded answers, or a live server.
LIVE="${ADVISOR_URL:-}"
if [ -n "$LIVE" ]; then
  [ -n "${ADVISOR_MODEL:-}" ] || { echo "$NAME: ADVISOR_URL is set but ADVISOR_MODEL is not" >&2; exit 2; }
  [ "$BREAK" != advice ] || { echo "$NAME: DEMO_E2E_BREAK=advice breaks demo-advisor, which ADVISOR_URL replaces" >&2; exit 2; }
  ADV_URL=$ADVISOR_URL
  ADV_MODEL=$ADVISOR_MODEL
else
  ADV_URL=http://demo-advisor.$DEMO_NAMESPACE.svc:8080
  ADV_MODEL=recorded
fi

# on_keep runs when KEEP_CLUSTER=1 leaves the cluster: it brings the workload
# back to its default (Prometheus up, reporting off; scenario C ends with the
# opposite) and prints how to look at the Incidents and their briefs. Best
# effort: lib.sh's cleanup ignores its failures and keeps the run's status.
on_keep() {
  kubectl -n "$MONITORING_NAMESPACE" scale deployment/prometheus --replicas=1 --request-timeout=20s >/dev/null 2>&1 ||
    echo "$NAME: could not scale prometheus back to 1" >&2
  kubectl -n "$DEMO_NAMESPACE" scale deployment/demo-reporting --replicas=0 --request-timeout=20s >/dev/null 2>&1 ||
    echo "$NAME: could not scale demo-reporting back to 0" >&2
  kubectl -n "$DEMO_NAMESPACE" scale deployment/demo-advisor --replicas=1 --request-timeout=20s >/dev/null 2>&1 ||
    echo "$NAME: could not scale demo-advisor back to 1" >&2
  echo "$NAME: Prometheus and demo-advisor are scaled back to 1 and demo-reporting to 0."
  echo "List the Incidents with:"
  printf '  KUBECONFIG=%q kubectl -n %q get incidents.olorin.meal.github.io\n' "$KUBECONFIG" "$NAMESPACE"
  echo "Print the brief of one with:"
  printf '  KUBECONFIG=%q kubectl -n %q exec deploy/%q -- /olorin brief <incident>\n' "$KUBECONFIG" "$NAMESPACE" "$RELEASE"
  if [ -z "$SLACK_REAL" ]; then
    echo "Print the Slack messages demo-slack holds with:"
    printf '  KUBECONFIG=%q kubectl get --raw %q | jq .\n' "$KUBECONFIG" "$SLACK_MESSAGES"
  fi
}

# diagnostics prints the state of the run to stderr; with a real workspace
# the channel ID is replaced by [channel] wherever it appears.
diagnostics() {
  if [ -n "$SLACK_REAL" ]; then
    diagnostics_all 2>&1 | sed "s/$SLACK_CHANNEL/[channel]/g" >&2
  else
    diagnostics_all
  fi
}

diagnostics_all() {
  echo "---- diagnostics ----" >&2
  kubectl -n "$NAMESPACE" get incidents -o yaml >&2 || true
  echo "-- delivery --" >&2
  kubectl -n "$NAMESPACE" get incidents.olorin.meal.github.io -o json 2>/dev/null |
    jq -r '.items[] | "\(.metadata.name) \(.status.phase): \(.status.delivery // {} | tojson)"' >&2 || true
  if [ -z "$SLACK_REAL" ]; then
    echo "-- demo-slack --" >&2
    kubectl get --raw "$SLACK_MESSAGES" 2>/dev/null |
      jq -c '{calls, messages: [.messages[] | {ts, edits, replies, header: .blocks[0].text.text}]}' >&2 || true
    kubectl -n "$DEMO_NAMESPACE" logs -l app=demo-slack --tail=20 >&2 || true
  fi
  echo "-- the Slack process --" >&2
  kubectl -n "$NAMESPACE" logs -l "$SLACK_SELECTOR" --tail=100 >&2 || true
  kubectl -n "$NAMESPACE" get lease "$SLACK_LEASE" -o jsonpath='{.spec.holderIdentity}{"\n"}' >&2 || true
  echo "-- advice --" >&2
  kubectl -n "$NAMESPACE" get incidents.olorin.meal.github.io -o json 2>/dev/null |
    jq -r '.items[] | "\(.metadata.name): \(.status.investigation.advice // {} | {state, errorClass,
      reads: [.reads[]? | {id, queryID, state, errorClass, requestedBy}], hypotheses: ([.hypotheses[]?] | length), dropped} | tojson)"' >&2 || true
  kubectl -n "$NAMESPACE" get pods -o wide >&2 || true
  kubectl -n "$NAMESPACE" describe pods >&2 || true
  kubectl -n "$NAMESPACE" logs -l app.kubernetes.io/name=olorin --tail=200 >&2 || true
  kubectl -n "$DEMO_NAMESPACE" get deployments,pods,events -o wide >&2 || true
  kubectl -n "$DEMO_NAMESPACE" logs deploy/demo-backend --tail=50 >&2 || true
  kubectl -n "$DEMO_NAMESPACE" logs -l app=demo-advisor --tail=50 >&2 || true
  kubectl -n "$DEMO_NAMESPACE" logs -l app=demo-advisor --tail=50 --previous >&2 2>/dev/null || true
  kubectl -n "$MONITORING_NAMESPACE" get deployments,pods,events -o wide >&2 || true
  kubectl -n "$MONITORING_NAMESPACE" logs deploy/prometheus --tail=50 >&2 || true
  echo "---- end diagnostics ----" >&2
}

# expr_of ID prints the PromQL of a catalogue query with this run's target
# substituted, as the operator sends it; it fails (printing nothing) when the
# catalogue has no expr for ID. Callers check, since fail inside $(...) would
# only leave the subshell.
expr_of() {
  local e
  e="$(awk -v id="$1" '$1 == "-" && $2 == "id:" { cur = $3 }
    cur == id && $1 == "expr:" { sub(/^[^:]*expr: /, ""); print; exit }' "$KNOWLEDGE/queries.yaml")"
  [ -n "$e" ] || return 1
  e="${e//\{\{namespace\}\}/$DEMO_NAMESPACE}"
  e="${e//\{\{deployment\}\}/$DEPLOYMENT}"
  printf '%s' "${e//\{\{service\}\}/$SERVICE}"
}

# prom QUERY prints the first sample value of an instant query, run inside the
# Prometheus pod, or nothing (no result, or Prometheus not answering).
prom() {
  local q body
  q="$(jq -rn --arg q "$1" '$q | @uri')"
  body="$(kubectl -n "$MONITORING_NAMESPACE" exec deploy/prometheus -- \
    wget -qO- "http://localhost:9090/api/v1/query?query=$q" 2>/dev/null)" || return 0
  printf '%s' "$body" | jq -r '.data.result[0].value[1] // empty' 2>/dev/null || true
}

# holds VALUE OP [THRESHOLD]: OP is "finite" (a plain number, not NaN or
# ±Inf) or an awk comparison against THRESHOLD; the value must be finite.
holds() {
  [[ "$1" =~ ^-?[0-9]+(\.[0-9]+)?([eE][-+]?[0-9]+)?$ ]] || return 1
  [ "$2" = finite ] && return 0
  awk -v v="$1" -v t="$3" "BEGIN { exit !(v $2 t) }"
}

# wait_symptoms TIMEOUT "QUERY_ID OP [THRESHOLD]"...: polls Prometheus until
# every condition holds at once on two consecutive polls. On timeout it fails
# naming the conditions that did not hold on the last poll, their expressions
# and their last values.
wait_symptoms() {
  local timeout=$1
  shift
  local deadline=$((SECONDS + timeout)) cond id op t q v unmet streak=0
  local -a exprs=()
  for cond in "$@"; do
    read -r id _ <<<"$cond"
    q="$(expr_of "$id")" || fail "no expr for query $id in $KNOWLEDGE/queries.yaml"
    exprs+=("$q")
  done
  echo "waiting (at most ${timeout}s) until, on two consecutive polls: $(printf '%s; ' "$@")"
  while :; do
    unmet=""
    local i=0
    for cond in "$@"; do
      read -r id op t <<<"$cond"
      q="${exprs[$i]}"
      i=$((i + 1))
      v="$(prom "$q")"
      holds "$v" "$op" "$t" ||
        unmet+="$id $op${t:+ $t}: query $q last value '${v:-no result}'; "
    done
    if [ -z "$unmet" ]; then
      streak=$((streak + 1))
      if [ "$streak" -ge 2 ]; then
        ok "Prometheus measures: $(printf '%s; ' "$@")"
        return 0
      fi
    else
      streak=0
    fi
    [ "$SECONDS" -lt "$deadline" ] || fail "timed out after ${timeout}s waiting for: ${unmet:-a second consecutive poll}"
    sleep 2
  done
}

now() { date -u +%Y-%m-%dT%H:%M:%SZ; }

# alert STATUS STARTS_AT [ENDS_AT]: posts one Grafana-shaped delivery (the
# structure of testdata/grafana/firing.json) for the demo alert's series and
# expects 200.
alert() {
  local status=$1 starts=$2 ends=${3:-0001-01-01T00:00:00Z}
  local file="$WORK/alert-$status-${starts//:/}.json"
  jq -n --arg status "$status" --arg starts "$starts" --arg ends "$ends" \
    --arg fp "$FINGERPRINT" --arg service "$SERVICE" '
    {alertname: "OldestMessageAgeHigh", service: $service, environment: "staging"} as $labels
    | {
        receiver: "olorin", status: $status,
        alerts: [{
          status: $status, labels: $labels,
          annotations: {summary: "demo acceptance run"},
          startsAt: $starts, endsAt: $ends,
          generatorURL: "http://localhost:3000/alerting/grafana/demo-age/view?orgId=1",
          fingerprint: $fp, silenceURL: "", dashboardURL: "", panelURL: "",
          ruleUID: "demo-age", values: {A: 1, C: 1}, valueString: "", orgId: 1
        }],
        groupLabels: {alertname: "OldestMessageAgeHigh"},
        commonLabels: $labels, commonAnnotations: {summary: "demo acceptance run"},
        externalURL: "http://localhost:3000/", appVersion: "13.3.2", version: "1",
        groupKey: "{}:{alertname=\"OldestMessageAgeHigh\"}", truncatedAlerts: 0,
        orgId: 1, title: "OldestMessageAgeHigh", state: "alerting", message: ""
      }' >"$file"
  kill -0 "$PF_PID" 2>/dev/null || start_pf
  expect_post "$file" "$TOKEN" 200
}

# firing_incident prints the name of the one Firing Incident of the series.
firing_incident() {
  kubectl -n "$NAMESPACE" get incidents.olorin.meal.github.io \
    -l "olorin.meal.github.io/fingerprint=$FINGERPRINT" \
    -o jsonpath='{range .items[?(@.status.phase=="Firing")]}{.metadata.name}{"\n"}{end}'
}

INC=""
investigation() { kubectl -n "$NAMESPACE" get incidents.olorin.meal.github.io "$INC" -o jsonpath="{.status.investigation$1}"; }
investigated() { [ -n "$(investigation .outcome)" ]; }

# fire PHASES: posts a firing episode starting now, waits for the Incident
# phases to read PHASES, selects the Firing Incident and waits for its
# investigation.
fire() {
  STARTS_AT="$(now)"
  alert firing "$STARTS_AT"
  wait_for "incident phases $1" 60 phases_are "$1" ||
    fail "want incident phases $1, have: $(incident_phases)"
  ok "incident phases are $1"
  INC="$(firing_incident)" || fail "cannot read the Firing incident"
  [ "$(printf '%s\n' "$INC" | grep -c .)" = 1 ] || fail "want one Firing incident, have: '$INC'"
  wait_for "status.investigation on $INC" 90 investigated
  RECORDS="$(kubectl -n "$NAMESPACE" get incidents.olorin.meal.github.io "$INC" \
    -o jsonpath='{range .status.investigation.evidence[*]}{.source}|{.queryID}|{.state}|{.errorClass}{"\n"}{end}')" ||
    fail "cannot read the evidence records"
}

# resolve PHASES: resolves the current episode and waits for PHASES.
resolve() {
  alert resolved "$STARTS_AT" "$(now)"
  wait_for "incident phases $1" 60 phases_are "$1" ||
    fail "want incident phases $1, have: $(incident_phases)"
  ok "the previous episode is Resolved"
}

decision() {
  echo "kind=$(investigation .decision.kind) action=$(investigation .decision.actionID)" \
    "query=$(investigation .decision.queryID) failedCondition=$(investigation .decision.failedCondition)" \
    "outcome=$(investigation .outcome)"
}

# brief runs `olorin brief` in the operator pod, prints it indented and keeps
# it in $WORK/brief.out.
brief() {
  kubectl -n "$NAMESPACE" exec "deploy/$RELEASE" -- /olorin brief "$INC" >"$WORK/brief.out" 2>"$WORK/brief.err" ||
    fail "olorin brief exited non-zero: $(cat "$WORK/brief.err")"
  sed "s/^/  | /" "$WORK/brief.out"
}

# proposes_target FILE: the brief's next step is a proposed change whose
# target is the demo worker.
proposes_target() {
  grep '^Next step: Proposed change: ' "$1" | grep -qF " $DEMO_NAMESPACE/demo-worker "
}

brief_lacks() { ! grep -qE -- "$1" "$WORK/brief.out" || fail "the brief has '$1': $(cat "$WORK/brief.out")"; }
brief_has() { grep -qE -- "$1" "$WORK/brief.out" || fail "the brief lacks '$1': $(cat "$WORK/brief.out")"; }

# --- the model assessment ------------------------------------------------------
# SCEN names the scenario in failure messages. The assessment is written after
# the rest of the investigation, so await_advice polls for it and then keeps
# the investigation as JSON in $WORK/investigation.json for the checks.
SCEN=""
advised() { [ -n "$(investigation .advice.state)" ]; }
inv() { jq -r "$@" "$WORK/investigation.json"; }
advice_summary() {
  inv '.advice | "state=\(.state) errorClass=\(.errorClass // "") reads=[\([.reads[]? |
    "\(.id) \(.queryID) \(.state)\(if .errorClass then " (\(.errorClass))" else "" end) by \(.requestedBy)"] | join(", "))]" +
    " hypotheses=\([.hypotheses[]?] | length) dropped=\(.dropped // 0)"'
}
await_advice() {
  local t=$SECONDS
  # Above the 90 s default budget.
  wait_for "status.investigation.advice on $INC" 150 advised
  kubectl -n "$NAMESPACE" get incidents.olorin.meal.github.io "$INC" -o json |
    jq '.status.investigation' >"$WORK/investigation.json" || fail "cannot read the investigation of $INC"
  ok "the assessment is stored after $((SECONDS - t))s: $(advice_summary)"
}

# advice_state STATE...: the assessment's state is one of STATE.
advice_state() {
  local got want
  got="$(inv '.advice.state')"
  for want in "$@"; do [ "$got" = "$want" ] && return 0; done
  fail "scenario $SCEN: want advice state $*, have $(advice_summary)"
}

# cited_available: every record a hypothesis cites is an available record of
# the investigation or of the assessment's own reads.
cited_available() {
  local bad
  bad="$(inv '([.evidence[]?, .advice.reads[]?] | map(select(.state == "available") | .id)) as $ok
    | [.advice.hypotheses[]?.evidence[] | select(. as $id | $ok | any(. == $id) | not)] | unique | join(" ")')"
  [ -z "$bad" ] || fail "scenario $SCEN: hypotheses cite records that are not available: $bad; $(advice_summary)"
  ok "every record the assessment cites is available"
}

# recorded RECORDING: with demo-advisor, the stored hypotheses are exactly the
# recorded answer's, text and cited records. Not checked against a live model.
recorded() {
  [ -z "$LIVE" ] || return 0
  local want got
  want="$(jq -c '.response.choices[0].message.content | fromjson | .hypotheses | map({text, evidence})' "$RECORDINGS/$1.hypotheses.json")" ||
    fail "cannot read $RECORDINGS/$1.hypotheses.json"
  got="$(jq -c '[.advice.hypotheses[]? | {text, evidence}]' "$WORK/investigation.json")"
  [ "$got" = "$want" ] || fail "scenario $SCEN: stored hypotheses $got, want the recorded $want"
  ok "the stored hypotheses are the recorded answer $1"
}

# hypothesized: a Complete assessment holds at least one hypothesis. The
# recorded answers are compared whole; this is what a live model is held to.
hypothesized() {
  [ "$(inv '[.advice.hypotheses[]?] | length')" -ge 1 ] ||
    fail "scenario $SCEN: a Complete assessment without hypotheses: $(advice_summary)"
  ok "the assessment holds at least one hypothesis"
}

# assessment_shown: the brief has the assessment's header and every stored
# hypothesis.
assessment_shown() {
  grep -qxF "Model assessment ($ADV_MODEL; not verified, may be wrong):" "$WORK/brief.out" ||
    fail "the brief has no model assessment header: $(cat "$WORK/brief.out")"
  local text
  while IFS= read -r text; do
    grep -qF -- "- $text [" "$WORK/brief.out" || fail "the brief does not show the hypothesis '$text': $(cat "$WORK/brief.out")"
  done < <(inv '.advice.hypotheses[]?.text')
}

# playbook_read: the assessment's first read is the operator's read of the
# pool's connections by client, available; sets E_POOL to its ID.
E_POOL=""
playbook_read() {
  [ "$(inv '.advice.reads[0] | "\(.queryID)|\(.requestedBy)|\(.state)"')" = \
    "database.pool_connections_by_client|playbook|available" ] ||
    fail "scenario $SCEN: the first read is not the playbook's available read of database.pool_connections_by_client: $(advice_summary)"
  E_POOL="$(inv '.advice.reads[0].id')"
}

# --- Slack ---------------------------------------------------------------------
# Delivery is asynchronous: every check polls. SLACK_MSGS is the number of
# messages the fake must hold (one per scenario that ran); SLACK_TS is the ts
# stored for $INC. A predicate that does not hold sets WHY.
SLACK_MSGS=0
SLACK_TS=""
WHY=""
TEXT=""

delivery_of() {
  kubectl -n "$NAMESPACE" get incidents.olorin.meal.github.io "$1" -o json | jq -c '.status.delivery // {}'
}
is_closed() { [ "$(kubectl -n "$NAMESPACE" get incidents.olorin.meal.github.io "$1" -o jsonpath='{.status.delivery.closed}')" = true ]; }

# slack_read keeps the fake's GET /messages in $WORK/slack.json.
slack_read() {
  kubectl get --raw "$SLACK_MESSAGES" >"$WORK/slack.json" 2>/dev/null &&
    jq -e '(.calls | type == "number") and (.messages | type == "array")' "$WORK/slack.json" >/dev/null 2>&1
}

# msg TS FILTER applies FILTER to the fake's message TS (null when none);
# `text` is the text of its blocks, one line per line. msg TS message_hash
# prints the message's hash as status.delivery.hash holds it: "sha256:" and
# the digest of the JSON of its text and blocks, as Go's encoding/json writes
# it (no spaces; <, >, &, U+2028 and U+2029 escaped).
msg() {
  if [ "$2" = message_hash ]; then
    # Recomputing Go's hash with jq relies on three things: the fake stores
    # the blocks verbatim, keys in the order Go wrote them; Clean has made
    # every text printable valid UTF-8, so apart from the newlines between
    # lines (\n for both) the only characters jq and Go encode differently
    # are the ones escaped here; and the blocks hold no numbers, whose form
    # jq might change.
    local json
    json="$(msg "$1" '{text, blocks} | tojson | gsub("<"; "\\u003c") | gsub(">"; "\\u003e") | gsub("&"; "\\u0026")
      | gsub("\u2028"; "\\u2028") | gsub("\u2029"; "\\u2029")')" || return 1
    printf 'sha256:%s' "$(printf '%s' "$json" | sha256 | cut -d' ' -f1)"
    return
  fi
  jq -r --arg ts "$1" "def text: [.blocks[]? | (.text.text?, .elements[]?.text?) | strings] | join(\"\\n\");
    first(.messages[] | select(.ts == \$ts)) // null | $2" "$WORK/slack.json"
}
sha256() { if command -v sha256sum >/dev/null; then sha256sum; else shasum -a 256; fi; }

# slack_delivered polls until the Slack process records $INC as Delivered,
# and fails unless its ts is in Slack's format; sets SLACK_TS. A failure
# that needs a person (class auth, channel or rejected) fails at once; a
# transient one (unreachable, timeout, rate_limited), no record yet, or a
# read of the Incident that failed is retried for up to 90 s.
slack_delivered() {
  local d have deadline=$((SECONDS + 90))
  while :; do
    if d="$(delivery_of "$INC")" && jq -e . >/dev/null 2>&1 <<<"$d"; then
      [ "$(jq -r '.state // ""' <<<"$d")" != Delivered ] || break
      have="$(jq -r 'if .state then "\(.state) (errorClass \(.errorClass // "none"), attempts \(.attempts // 0))" else "none" end' <<<"$d")"
      case "$(jq -r '.errorClass // ""' <<<"$d")" in
      auth | channel | rejected) fail "scenario $SCEN: want status.delivery.state Delivered, have $have" ;;
      esac
    else
      have="unknown: the Incident could not be read"
    fi
    [ "$SECONDS" -lt "$deadline" ] ||
      fail "scenario $SCEN: timed out after 90s waiting for status.delivery.state Delivered, have $have"
    sleep 1
  done
  SLACK_TS="$(jq -r '.ts // ""' <<<"$d")"
  [[ "$SLACK_TS" =~ ^[0-9]{10}\.[0-9]{6}$ ]] || fail "scenario $SCEN: status.delivery.ts '$SLACK_TS' is not in Slack's format"
}

# has_line ERE / has_exact LINE: a line of the message's blocks ($TEXT).
has_line() { grep -qE -- "$1" <<<"$TEXT" || { WHY="its blocks have no line matching '$1': $TEXT"; return 1; }; }
has_exact() { grep -qxF -- "$1" <<<"$TEXT" || { WHY="its blocks have no line '$1': $TEXT"; return 1; }; }

# message_holds PREDICATE: the fake holds $SLACK_MSGS messages, one under
# $SLACK_TS, and PREDICATE holds for it.
message_holds() {
  WHY="GET /messages did not answer"
  slack_read || return 1
  local n
  n="$(jq '.messages | length' "$WORK/slack.json")"
  [ "$n" = "$SLACK_MSGS" ] || { WHY="the fake holds $n messages, want $SLACK_MSGS"; return 1; }
  [ "$(msg "$SLACK_TS" .ts)" = "$SLACK_TS" ] || { WHY="the fake holds no message $SLACK_TS"; return 1; }
  local want got
  want="$(delivery_of "$INC" | jq -r '"\(.state) \(.hash)"')"
  got="Delivered $(msg "$SLACK_TS" message_hash)"
  [ "$got" = "$want" ] || { WHY="status.delivery holds '$want', the fake's message hashes to '$got'"; return 1; }
  TEXT="$(msg "$SLACK_TS" text)"
  "$1"
}

# slack_message DESCRIPTION PREDICATE: checks $INC's delivery and, with the
# fake, polls until its message is as PREDICATE wants. With a real workspace
# only status.delivery is checked.
slack_message() {
  slack_delivered
  if [ -n "$SLACK_REAL" ]; then
    ok "status.delivery of $INC: Delivered, ts $SLACK_TS"
    return 0
  fi
  SLACK_MSGS=$((SLACK_MSGS + 1))
  local deadline=$((SECONDS + 60))
  until message_holds "$2"; do
    [ "$SECONDS" -lt "$deadline" ] || fail "scenario $SCEN: timed out after 60s waiting for $1: $WHY"
    sleep 1
  done
  ok "Slack: the fake holds $SLACK_MSGS message(s); $INC's, ts $SLACK_TS (= status.delivery.ts, hash = status.delivery.hash), $1"
}

# slack_closed INCIDENT: once INCIDENT's status.delivery.closed is true, its
# message says Resolved and its thread holds one reply, the closing one.
slack_closed() {
  local ts
  wait_for "status.delivery.closed on $1" 90 is_closed "$1"
  if [ -n "$SLACK_REAL" ]; then
    ok "status.delivery of $1: closed"
    return 0
  fi
  ts="$(delivery_of "$1" | jq -r .ts)"
  slack_read || fail "GET /messages did not answer"
  [ "$(msg "$ts" '.blocks[0].text.text // "" | startswith("✅ Resolved · ")')" = true ] ||
    fail "scenario $SCEN: the message of $1 ($ts) does not say Resolved: $(msg "$ts" '.blocks[0].text.text')"
  [ "$(msg "$ts" '.replies | length')" = 1 ] && [ "$(msg "$ts" '.replies[0] | startswith("Resolved at ")')" = true ] ||
    fail "scenario $SCEN: the thread of $1 ($ts) does not hold exactly one reply 'Resolved at …': $(msg "$ts" '.replies | tojson')"
  # The closing edit always happens (the headline changes), whichever of the
  # assessment and the first post came first.
  [ "$(msg "$ts" .edits)" -ge 1 ] || fail "scenario $SCEN: the closed message of $1 ($ts) was never edited"
  ok "Slack: the message of $1 says Resolved, was edited ($(msg "$ts" .edits) edits) and holds one reply: $(msg "$ts" '.replies[0]')"
}

# The scenarios' messages.
slack_a() {
  has_line '^Next step: Proposed change: .* '"$DEMO_NAMESPACE/demo-worker"' ' &&
    has_exact "Model assessment ($ADV_MODEL; not verified, may be wrong):"
}
slack_b() {
  has_line '^- Database pool connections by client: (.*, )?reporting 19[, ]' &&
    has_line '^Next step: Read: Database pool connections by client '
}
slack_c() {
  has_exact 'Missing evidence:' || return 1
  local rec q class
  for rec in $PROM_RECORDS; do
    IFS='|' read -r _ q _ class <<<"$rec"
    has_line "^- E[0-9]+ ${q//./\\.}: error \\(${class}\\)\$" || return 1
  done
}
slack_d() { has_line '^Model assessment: not available \('; }

# slack_settled: the fake's call count is the same on two polls 5 s apart.
slack_settled() {
  local deadline=$((SECONDS + 90)) prev="" cur
  while :; do
    slack_read || fail "GET /messages did not answer"
    cur="$(jq .calls "$WORK/slack.json")"
    [ "$cur" = "$prev" ] && return 0
    prev=$cur
    [ "$SECONDS" -lt "$deadline" ] || fail "the fake's call count did not settle within 90s (last $cur)"
    sleep 5
  done
}

SLACK_POD=""
# new_slack_pod OLD: a Ready Slack pod other than OLD exists; sets SLACK_POD.
new_slack_pod() {
  SLACK_POD="$(kubectl -n "$NAMESPACE" get pods -l "$SLACK_SELECTOR" -o json | jq -r --arg old "$1" '
    [.items[] | select(.metadata.name != $old and .metadata.deletionTimestamp == null
      and any(.status.conditions[]?; .type == "Ready" and .status == "True")) | .metadata.name] | first // ""')"
  [ -n "$SLACK_POD" ]
}
# slack_leads: the Lease names $SLACK_POD (controller-runtime's identity is
# the pod name, "_" and a UUID).
slack_leads() {
  local holder
  holder="$(kubectl -n "$NAMESPACE" get lease "$SLACK_LEASE" -o jsonpath='{.spec.holderIdentity}')" || return 1
  [[ "$holder" == "${SLACK_POD}_"* ]]
}

# slack_restart deletes the Slack pod and checks that its successor, once it
# leads and the fake's call count has settled, made no call: the call count,
# the messages, their edits and their replies are as they were.
slack_restart() {
  local old before after
  slack_settled
  before="$(jq -c '{calls, messages: [.messages[] | {ts, edits, replies: (.replies | length)}]}' "$WORK/slack.json")"
  old="$(kubectl -n "$NAMESPACE" get pods -l "$SLACK_SELECTOR" -o jsonpath='{.items[*].metadata.name}')" ||
    fail "cannot list the Slack pod"
  [ -n "$old" ] && [ "${old// /}" = "$old" ] || fail "want one Slack pod, have: '$old'"
  kubectl -n "$NAMESPACE" delete pod "$old" --timeout=90s
  wait_for "a new Ready Slack pod" 120 new_slack_pod "$old"
  wait_for "the Lease $SLACK_LEASE to name $SLACK_POD" 60 slack_leads
  ok "the Slack pod $old is replaced by $SLACK_POD, which holds the Lease $SLACK_LEASE"
  slack_settled
  after="$(jq -c '{calls, messages: [.messages[] | {ts, edits, replies: (.replies | length)}]}' "$WORK/slack.json")"
  [ "$after" = "$before" ] ||
    fail "after the restart the fake's call count, messages, edits and replies are $after, want $before"
  ok "Slack: after the restart no call was made: still $(jq .calls <<<"$after") calls, $SLACK_MSGS messages, no new edit or reply"
}

# ---------------------------------------------------------------------------

require_tools docker helm kubectl curl go jq
require_image "$IMAGE" image
require_image "$DEMO_IMAGE" demo-image

RUN_START=$SECONDS
create_cluster
# Prometheus (quay.io/prometheus/prometheus:v3.16.0) is pulled by the node
# itself: `kind load` of a pulled multi-platform image fails with Docker's
# containerd image store.
load_image "$IMAGE"
load_image "$DEMO_IMAGE"

for ns in "$NAMESPACE" "$DEMO_NAMESPACE" "$MONITORING_NAMESPACE"; do
  kubectl create namespace "$ns"
done
# One List of every object of the manifest (kubectl prints one object each).
kubectl create --dry-run=client -o json -f "$MANIFESTS/demo.yaml" |
  jq -s '{apiVersion: "v1", kind: "List", items: [.[] | if .kind == "List" then .items[] else . end]}' >"$WORK/demo.json" ||
  fail "cannot read the demo manifest"
# The token demo-slack accepts, from its manifest.
SLACK_FAKE_TOKEN="$(jq -r '.items[] | select(.kind == "Deployment" and .metadata.name == "demo-slack")
  | .spec.template.spec.containers[0].args[] | select(startswith("--token=")) | ltrimstr("--token=")' "$WORK/demo.json")" &&
  [ -n "$SLACK_FAKE_TOKEN" ] || fail "no --token for demo-slack in $MANIFESTS/demo.yaml"
case "$BREAK" in
advice)
  # demo-advisor reads an empty directory instead of the recordings: it
  # refuses to start, so the operator cannot reach a model.
  echo "DEMO_E2E_BREAK=advice: demo-advisor gets no recordings; scenario A must fail on the assessment"
  broken='if .kind == "Deployment" and .metadata.name == "demo-advisor" then
      .spec.template.spec |= (.volumes = [{name: "empty", emptyDir: {}}]
        | .containers[0].args = ["advisor-replay", "--listen=:8080", "--recordings=/empty"]
        | .containers[0].volumeMounts = [{name: "empty", mountPath: "/empty"}])
    else . end'
  ;;
slack)
  # demo-slack accepts another token than the one in the Slack Secret, so
  # every call fails with invalid_auth.
  echo "DEMO_E2E_BREAK=slack: demo-slack accepts another token; scenario A must fail on status.delivery.state"
  broken='if .kind == "Deployment" and .metadata.name == "demo-slack" then
      .spec.template.spec.containers[0].args |= map(if startswith("--token=") then . + "-other" else . end)
    else . end'
  ;;
*) broken=. ;;
esac
jq ".items |= map($broken)" "$WORK/demo.json" >"$WORK/demo-applied.json" ||
  fail "cannot write the demo manifest"
kubectl apply -f "$WORK/demo-applied.json" -f "$MANIFESTS/prometheus.yaml"
kubectl -n "$NAMESPACE" create secret generic olorin-tokens --from-literal="$SOURCE=$TOKEN"
# The Slack token: never echoed (kubectl prints only the Secret's name).
if [ -n "$SLACK_REAL" ]; then
  kubectl -n "$NAMESPACE" create secret generic "$SLACK_SECRET" --from-file=token="$SLACK_TOKEN_FILE"
  SLACK_CHANNEL_ID=$SLACK_CHANNEL
else
  kubectl -n "$NAMESPACE" create secret generic "$SLACK_SECRET" --from-literal=token="$SLACK_FAKE_TOKEN"
  SLACK_CHANNEL_ID="$(jq -r '.items[] | select(.kind == "Deployment" and .metadata.name == "demo-slack")
    | .spec.template.spec.containers[0].args[] | select(startswith("--channel=")) | ltrimstr("--channel=")' "$WORK/demo.json")" &&
    [ -n "$SLACK_CHANNEL_ID" ] || fail "no --channel for demo-slack in $MANIFESTS/demo.yaml"
fi

cat >"$WORK/values.yaml" <<VALUES
image:
  repository: ${IMAGE%%:*}
  tag: ${IMAGE##*:}
  pullPolicy: Never
tokens:
  existingSecret: olorin-tokens
slack:
  enabled: true
  existingSecret: $SLACK_SECRET
config:
  retention: 168h
  maxOpenIncidents: 500
  sources:
    - name: $SOURCE
      type: grafana
      tokenFile: /etc/olorin/tokens/$SOURCE
      cluster: demo
      environment: staging
      serviceLabel: service
      services: [{name: $SERVICE, namespace: $DEMO_NAMESPACE, deployment: $DEPLOYMENT}]
      storedLabels: [alertname, service]
  evidence:
    prometheus:
      url: http://prometheus.$MONITORING_NAMESPACE.svc:9090
  advisor:
    url: $(jq -n --arg v "$ADV_URL" '$v')
    model: $(jq -n --arg v "$ADV_MODEL" '$v')
VALUES
if [ -n "${ADVISOR_REASONING_READS:-}${ADVISOR_REASONING_HYPOTHESES:-}" ]; then
  echo "    reasoning:" >>"$WORK/values.yaml"
  [ -z "${ADVISOR_REASONING_READS:-}" ] ||
    echo "      reads: $(jq -n --arg v "$ADVISOR_REASONING_READS" '$v')" >>"$WORK/values.yaml"
  [ -z "${ADVISOR_REASONING_HYPOTHESES:-}" ] ||
    echo "      hypotheses: $(jq -n --arg v "$ADVISOR_REASONING_HYPOTHESES" '$v')" >>"$WORK/values.yaml"
fi
# config.slack; a real workspace uses the default apiURL.
{
  echo "  slack:"
  echo "    channel: $(jq -n --arg v "$SLACK_CHANNEL_ID" '$v')"
  echo "    tokenFile: /etc/olorin/slack/token"
  [ -n "$SLACK_REAL" ] || echo "    apiURL: http://demo-slack.$DEMO_NAMESPACE.svc:8080"
} >>"$WORK/values.yaml"
helm install "$RELEASE" "$ROOT/charts/olorin" --namespace "$NAMESPACE" \
  -f "$WORK/values.yaml" \
  --set-file "knowledge.queries=$KNOWLEDGE/queries.yaml" \
  --set-file "knowledge.playbooks.${PLAYBOOK//./\\.}=$KNOWLEDGE/playbooks/$PLAYBOOK" \
  --wait --timeout 180s ||
  fail "helm install"

DEMO_DEPLOYMENTS="demo-backend demo-worker demo-producer demo-reporting demo-slack"
[ "$BREAK" = advice ] || DEMO_DEPLOYMENTS+=" demo-advisor"
for d in $DEMO_DEPLOYMENTS; do
  kubectl -n "$DEMO_NAMESPACE" rollout status "deployment/$d" --timeout=180s ||
    fail "the $d Deployment did not roll out"
done
# The node pulls Prometheus from quay.io, which can be slow on a cold CI runner.
kubectl -n "$MONITORING_NAMESPACE" rollout status deployment/prometheus --timeout=300s ||
  fail "the prometheus Deployment did not roll out"
kubectl -n "$NAMESPACE" rollout status "deployment/$RELEASE" --timeout=120s ||
  fail "the operator did not roll out"
kubectl -n "$NAMESPACE" rollout status "deployment/$RELEASE-slack" --timeout=120s ||
  fail "the Slack process did not roll out"
ok "the operator, the Slack process, the demo workload and Prometheus are running ($((SECONDS - RUN_START))s)"
if [ -n "$SLACK_REAL" ]; then
  echo "the Slack process posts to the channel in SLACK_CHANNEL; only status.delivery is checked"
elif [ "$BREAK" = slack ]; then
  echo "DEMO_E2E_BREAK=slack: demo-slack refuses the Slack process's token; A must fail on status.delivery.state"
else
  ok "the Slack process posts to demo-slack"
fi
if [ -n "$LIVE" ]; then
  echo "the Advisor uses the model $ADV_MODEL at the address in ADVISOR_URL"
elif [ "$BREAK" = advice ]; then
  echo "DEMO_E2E_BREAK=advice: demo-advisor has no recordings; A must fail on the assessment"
else
  ok "the Advisor uses demo-advisor's recorded answers"
fi
start_pf
# The catalogue entries the model may choose besides the playbook's.
wait_symptoms 120 "database.pool_connections_in_use finite" "worker.busy_workers finite"

if [ "$BREAK" = action ]; then
  echo "DEMO_E2E_BREAK=action: turning the reporting job on before scenario A; A must fail"
  kubectl -n "$DEMO_NAMESPACE" scale deployment/demo-reporting --replicas=1
  kubectl -n "$DEMO_NAMESPACE" rollout status deployment/demo-reporting --timeout=120s
fi

# --- A: workers are the bottleneck --------------------------------------------
echo "=== Scenario A: workers are the bottleneck ==="
T=$SECONDS
# The symptom, and every condition of the playbook
# (examples/demo/knowledge/playbooks/demo.worker-capacity.yaml: p95 <= 50,
# headroom >= 5, busy ratio >= 0.9; ready replicas come from the API). The p95
# must be a number: over a minute without acquisitions it is NaN, an error
# that would block the action; "<= 50" holds only for a finite value.
# With DEMO_E2E_BREAK=action the playbook's conditions cannot hold, so only
# the symptom is awaited: the alert is posted and the decision check must fail.
if [ "$BREAK" = action ]; then
  wait_symptoms 360 "queue.oldest_message_age > 30" "queue.dequeue_rate > 0" \
    "database.connection_wait_p95 finite"
else
  wait_symptoms 360 "queue.oldest_message_age > 30" "queue.dequeue_rate > 0" \
    "database.connection_wait_p95 <= 50" "database.connection_headroom >= 5" \
    "worker.busy_ratio >= 0.9"
fi
fire Firing
[ "$(investigation .decision.kind)" = action ] && [ "$(investigation .decision.actionID)" = demo.scale-worker ] ||
  fail "scenario A: want decision action demo.scale-worker, got $(decision)"
ok "the decision is action demo.scale-worker"
[ "$(investigation .outcome)" = Complete ] || fail "scenario A: outcome is '$(investigation .outcome)', want Complete"
[ "$(printf '%s\n' "$RECORDS" | grep -c '|available|')" = 8 ] && [ "$(printf '%s\n' "$RECORDS" | grep -c .)" = 8 ] ||
  fail "scenario A: want eight available evidence records, have: $RECORDS"
ok "outcome Complete, all eight evidence records available"
[ "$(investigation .timelineState)" = Complete ] ||
  fail "scenario A: timelineState is '$(investigation .timelineState)', want Complete"
ok "timelineState is Complete"
SCEN=A
await_advice
brief
# The target must be on the proposal itself: the evidence links name the
# Deployment in every brief.
proposes_target "$WORK/brief.out" ||
  fail "the brief's Next step line does not propose a change to $DEMO_NAMESPACE/demo-worker: $(cat "$WORK/brief.out")"
brief_lacks '^Notice:'
ok "the brief proposes the change to $DEMO_NAMESPACE/demo-worker and prints no notice"
advice_state Complete
[ "$(inv '[.advice.reads[]? | select(.requestedBy == "playbook")] | length')" = 0 ] ||
  fail "scenario A: an action decision has no playbook read, have: $(advice_summary)"
ok "advice Complete, no playbook read"
hypothesized
cited_available
recorded a-scale
[ "$(inv '.decision | "\(.kind) \(.actionID)"')" = "action demo.scale-worker" ] ||
  fail "scenario A: after the assessment the decision is $(inv '.decision | tojson'), want action demo.scale-worker"
assessment_shown
ok "the decision is still action demo.scale-worker; the brief shows the model assessment and still proposes the change"
INC_A=$INC
slack_message "proposing the change to $DEMO_NAMESPACE/demo-worker, with the model assessment" slack_a
DUR_A=$((SECONDS - T))
echo "=== Scenario A passed in ${DUR_A}s ==="

# --- B: the database is the bottleneck ----------------------------------------
echo "=== Scenario B: the database is the bottleneck ==="
T=$SECONDS
resolve Resolved
kubectl -n "$DEMO_NAMESPACE" scale deployment/demo-reporting --replicas=1
kubectl -n "$DEMO_NAMESPACE" rollout status deployment/demo-reporting --timeout=120s ||
  fail "the reporting job did not start"
# The one-minute rate still remembers A's quick acquisitions: wait until the
# p95 is far above the playbook's 50 ms.
wait_symptoms 240 "database.connection_wait_p95 > 100"
fire Firing,Resolved
# Every otherwise branch of the playbook reads the same query, and the
# headroom is also short in B: the condition that blocked tells them apart.
[ "$(investigation .decision.kind)" = query ] &&
  [ "$(investigation .decision.queryID)" = database.pool_connections_by_client ] &&
  [ "$(investigation .decision.failedCondition)" = database.connection_wait_p95 ] ||
  fail "scenario B: want decision query database.pool_connections_by_client blocked by database.connection_wait_p95, got $(decision)"
ok "the decision is query database.pool_connections_by_client, blocked by database.connection_wait_p95"
[ "$(investigation .outcome)" = Complete ] || fail "scenario B: outcome is '$(investigation .outcome)', want Complete"
ok "outcome Complete"
SCEN=B
await_advice
brief
grep '^Next step:' "$WORK/brief.out" | grep -qF 'Database pool connections by client' ||
  fail "the brief's Next step line does not read the pool's connections: $(cat "$WORK/brief.out")"
brief_lacks 'Proposed change'
ok "the brief's next step reads the pool's connections by client; no change proposed"
advice_state Complete
playbook_read
# Captured first: under pipefail an early exit of grep -q could fail jq.
labels="$(inv '.advice.reads[0].rows[]?.label')"
grep -qx reporting <<<"$labels" ||
  fail "scenario B: $E_POOL has no row labelled reporting: $(inv '.advice.reads[0].rows | tojson')"
ok "advice Complete; the first read is the playbook's $E_POOL database.pool_connections_by_client, available, with a row labelled reporting"
[ "$(jq -r --arg id "$E_POOL" '[.advice.hypotheses[]? | select(any(.evidence[]; . == $id))] | length' "$WORK/investigation.json")" -ge 1 ] ||
  fail "scenario B: no hypothesis cites $E_POOL: $(inv '.advice.hypotheses | tojson')"
ok "a hypothesis cites $E_POOL"
hypothesized
cited_available
recorded b-pool
[ "$(inv '.decision | "\(.kind) \(.queryID) \(.failedCondition)"')" = \
  "query database.pool_connections_by_client database.connection_wait_p95" ] ||
  fail "scenario B: after the assessment the decision is $(inv '.decision | tojson')"
grep -E '^- Database pool connections by client: ' "$WORK/brief.out" | grep -E '(: |, )reporting [0-9]' |
  grep -qF "[$E_POOL] (read because the playbook asked)" ||
  fail "the brief has no fact of $E_POOL with the reporting row: $(cat "$WORK/brief.out")"
assessment_shown
ok "the decision is unchanged; the brief shows the table fact $E_POOL and the model assessment"
INC_B=$INC
slack_closed "$INC_A"
slack_message "with the row reporting 19 and the read of the pool's connections as the next step" slack_b
DUR_B=$((SECONDS - T))
echo "=== Scenario B passed in ${DUR_B}s ==="

# --- C: Prometheus is down -----------------------------------------------------
echo "=== Scenario C: Prometheus is down ==="
T=$SECONDS
resolve Resolved,Resolved
kubectl -n "$MONITORING_NAMESPACE" scale deployment/prometheus --replicas=0
prometheus_gone() {
  local pods
  pods="$(kubectl -n "$MONITORING_NAMESPACE" get pods -l app=prometheus -o name)" || return 1
  [ -z "$pods" ]
}
wait_for "the Prometheus pod to be gone" 120 prometheus_gone
ok "Prometheus is scaled to zero and its pod is gone"
fire Firing,Resolved,Resolved
[ "$(investigation .outcome)" = Partial ] || fail "scenario C: outcome is '$(investigation .outcome)', want Partial; $(decision)"
ok "outcome Partial"
printf '%s\n' "$RECORDS" | grep -qxF 'kubernetes|worker.ready_replicas|available|' ||
  fail "scenario C: worker.ready_replicas is not available: $RECORDS"
PROM_RECORDS="$(printf '%s\n' "$RECORDS" | grep '^prometheus|' || true)"
[ "$(printf '%s\n' "$RECORDS" | grep -c .)" = 8 ] && [ "$(printf '%s\n' "$PROM_RECORDS" | grep -c .)" = 7 ] ||
  fail "scenario C: want eight records, seven from Prometheus: $RECORDS"
if printf '%s\n' "$PROM_RECORDS" | grep -qvE '\|error\|(unreachable|timeout|not_attempted)$'; then
  fail "scenario C: a Prometheus record is not error unreachable/timeout/not_attempted: $RECORDS"
fi
printf '%s\n' "$PROM_RECORDS" | grep -qE '\|error\|(unreachable|timeout)$' ||
  fail "scenario C: no Prometheus record is unreachable or timeout: $RECORDS"
ok "worker.ready_replicas available; every Prometheus record is an error (unreachable, timeout or not_attempted)"
[ "$(investigation .decision.kind)" = query ] || fail "scenario C: want a query decision, got $(decision)"
ok "the decision is a query, not an action ($(decision))"
SCEN=C
await_advice
brief
awk '/^Missing evidence:/ { in_section = 1; next } in_section && /^$/ { exit } in_section' \
  "$WORK/brief.out" >"$WORK/missing.out"
for rec in $PROM_RECORDS; do
  IFS='|' read -r _ q _ class <<<"$rec"
  grep -qE "^- E[0-9]+ ${q//./\\.}: error \(${class}\)\$" "$WORK/missing.out" ||
    fail "the Missing evidence section does not list $q as error ($class): $(cat "$WORK/missing.out")"
done
brief_lacks 'Proposed change'
ok "the brief lists every Prometheus record under Missing evidence and proposes no change"
advice_state Complete NoEvidence
cited_available
recorded c-prometheus-down
ok "advice $(inv '.advice.state'); it rests on no record that is not available"
INC_C=$INC
slack_closed "$INC_B"
slack_message "listing every Prometheus record under Missing evidence" slack_c
DUR_C=$((SECONDS - T))
echo "=== Scenario C passed in ${DUR_C}s ==="

# --- D: the model server is down -----------------------------------------------
echo "=== Scenario D: the model server is down ==="
T=$SECONDS
if [ -n "$LIVE" ]; then
  echo "scenario D stops demo-advisor, which ADVISOR_URL replaces: skipped"
  DUR_D=skipped
else
  resolve Resolved,Resolved,Resolved
  # Prometheus comes back with empty storage; the reporting job is still on.
  kubectl -n "$MONITORING_NAMESPACE" scale deployment/prometheus --replicas=1
  kubectl -n "$MONITORING_NAMESPACE" rollout status deployment/prometheus --timeout=180s ||
    fail "Prometheus did not come back"
  kubectl -n "$DEMO_NAMESPACE" scale deployment/demo-advisor --replicas=0
  advisor_gone() {
    local pods
    pods="$(kubectl -n "$DEMO_NAMESPACE" get pods -l app=demo-advisor -o name)" || return 1
    [ -z "$pods" ]
  }
  wait_for "the demo-advisor pod to be gone" 120 advisor_gone
  ok "demo-advisor is scaled to zero and its pod is gone"
  wait_symptoms 300 "queue.oldest_message_age > 30" "database.connection_wait_p95 > 100"
  fire Firing,Resolved,Resolved,Resolved
  [ "$(investigation .decision.kind)" = query ] &&
    [ "$(investigation .decision.queryID)" = database.pool_connections_by_client ] ||
    fail "scenario D: want decision query database.pool_connections_by_client, got $(decision)"
  ok "the decision is query database.pool_connections_by_client"
  SCEN=D
  await_advice
  advice_state Failed
  case "$(inv '.advice.errorClass')" in
  unreachable | timeout) ;;
  *) fail "scenario D: want advice error class unreachable or timeout, have $(advice_summary)" ;;
  esac
  playbook_read
  ok "advice Failed ($(inv '.advice.errorClass')); the playbook's read $E_POOL is stored and available"
  brief
  brief_has '^Model assessment: not available \('
  ok "the brief says the model assessment is not available"
  slack_closed "$INC_C"
  slack_message "saying the model assessment is not available" slack_d
  DUR_D="$((SECONDS - T))s"
fi
echo "=== Scenario D: ${DUR_D} ==="


# --- the Slack process restarts --------------------------------------------------
echo "=== The Slack process restarts ==="
T=$SECONDS
if [ -n "$SLACK_REAL" ]; then
  echo "the restart check counts the fake's messages, which a real workspace replaces: skipped"
  DUR_R=skipped
else
  slack_restart
  DUR_R="$((SECONDS - T))s"
fi
echo "=== The Slack process restarts: ${DUR_R} ==="

echo "demo-e2e: passed (A ${DUR_A}s, B ${DUR_B}s, C ${DUR_C}s, D ${DUR_D}, restart ${DUR_R}, total $((SECONDS - RUN_START))s)"

if [ -n "${DEMO_E2E_THEN:-}" ]; then
  echo "=== $DEMO_E2E_THEN ==="
  "$DEMO_E2E_THEN" || fail "$DEMO_E2E_THEN failed"
fi
