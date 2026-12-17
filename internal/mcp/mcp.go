// Package mcp serves Olorin's incidents to an agent over the Model Context
// Protocol: read-only tools that list incidents and return a brief, a report
// or the stored record of one. It never writes to the cluster.
package mcp

import (
	"context"
	"errors"
	"io"

	"github.com/meal/olorin/api/v1alpha1"
)

// Store is what the server reads incidents through.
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

// Serve runs the server on in and out (stdio transport) until ctx ends or in
// is closed. version is reported to the client.
func Serve(_ context.Context, _ Store, _ string, _ io.Reader, _ io.Writer) error {
	return errors.New("mcp: not implemented")
}
