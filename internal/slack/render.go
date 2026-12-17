// Package slack renders an incident's brief as a Slack message.
package slack

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	slackapi "github.com/slack-go/slack"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/collect/kube"
)

// Slack's limits, in characters, with room left under the section limit of
// 3,000 for the cut suffix.
const (
	MaxHeader  = 150
	MaxSection = 2900
	// MaxBlocks bounds a message; the layout makes at most nine blocks, so
	// no message is ever cut to it.
	MaxBlocks = 45
	CutSuffix = "… (cut; see olorin brief)"
)

// maxLayout is the most blocks Render makes: the header, the notice, the
// impact, the findings, the facts, the hypothesis, the assessment, the
// missing evidence, the next step and the context line are ten parts, and
// when a brief has all of them the findings give way: they lose their own
// section and lead the facts' section, so nothing is left out and the facts
// are what a cut shortens.
const maxLayout = 9

// Message is what is posted for an incident: the fallback text shown in
// notifications and the blocks shown in the channel.
type Message struct {
	Text   string
	Blocks []slackapi.Block
}

// Hash identifies what the message shows: "sha256:" and the hex digest of
// the JSON of its text and blocks.
func (m Message) Hash() string {
	raw, err := json.Marshal(struct {
		Text   string           `json:"text"`
		Blocks []slackapi.Block `json:"blocks"`
	}{m.Text, m.Blocks})
	if err != nil {
		// Every block is built here from strings; marshalling cannot fail.
		panic(fmt.Sprintf("marshal message: %v", err))
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Clean makes text fit for a message: anything unprintable becomes a space,
// and < and > become ‹ and ›, so that no mention, link or command Slack would
// parse can occur.
func Clean(s string) string {
	return strings.NewReplacer("<", "‹", ">", "›").Replace(kube.Printable(s))
}

// Render turns a validated brief into the incident's message. Every text
// object is plain_text and every piece of text in it passes through Clean.
//
// Of what triage stored the message shows the findings only, each as its
// sentence and the IDs of its records: the triage records and their values
// stay in the brief, and log text, which is the workload's own, is never
// sent to Slack. An agent's assessment is shown with each hypothesis'
// confidence and what the model rules out. The message has at most
// maxLayout blocks.
func Render(inc *v1alpha1.Incident, b brief.Brief) Message {
	a := b.Alert
	blocks := []slackapi.Block{header(inc, a.Alertname, a.Service, a.Environment)}
	if b.Notice != "" {
		blocks = append(blocks, section("Notice: "+Clean(b.Notice)))
	}
	blocks = append(blocks, section("Impact: "+Clean(brief.ImpactText(b))))

	facts := "Facts: none"
	if len(b.Facts) > 0 {
		lines := []string{"Facts:"}
		for _, f := range b.Facts {
			lines = append(lines, "- "+Clean(brief.FactText(b, f)))
		}
		facts = strings.Join(lines, "\n")
	}
	if len(b.Findings) > 0 {
		lines := []string{"Workload findings:"}
		for _, f := range b.Findings {
			lines = append(lines, "- "+Clean(brief.FindingSummary(f)))
		}
		findings := strings.Join(lines, "\n")
		if b.Notice != "" && len(b.Hypotheses) > 0 && b.Assessment != nil && len(b.MissingEvidence) > 0 {
			// Every other part is present: one section for both (maxLayout).
			facts = findings + "\n" + facts
		} else {
			blocks = append(blocks, section(findings))
		}
	}
	blocks = append(blocks, section(facts))

	if len(b.Hypotheses) > 0 {
		var hs []string
		for _, h := range b.Hypotheses {
			hs = append(hs, Clean(brief.HypothesisText(h)))
		}
		blocks = append(blocks, section("Hypothesis: "+strings.Join(hs, " ")))
	}
	if lines := brief.AssessmentLines(b); len(lines) > 0 {
		for i := range lines {
			lines[i] = Clean(lines[i])
		}
		blocks = append(blocks, section(strings.Join(lines, "\n")))
	}
	if len(b.MissingEvidence) > 0 {
		lines := []string{"Missing evidence:"}
		for _, id := range b.MissingEvidence {
			lines = append(lines, "- "+Clean(brief.MissingText(b, id)))
		}
		blocks = append(blocks, section(strings.Join(lines, "\n")))
	}
	var next []string
	for _, l := range brief.NextStepText(b) {
		next = append(next, Clean(l))
	}
	blocks = append(blocks, section("Next step: "+strings.Join(next, "\n")))

	procedure := "No matching procedure"
	if r := b.RunbookRef; r != nil {
		procedure = fmt.Sprintf("Procedure %s v%d", Clean(r.ID), r.Version)
	}
	name := Clean(inc.Name)
	blocks = append(blocks, slackapi.NewContextBlock("", plain(cut(
		fmt.Sprintf("%s · Incident %s · Full brief: olorin brief %s", procedure, name, name), MaxSection, CutSuffix))))

	return Message{Text: fallback(inc, a.Alertname, a.Service), Blocks: blocks}
}

// Unbuilt is the message of an incident whose brief could not be built or
// validated: the headline and where to find the reason.
func Unbuilt(inc *v1alpha1.Incident) Message {
	s := inc.Spec
	return Message{
		Text: fallback(inc, s.AlertName, s.Service),
		Blocks: []slackapi.Block{
			header(inc, s.AlertName, s.Service, s.Environment),
			section(fmt.Sprintf("The brief could not be built; run olorin brief %s for the reason.", Clean(inc.Name))),
		},
	}
}

// ClosingReply is the thread reply that closes a resolved or superseded
// incident's message, and "" for any other phase.
func ClosingReply(inc *v1alpha1.Incident) string {
	switch inc.Status.Phase {
	case v1alpha1.PhaseResolved:
		c := meta.FindStatusCondition(inc.Status.Conditions, v1alpha1.ConditionResolved)
		if c == nil || c.Status != metav1.ConditionTrue {
			return "Resolved."
		}
		return "Resolved at " + c.LastTransitionTime.UTC().Format("15:04") + " UTC."
	case v1alpha1.PhaseSuperseded:
		return "Superseded by a newer episode."
	}
	return ""
}

// phase is the headline's prefix. An incident whose phase has not been
// written yet is firing: only firing incidents are investigated.
func phase(inc *v1alpha1.Incident) string {
	switch inc.Status.Phase {
	case v1alpha1.PhaseResolved:
		return "✅ Resolved"
	case v1alpha1.PhaseSuperseded:
		return "⚪ Superseded"
	}
	return "🔴 Firing"
}

func header(inc *v1alpha1.Incident, alertname, service, environment string) slackapi.Block {
	text := strings.Join([]string{phase(inc), Clean(alertname), Clean(service), Clean(environment)}, " · ")
	return slackapi.NewHeaderBlock(plain(cut(text, MaxHeader, "…")))
}

// fallback is the one-line text shown in notifications: phase, alert name
// and service, with & escaped as Slack requires of message text.
func fallback(inc *v1alpha1.Incident, alertname, service string) string {
	text := phase(inc) + ": " + Clean(alertname) + " · " + Clean(service)
	return strings.ReplaceAll(text, "&", "&amp;")
}

// section is a plain_text section. A text over MaxSection is cut after its
// last whole line that fits, or within its only line.
func section(text string) slackapi.Block {
	if short := cut(text, MaxSection, CutSuffix); short != text {
		kept := strings.TrimSuffix(short, CutSuffix)
		if i := strings.LastIndex(kept, "\n"); i > 0 {
			text = kept[:i+1] + CutSuffix
		} else {
			text = short
		}
	}
	return slackapi.NewSectionBlock(plain(text), nil, nil)
}

// plain is a plain_text object with emoji shortcodes left as typed.
func plain(text string) *slackapi.TextBlockObject {
	return slackapi.NewTextBlockObject(slackapi.PlainTextType, text, false, false)
}

// cut shortens s to at most max characters (Unicode code points, as Slack
// counts them), ending it with suffix when anything was cut.
func cut(s string, max int, suffix string) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-len([]rune(suffix))]) + suffix
}
