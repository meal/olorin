# Functions shared by hack/e2e.sh and hack/demo-e2e.sh. Sourcing this file
# only defines functions; it runs nothing and sets no trap.
#
# The sourcing script sets, before it calls any of them:
#   NAME            prefix of its own messages (e2e, demo-e2e)
#   CLUSTER         kind cluster name; KIND_VERSION  kind module version
#   ROOT            repository root; WORK  its temporary directory
#   KUBECONFIG      exported, a file in $WORK (never ~/.kube/config)
#   NAMESPACE, RELEASE, SOURCE   operator namespace, Helm release, source name
#   PF_PID="" CLUSTER_CREATED="" PF_LOG="$WORK/port-forward.log" PORT=""
#   KEEP_ON_EXIT    non-empty: leave the cluster (and $WORK) on exit
# and defines diagnostics(), which fail() calls, and optionally on_keep(),
# which cleanup calls before it reports a kept cluster.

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
  if [ -n "$CLUSTER_CREATED" ] && [ -n "${KEEP_ON_EXIT:-}" ]; then
    # A script may restore its workload and print more commands first; that
    # is best effort and never changes the exit status.
    if declare -F on_keep >/dev/null; then
      on_keep || true
    fi
    echo "$NAME: kept kind cluster '$CLUSTER'. Use it with:"
    printf '  export KUBECONFIG=%q\n' "$KUBECONFIG"
    echo "Delete it with:"
    printf '  go run sigs.k8s.io/kind@%s delete cluster --name %q --kubeconfig %q && rm -rf %q\n' \
      "$KIND_VERSION" "$CLUSTER" "$KUBECONFIG" "$WORK"
    exit "$status"
  fi
  if [ -n "$CLUSTER_CREATED" ] &&
    ! kind delete cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG" >"$WORK/kind-delete.log" 2>&1; then
    # $WORK is kept: the command below needs its kubeconfig (without one,
    # kind would edit the default kubeconfig).
    echo "WARNING: could not delete kind cluster '$CLUSTER'; delete it with:" >&2
    printf '  go run sigs.k8s.io/kind@%s delete cluster --name %q --kubeconfig %q && rm -rf %q\n' \
      "$KIND_VERSION" "$CLUSTER" "$KUBECONFIG" "$WORK" >&2
    cat "$WORK/kind-delete.log" >&2 || true
    exit "$status"
  fi
  rm -rf "$WORK"
  exit "$status"
}

# install_cleanup deletes the cluster and $WORK on every exit, also on failure
# and on Ctrl-C.
install_cleanup() {
  trap cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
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

# require_tools TOOL...: exit 2 naming the first tool that is not on PATH.
require_tools() {
  local tool
  for tool in "$@"; do
    command -v "$tool" >/dev/null || { echo "$NAME: $tool is required" >&2; exit 2; }
  done
}

# require_image IMAGE MAKE_TARGET: exit 2 unless the image was built.
require_image() {
  docker image inspect "$1" >/dev/null 2>&1 ||
    { echo "$NAME: image $1 not found; run 'make $2' (make $NAME does)" >&2; exit 2; }
}

# create_cluster replaces a leftover cluster of the same name and creates a
# fresh one; from here on cleanup deletes it.
create_cluster() {
  if kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
    echo "$NAME: removing leftover cluster $CLUSTER"
    kind delete cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG"
  fi
  CLUSTER_CREATED=1
  kind create cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG" --wait 120s
}

# load_image IMAGE: copies a host image into the cluster's node.
load_image() { kind load docker-image "$1" --name "$CLUSTER"; }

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
