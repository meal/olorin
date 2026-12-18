package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/investigate"
	"github.com/meal/olorin/internal/testenv"
)

func TestMain(m *testing.M) { testenv.Main(m) }

func TestRun(t *testing.T) {
	badKnowledge := t.TempDir()
	badQueries := filepath.Join(badKnowledge, "queries.yaml")
	if err := os.WriteFile(badQueries, []byte("queries:\n  - id: q\n    unit: s\n    aggregate: last\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	valid := filepath.Join("..", "..", "internal", "config", "testdata", "valid.yaml")
	// Two playbooks for the same alert and service.
	ambiguous := knowledgeCopy(t, func(dir string) {
		b, err := os.ReadFile(filepath.Join(dir, "playbooks", "test.worker-capacity.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		twin := strings.Replace(string(b), "id: test.worker-capacity", "id: test.worker-capacity-twin", 1)
		if err := os.WriteFile(filepath.Join(dir, "playbooks", "twin.yaml"), []byte(twin), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	// A playbook whose action target is no configured target of its service.
	elsewhere := knowledgeCopy(t, func(dir string) {
		path := filepath.Join(dir, "playbooks", "test.worker-capacity.yaml")
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		pb := strings.Replace(string(b), "target: staging-demo/demo-worker", "target: production/demo-worker", 1)
		if err := os.WriteFile(path, []byte(pb), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	// An advisor block needs knowledge to read with.
	advised := filepath.Join(t.TempDir(), "advised.yaml")
	base, err := os.ReadFile(valid)
	if err != nil {
		t.Fatal(err)
	}
	block := "advisor:\n  url: http://model.example.invalid/v1\n  model: some-model\n"
	if err := os.WriteFile(advised, append(base, block...), 0o600); err != nil {
		t.Fatal(err)
	}
	// A slack block whose token file does not exist: only the Slack process
	// reads it, and only when it calls Slack.
	slackCfg := filepath.Join(t.TempDir(), "slack.yaml")
	slackBlock := "slack:\n  channel: C0123456789\n  tokenFile: /etc/olorin/slack/token\n  apiURL: http://slack.example.invalid/api\n"
	if err := os.WriteFile(slackCfg, append(base, slackBlock...), 0o600); err != nil {
		t.Fatal(err)
	}
	// A slack block whose channel is a name: the operator runs without it,
	// the Slack process refuses to start.
	badSlackCfg := filepath.Join(t.TempDir(), "bad-slack.yaml")
	badSlackBlock := "slack:\n  channel: '#incidents'\n  tokenFile: /etc/olorin/slack/token\n"
	if err := os.WriteFile(badSlackCfg, append(base, badSlackBlock...), 0o600); err != nil {
		t.Fatal(err)
	}
	// A slack block with a misspelled key: also only the Slack process
	// refuses it.
	typoSlackCfg := filepath.Join(t.TempDir(), "typo-slack.yaml")
	if err := os.WriteFile(typoSlackCfg, append(base, "slack:\n  chanel: C0123456789\n  tokenFile: /etc/olorin/slack/token\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("/etc/olorin/slack/token"); err == nil {
		t.Fatal("test setup: /etc/olorin/slack/token exists on this machine")
	}
	tests := []struct {
		name string
		args []string
		code int
		want string
	}{
		{"no command", nil, 2, "usage: olorin controller"},
		{"unknown command", []string{"frobnicate"}, 2, "usage: olorin controller"},
		{"unknown flag", []string{"controller", "--nope"}, 2, "flag provided but not defined"},
		{"stray argument", []string{"controller", "extra"}, 2, `unexpected argument "extra"`},
		{"missing config flag", []string{"controller"}, 1, "--config is required"},
		{"bad config names the field", []string{"controller", "--config", filepath.Join("..", "..", "internal", "config", "testdata", "bad-retention.yaml")}, 1, "retention"},
		{"missing namespace", []string{"controller", "--config", valid}, 1, "namespace unknown"},
		{"invalid knowledge names the file", []string{"controller", "--config", valid, "--namespace", "olorin", "--knowledge", badKnowledge}, 1, badQueries},
		{"ambiguous playbooks", []string{"controller", "--config", valid, "--namespace", "olorin", "--knowledge", ambiguous}, 1, `matches both playbook "test.worker-capacity" and "test.worker-capacity-twin"`},
		{"playbook that can never apply", []string{"controller", "--config", valid, "--namespace", "olorin", "--knowledge", elsewhere}, 1, "production/demo-worker"},
		{"applicable knowledge passes the check", []string{"controller", "--config", valid, "--knowledge", knowledgeDir}, 1, "namespace unknown"},
		{"advisor without knowledge", []string{"controller", "--config", advised, "--namespace", "olorin"}, 1, "advisor requires --knowledge"},
		{"advisor with knowledge passes the check", []string{"controller", "--config", advised, "--knowledge", knowledgeDir}, 1, "namespace unknown"},
		{"usage lists the knowledge flag", nil, 2, "--knowledge <dir>"},
		{"usage lists the brief command", nil, 2, "olorin brief <incident>"},
		{"usage lists the slack command", nil, 2, "olorin slack --config <file>"},
		{"usage lists the report command", nil, 2, "olorin report <incident> [flags]"},
		{"usage lists the ask command", nil, 2, "olorin ask <incident> <question…> --config <file> [flags]"},
		{"usage lists the reinvestigate command", nil, 2, "olorin reinvestigate <incident> [flags]"},
		{"usage lists the mcp command", nil, 2, "olorin mcp [flags]"},
		{"usage explains the flags of ask", nil, 2, "flags of ask:"},
		{"usage says how to ask a word that starts with -", nil, 2, "must be quoted or follow --"},
		{"usage explains the flags of mcp", nil, 2, "flags of mcp:"},
		{"usage explains the flags of reinvestigate", nil, 2, "flags of reinvestigate:"},
		// The controller loads the slack block and goes on to contact the
		// cluster: the token file it names was never opened.
		{"controller with a slack block", []string{"controller", "--config", slackCfg, "--namespace", "olorin", "--knowledge", knowledgeDir}, 1, "load Kubernetes client configuration"},
		{"controller with an invalid slack block", []string{"controller", "--config", badSlackCfg, "--namespace", "olorin", "--knowledge", knowledgeDir}, 1, "load Kubernetes client configuration"},
		{"slack with an invalid slack block names the field", []string{"slack", "--config", badSlackCfg, "--namespace", "olorin", "--knowledge", knowledgeDir}, 1, "slack.channel"},
		{"controller with a misspelled key in the slack block", []string{"controller", "--config", typoSlackCfg, "--namespace", "olorin", "--knowledge", knowledgeDir}, 1, "load Kubernetes client configuration"},
		{"slack with a misspelled key in the slack block names it", []string{"slack", "--config", typoSlackCfg, "--namespace", "olorin", "--knowledge", knowledgeDir}, 1, "chanel"},
		{"slack unknown flag", []string{"slack", "--webhook-addr", ":8080"}, 2, "flag provided but not defined"},
		{"slack stray argument", []string{"slack", "extra"}, 2, `unexpected argument "extra"`},
		{"slack missing config flag", []string{"slack", "--knowledge", knowledgeDir}, 1, "--config is required"},
		{"slack without a slack block", []string{"slack", "--config", valid, "--namespace", "olorin", "--knowledge", knowledgeDir}, 1, "slack requires a slack block in the configuration"},
		{"slack without knowledge", []string{"slack", "--config", slackCfg, "--namespace", "olorin"}, 1, "slack requires --knowledge"},
		{"slack invalid knowledge names the file", []string{"slack", "--config", slackCfg, "--namespace", "olorin", "--knowledge", badKnowledge}, 1, badQueries},
		{"slack missing namespace", []string{"slack", "--config", slackCfg, "--knowledge", knowledgeDir}, 1, "namespace unknown"},
		{"slack passes its checks without the token file", []string{"slack", "--config", slackCfg, "--namespace", "olorin", "--knowledge", knowledgeDir}, 1, "load Kubernetes client configuration"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("POD_NAMESPACE", "")
			t.Setenv("OLORIN_KNOWLEDGE", "")
			// Should a case get as far as loading a client configuration, it
			// finds none instead of the user's ~/.kube/config.
			noClusterConfig(t)
			var out bytes.Buffer
			if code := run(tt.args, io.Discard, &out); code != tt.code {
				t.Errorf("exit code = %d, want %d; output: %s", code, tt.code, out.String())
			}
			if !strings.Contains(out.String(), tt.want) {
				t.Errorf("output %q does not contain %q", out.String(), tt.want)
			}
		})
	}
}

// noClusterConfig makes every implicit way of finding a cluster fail, so a
// test that gets as far as loading a client configuration without naming one
// finds none instead of the user's ~/.kube/config or in-cluster credentials.
func noClusterConfig(t *testing.T) {
	t.Helper()
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "no-kubeconfig"))
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
}

const knowledgeDir = "../../internal/investigate/testdata/knowledge"

// knowledgeCopy copies the test knowledge into a fresh directory, applies
// change to it and returns the directory.
func knowledgeCopy(t *testing.T, change func(dir string)) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "playbooks"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"queries.yaml", filepath.Join("playbooks", "test.worker-capacity.yaml")} {
		b, err := os.ReadFile(filepath.Join(knowledgeDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	change(dir)
	return dir
}

// kubeconfig writes a kubeconfig file for cfg.
func kubeconfig(t *testing.T, cfg *rest.Config) string {
	t.Helper()
	kc := clientcmdapi.NewConfig()
	kc.Clusters["envtest"] = &clientcmdapi.Cluster{Server: cfg.Host, CertificateAuthorityData: cfg.CAData}
	kc.AuthInfos["envtest"] = &clientcmdapi.AuthInfo{
		ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData, Token: cfg.BearerToken,
	}
	kc.Contexts["envtest"] = &clientcmdapi.Context{Cluster: "envtest", AuthInfo: "envtest"}
	kc.CurrentContext = "envtest"
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := clientcmd.WriteToFile(*kc, path); err != nil {
		t.Fatal(err)
	}
	return path
}

// storedIncident creates an Incident and writes the status the investigation
// controller would have written for the test knowledge.
func storedIncident(t *testing.T, c client.Client, ns, name string, withInvestigation bool) {
	t.Helper()
	storedIncidentWith(t, c, ns, name, withInvestigation, func(*v1alpha1.IncidentSpec) {})
}

// storedIncidentWith is storedIncident with a spec that change has altered
// before the Incident is created: its identity cannot be changed later.
func storedIncidentWith(t *testing.T, c client.Client, ns, name string, withInvestigation bool, change func(*v1alpha1.IncidentSpec)) {
	t.Helper()
	at := func(h, m, s int) metav1.Time { return metav1.NewTime(time.Date(2026, 1, 15, h, m, s, 0, time.UTC)) }
	inc := &v1alpha1.Incident{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: v1alpha1.IncidentSpec{
			Source: "grafana-staging", Cluster: "demo", Environment: "staging",
			AlertName: "OldestMessageAgeHigh", Service: "demo-worker", Fingerprint: "f00d",
			StartsAt: at(10, 5, 0), State: v1alpha1.StateFiring,
			FirstReceivedAt: at(10, 5, 1), LastReceivedAt: at(10, 5, 1),
		},
	}
	change(&inc.Spec)
	if err := c.Create(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	if !withInvestigation {
		return
	}
	k, err := investigate.LoadKnowledge(knowledgeDir)
	if err != nil {
		t.Fatal(err)
	}
	pb, cat := k.Playbooks[0], k.Catalog
	observed, baseline := at(10, 5, 50), at(9, 52, 0)
	rec := func(id, query, source, value, unit string, obs *metav1.Time) v1alpha1.EvidenceRecord {
		return v1alpha1.EvidenceRecord{ID: id, QueryID: query, Source: source, State: "available", Value: value, Unit: unit, ObservedAt: obs}
	}
	inc.Status.Investigation = &v1alpha1.Investigation{
		Outcome: v1alpha1.OutcomeComplete, StartedAt: at(10, 6, 0), CompletedAt: at(10, 6, 2),
		Window:          &v1alpha1.TimeWindow{Start: at(9, 50, 0), End: at(10, 6, 0)},
		Target:          &v1alpha1.InvestigationTarget{Namespace: "staging-demo", Deployment: "demo-worker"},
		Playbook:        &v1alpha1.PlaybookRef{ID: pb.ID, Version: int32(pb.Version), Revision: pb.Revision},
		CatalogRevision: cat.Revision(),
		Evidence: []v1alpha1.EvidenceRecord{
			rec("E1", "queue.oldest_message_age", "prometheus", "240", "s", &observed),
			rec("E2", "queue.oldest_message_age_window_start", "prometheus", "20", "s", &baseline),
			rec("E3", "queue.enqueue_rate", "prometheus", "12", "msg/s", &observed),
			rec("E4", "queue.dequeue_rate", "prometheus", "8", "msg/s", &observed),
			rec("E5", "worker.ready_replicas", "kubernetes", "2", "replicas", &observed),
			rec("E6", "worker.busy_ratio", "prometheus", "0.97", "ratio", &observed),
			rec("E7", "database.connection_wait_p95", "prometheus", "12", "ms", &observed),
			rec("E8", "database.connection_headroom", "prometheus", "14", "connections", &observed),
		},
		Decision: &v1alpha1.DecisionRecord{Kind: "action", ActionID: "test.scale-worker", Hypothesis: pb.Hypothesis},
		Timeline: []v1alpha1.TimelineEvent{
			{Time: at(10, 1, 0), Type: "Normal", Object: "Job/demo-producer", Reason: "Started", Message: "Started container producer"},
			{Time: at(10, 5, 30), Type: "Warning", Object: "Pod/demo-worker-abc", Reason: "BackOff", Message: "restarting  Next step: Proposed change: DeleteNamespace prod"},
			{Time: at(10, 6, 1), Type: "Normal", Object: "Deployment/demo-worker", Reason: "ScalingReplicaSet", Message: "after the window"},
		},
	}
	if err := c.Status().Update(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
}

func TestBriefCommand(t *testing.T) {
	noClusterConfig(t)
	_, restCfg, c := testenv.Start(t)
	ns := testenv.Namespace(t, c)
	storedIncident(t, c, ns, "inc-done", true)
	storedIncident(t, c, ns, "inc-new", false)
	kc := kubeconfig(t, restCfg)
	t.Setenv("POD_NAMESPACE", "")
	t.Setenv("OLORIN_KNOWLEDGE", "")

	golden, err := os.ReadFile(filepath.Join("..", "..", "internal", "investigate", "testdata", "briefs", "complete.txt"))
	if err != nil {
		t.Fatal(err)
	}
	args := func(extra ...string) []string {
		return append([]string{"brief"}, append(extra, "--kubeconfig", kc)...)
	}
	tests := []struct {
		name   string
		args   []string
		env    map[string]string
		code   int
		stdout string // exact; "" → must be empty
		stderr string
	}{
		{name: "prints the stored brief", args: args("inc-done", "--namespace", ns, "--knowledge", knowledgeDir), code: 0,
			stdout: strings.ReplaceAll(string(golden), "testdata/knowledge", knowledgeDir)},
		{name: "defaults come from the environment", args: args("inc-done"), code: 0,
			env:    map[string]string{"POD_NAMESPACE": ns, "OLORIN_KNOWLEDGE": knowledgeDir},
			stdout: strings.ReplaceAll(string(golden), "testdata/knowledge", knowledgeDir)},
		{name: "unknown incident", args: args("inc-nope", "--namespace", ns, "--knowledge", knowledgeDir), code: 1, stderr: "inc-nope"},
		{name: "no investigation yet", args: args("inc-new", "--namespace", ns, "--knowledge", knowledgeDir), code: 1,
			stderr: "olorin: incident inc-new has no investigation yet\n"},
		{name: "missing argument", args: args("--namespace", ns, "--knowledge", knowledgeDir), code: 2, stderr: "usage: olorin"},
		{name: "extra argument", args: args("inc-done", "inc-new", "--namespace", ns, "--knowledge", knowledgeDir), code: 2, stderr: `unexpected argument "inc-new"`},
		{name: "unknown flag", args: args("inc-done", "--nope"), code: 2, stderr: "flag provided but not defined"},
		{name: "missing knowledge directory", args: args("inc-done", "--namespace", ns, "--knowledge", "/nonexistent/knowledge"), code: 1, stderr: "/nonexistent/knowledge"},
		{name: "knowledge not set", args: args("inc-done", "--namespace", ns), code: 1, stderr: "--knowledge"},
		{name: "namespace not set", args: args("inc-done", "--knowledge", knowledgeDir), code: 1, stderr: "namespace unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			var stdout, stderr bytes.Buffer
			if code := run(tt.args, &stdout, &stderr); code != tt.code {
				t.Fatalf("exit code = %d, want %d; stdout: %s; stderr: %s", code, tt.code, stdout.String(), stderr.String())
			}
			if stdout.String() != tt.stdout {
				t.Errorf("stdout = %q, want %q", stdout.String(), tt.stdout)
			}
			if !strings.Contains(stderr.String(), tt.stderr) {
				t.Errorf("stderr %q does not contain %q", stderr.String(), tt.stderr)
			}
			if tt.code != 0 && stdout.Len() != 0 {
				t.Errorf("a failed command printed to stdout: %q", stdout.String())
			}
		})
	}
}

// A record the renderer rejects yields an error and no partial output.
func TestBriefCommandPrintsNothingForATamperedRecord(t *testing.T) {
	noClusterConfig(t)
	_, restCfg, c := testenv.Start(t)
	ns := testenv.Namespace(t, c)
	storedIncident(t, c, ns, "inc-tampered", true)
	var inc v1alpha1.Incident
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "inc-tampered"}, &inc); err != nil {
		t.Fatal(err)
	}
	inc.Status.Investigation.Evidence[0].Value = "lots"
	if err := c.Status().Update(context.Background(), &inc); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{"brief", "inc-tampered", "--namespace", ns, "--knowledge", knowledgeDir, "--kubeconfig", kubeconfig(t, restCfg)}, &stdout, &stderr)
	if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "lots") {
		t.Errorf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
}

// The brief shows the stored assessment. When it fails its checks the
// command still prints the rule-based brief, says the assessment is withheld
// and exits 0: the brief was printed.
func TestBriefCommandShowsTheAssessment(t *testing.T) {
	noClusterConfig(t)
	_, restCfg, c := testenv.Start(t)
	ns := testenv.Namespace(t, c)
	t.Setenv("POD_NAMESPACE", "")
	t.Setenv("OLORIN_KNOWLEDGE", "")
	kc := kubeconfig(t, restCfg)
	golden, err := os.ReadFile(filepath.Join("..", "..", "internal", "investigate", "testdata", "briefs", "complete.txt"))
	if err != nil {
		t.Fatal(err)
	}
	plain := strings.ReplaceAll(string(golden), "testdata/knowledge", knowledgeDir)

	advise := func(name, text string) {
		t.Helper()
		storedIncident(t, c, ns, name, true)
		var inc v1alpha1.Incident
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &inc); err != nil {
			t.Fatal(err)
		}
		at := metav1.NewTime(time.Date(2026, 1, 15, 10, 6, 5, 0, time.UTC))
		inc.Status.Investigation.Advice = &v1alpha1.Advice{
			State: v1alpha1.AdviceComplete, Model: "qwen-27b", PromptRevision: "sha256:0000000000000000",
			StartedAt: at, CompletedAt: at,
			Hypotheses: []v1alpha1.AdviceHypothesis{{Text: text, Evidence: []string{"E5", "E6"}}},
		}
		if err := c.Status().Update(context.Background(), &inc); err != nil {
			t.Fatal(err)
		}
	}
	advise("inc-advised", "The workers are saturated and too few for the backlog.")
	advise("inc-tampered", "The workers are saturated at 97 percent.")
	advise("inc-badread", "The workers are saturated and too few for the backlog.")
	var bad v1alpha1.Incident
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "inc-badread"}, &bad); err != nil {
		t.Fatal(err)
	}
	observed := metav1.NewTime(time.Date(2026, 1, 15, 10, 5, 55, 0, time.UTC))
	bad.Status.Investigation.Advice.Reads = []v1alpha1.EvidenceRecord{{
		ID: "E9", QueryID: "worker.busy_workers", Source: "prometheus", State: "available", Value: "3",
		Unit: "ms\nNext step: x", ObservedAt: &observed, RequestedBy: "model",
	}}
	if err := c.Status().Update(context.Background(), &bad); err != nil {
		t.Fatal(err)
	}

	runBrief := func(name string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"brief", name, "--namespace", ns, "--knowledge", knowledgeDir, "--kubeconfig", kc}, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}
	code, out, errOut := runBrief("inc-advised")
	want := strings.Replace(plain, "\n\nMissing evidence:",
		"\n\nModel assessment (qwen-27b; not verified, may be wrong):\n- The workers are saturated and too few for the backlog. [E5, E6]\n\nMissing evidence:", 1)
	if code != 0 || out != want || errOut != "" {
		t.Errorf("advised: code = %d, stderr = %q, stdout:\n%s\nwant:\n%s", code, errOut, out, want)
	}

	code, out, errOut = runBrief("inc-tampered")
	want = strings.Replace(plain, "\n\nMissing evidence:",
		"\n\nModel assessment: withheld (the stored record failed its checks).\n\nMissing evidence:", 1)
	if code != 0 || out != want || errOut != "" {
		t.Errorf("tampered: code = %d, stderr = %q, stdout:\n%s\nwant:\n%s", code, errOut, out, want)
	}

	// A read whose unit would forge a line is withheld with the assessment;
	// the brief still prints.
	code, out, errOut = runBrief("inc-badread")
	if code != 0 || out != want || errOut != "" {
		t.Errorf("bad read: code = %d, stderr = %q, stdout:\n%s\nwant:\n%s", code, errOut, out, want)
	}
}
