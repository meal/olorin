package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/testenv"
)

// lockedBuffer is a buffer two goroutines may use.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// mcpProcess is `olorin mcp` run in this process on pipes, and an MCP client
// of the official SDK connected to them.
type mcpProcess struct {
	session *sdk.ClientSession
	stdin   *io.PipeWriter
	wire    *lockedBuffer // everything the command wrote to stdout
	stderr  *lockedBuffer
	exit    chan int
}

func startMCP(t *testing.T, args ...string) *mcpProcess {
	t.Helper()
	stdin, toStdin := io.Pipe()
	fromStdout, stdout := io.Pipe()
	p := &mcpProcess{stdin: toStdin, wire: &lockedBuffer{}, stderr: &lockedBuffer{}, exit: make(chan int, 1)}
	go func() {
		p.exit <- runWith(append([]string{"mcp"}, args...), stdin, io.MultiWriter(stdout, p.wire), p.stderr)
		// As when the process exits: the client's ends see the pipes close.
		_ = stdin.Close()
		_ = stdout.Close()
	}()
	t.Cleanup(func() {
		_ = toStdin.Close()
		_ = fromStdout.Close()
	})
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "0"}, nil).
		Connect(t.Context(), &sdk.IOTransport{Reader: fromStdout, Writer: toStdin}, nil)
	if err != nil {
		t.Fatalf("connect: %v; stderr: %s", err, p.stderr.String())
	}
	p.session = cs
	return p
}

// stop closes the command's input, as a client that is done does, and
// returns its exit code.
func (p *mcpProcess) stop(t *testing.T) int {
	t.Helper()
	_ = p.stdin.Close()
	select {
	case code := <-p.exit:
		return code
	case <-time.After(15 * time.Second):
		t.Fatal("olorin mcp did not stop when its input closed")
		return -1
	}
}

func (p *mcpProcess) call(t *testing.T, tool string, args map[string]any) *sdk.CallToolResult {
	t.Helper()
	res, err := p.session.CallTool(t.Context(), &sdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s %v: %v", tool, args, err)
	}
	return res
}

// toolText is the single text block of a result.
func toolText(t *testing.T, res *sdk.CallToolResult) string {
	t.Helper()
	if len(res.Content) != 1 {
		t.Fatalf("result has %d content blocks, want 1", len(res.Content))
	}
	text, ok := res.Content[0].(*sdk.TextContent)
	if !ok {
		t.Fatalf("content is %T, want text", res.Content[0])
	}
	return text.Text
}

func TestMCPCommand(t *testing.T) {
	noClusterConfig(t)
	_, restCfg, c := testenv.Start(t)
	ns, other := testenv.Namespace(t, c), testenv.Namespace(t, c)
	kc := kubeconfig(t, restCfg)
	t.Setenv("POD_NAMESPACE", "")
	t.Setenv("OLORIN_KNOWLEDGE", "")
	ctx := context.Background()

	// Three incidents of the served namespace, created oldest name last so
	// that neither the name nor the creation order is the wanted order, and
	// one in a namespace that is not served.
	startedAt := func(minute int) func(*v1alpha1.IncidentSpec) {
		return func(spec *v1alpha1.IncidentSpec) {
			spec.StartsAt = metav1.NewTime(time.Date(2026, 1, 15, 10, minute, 0, 0, time.UTC))
		}
	}
	storedIncident(t, c, ns, "inc-b-done", true) // starts 10:05
	storedIncidentWith(t, c, ns, "inc-c-new", false, startedAt(9))
	storedIncidentWith(t, c, ns, "inc-a-oldest", false, startedAt(1))
	storedIncident(t, c, other, "inc-elsewhere", true)

	p := startMCP(t, "--namespace", ns, "--knowledge", knowledgeDir, "--kubeconfig", kc)

	if info := p.session.InitializeResult().ServerInfo; info.Name != "olorin" || info.Version == "" {
		t.Errorf("server is %+v, want olorin with a version", info)
	}
	tools, err := p.session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if want := []string{"get_incident", "get_incident_brief", "get_incident_report", "list_incidents"}; !slices.Equal(names, want) {
		t.Errorf("tools %v, want %v", names, want)
	}

	// Newest first, and only the served namespace.
	var list struct {
		Matched   int `json:"matched"`
		Incidents []struct {
			Name     string `json:"name"`
			Decision string `json:"decision"`
		} `json:"incidents"`
	}
	res := p.call(t, "list_incidents", nil)
	if res.IsError {
		t.Fatalf("list_incidents failed: %s; stderr: %s", toolText(t, res), p.stderr.String())
	}
	if err := json.Unmarshal([]byte(toolText(t, res)), &list); err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, row := range list.Incidents {
		listed = append(listed, row.Name)
	}
	if want := []string{"inc-c-new", "inc-b-done", "inc-a-oldest"}; !slices.Equal(listed, want) || list.Matched != len(want) {
		t.Errorf("listed %v (matched %d), want %v", listed, list.Matched, want)
	}
	if list.Incidents[1].Decision != "action" {
		t.Errorf("the investigated incident is listed with decision %q", list.Incidents[1].Decision)
	}

	// The brief and the report are the commands' own.
	var cli, cliErr bytes.Buffer
	if code := run([]string{"brief", "inc-b-done", "--namespace", ns, "--knowledge", knowledgeDir, "--kubeconfig", kc}, &cli, &cliErr); code != 0 {
		t.Fatalf("olorin brief: %s", cliErr.String())
	}
	if got := toolText(t, p.call(t, "get_incident_brief", map[string]any{"name": "inc-b-done"})); got != cli.String() || got == "" {
		t.Errorf("brief over MCP:\n%s\nolorin brief prints:\n%s", got, cli.String())
	}
	if got := toolText(t, p.call(t, "get_incident_report", map[string]any{"name": "inc-b-done"})); got != wantReport(t, c, ns, "inc-b-done") {
		t.Errorf("report over MCP:\n%s", got)
	}

	// The stored record, as JSON.
	res = p.call(t, "get_incident", map[string]any{"name": "inc-b-done"})
	if res.IsError || !strings.Contains(toolText(t, res), `"queue.oldest_message_age"`) || !strings.Contains(toolText(t, res), `"test.scale-worker"`) {
		t.Errorf("get_incident: %s", toolText(t, res))
	}

	// An incident without an investigation has a report and no brief, and
	// the client is told so in the server's fixed words.
	if got := toolText(t, p.call(t, "get_incident_report", map[string]any{"name": "inc-c-new"})); got != wantReport(t, c, ns, "inc-c-new") {
		t.Errorf("report of an incident without an investigation:\n%s", got)
	}
	res = p.call(t, "get_incident_brief", map[string]any{"name": "inc-c-new"})
	if !res.IsError || !strings.Contains(toolText(t, res), `incident "inc-c-new" has no investigation yet`) {
		t.Errorf("brief of an incident without an investigation: error %v, %s", res.IsError, toolText(t, res))
	}

	// Unknown, and known only to another namespace: not found, whichever
	// tool asks. The store's errors keep what the server tells them apart by.
	for _, name := range []string{"inc-nope", "inc-elsewhere"} {
		for _, tool := range []string{"get_incident", "get_incident_brief", "get_incident_report"} {
			res := p.call(t, tool, map[string]any{"name": name})
			if want := `incident "` + name + `" not found`; !res.IsError || toolText(t, res) != want {
				t.Errorf("%s %s: error %v, %q, want %q", tool, name, res.IsError, toolText(t, res), want)
			}
		}
	}

	// A stored record the brief rejects: the client learns that it failed,
	// the reason goes to stderr, and the session goes on.
	bad := getIncidentT(t, c, ns, "inc-b-done")
	bad.Status.Investigation.Evidence[0].Value = "lots"
	if err := c.Status().Update(ctx, bad); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"get_incident_brief", "get_incident_report"} {
		res := p.call(t, tool, map[string]any{"name": "inc-b-done"})
		if !res.IsError || !strings.Contains(toolText(t, res), "could not be rendered") || strings.Contains(toolText(t, res), "lots") {
			t.Errorf("%s of a tampered record: error %v, %s", tool, res.IsError, toolText(t, res))
		}
	}
	if !strings.Contains(p.stderr.String(), "lots") {
		t.Errorf("the reason was not logged to stderr: %q", p.stderr.String())
	}
	if res := p.call(t, "list_incidents", map[string]any{"limit": 1}); res.IsError {
		t.Errorf("the session did not survive a failed call: %s", toolText(t, res))
	}

	if code := p.stop(t); code != 0 {
		t.Errorf("exit code %d after the input closed; stderr: %s", code, p.stderr.String())
	}
	// Nothing but protocol on stdout: one JSON-RPC message per line.
	wire := strings.TrimSuffix(p.wire.String(), "\n")
	if wire == "" {
		t.Fatal("nothing was written to stdout")
	}
	for line := range strings.SplitSeq(wire, "\n") {
		var msg struct {
			JSONRPC string `json:"jsonrpc"`
		}
		if err := json.Unmarshal([]byte(line), &msg); err != nil || msg.JSONRPC != "2.0" {
			t.Errorf("stdout holds a line that is not a JSON-RPC message: %q", line)
		}
	}
	// The API server's address is logged at most, never sent.
	if strings.Contains(p.wire.String(), restCfg.Host) {
		t.Errorf("stdout names the API server %s", restCfg.Host)
	}
}

// A store that cannot be opened is refused before anything is served, with
// nothing on stdout: a client would take any byte there for protocol.
func TestMCPCommandRefuses(t *testing.T) {
	noClusterConfig(t)
	t.Setenv("POD_NAMESPACE", "")
	t.Setenv("OLORIN_KNOWLEDGE", "")
	tests := []struct {
		name string
		args []string
		env  map[string]string
		code int
		want string
	}{
		{name: "namespace not set", args: []string{"--knowledge", knowledgeDir}, code: 1, want: "namespace unknown"},
		{name: "knowledge not set", args: []string{"--namespace", "olorin"}, code: 1, want: "--knowledge"},
		{name: "missing knowledge directory", args: []string{"--namespace", "olorin", "--knowledge", "/nonexistent/knowledge"}, code: 1, want: "/nonexistent/knowledge"},
		{name: "no cluster configuration", args: []string{"--namespace", "olorin", "--knowledge", knowledgeDir}, code: 1, want: "load Kubernetes client configuration"},
		{name: "defaults come from the environment", env: map[string]string{"POD_NAMESPACE": "olorin", "OLORIN_KNOWLEDGE": knowledgeDir},
			code: 1, want: "load Kubernetes client configuration"},
		{name: "a kubeconfig that does not exist", args: []string{"--namespace", "olorin", "--knowledge", knowledgeDir, "--kubeconfig", "/nonexistent/kubeconfig"},
			code: 1, want: "/nonexistent/kubeconfig"},
		{name: "stray argument", args: []string{"inc-done"}, code: 2, want: `unexpected argument "inc-done"`},
		{name: "unknown flag", args: []string{"--config", "x"}, code: 2, want: "flag provided but not defined"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			var stdout, stderr bytes.Buffer
			// An input that would block for ever if the command read it.
			stdin, w := io.Pipe()
			defer func() { _ = w.Close() }()
			if code := runWith(append([]string{"mcp"}, tt.args...), stdin, &stdout, &stderr); code != tt.code {
				t.Errorf("exit code = %d, want %d; stderr: %s", code, tt.code, stderr.String())
			}
			if !strings.Contains(stderr.String(), tt.want) {
				t.Errorf("stderr %q does not contain %q", stderr.String(), tt.want)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want nothing", stdout.String())
			}
		})
	}
}

// The store pages through the incidents and still returns them newest
// first; ties in the start time are settled by name.
func TestClusterStoreListsNewestFirstAcrossPages(t *testing.T) {
	noClusterConfig(t)
	_, _, c := testenv.Start(t)
	ns := testenv.Namespace(t, c)
	names := []string{"inc-d", "inc-a", "inc-c", "inc-b", "inc-e"}
	minutes := []int{3, 7, 3, 9, 1}
	for i, name := range names {
		storedIncidentWith(t, c, ns, name, false, func(spec *v1alpha1.IncidentSpec) {
			spec.StartsAt = metav1.NewTime(time.Date(2026, 1, 15, 10, minutes[i], 0, 0, time.UTC))
		})
	}
	s := &clusterStore{c: c, namespace: ns, pageSize: 2}
	got, err := s.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, inc := range got {
		order = append(order, inc.Name)
	}
	if want := []string{"inc-b", "inc-a", "inc-c", "inc-d", "inc-e"}; !slices.Equal(order, want) {
		t.Errorf("listed %v, want %v", order, want)
	}
}

// What the store returns for a missing incident is the API server's own
// error, wrapped: the server needs its status details to tell "no such
// incident" from "this cluster has no incidents".
func TestClusterStoreKeepsTheAPIServersError(t *testing.T) {
	noClusterConfig(t)
	_, _, c := testenv.Start(t)
	ns := testenv.Namespace(t, c)
	s := &clusterStore{c: c, namespace: ns}
	_, err := s.Get(context.Background(), "inc-nope")
	if err == nil || !apierrors.IsNotFound(err) {
		t.Fatalf("Get of a missing incident: %v", err)
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) || status.Status().Details == nil || status.Status().Details.Name != "inc-nope" {
		t.Errorf("the error lost the API server's details: %v", err)
	}
}
