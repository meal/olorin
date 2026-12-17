// Package report renders a stored incident as a Markdown document: what
// happened, what was measured, what was decided and what is not known. It is
// a starting point for a post-incident review, written without a model.
package report

import (
	"errors"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/brief"
)

// Markdown renders the report of inc. b is the incident's validated brief
// (see investigate.Brief), or nil when the incident has no investigation:
// the report then holds only what the Incident itself says. Text that came
// from outside (alert name, service, labels, event text, log samples, model
// text) is escaped so that it cannot form Markdown or HTML.
func Markdown(_ *v1alpha1.Incident, _ *brief.Brief) (string, error) {
	return "", errors.New("report: not implemented")
}
