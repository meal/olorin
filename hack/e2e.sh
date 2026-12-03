#!/usr/bin/env bash
# Cluster smoke test: builds nothing itself (run through `make e2e`, which builds
# the image first). Creates a throw-away kind cluster with its own kubeconfig,
# installs the chart, posts the captured Grafana payloads through a
# port-forward and checks the resulting Incidents. The cluster is deleted on
# exit, also on failure and on Ctrl-C. ~/.kube/config is never read or written.
set -euo pipefail

CLUSTER=olorin-e2e
NAMESPACE=olorin-system
RELEASE=olorin
SOURCE=grafana-demo
TOKEN=e2e-token-$RANDOM$RANDOM
IMAGE_REPO=olorin
IMAGE_TAG=dev
KIND_VERSION=v0.33.0

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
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
      services: [{name: demo-worker, namespace: $NAMESPACE}]
      storedLabels: [alertname, service]
VALUES
helm install "$RELEASE" "$ROOT/charts/olorin" --namespace "$NAMESPACE" \
  -f "$WORK/values.yaml" --wait --timeout 180s ||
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

echo "e2e: passed"
