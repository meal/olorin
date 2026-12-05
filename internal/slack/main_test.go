package slack

import (
	"testing"

	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/meal/olorin/internal/testenv"
)

func TestMain(m *testing.M) {
	// Code under test that logs without a logger in its context would
	// otherwise warn that no logger is set.
	ctrl.SetLogger(logr.Discard())
	testenv.Main(m)
}
