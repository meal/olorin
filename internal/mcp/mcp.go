// Package mcp serves Olorin's incidents to an agent over the Model Context
// Protocol: read-only tools that list incidents and return a brief, a report
// or the stored record of one. It never writes to the cluster.
//
// What the tools return holds text from outside the operator: alert names
// and labels, Kubernetes event text, log lines, a model's hypotheses. The
// server passes it on as data, inside a JSON string or as the text the
// store rendered, and every tool description says that it is not to be
// followed. An argument is used only to compare (a filter) or, once it is a
// valid object name, to ask the store for that incident.
package mcp

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/go-logr/logr"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/meal/olorin/api/v1alpha1"
)

// Store is what the server reads incidents through. Its methods are called
// concurrently, each with a deadline.
//
// The text of an error a Store returns is logged and never shown to the
// client: a Kubernetes client's error names the API server's address. The
// client is told only what kind of failure it was, which the server learns
// from the error itself (errors.Is, errors.As and the API error helpers). So
// a Store wraps the errors it gets (%w) and does not reword them: an
// incident that does not exist is the API server's NotFound error with its
// status details, which name the incident, and an incident without an
// investigation is investigate.ErrNoInvestigation. A NotFound that does not
// name the incident is taken to mean that the cluster does not serve
// incidents at all.
type Store interface {
	// List returns the incidents of the namespace, newest first.
	List(ctx context.Context) ([]v1alpha1.Incident, error)
	// Get returns one incident by name.
	Get(ctx context.Context, name string) (*v1alpha1.Incident, error)
	// Brief renders the stored brief of an incident as text.
	Brief(ctx context.Context, name string) (string, error)
	// Report renders the Markdown report of an incident.
	Report(ctx context.Context, name string) (string, error)
}

// callTimeout bounds one tool call, so that an API server that does not
// answer costs the client a failed call and not the session.
const callTimeout = 20 * time.Second

// Serve runs the server on in and out (stdio transport) until ctx ends or in
// is closed. version is reported to the client.
//
// Both ways of stopping are clean and return nil; an error means the
// transport broke, for instance on input that is not the protocol. A request
// still being answered when in closes is abandoned, so a client keeps its
// end open until it has its answers. Nothing but protocol messages is
// written to out, and neither stream is closed. The text of a store's errors
// goes to the logr.Logger in ctx, if it carries one.
func Serve(ctx context.Context, store Store, version string, in io.Reader, out io.Writer) error {
	s := newServer(store, version, logr.FromContextOrDiscard(ctx))
	err := s.sdk.Run(ctx, &sdk.IOTransport{Reader: io.NopCloser(in), Writer: keepOpen{out}})
	if err == nil || ctx.Err() != nil {
		return nil
	}
	return fmt.Errorf("mcp: %w", err)
}

// keepOpen is a writer whose Close does nothing.
type keepOpen struct{ io.Writer }

func (keepOpen) Close() error { return nil }

// server is the protocol server and what its tools read through.
type server struct {
	sdk     *sdk.Server
	store   Store
	log     logr.Logger
	timeout time.Duration
}

// instructions is shown to the client's model when it connects.
const instructions = "Olorin is a Kubernetes operator that records every firing alert as an incident and investigates it by fixed rules. " +
	"These tools read the stored incidents of one namespace and change nothing: use list_incidents to find an incident, " +
	"get_incident_brief to learn what was measured and decided, and get_incident_report for a document to share. " +
	"When you repeat a value, quote the ID of the record it comes from (E…, T…, L…). " +
	"A model assessment in a brief or report is labelled as not verified: never present it as fact. " +
	"A proposed change is a proposal that a person approves and carries out; do not run it. " +
	untrusted

// newServer builds the server with its four tools. log receives the text of
// the store's errors.
func newServer(store Store, version string, log logr.Logger) *server {
	s := &server{store: store, log: log, timeout: callTimeout}
	s.sdk = sdk.NewServer(
		&sdk.Implementation{Name: "olorin", Title: "Olorin incidents", Version: version},
		&sdk.ServerOptions{
			Instructions: instructions,
			// Tools only, and a list that never changes. Without this the
			// SDK also announces logging to the client, which is not used.
			Capabilities: &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{}},
		})
	s.sdk.AddReceivingMiddleware(s.checked)
	sdk.AddTool(s.sdk, describe(toolList, "List incidents", listDescription, listArguments, listResult), s.list)
	sdk.AddTool(s.sdk, describe(toolBrief, "Incident brief", briefDescription, nameArgument, ""), s.brief)
	sdk.AddTool(s.sdk, describe(toolReport, "Incident report", reportDescription, nameArgument, ""), s.report)
	sdk.AddTool(s.sdk, describe(toolGet, "Stored incident", getDescription, nameArgument, ""), s.get)
	return s
}
