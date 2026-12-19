#!/usr/bin/env bash
# Cluster smoke test: builds nothing itself (run through `make e2e`, which builds
# the image first). Creates a throw-away kind cluster with its own kubeconfig,
# installs the chart with the test knowledge, posts the captured Grafana
# payloads through a port-forward and checks the resulting Incidents and the
# investigation of the first one: Prometheus is not configured, so it must be
# Partial, with the Deployment's ready replicas measured and no change
# proposed. Triage is switched on (without logs): the investigation must hold
# the triage records, `olorin report` must print Markdown, `olorin
# reinvestigate` must lead to a second run, and the ServiceAccount must be
# allowed the lists triage makes in the service namespace and nothing more:
# no log, no Secret, nothing cluster-wide. The cluster is deleted on exit,
# also on failure and on Ctrl-C. ~/.kube/config is never read or written.
set -euo pipefail

NAME=e2e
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
KEEP_ON_EXIT=""

# shellcheck source=hack/lib.sh
. "$ROOT/hack/lib.sh"
install_cleanup

diagnostics() {
  echo "---- diagnostics ----" >&2
  kubectl -n "$NAMESPACE" get incidents -o yaml >&2 || true
  kubectl -n "$NAMESPACE" get pods -o wide >&2 || true
  kubectl -n "$NAMESPACE" describe pods >&2 || true
  kubectl -n "$NAMESPACE" logs -l app.kubernetes.io/name=olorin --tail=200 >&2 || true
  kubectl -n "$DEMO_NAMESPACE" get deployments,pods,events -o wide >&2 || true
  echo "---- end diagnostics ----" >&2
}

# ---------------------------------------------------------------------------

require_tools docker helm kubectl curl go
require_image "$IMAGE_REPO:$IMAGE_TAG" image

create_cluster
load_image "$IMAGE_REPO:$IMAGE_TAG"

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
  triage:
    enabled: true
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
INC="$(kubectl -n "$NAMESPACE" get incidents.olorin.io \
  -l "olorin.io/fingerprint=$FIRING_FP" -o jsonpath='{.items[0].metadata.name}')" ||
  fail "cannot read the name of the first incident"
[ -n "$INC" ] || fail "the first incident has no name"
investigation() { kubectl -n "$NAMESPACE" get incidents.olorin.io "$INC" -o jsonpath="{.status.investigation$1}"; }
investigated() { [ -n "$(investigation .outcome)" ]; }
wait_for "status.investigation on $INC" 90 investigated
[ "$(investigation .outcome)" = Partial ] ||
  fail "investigation outcome is '$(investigation .outcome)', want Partial"
ok "investigation outcome is Partial"
[ "$(investigation .decision.kind)" = query ] ||
  fail "decision kind is '$(investigation .decision.kind)', want query"
ok "the decision is a query, not an action"
RECORDS="$(kubectl -n "$NAMESPACE" get incidents.olorin.io "$INC" \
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
TIMELINE="$(kubectl -n "$NAMESPACE" get incidents.olorin.io "$INC" \
  -o jsonpath='{range .status.investigation.timeline[*]}{.object}|{.reason}{"\n"}{end}')" ||
  fail "cannot read the timeline"
# Creating the Deployment made its controller scale up a ReplicaSet.
printf '%s\n' "$TIMELINE" | grep -qxF "Deployment/$DEMO_DEPLOYMENT|ScalingReplicaSet" ||
  fail "the timeline has no ScalingReplicaSet event about Deployment/$DEMO_DEPLOYMENT: $TIMELINE"
ok "timelineState is Complete and the timeline holds the Deployment's ScalingReplicaSet event"

# 2b. Triage is on: the investigation holds the built-in reads of the
# workload, the first two of them (desired and ready replicas) measured.
TRIAGE="$(kubectl -n "$NAMESPACE" get incidents.olorin.io "$INC" \
  -o jsonpath='{range .status.investigation.triage.records[*]}{.id}|{.queryID}|{.state}{"\n"}{end}')" ||
  fail "cannot read the triage records"
for rec in 'T1|triage.replicas_desired|available' 'T2|triage.replicas_ready|available'; do
  grep -qxF "$rec" <<<"$TRIAGE" ||
    fail "status.investigation.triage.records lacks '$rec'; records: $TRIAGE"
done
ok "status.investigation.triage.records holds T1 and T2, both available ($(grep -c . <<<"$TRIAGE") triage records)"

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

# `olorin report` prints Markdown: its first line is the title.
kubectl -n "$NAMESPACE" exec "deploy/$RELEASE" -- /olorin report "$INC" >"$WORK/report.out" 2>"$WORK/report.err" ||
  fail "olorin report exited non-zero: $(cat "$WORK/report.err")"
IFS= read -r TITLE <"$WORK/report.out" || true
[[ "$TITLE" == "# "?* ]] ||
  fail "olorin report does not start with a Markdown heading: $(head -n5 "$WORK/report.out")"
grep -q '^## Workload findings$' "$WORK/report.out" ||
  fail "olorin report has no section 'Workload findings': $(cat "$WORK/report.out")"
ok "olorin report prints Markdown that starts with a heading: $TITLE"

# `olorin reinvestigate` sets the annotation with the operator's own
# permissions; the controller then investigates again and counts the run. The
# incident is still firing here, which a second investigation needs.
run_of() { [ "$(investigation .run)" = "$1" ]; }
[ -z "$(investigation .run)" ] || fail "the first investigation has run '$(investigation .run)', want none (absent means the first)"
kubectl -n "$NAMESPACE" exec "deploy/$RELEASE" -- /olorin reinvestigate "$INC" >"$WORK/reinvestigate.out" 2>"$WORK/reinvestigate.err" ||
  fail "olorin reinvestigate exited non-zero: $(cat "$WORK/reinvestigate.err")"
wait_for "status.investigation.run 2 on $INC" 90 run_of 2
[ "$(investigation .outcome)" = Partial ] ||
  fail "the second investigation's outcome is '$(investigation .outcome)', want Partial"
REQUEST="$(kubectl -n "$NAMESPACE" get incidents.olorin.io "$INC" -o jsonpath='{.metadata.annotations.olorin\.io/reinvestigate}')"
[ -n "$REQUEST" ] && [ "$(investigation .request)" = "$REQUEST" ] ||
  fail "status.investigation.request is '$(investigation .request)', the annotation olorin.io/reinvestigate is '$REQUEST'"
ok "olorin reinvestigate leads to status.investigation.run 2, answering request $REQUEST"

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
  got="$(kubectl -n "$NAMESPACE" get incidents.olorin.io \
    -l "olorin.io/fingerprint=$FREE_FP" \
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
answer="$(kubectl -n "$NAMESPACE" auth can-i list incidents.olorin.io --as "$SA" || true)"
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
answer="$(kubectl -n "$DEMO_NAMESPACE" auth can-i list secrets --as "$SA" || true)"
[ "$answer" = no ] || fail "ServiceAccount can list Secrets in $DEMO_NAMESPACE: can-i answered '$answer'"
ok "ServiceAccount reads Secrets nowhere and may get, not list, the Deployment in $DEMO_NAMESPACE"

# 6. Triage is on, logs are off: the ServiceAccount may make the lists triage
# makes in the service namespace, may not read a container's log, and holds
# no cluster-wide rule.
for resource in pods replicasets.apps horizontalpodautoscalers.autoscaling events; do
  answer="$(kubectl -n "$DEMO_NAMESPACE" auth can-i list "$resource" --as "$SA" || true)"
  [ "$answer" = yes ] || fail "ServiceAccount cannot list $resource in $DEMO_NAMESPACE: can-i answered '$answer'"
done
ok "ServiceAccount may list pods, replicasets, horizontalpodautoscalers and events in $DEMO_NAMESPACE"
# --subresource asks about pods/log itself; "get pods/log" would ask about a
# Pod named log.
answer="$(kubectl -n "$DEMO_NAMESPACE" auth can-i get pods --subresource=log --as "$SA" || true)"
[ "$answer" = no ] || fail "ServiceAccount can get pods/log in $DEMO_NAMESPACE although triage.logs is off: can-i answered '$answer'"
answer="$(kubectl -n "$DEMO_NAMESPACE" auth can-i get pods --as "$SA" || true)"
[ "$answer" = no ] || fail "ServiceAccount can get Pods in $DEMO_NAMESPACE: can-i answered '$answer'"
ok "ServiceAccount may not read a container's log (triage.logs is off) and may not get a Pod"
for resource in pods replicasets.apps horizontalpodautoscalers.autoscaling events deployments.apps incidents.olorin.io; do
  answer="$(kubectl auth can-i list "$resource" --all-namespaces --as "$SA" || true)"
  [ "$answer" = no ] || fail "ServiceAccount can list $resource in all namespaces: can-i answered '$answer'"
done
answer="$(kubectl -n kube-system auth can-i list pods --as "$SA" || true)"
[ "$answer" = no ] || fail "ServiceAccount can list Pods in kube-system: can-i answered '$answer'"
# kubectl warns on stderr that nodes are not namespaced.
answer="$(kubectl auth can-i list nodes --as "$SA" 2>/dev/null || true)"
[ "$answer" = no ] || fail "ServiceAccount can list Nodes: can-i answered '$answer'"
# No ClusterRoleBinding names the ServiceAccount; what a group it is in may do
# cluster-wide (discovery) is not the chart's.
BOUND="$(kubectl get clusterrolebindings \
  -o jsonpath='{range .items[*]}{.metadata.name}{":"}{range .subjects[*]}{" "}{.kind}/{.namespace}/{.name}{end}{"\n"}{end}')" ||
  fail "cannot list the ClusterRoleBindings"
[ -n "$BOUND" ] || fail "the cluster has no ClusterRoleBinding at all; the check below would prove nothing"
if printf '%s\n' "$BOUND" | grep -E " ServiceAccount/$NAMESPACE/$RELEASE( |\$)"; then
  fail "a ClusterRoleBinding names the ServiceAccount $NAMESPACE/$RELEASE"
fi
ok "ServiceAccount has no cluster-wide rule: no ClusterRoleBinding names it and it lists nothing in all namespaces"

echo "e2e: passed"
