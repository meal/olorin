#!/usr/bin/env bash
# Records docs/demo.gif, the terminal recording at the top of the README, with
# vhs from hack/demo-video.tape. Run it through `make demo-video`:
# hack/demo-e2e.sh runs the demo in its throw-away kind cluster and, once every
# scenario has passed, calls this script (DEMO_E2E_THEN) with that cluster's
# kubeconfig, before it deletes the cluster.
#
#   hack/demo-video.sh --check   only checks the tools and the tape
#
# The recording shows a bare shell in an empty temporary directory: no
# profile, a fixed prompt, and a copy of the cluster's kubeconfig. It refuses
# to run without KUBECONFIG, with the default kubeconfig, or against anything
# but the demo's kind cluster. ~/.kube/config is never read or written.
set -euo pipefail

NAME=demo-video
CLUSTER=olorin-demo
NAMESPACE=olorin-system
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TAPE="$ROOT/hack/demo-video.tape"
OUT="$ROOT/docs/demo.gif"
MAX_BYTES=$((4 * 1024 * 1024))

die() {
  echo "$NAME: $*" >&2
  exit 1
}

for tool in vhs kubectl jq; do
  command -v "$tool" >/dev/null || die "needs $tool on PATH"
done
vhs validate "$TAPE" >/dev/null || die "$TAPE is not a valid tape"
if [ "${1:-}" = --check ]; then
  echo "$NAME: tools and tape are fine"
  exit 0
fi

[ -n "${KUBECONFIG:-}" ] || die "KUBECONFIG is not set; run it through 'make demo-video'"
[ -f "$KUBECONFIG" ] || die "KUBECONFIG is not a file"
case "$KUBECONFIG" in
*:*) die "KUBECONFIG must name one file" ;;
esac
[ ! "$KUBECONFIG" -ef "$HOME/.kube/config" ] || die "refusing to use the default kubeconfig"
context="$(kubectl config current-context)"
[ "$context" = "kind-$CLUSTER" ] || die "the kubeconfig's context is not kind-$CLUSTER"

# The Incidents to show: scenario A (the playbook proposed scaling the worker)
# and scenario B (it asked for the pool's connections and the model assessed).
incidents="$(kubectl -n "$NAMESPACE" get incidents.olorin.meal.github.io -o json)"
pick() { jq -r "[.items[] | select($1) | .metadata.name][0] // empty" <<<"$incidents"; }
A="$(pick '.status.investigation.decision.actionID == "demo.scale-worker"
  and .status.investigation.advice.state == "Complete"')"
B="$(pick '.status.investigation.decision.queryID == "database.pool_connections_by_client"
  and .status.investigation.advice.state == "Complete"
  and (.status.investigation.advice.hypotheses | length) > 0')"
[ -n "$A" ] || die "found no Incident of scenario A with a stored assessment"
[ -n "$B" ] || die "found no Incident of scenario B with a stored assessment"
case "$A$B" in
*[!a-z0-9.-]*) die "unexpected characters in an Incident name" ;;
esac

STAGE="$(mktemp -d)"
trap 'rm -rf "$STAGE"' EXIT
# A copy, so that setting the default namespace leaves the run's own
# kubeconfig as it was.
cp "$KUBECONFIG" "$STAGE/kubeconfig"
chmod 600 "$STAGE/kubeconfig"
KUBECONFIG="$STAGE/kubeconfig" kubectl config set-context --current --namespace "$NAMESPACE" >/dev/null
sed -e "s/@A@/$A/g" -e "s/@B@/$B/g" "$TAPE" >"$STAGE/demo.tape"

echo "$NAME: recording (about two minutes)"
(cd "$STAGE" && KUBECONFIG="$STAGE/kubeconfig" vhs demo.tape >"$STAGE/vhs.log" 2>&1) ||
  die "vhs failed: $(tail -n 20 "$STAGE/vhs.log")"
[ -s "$STAGE/demo.gif" ] || die "vhs wrote no recording"
# The briefs the recording printed from: an empty one means a command in the
# tape failed and the recording shows an error.
for f in a.txt b.txt; do
  grep -q '^Next step: ' "$STAGE/$f" || die "the recorded session did not save a brief in $f"
done
grep -q '^Model assessment (' "$STAGE/b.txt" || die "the recorded brief of scenario B has no model assessment"
size="$(wc -c <"$STAGE/demo.gif" | tr -d ' ')"
[ "$size" -le "$MAX_BYTES" ] || die "the recording is $size bytes, over the limit of $MAX_BYTES"

mkdir -p "$(dirname "$OUT")"
mv "$STAGE/demo.gif" "$OUT"
echo "$NAME: wrote docs/demo.gif ($size bytes)"
