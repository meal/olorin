package investigate

import (
	"log/slog"
	"testing"

	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/meal/olorin/internal/testenv"
)

func TestMain(m *testing.M) {
	// Managers started by the tests would otherwise warn that no logger is set.
	ctrl.SetLogger(logr.Discard())
	// The advisor replay logs every request it answers.
	slog.SetDefault(slog.New(slog.DiscardHandler))
	testenv.Main(m)
}
