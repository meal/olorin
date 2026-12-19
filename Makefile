.PHONY: test replay generate envtest-assets test-envtest image demo-image chart-lint e2e demo-e2e demo-video site

CONTROLLER_GEN = go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.23.0
SETUP_ENVTEST  = go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25
ENVTEST_K8S    = 1.37.0
IMAGE          = olorin:dev
DEMO_IMAGE     = olorin-demo:dev

test:
	go test ./...

# Replays the public demo scenarios and prints both briefs. Uses no network at
# run time; the first build downloads one Go module (go.yaml.in/yaml/v4).
replay:
	@go run ./cmd/replay

# Regenerates deepcopy code and the Incident CRD. Needs network on first run
# (downloads controller-gen).
generate:
	$(CONTROLLER_GEN) object paths=./api/...
	$(CONTROLLER_GEN) crd paths=./api/... output:crd:dir=charts/olorin/crds

# Prints the directory holding the kube-apiserver and etcd binaries for
# $(ENVTEST_K8S), downloading them on first use.
envtest-assets:
	@$(SETUP_ENVTEST) use $(ENVTEST_K8S) -p path

# Runs every test, including those that need a real API server. The chart
# tests need helm; without it they would skip, so stop here instead.
test-envtest:
	@command -v helm >/dev/null 2>&1 || { echo "test-envtest: helm is not on PATH; the chart tests need it. Install Helm and run again." >&2; exit 1; }
	KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S) -p path)" go test -count=1 ./...

# Builds the operator image. Needs Docker.
image:
	docker build -t $(IMAGE) .

# Builds the demo workload image. Needs Docker.
demo-image:
	docker build -f Dockerfile.demo -t $(DEMO_IMAGE) .

# Lints the Helm chart with the example values and a placeholder Secret name.
chart-lint:
	helm lint charts/olorin --set tokens.existingSecret=olorin-tokens

# Cluster smoke test: builds the image, creates a throw-away kind cluster with
# its own kubeconfig, installs the chart with triage switched on (logs off)
# and posts the captured payloads. Besides the Incidents and the first one's
# investigation it checks the stored triage records, `olorin report`, a
# second investigation asked for with `olorin reinvestigate`, and what the
# ServiceAccount may do: the lists triage makes in the service namespace, no
# log, no Secret, nothing cluster-wide. Needs Docker, helm and kubectl; kind
# runs through `go run`. Not part of `make test`. The cluster is deleted on
# exit.
e2e: image
	hack/e2e.sh

# Acceptance run of the demo: builds both images, creates a throw-away kind
# cluster with its own kubeconfig, runs the demo workload, Prometheus and the
# replay of recorded model answers and a fake of Slack's API, installs the
# chart with the demo knowledge, the Advisor, triage with log excerpts and
# the Slack process, and checks the operator's conclusion, the model
# assessment and the Slack message in four scenarios with a playbook (A to
# D). A fifth (E) has none: the release is upgraded with the agent, a
# workload is rolled out into a crash loop, and the run checks the triage
# findings, the log excerpt, the agent's assessment (replayed from recordings
# of a real model), the brief, the Slack message, `olorin report`,
# `olorin ask`, a second investigation by `olorin reinvestigate` and
# `olorin mcp`. Last, a restart of the Slack process must post nothing again.
# Needs Docker, helm, kubectl, curl and jq; kind runs through `go run`. The
# cluster is deleted on exit unless KEEP_CLUSTER=1. DEMO_E2E_BREAK=action,
# advice, slack or triage makes the run fail on purpose (the first three at
# A, triage at E).
demo-e2e: image demo-image
	hack/demo-e2e.sh

# Records docs/demo.gif, the terminal recording in the README: runs the demo
# as `make demo-e2e` does and, once it has passed, records real commands
# against its cluster with vhs (hack/demo-video.tape). Needs what demo-e2e
# needs, and vhs. The cluster is deleted on exit.
demo-video: image demo-image
	hack/demo-video.sh --check
	DEMO_E2E_THEN=$(CURDIR)/hack/demo-video.sh hack/demo-e2e.sh

# Assembles the landing page (olorin.io) in _site/: the page, its fonts and
# the demo recording. The Pages workflow publishes that directory.
site:
	mkdir -p _site
	cp -R site/index.html site/fonts _site/
	cp docs/demo.gif _site/
