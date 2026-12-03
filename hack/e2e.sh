#!/usr/bin/env bash
# Cluster smoke test: builds nothing itself (run through `make e2e`, which builds
# the image first). Creates a throw-away kind cluster with its own kubeconfig,
# installs the chart with the test knowledge, posts the captured Grafana
# payloads through a port-forward and checks the resulting Incidents and the
# investigation of the first one: Prometheus is not configured, so it must be
# Partial, with the Deployment's ready replicas measured and no change
# proposed. The cluster is deleted on exit, also on failure and on Ctrl-C.
# ~/.kube/config is never read or written.
set -euo pipefail

CLUSTER=olorin-e2e
NAMESPACE=olorin-system
DEMO_NAMESPACE=staging-demo
DEMO_DEPLOYMENT=demo-worker
PAUSE_IMAGE=registry.k8s.io/pause:3.10.2
PLAYBOOK=test.worker-capacity.yaml
FIRING_FP=4171c96da1dfa8ae
RELEASE=olorin
SOURCE=grafana-demo
TOKEN=e2e-token-$RANDOM$RANDOM
IMAGE_REPO=olorin
IMAGE_TAG=dev
KIND_VERSION=v0.33.0

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
KNOWLEDGE="$ROOT/internal/investigate/testdata/knowledge"
WORK="$(mktemp -d)"
export KUBECONFIG="$WORK/kubeconfig"
PF_PID=""
CLUSTER_CREATED=""
PF_LOG="$WORK/port-forward.log"
PORT=""

kind() { go run "sigs.k8s.io/kind@${KIND_VERSION}" "$@"; }

stop_pf() {
  if [ -n "$PF_PID" ]; then
    kill "$PF_PID" 2>/dev/null || true
    wait "$PF_PID" 2>/dev/null || true
    PF_PID=""
  fi
}

cleanup() {
  local status=$?
  trap - EXIT INT TERM
  stop_pf
  if [ -n "$CLUSTER_CREATED" ] &&
    ! kind delete cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG" >"$WORK/kind-delete.log" 2>&1; then
    echo "WARNING: could not delete kind cluster '$CLUSTER'; delete it with:" >&2
    echo "  go run sigs.k8s.io/kind@${KIND_VERSION} delete cluster --name $CLUSTER" >&2
    cat "$WORK/kind-delete.log" >&2 || true
  fi
  rm -rf "$WORK"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

diagnostics() {
  echo "---- diagnostics ----" >&2
  kubectl -n "$NAMESPACE" get incidents -o yaml >&2 || true
  kubectl -n "$NAMESPACE" get pods -o wide >&2 || true
  kubectl -n "$NAMESPACE" describe pods >&2 || true
  kubectl -n "$NAMESPACE" logs -l app.kubernetes.io/name=olorin --tail=200 >&2 || true
  kubectl -n "$DEMO_NAMESPACE" get deployments,pods,events -o wide >&2 || true
  echo "---- end diagnostics ----" >&2
}

fail() {
  echo "FAIL: $*" >&2
  diagnostics
  exit 1
}

ok() { echo "ok: $*"; }

# wait_for DESCRIPTION TIMEOUT_SECONDS COMMAND...: poll until COMMAND succeeds.
wait_for() {
  local what=$1 timeout=$2
  shift 2
  local deadline=$((SECONDS + timeout))
  until "$@" >/dev/null 2>&1; do
    if [ "$SECONDS" -ge "$deadline" ]; then
      fail "timed out after ${timeout}s waiting for: $what"
    fi
    sleep 1
  done
}

# incident_phases prints the sorted phases, comma-separated; it fails when
# kubectl fails, so an unreachable cluster never reads as "no incidents".
incident_phases() {
  local out
  out="$(kubectl -n "$NAMESPACE" get incidents.olorin.meal.github.io \
    -o jsonpath='{range .items[*]}{.status.phase}{"\n"}{end}')" || return 1
  printf '%s' "$out" | sort | paste -sd, -
}

phases_are() {
  local got
  got="$(incident_phases)" || return 1
  [ "$got" = "$1" ]
}

start_pf() {
  stop_pf
  : >"$PF_LOG"
  kubectl -n "$NAMESPACE" port-forward "svc/$RELEASE" :8080 >"$PF_LOG" 2>&1 &
  PF_PID=$!
  local deadline=$((SECONDS + 60))
  PORT=""
  while [ -z "$PORT" ]; do
    PORT="$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) ->.*/\1/p' "$PF_LOG" | head -n1)"
    if [ -z "$PORT" ]; then
      kill -0 "$PF_PID" 2>/dev/null || fail "port-forward exited: $(cat "$PF_LOG")"
      [ "$SECONDS" -lt "$deadline" ] || fail "port-forward did not start"
      sleep 1
    fi
  done
  # An unknown source answers 404: any HTTP answer proves the path to the pod.
  wait_for "the webhook to answer through the port-forward" 60 \
    bash -c "[ \"\$(curl -s -o /dev/null -w '%{http_code}' -X POST http://127.0.0.1:$PORT/v1/webhooks/grafana/none)\" = 404 ]"
}

# post FILE TOKEN: prints the HTTP status code. FILE is a name in
# testdata/grafana/ or an absolute path.
post() {
  local file=$1
  case "$file" in /*) ;; *) file="$ROOT/testdata/grafana/$file" ;; esac
  curl -s -o /dev/null -w '%{http_code}' -X POST \
    -H "Authorization: Bearer $2" -H 'Content-Type: application/json' \
    --data-binary "@$file" \
    "http://127.0.0.1:$PORT/v1/webhooks/grafana/$SOURCE" || true
}

expect_post() {
  local file=$1 token=$2 want=$3 got
  got="$(post "$file" "$token")"
  [ "$got" = "$want" ] || fail "POST $file: want HTTP $want, got $got"
}

# ---------------------------------------------------------------------------

for tool in docker helm kubectl curl go; do
  command -v "$tool" >/dev/null || { echo "e2e: $tool is required" >&2; exit 2; }
done
docker image inspect "$IMAGE_REPO:$IMAGE_TAG" >/dev/null 2>&1 ||
  { echo "e2e: image $IMAGE_REPO:$IMAGE_TAG not found; run 'make image' (make e2e does)" >&2; exit 2; }

if kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  echo "e2e: removing leftover cluster $CLUSTER"
  kind delete cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG"
fi

CLUSTER_CREATED=1
kind create cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG" --wait 120s
kind load docker-image "$IMAGE_REPO:$IMAGE_TAG" --name "$CLUSTER"

kubectl create namespace "$NAMESPACE"
# The chart creates a Role in the service's namespace, so that namespace must
# exist before the install. The workload is a one-replica Deployment that
# becomes Ready: the operator reads its ready replicas.
kubectl create namespace "$DEMO_NAMESPACE"
kubectl -n "$DEMO_NAMESPACE" create deployment "$DEMO_DEPLOYMENT" --image="$PAUSE_IMAGE" --replicas=1
kubectl -n "$DEMO_NAMESPACE" rollout status "deployment/$DEMO_DEPLOYMENT" --timeout=180s ||
  fail "the $DEMO_DEPLOYMENT Deployment did not become Ready"
kubectl -n "$NAMESPACE" create secret generic olorin-tokens \
  --from-literal="$SOURCE=$TOKEN"

cat >"$WORK/values.yaml" <<VALUES
image:
  repository: $IMAGE_REPO
  tag: $IMAGE_TAG
  pullPolicy: Never
tokens:
  existingSecret: olorin-tokens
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
      services: [{name: $DEMO_DEPLOYMENT, namespace: $DEMO_NAMESPACE}]
      storedLabels: [alertname, service]
VALUES
helm install "$RELEASE" "$ROOT/charts/olorin" --namespace "$NAMESPACE" \
  -f "$WORK/values.yaml" \
  --set-file "knowledge.queries=$KNOWLEDGE/queries.yaml" \
  --set-file "knowledge.playbooks.${PLAYBOOK//./\\.}=$KNOWLEDGE/playbooks/$PLAYBOOK" \
  --wait --timeout 180s ||
  fail "helm install"

# 1. The operator pod is Ready.
kubectl -n "$NAMESPACE" wait --for=condition=Ready pod \
  -l app.kubernetes.io/name=olorin --timeout=120s >/dev/null ||
  fail "operator pod did not become Ready"
ok "operator pod is Ready"

start_pf

# 2. Authentication, then the first firing delivery.
expect_post firing.json wrong-token 401
ok "wrong token answers 401"
phases_are "" || fail "an incident exists after a rejected delivery, or kubectl failed"
expect_post firing.json "$TOKEN" 200
ok "right token answers 200"
wait_for "one Firing incident" 60 phases_are Firing ||
  fail "want one Firing incident, have: $(incident_phases)"
ok "one Incident, phase Firing"

# 2a. The investigation. Prometheus is not configured: the Prometheus records
# are errors of class source_disabled, the Deployment's ready replicas are
# measured, and the decision is to read, never to change.
INC="$(kubectl -n "$NAMESPACE" get incidents.olorin.meal.github.io \
  -l "olorin.meal.github.io/fingerprint=$FIRING_FP" -o jsonpath='{.items[0].metadata.name}')" ||
  fail "cannot read the name of the first incident"
[ -n "$INC" ] || fail "the first incident has no name"
investigation() { kubectl -n "$NAMESPACE" get incidents.olorin.meal.github.io "$INC" -o jsonpath="{.status.investigation$1}"; }
investigated() { [ -n "$(investigation .outcome)" ]; }
wait_for "status.investigation on $INC" 90 investigated
[ "$(investigation .outcome)" = Partial ] ||
  fail "investigation outcome is '$(investigation .outcome)', want Partial"
ok "investigation outcome is Partial"
[ "$(investigation .decision.kind)" = query ] ||
  fail "decision kind is '$(investigation .decision.kind)', want query"
ok "the decision is a query, not an action"
RECORDS="$(kubectl -n "$NAMESPACE" get incidents.olorin.meal.github.io "$INC" \
  -o jsonpath='{range .status.investigation.evidence[*]}{.source}|{.queryID}|{.state}|{.errorClass}|{.value}{"\n"}{end}')" ||
  fail "cannot read the evidence records"
printf '%s\n' "$RECORDS" | grep -qxF 'kubernetes|worker.ready_replicas|available||1' ||
  fail "the Kubernetes record is not 'worker.ready_replicas available, value 1'; records: $RECORDS"
[ "$(printf '%s\n' "$RECORDS" | grep -c '^prometheus|')" -ge 1 ] || fail "no Prometheus records: $RECORDS"
if printf '%s\n' "$RECORDS" | grep '^prometheus|' | grep -qv '|error|source_disabled|$'; then
  fail "a Prometheus record is not error/source_disabled: $RECORDS"
fi
ok "worker.ready_replicas is available (1); every Prometheus record is error/source_disabled"
[ "$(investigation .timelineState)" = Complete ] ||
  fail "timelineState is '$(investigation .timelineState)', want Complete"
TIMELINE="$(kubectl -n "$NAMESPACE" get incidents.olorin.meal.github.io "$INC" \
  -o jsonpath='{range .status.investigation.timeline[*]}{.object}|{.reason}{"\n"}{end}')" ||
  fail "cannot read the timeline"
# Creating the Deployment made its controller scale up a ReplicaSet.
printf '%s\n' "$TIMELINE" | grep -qxF "Deployment/$DEMO_DEPLOYMENT|ScalingReplicaSet" ||
  fail "the timeline has no ScalingReplicaSet event about Deployment/$DEMO_DEPLOYMENT: $TIMELINE"
ok "timelineState is Complete and the timeline holds the Deployment's ScalingReplicaSet event"

# `olorin brief` runs in the operator pod, where the knowledge is mounted. The
# files arrive unchanged, so no "procedure changed" notice may be printed.
kubectl -n "$NAMESPACE" exec "deploy/$RELEASE" -- /olorin brief "$INC" >"$WORK/brief.out" 2>"$WORK/brief.err" ||
  fail "olorin brief exited non-zero: $(cat "$WORK/brief.err")"
grep -qF 'Ready worker replicas: 1 replicas' "$WORK/brief.out" ||
  fail "the brief lacks the ready-replicas fact: $(cat "$WORK/brief.out")"
# The "Missing evidence:" section, up to the blank line that ends it, lists
# every Prometheus record and nothing else.
awk '/^Missing evidence:/ { in_section = 1; next } in_section && /^$/ { exit } in_section' \
  "$WORK/brief.out" >"$WORK/missing.out"
PROM_QUERIES="$(printf '%s\n' "$RECORDS" | awk -F'|' '$1 == "prometheus" { print $2 }')"
[ "$(wc -l <"$WORK/missing.out" | tr -d ' ')" = "$(printf '%s\n' "$PROM_QUERIES" | wc -l | tr -d ' ')" ] ||
  fail "the Missing evidence section does not list exactly the Prometheus records: $(cat "$WORK/missing.out")"
for q in $PROM_QUERIES; do
  grep -qE "^- E[0-9]+ ${q//./\\.}: error \(source_disabled\)\$" "$WORK/missing.out" ||
    fail "the Missing evidence section does not list $q as error (source_disabled): $(cat "$WORK/missing.out")"
done
grep -qF "ScalingReplicaSet" "$WORK/brief.out" ||
  fail "the brief's timeline lacks the ScalingReplicaSet event: $(cat "$WORK/brief.out")"
if grep -qF 'Proposed change' "$WORK/brief.out"; then
  fail "the brief proposes a change: $(cat "$WORK/brief.out")"
fi
if grep -q '^Notice:' "$WORK/brief.out"; then
  fail "the brief starts with a notice (knowledge revisions differ?): $(cat "$WORK/brief.out")"
fi
sed "s/^/  | /" "$WORK/brief.out"
ok "olorin brief shows the ready replicas, lists every Prometheus record under Missing evidence, shows the timeline, proposes no change and prints no notice"

# An alert rule whose name is free text (a space) is stored, not skipped.
# Constructed from firing.json: another alert name and fingerprint.
FREE_FP=e2e0000000000001
sed -e 's/"alertname": "OldestMessageAgeHigh"/"alertname": "High queue age"/' \
  -e "s/\"fingerprint\": \"4171c96da1dfa8ae\"/\"fingerprint\": \"$FREE_FP\"/" \
  "$ROOT/testdata/grafana/firing.json" >"$WORK/constructed-free-text.json"
grep -q "$FREE_FP" "$WORK/constructed-free-text.json" || fail "constructed payload lacks its fingerprint"
expect_post "$WORK/constructed-free-text.json" "$TOKEN" 200
free_text_firing() {
  local got
  got="$(kubectl -n "$NAMESPACE" get incidents.olorin.meal.github.io \
    -l "olorin.meal.github.io/fingerprint=$FREE_FP" \
    -o jsonpath='{range .items[*]}{.spec.alertName}/{.status.phase}{"\n"}{end}')" || return 1
  [ "$got" = "High queue age/Firing" ]
}
wait_for "the free-text alert to be stored and Firing" 60 free_text_firing
wait_for "two Firing incidents" 60 phases_are Firing,Firing ||
  fail "want Firing,Firing, have: $(incident_phases)"
ok "alertname 'High queue age' is stored, phase Firing"

# 3. Restart: the Incident survives, and resolves afterwards.
OLD_POD="$(kubectl -n "$NAMESPACE" get pod -l app.kubernetes.io/name=olorin -o jsonpath='{.items[0].metadata.name}')"
kubectl -n "$NAMESPACE" delete pod "$OLD_POD" --wait=false >/dev/null
stop_pf
phases_are Firing,Firing || fail "the Incidents are gone or changed while the pod restarts: $(incident_phases)"
ok "Incidents still exist while the pod restarts"
new_pod_ready() {
  local name
  name="$(kubectl -n "$NAMESPACE" get pod -l app.kubernetes.io/name=olorin \
    -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' | grep -vx "$OLD_POD" | head -n1)"
  [ -n "$name" ] &&
    [ "$(kubectl -n "$NAMESPACE" get pod "$name" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" = True ]
}
wait_for "the replacement pod to be Ready" 180 new_pod_ready
ok "replacement pod is Ready"
start_pf
expect_post resolved.json "$TOKEN" 200
wait_for "one Resolved incident beside the free-text one" 60 phases_are Firing,Resolved ||
  fail "want Firing,Resolved, have: $(incident_phases)"
ok "after the restart resolved.json gives phase Resolved"

# 4. A re-fire is a new episode.
expect_post refire.json "$TOKEN" 200
wait_for "the re-fire beside the earlier incidents" 60 phases_are Firing,Firing,Resolved ||
  fail "want Firing,Firing,Resolved, have: $(incident_phases)"
ok "refire.json gives a new Incident: the demo series is Resolved and Firing"

# 5. The ServiceAccount cannot read Secrets.
SA="system:serviceaccount:$NAMESPACE:$RELEASE"
answer="$(kubectl -n "$NAMESPACE" auth can-i list secrets --as "$SA" || true)"
[ "$answer" = no ] || fail "ServiceAccount can list Secrets: can-i answered '$answer'"
answer="$(kubectl -n "$NAMESPACE" auth can-i list incidents.olorin.meal.github.io --as "$SA" || true)"
[ "$answer" = yes ] || fail "ServiceAccount cannot list Incidents: can-i answered '$answer'"
ok "ServiceAccount cannot list Secrets (and can list Incidents)"
answer="$(kubectl auth can-i list secrets --all-namespaces --as "$SA" || true)"
[ "$answer" = no ] || fail "ServiceAccount can list Secrets in all namespaces: can-i answered '$answer'"
answer="$(kubectl -n "$DEMO_NAMESPACE" auth can-i get secrets --as "$SA" || true)"
[ "$answer" = no ] || fail "ServiceAccount can get Secrets in $DEMO_NAMESPACE: can-i answered '$answer'"
answer="$(kubectl -n "$DEMO_NAMESPACE" auth can-i list deployments.apps --as "$SA" || true)"
[ "$answer" = no ] || fail "ServiceAccount can list Deployments in $DEMO_NAMESPACE: can-i answered '$answer'"
answer="$(kubectl -n "$DEMO_NAMESPACE" auth can-i get "deployments.apps/$DEMO_DEPLOYMENT" --as "$SA" || true)"
[ "$answer" = yes ] || fail "ServiceAccount cannot get the Deployment in $DEMO_NAMESPACE: can-i answered '$answer'"
ok "ServiceAccount reads Secrets nowhere and may only get the Deployment (and list events) in $DEMO_NAMESPACE"

echo "e2e: passed"
