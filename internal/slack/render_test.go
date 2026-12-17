package slack

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/investigate"
)

var update = flag.Bool("update", false, "rewrite golden files")

// The stored-investigation fixtures of the brief tests.
var fixtures = filepath.Join("..", "investigate", "testdata")

func knowledge(t *testing.T) *investigate.Knowledge {
	t.Helper()
	k, err := investigate.LoadKnowledge(filepath.Join(fixtures, "knowledge"))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// loadIncident reads a stored Incident from the brief tests' fixtures, fills
// in the revisions of the test knowledge and marks it firing, as the
// incident controller would.
func loadIncident(t *testing.T, name string, k *investigate.Knowledge) *v1alpha1.Incident {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(fixtures, "incidents", name+".yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var inc v1alpha1.Incident
	if err := yaml.UnmarshalStrict(raw, &inc); err != nil {
		t.Fatal(err)
	}
	inv := inc.Status.Investigation
	if inv.Playbook != nil {
		inv.Playbook.Revision = k.Playbooks[0].Revision
	}
	inv.CatalogRevision = k.Catalog.Revision()
	inc.Status.Phase = v1alpha1.PhaseFiring
	return &inc
}

// scenarioA is scenario B's record with a database that is not waiting: every
// condition holds and the playbook proposes to scale the workers.
func scenarioA(t *testing.T, k *investigate.Knowledge) *v1alpha1.Incident {
	t.Helper()
	inc := loadIncident(t, "advised-b", k)
	inc.Name = "inc-a"
	inv := inc.Status.Investigation
	inv.Advice = nil
	inv.Evidence[6].Value = "12" // E7 database.connection_wait_p95, ms
	inv.Decision = &v1alpha1.DecisionRecord{Kind: "action", ActionID: "test.scale-worker", Hypothesis: k.Playbooks[0].Hypothesis}
	return inc
}

// prometheusDown is scenario A with every Prometheus read failed.
func prometheusDown(t *testing.T, k *investigate.Knowledge) *v1alpha1.Incident {
	t.Helper()
	inc := scenarioA(t, k)
	inc.Name = "inc-p"
	inv := inc.Status.Investigation
	inv.Outcome = v1alpha1.OutcomePartial
	for i, r := range inv.Evidence {
		if r.Source == "prometheus" {
			inv.Evidence[i] = v1alpha1.EvidenceRecord{ID: r.ID, QueryID: r.QueryID, Source: r.Source, State: "error", Unit: r.Unit, ErrorClass: "unreachable"}
		}
	}
	inv.Decision = &v1alpha1.DecisionRecord{
		Kind: "query", QueryID: "queue.oldest_message_age", Hypothesis: "Not enough evidence to choose between hypotheses.",
		Missing: []string{"E1", "E2", "E3", "E4", "E6", "E7", "E8"},
	}
	return inc
}

// adviceFailed is scenario B where the model timed out and the playbook's
// own read failed.
func adviceFailed(t *testing.T, k *investigate.Knowledge) *v1alpha1.Incident {
	t.Helper()
	inc := loadIncident(t, "advised-b", k)
	a := inc.Status.Investigation.Advice
	a.State, a.ErrorClass, a.Hypotheses = v1alpha1.AdviceFailed, "timeout", nil
	a.Reads = []v1alpha1.EvidenceRecord{{ID: "E9", QueryID: "database.pool_connections_by_client", Source: "prometheus", State: "error",
		Unit: "connections", ErrorClass: "unreachable", RequestedBy: "playbook"}}
	return inc
}

func resolvedAt(inc *v1alpha1.Incident, at time.Time) *v1alpha1.Incident {
	ended := metav1.NewTime(at)
	inc.Spec.State, inc.Spec.EndsAt = v1alpha1.StateResolved, &ended
	inc.Status.Phase = v1alpha1.PhaseResolved
	inc.Status.Conditions = []metav1.Condition{
		{Type: v1alpha1.ConditionResolved, Status: metav1.ConditionTrue, Reason: "AlertResolved", LastTransitionTime: metav1.NewTime(at.Add(5 * time.Second))},
		{Type: v1alpha1.ConditionSuperseded, Status: metav1.ConditionFalse, Reason: "Resolved", LastTransitionTime: metav1.NewTime(at.Add(5 * time.Second))},
	}
	return inc
}

func superseded(inc *v1alpha1.Incident) *v1alpha1.Incident {
	inc.Status.Phase = v1alpha1.PhaseSuperseded
	inc.Status.Conditions = []metav1.Condition{
		{Type: v1alpha1.ConditionResolved, Status: metav1.ConditionFalse, Reason: "NotResolved", LastTransitionTime: metav1.NewTime(time.Date(2026, 1, 15, 10, 30, 0, 0, time.UTC))},
		{Type: v1alpha1.ConditionSuperseded, Status: metav1.ConditionTrue, Reason: "LaterEpisode", LastTransitionTime: metav1.NewTime(time.Date(2026, 1, 15, 10, 30, 0, 0, time.UTC))},
	}
	return inc
}

func briefOf(t *testing.T, inc *v1alpha1.Incident, k *investigate.Knowledge) brief.Brief {
	t.Helper()
	b, err := investigate.Brief(inc, k)
	if err != nil {
		t.Fatalf("Brief: %v", err)
	}
	if err := brief.Validate(b); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	return b
}

func render(t *testing.T, inc *v1alpha1.Incident, k *investigate.Knowledge) Message {
	t.Helper()
	return Render(inc, briefOf(t, inc, k))
}

// readable is the message as JSON for a person to read: indented, with <, >
// and & as themselves.
func readable(t *testing.T, m Message) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(struct {
		Text   string `json:"text"`
		Blocks any    `json:"blocks"`
	}{m.Text, m.Blocks}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", "messages", name+".json")
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("message differs from %s:\n--- got ---\n%s\n--- want ---\n%s", path, got, want)
	}
}

func TestRenderGoldens(t *testing.T) {
	k := knowledge(t)
	for _, tt := range []struct {
		name string
		inc  func() *v1alpha1.Incident
	}{
		{"scenario-a", func() *v1alpha1.Incident { return scenarioA(t, k) }},
		{"scenario-b", func() *v1alpha1.Incident { return loadIncident(t, "advised-b", k) }},
		{"noprocedure", func() *v1alpha1.Incident { return loadIncident(t, "advised-noprocedure", k) }},
		{"prometheus-down", func() *v1alpha1.Incident { return prometheusDown(t, k) }},
		{"advice-failed", func() *v1alpha1.Incident { return adviceFailed(t, k) }},
		{"resolved", func() *v1alpha1.Incident {
			return resolvedAt(loadIncident(t, "advised-b", k), time.Date(2026, 1, 15, 10, 42, 10, 0, time.UTC))
		}},
		{"superseded", func() *v1alpha1.Incident { return superseded(scenarioA(t, k)) }},
		{"triage-noprocedure", func() *v1alpha1.Incident { return triagedOnly(t, k) }},
		{"triage-action", func() *v1alpha1.Incident { return actionWithTriage(t, k) }},
		{"agent", func() *v1alpha1.Incident { return loadIncident(t, "triage-crashloop", k) }},
		{"fullest", func() *v1alpha1.Incident { return fullest(t, k) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := render(t, tt.inc(), k)
			checkMessage(t, m)
			checkGolden(t, tt.name, readable(t, m))
		})
	}
}

// textObjects walks the JSON of the blocks and returns every text object.
func textObjects(t *testing.T, m Message) []map[string]any {
	t.Helper()
	raw, err := json.Marshal(m.Blocks)
	if err != nil {
		t.Fatal(err)
	}
	var tree any
	if err := json.Unmarshal(raw, &tree); err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			if typ, ok := v["type"].(string); ok && (typ == "plain_text" || typ == "mrkdwn") {
				out = append(out, v)
			}
			for _, c := range v {
				walk(c)
			}
		case []any:
			for _, c := range v {
				walk(c)
			}
		}
	}
	walk(tree)
	return out
}

// checkMessage asserts what holds for every message: Slack's limits, only
// plain_text text objects with emoji off, none of them empty, and no < or >.
func checkMessage(t *testing.T, m Message) {
	t.Helper()
	if n := len(m.Blocks); n == 0 || n > MaxBlocks {
		t.Fatalf("message has %d blocks", n)
	}
	if m.Text == "" || strings.ContainsAny(m.Text, "<>\n") {
		t.Errorf("fallback text %q is empty, holds < or > or is not one line", m.Text)
	}
	for _, o := range textObjects(t, m) {
		text, _ := o["text"].(string)
		if o["type"] != "plain_text" || o["emoji"] != false {
			t.Errorf("text object %v is not plain_text with emoji false", o)
		}
		if text == "" || !utf8.ValidString(text) || strings.ContainsAny(text, "<>") {
			t.Errorf("text object holds %q", text)
		}
		if n := utf8.RuneCountInString(text); n > MaxSection {
			t.Errorf("text object has %d characters", n)
		}
	}
	raw, err := json.Marshal(m.Blocks)
	if err != nil {
		t.Fatal(err)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text *struct {
			Text string `json:"text"`
		} `json:"text"`
		Elements []json.RawMessage `json:"elements"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		t.Fatal(err)
	}
	if blocks[0].Type != "header" || utf8.RuneCountInString(blocks[0].Text.Text) > MaxHeader {
		t.Errorf("first block is %s with %q", blocks[0].Type, blocks[0].Text.Text)
	}
	for _, b := range blocks[1:] {
		switch b.Type {
		case "section":
		case "context":
			if len(b.Elements) == 0 {
				t.Error("context block has no elements")
			}
		default:
			t.Errorf("unexpected block type %s", b.Type)
		}
	}
}

func allText(t *testing.T, m Message) string {
	t.Helper()
	var parts []string
	for _, o := range textObjects(t, m) {
		parts = append(parts, o["text"].(string))
	}
	return strings.Join(parts, "\n")
}

const hostile = "<!channel> <@U123> <http://x|y> *b* &"

// shown is hostile as the message shows it.
const shown = "‹!channel› ‹@U123› ‹http://x|y› *b* &"

func TestRenderHostileText(t *testing.T) {
	k := knowledge(t)
	inc := loadIncident(t, "advised-b", k)
	inc.Spec.AlertName = hostile + "\u202e"
	inc.Spec.Service, inc.Spec.Environment = hostile, hostile

	// Constructed: a playbook hypothesis is compared with the playbook on
	// disk, so a hostile one cannot come through investigate.Brief at equal
	// revisions; the brief is changed after it was built and validated again.
	b := briefOf(t, inc, k)
	b.Hypotheses[0].Text = hostile
	b.Assessment.Hypotheses[0].Text = hostile
	b.Assessment.Model = hostile
	if err := brief.Validate(b); err != nil {
		t.Fatalf("constructed brief: %v", err)
	}

	m := Render(inc, b)
	checkMessage(t, m)
	text := allText(t, m)
	if n := strings.Count(text, shown); n != 6 { // alert name, service, environment, hypothesis, model, model sentence
		t.Errorf("the hostile string is shown %d times, want 6:\n%s", n, text)
	}
	if strings.Contains(text, "\u202e") {
		t.Error("a bidi control character reached the message")
	}
	if !strings.Contains(m.Text, "&amp;") || strings.Contains(m.Text, "<") {
		t.Errorf("fallback text = %q", m.Text)
	}
	if want := "🔴 Firing: " + strings.ReplaceAll(shown, "&", "&amp;") + "  · " + strings.ReplaceAll(shown, "&", "&amp;"); m.Text != want {
		t.Errorf("fallback text = %q, want %q", m.Text, want)
	}

	u := Unbuilt(inc)
	checkMessage(t, u)
	if n := strings.Count(allText(t, u), shown); n != 3 {
		t.Errorf("unbuilt message shows the hostile string %d times, want 3", n)
	}
}

// largestIncident is the largest stored investigation the CRD allows: a
// 256-character alert name, 32 evidence records each a table of 10 rows with
// 63-byte labels, a 512-character playbook hypothesis (shown because the
// procedure changed since), five reads for the assessment and three
// 300-character model sentences.
func largestIncident(t *testing.T, k *investigate.Knowledge) *v1alpha1.Incident {
	t.Helper()
	inc := loadIncident(t, "advised-b", k)
	inc.Name = strings.Repeat("n", 253)
	inc.Spec.AlertName = strings.Repeat("é", v1alpha1.MaxTextLength)
	inc.Spec.Service, inc.Spec.Environment = strings.Repeat("s", 63), strings.Repeat("e", 63)
	inv := inc.Status.Investigation
	inv.Playbook.Revision = "sha256:000000000000" // not the one on disk
	observed := metav1.NewTime(time.Date(2026, 1, 15, 10, 5, 50, 0, time.UTC))
	table := func(id int, requestedBy string) v1alpha1.EvidenceRecord {
		r := v1alpha1.EvidenceRecord{
			ID: fmt.Sprintf("E%d", id), QueryID: "database.pool_connections_by_client", Source: "prometheus",
			State: "available", Unit: "connections", ObservedAt: &observed, Truncated: true, RequestedBy: requestedBy,
		}
		for row := range 10 {
			r.Rows = append(r.Rows, v1alpha1.EvidenceRow{
				Label: fmt.Sprintf("%s-%02d-%02d", strings.Repeat("l", 57), id, row), Value: fmt.Sprintf("12345678901234%02d", 99-row),
			})
		}
		return r
	}
	inv.Evidence = nil
	for id := 1; id <= v1alpha1.MaxEvidenceRecords; id++ {
		inv.Evidence = append(inv.Evidence, table(id, ""))
	}
	inv.Decision = &v1alpha1.DecisionRecord{Kind: "query", QueryID: "database.pool_connections_by_client", Hypothesis: strings.Repeat("h", 512)}
	adv := inv.Advice
	adv.Reads = nil
	for id := 33; id < 33+v1alpha1.MaxAdviceReads; id++ {
		adv.Reads = append(adv.Reads, table(id, "model"))
	}
	adv.Hypotheses = nil
	for range v1alpha1.MaxAdviceHypotheses {
		adv.Hypotheses = append(adv.Hypotheses, v1alpha1.AdviceHypothesis{Text: strings.Repeat("é", v1alpha1.MaxAdviceText), Evidence: []string{"E1", "E33"}})
	}
	return inc
}

// wholeFact is a table fact of largestIncident as the brief words it.
var wholeFact = regexp.MustCompile(`^- Database pool connections by client: (l{57}-\d\d-\d\d \d{16}, ){9}l{57}-\d\d-\d\d \d{16} connections \(more not shown\) \[E\d+\]$`)

func TestRenderLargest(t *testing.T) {
	k := knowledge(t)
	inc := largestIncident(t, k)
	b := briefOf(t, inc, k)
	if b.Assessment == nil || len(b.Assessment.Hypotheses) != 3 || len(b.Facts) != 37 || b.Notice == "" {
		t.Fatalf("the largest record did not build the largest brief: assessment %+v, %d facts, notice %q", b.Assessment, len(b.Facts), b.Notice)
	}
	m := Render(inc, b)
	checkMessage(t, m)

	header := textObjects(t, m)[0]["text"].(string)
	if n := utf8.RuneCountInString(header); n != MaxHeader || !strings.HasPrefix(header, "🔴 Firing · éé") {
		t.Errorf("header has %d characters: %q", n, header)
	}
	if first := textObjects(t, m)[1]["text"].(string); !strings.HasPrefix(first, "Notice: the procedure changed") {
		t.Errorf("the first section is not the notice: %.60q", first)
	}
	cut := 0
	for _, o := range textObjects(t, m)[1:] {
		text := o["text"].(string)
		if strings.HasSuffix(text, CutSuffix) {
			cut++
			// The facts are cut after the last whole fact that fits; one
			// fact of this record is under 1,000 characters.
			if n := utf8.RuneCountInString(text); n > MaxSection || n < MaxSection-1000 {
				t.Errorf("a cut section has %d characters", n)
			}
			lines := strings.Split(text, "\n")
			if last := lines[len(lines)-1]; last != CutSuffix {
				t.Errorf("the cut section ends with %q", last)
			}
			if whole := lines[len(lines)-2]; !wholeFact.MatchString(whole) {
				t.Errorf("the last fact before the cut is not whole: %q", whole)
			}
		}
	}
	if cut != 1 {
		t.Errorf("%d sections were cut, want 1 (the facts)", cut)
	}
	text := allText(t, m)
	if !strings.Contains(text, "Next step: ") || !strings.Contains(text, "olorin brief "+inc.Name) {
		t.Error("the next step or the context line is missing")
	}
}

func TestRenderLeavesOut(t *testing.T) {
	k := knowledge(t)
	inc := scenarioA(t, k)
	at := metav1.NewTime(time.Date(2026, 1, 15, 10, 4, 0, 0, time.UTC))
	inc.Status.Investigation.Timeline = []v1alpha1.TimelineEvent{
		{Time: at, Type: "Normal", Object: "Job/demo-producer", Reason: "Started", Message: "Started container producer"},
		{Time: at, Type: "Warning", Object: "Pod/demo-worker-abc", Reason: "BackOff", Message: "restarting failed container"},
	}
	b := briefOf(t, inc, k)
	if len(b.Timeline) != 2 {
		t.Fatalf("brief has %d timeline events", len(b.Timeline))
	}
	m := Render(inc, b)
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"Started container producer", "restarting failed container", "demo-producer", "demo-worker-abc", "BackOff",
		"prometheus:", "kubernetes:", "Timeline", "Evidence:", "observed", "f00d", "grafana-staging", "sha256:",
	} {
		if bytes.Contains(raw, []byte(s)) {
			t.Errorf("message contains %q", s)
		}
	}
}

func TestHash(t *testing.T) {
	k := knowledge(t)
	base := render(t, loadIncident(t, "advised-b", k), k)
	if again := render(t, loadIncident(t, "advised-b", k), k); again.Hash() != base.Hash() {
		t.Error("equal messages hash differently")
	}
	if h := base.Hash(); !strings.HasPrefix(h, "sha256:") || len(h) != len("sha256:")+64 {
		t.Errorf("hash = %q", h)
	}
	changed := map[string]*v1alpha1.Incident{}
	changed["phase"] = resolvedAt(loadIncident(t, "advised-b", k), time.Date(2026, 1, 15, 10, 42, 0, 0, time.UTC))
	fact := loadIncident(t, "advised-b", k)
	fact.Status.Investigation.Evidence[2].Value = "13" // E3 enqueue rate
	changed["fact"] = fact
	noAdvice := loadIncident(t, "advised-b", k)
	noAdvice.Status.Investigation.Advice = nil
	changed["assessment"] = noAdvice
	for what, inc := range changed {
		if render(t, inc, k).Hash() == base.Hash() {
			t.Errorf("a changed %s leaves the hash as it was", what)
		}
	}
}

func TestUnbuilt(t *testing.T) {
	k := knowledge(t)
	inc := loadIncident(t, "advised-b", k)
	m := Unbuilt(inc)
	checkMessage(t, m)
	if got, want := allText(t, m), "🔴 Firing · OldestMessageAgeHigh · demo-worker · staging\n"+
		"The brief could not be built; run olorin brief inc-b for the reason."; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
	if m.Text != "🔴 Firing: OldestMessageAgeHigh · demo-worker" {
		t.Errorf("fallback text = %q", m.Text)
	}
	if superseded(inc); !strings.HasPrefix(allText(t, Unbuilt(inc)), "⚪ Superseded · ") {
		t.Error("the unbuilt message does not show the phase")
	}
}

func TestClosingReply(t *testing.T) {
	k := knowledge(t)
	if got := ClosingReply(resolvedAt(loadIncident(t, "advised-b", k), time.Date(2026, 1, 15, 10, 42, 10, 0, time.UTC))); got != "Resolved at 10:42 UTC." {
		t.Errorf("resolved: %q", got)
	}
	if got := ClosingReply(superseded(loadIncident(t, "advised-b", k))); got != "Superseded by a newer episode." {
		t.Errorf("superseded: %q", got)
	}
	// Constructed: a resolved phase without a true Resolved condition.
	inc := loadIncident(t, "advised-b", k)
	inc.Status.Phase = v1alpha1.PhaseResolved
	if got := ClosingReply(inc); got != "Resolved." {
		t.Errorf("resolved without a condition: %q", got)
	}
	if got := ClosingReply(loadIncident(t, "advised-b", k)); got != "" {
		t.Errorf("firing: %q", got)
	}
}

// An incident whose phase the incident controller has not written yet is
// shown as firing.
func TestRenderWithoutPhase(t *testing.T) {
	k := knowledge(t)
	inc := loadIncident(t, "advised-b", k)
	inc.Status.Phase = ""
	if got := textObjects(t, render(t, inc, k))[0]["text"]; got != "🔴 Firing · OldestMessageAgeHigh · demo-worker · staging" {
		t.Errorf("header = %q", got)
	}
}

func TestClean(t *testing.T) {
	if got, want := Clean("a\n<b>\u202e&"), "a ‹b› &"; got != want {
		t.Errorf("Clean = %q, want %q", got, want)
	}
}
