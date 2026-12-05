// Package evidence defines the measurement record every statement in a brief
// must point to, and the sources that produce it.
package evidence

import "time"

// State tells apart a measurement that exists from one that does not.
// A value of zero is StateAvailable; it is never used to signal absence.
type State string

const (
	// StateAvailable means at least one sample was found in the window.
	StateAvailable State = "available"
	// StateMissing means the source answered but had no sample in the window.
	StateMissing State = "missing"
	// StateError means the source could not be read.
	StateError State = "error"
)

// Window is the closed time range [Start, End] a measurement covers.
type Window struct {
	Start, End time.Time
}

// MaxRows is the most rows a table measurement keeps.
const MaxRows = 10

// Row is one line of a table measurement.
type Row struct {
	Label string
	Value float64
}

// Evidence is one measurement taken for an investigation.
type Evidence struct {
	ID         string // E1, E2, ... within one investigation
	Source     string
	QueryID    string
	Start, End time.Time
	ObservedAt time.Time // timestamp of the last sample used; zero unless available
	Value      float64
	// Rows and Truncated are set instead of Value for an available table
	// measurement: largest value first, at most MaxRows, Truncated when more
	// series existed.
	Rows       []Row
	Truncated  bool
	Unit       string
	State      State
	Link       string
	Detail     string // underlying error text when State is StateError; for logs only, never stored or rendered
	ErrorClass string // one of the Class* constants when State is StateError on a live source
	// RequestedBy is set only on a record read for the model's assessment:
	// "playbook" or "model". The investigation's own records leave it empty.
	RequestedBy string
}
