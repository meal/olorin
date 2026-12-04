// Package testenv starts a real Kubernetes API server for tests.
package testenv

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	v1alpha1 "github.com/meal/olorin/api/v1alpha1"
)

var shared struct {
	once   sync.Once
	env    *envtest.Environment
	cfg    *rest.Config
	scheme *runtime.Scheme
	err    error
	// started is set once an API server has been launched.
	started atomic.Bool
}

// Main runs a test binary's tests, stops the shared API server if one was
// started, and exits with the test result. Call it from TestMain.
func Main(m *testing.M) {
	code := m.Run()
	if shared.started.Load() && shared.env != nil {
		if err := shared.env.Stop(); err != nil {
			fmt.Fprintf(os.Stderr, "stop envtest: %v\n", err)
			if code == 0 {
				code = 1
			}
		}
	}
	os.Exit(code)
}

// Start returns the rest config and a client of an API server with the
// chart's CRD installed; the client knows Incident. One server is started per
// test binary, lazily, and stopped by Main. Start skips t when
// KUBEBUILDER_ASSETS is unset. Because the server is shared, tests must keep
// their objects in their own Namespace.
func Start(t *testing.T) (*envtest.Environment, *rest.Config, client.Client) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set; run `make test-envtest` to run tests that need an API server")
	}

	crdDir := filepath.Join(repoRoot(t), "charts", "olorin", "crds")
	shared.once.Do(func() {
		shared.started.Store(true)
		// Never an existing cluster, whatever USE_EXISTING_CLUSTER says:
		// the tests install CRDs, create namespaces and run managers.
		local := false
		shared.env = &envtest.Environment{
			CRDDirectoryPaths:     []string{crdDir},
			ErrorIfCRDPathMissing: true,
			UseExistingCluster:    &local,
		}
		shared.cfg, shared.err = shared.env.Start()
		if shared.err != nil {
			shared.err = fmt.Errorf("start envtest: %w", shared.err)
			return
		}
		shared.scheme = runtime.NewScheme()
		shared.err = errors.Join(
			clientgoscheme.AddToScheme(shared.scheme),
			v1alpha1.AddToScheme(shared.scheme),
		)
	})
	if shared.err != nil {
		t.Fatal(shared.err)
	}

	c, err := client.New(shared.cfg, client.Options{Scheme: shared.scheme})
	if err != nil {
		t.Fatalf("build client: %v", err)
	}
	return shared.env, shared.cfg, c
}

// Namespace creates a uniquely named namespace and returns its name.
func Namespace(t *testing.T, c client.Client) string {
	t.Helper()
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	name := "test-" + hex.EncodeToString(suffix)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := c.Create(context.Background(), ns); err != nil {
		t.Fatalf("create namespace %s: %v", name, err)
	}
	t.Cleanup(func() {
		// A fresh context: t.Context() is already cancelled during cleanup.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := c.Delete(ctx, ns); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete namespace %s: %v", name, err)
		}
	})
	return name
}

// repoRoot walks up from the working directory to the directory holding go.mod.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the working directory")
		}
		dir = parent
	}
}
