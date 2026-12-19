package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/meal/olorin/internal/advisor"
	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/investigate"
)

// runAsk puts one question about a stored investigation to the configured
// model and prints the question, the answer under its "not verified" label
// and the records the answer cites with their measured values.
//
// The model is shown what an agent's assessment is shown (the records, the
// triage findings and, only with advisor.agent.logs, the log excerpts) and
// nothing is read anew. Its answer is advice: it is printed only when it
// passes the checks of a hypothesis, and nothing reaches stdout otherwise.
// A stored record that `olorin brief` refuses, or one that was read with
// another catalogue than the loaded one, is not put to the model at all: the
// command says why in one line and exits 1.
// Without --config, or without an advisor block in it, the command says so
// in one line and exits 2: there is no model to ask.
func runAsk(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ask", flag.ContinueOnError)
	fs.SetOutput(stderr)
	store := storeFlags(fs)
	configPath := fs.String("config", "", "operator configuration file")
	words, ok := positional(fs, args)
	if !ok {
		return 2
	}
	if len(words) == 0 {
		_, _ = fmt.Fprintf(stderr, "an incident name and a question are required\n%s", usage)
		return 2
	}
	name := words[0]
	// The question as the model is asked it, which is also how it is printed.
	question := advisor.CleanQuestion(strings.Join(words[1:], " "))
	if question == "" {
		_, _ = fmt.Fprintf(stderr, "a question is required\n%s", usage)
		return 2
	}
	fail := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "olorin: %v\n", err)
		return 1
	}
	if *configPath == "" {
		_, _ = fmt.Fprintln(stderr, "olorin: ask needs --config with an advisor block")
		return 2
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return fail(err)
	}
	a := cfg.Advisor
	if a == nil {
		_, _ = fmt.Fprintf(stderr, "olorin: ask needs an advisor block in %s\n", *configPath)
		return 2
	}

	s, err := store.open()
	if err != nil {
		return fail(err)
	}
	inc, err := s.Get(context.Background(), name)
	if err != nil {
		return fail(s.worded(name, err))
	}
	// The model sees log text only where the operator's own assessment would.
	in, err := investigate.AgentBasis(inc, s.know, a.Agent != nil && a.Agent.Logs)
	if err == nil {
		// A stored record `olorin brief` refuses to print is not put to the
		// model either: what it holds would be told as the operator's own.
		var b brief.Brief
		if b, err = investigate.Brief(inc, s.know); err == nil {
			err = brief.Validate(b)
		}
	}
	if err != nil {
		return fail(s.worded(name, fmt.Errorf("incident %s: %w", name, err)))
	}

	model := &advisor.Client{URL: a.URL, Model: a.Model, TokenFile: a.TokenFile, CAFile: a.CAFile}
	if a.Agent != nil {
		model.Reasoning.Agent = a.Agent.Reasoning
	}
	// One call, so it may use the whole budget of an assessment.
	ctx, cancel := context.WithTimeout(context.Background(), a.Budget)
	defer cancel()
	answer, aerr := model.Answer(ctx, in, question)
	if aerr != nil {
		return fail(fmt.Errorf("no answer: %s", noAnswer(aerr, a)))
	}
	_, _ = io.WriteString(stdout, answerText(a.Model, question, answer, in))
	return 0
}

// noAnswer says in one line why the model gave no answer that can be shown.
// The model's text and the server's are never repeated: an answer that fails
// the checks is not shown, and a server's error body is outside text. Only a
// transport error adds its cause, which the client has already stripped of
// the address, and a server that answered with an HTTP error its status
// code: a wrong model name or path is no answer that failed the checks.
func noAnswer(err *advisor.Error, a *config.Advisor) string {
	switch err.Class {
	case evidence.ClassTimeout:
		return fmt.Sprintf("the model did not answer within %s (%s)", a.Budget, err.Class)
	case evidence.ClassUnreachable:
		return fmt.Sprintf("the model server could not be reached (%s): %s", err.Class, oneLine(err.Detail))
	case evidence.ClassForbidden:
		return fmt.Sprintf("the model server refused the request (%s)", err.Class)
	}
	if err.Status != 0 {
		return fmt.Sprintf("the model server answered HTTP %d (%s)", err.Status, err.Class)
	}
	// bad_response: the server answered something else than a completion,
	// or the answer failed the checks. Which of the two is in Detail, with
	// text of the server or the model next to it, so it stays there.
	return fmt.Sprintf("the model gave no answer that passes the checks; nothing of it is shown (%s)", err.Class)
}

// oneLine is s printable and on one line.
func oneLine(s string) string { return strings.Join(strings.Fields(kube.Printable(s)), " ") }

// answerText is what ask prints: the question as it was asked, the answer
// under the label every model text carries, and each cited record with what
// was measured, so that the reader can check the answer against the record
// instead of believing it. The answer has passed advisor.CheckAnswer: it is
// printable, holds no number of its own and cites only records in in. An ID
// is a stored value all the same and is printed on one line like any other.
func answerText(model, question string, a advisor.Answer, in advisor.AgentInput) string {
	var w strings.Builder
	fmt.Fprintf(&w, "Question: %s\n\n", question)
	fmt.Fprintf(&w, "Answer (%s; not verified, may be wrong):\n%s", model, a.Text)
	if len(a.Evidence) > 0 {
		ids := make([]string, len(a.Evidence))
		for i, id := range a.Evidence {
			ids[i] = oneLine(id)
		}
		fmt.Fprintf(&w, " [%s]", strings.Join(ids, ", "))
	}
	w.WriteString("\n\n")
	if len(a.Evidence) == 0 {
		w.WriteString("Cited records: none\n")
		return w.String()
	}
	w.WriteString("Cited records:\n")
	for _, id := range a.Evidence {
		fmt.Fprintf(&w, "- %s %s\n", oneLine(id), cited(id, in))
	}
	return w.String()
}

// cited describes the record or log excerpt called id: its description and
// what was measured. A log excerpt is named, not quoted: its text is the
// workload's and belongs under the brief's untrusted heading.
func cited(id string, in advisor.AgentInput) string {
	for _, e := range in.Evidence {
		if e.ID != id {
			continue
		}
		what := oneLine(in.Describe(e.QueryID))
		if len(e.Rows) == 0 {
			return fmt.Sprintf("%s: %s %s", what, number(e.Value), oneLine(e.Unit))
		}
		rows := make([]string, 0, len(e.Rows))
		for _, r := range e.Rows {
			rows = append(rows, oneLine(r.Label)+" "+number(r.Value))
		}
		more := ""
		if e.Truncated {
			more = ", more not shown"
		}
		return fmt.Sprintf("%s: %s%s (%s)", what, strings.Join(rows, ", "), more, oneLine(e.Unit))
	}
	for _, l := range in.Logs {
		if l.ID != id {
			continue
		}
		instance := "current"
		if l.Previous {
			instance = "previous"
		}
		return fmt.Sprintf("log excerpt of pod %s, container %s, %s instance: %s read (untrusted text; `olorin brief` prints it)",
			oneLine(l.Pod), oneLine(l.Container), instance, count(l.Lines, "line", "lines"))
	}
	// CheckAnswer accepted only IDs of in; this is not reached.
	return "not among the stored records"
}
