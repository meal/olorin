package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/brief"
	"github.com/meal/olorin/internal/investigate"
	"github.com/meal/olorin/internal/report"
)

// storeOptions are the flags of a command that reads stored Incidents.
type storeOptions struct{ namespace, knowledge, kubeconfig *string }

// storeFlags declares them on fs.
func storeFlags(fs *flag.FlagSet) storeOptions {
	return storeOptions{
		namespace:  fs.String("namespace", os.Getenv("POD_NAMESPACE"), "namespace of the Incident"),
		knowledge:  fs.String("knowledge", os.Getenv("OLORIN_KNOWLEDGE"), "knowledge directory"),
		kubeconfig: fs.String("kubeconfig", "", "client configuration file"),
	}
}

// open loads the knowledge and builds the client. No request is sent yet.
func (o storeOptions) open() (*clusterStore, error) {
	if *o.namespace == "" {
		return nil, errors.New("namespace unknown: set --namespace or POD_NAMESPACE")
	}
	if *o.knowledge == "" {
		return nil, errors.New("--knowledge or OLORIN_KNOWLEDGE is required")
	}
	know, err := investigate.LoadKnowledge(*o.knowledge)
	if err != nil {
		return nil, err
	}
	c, err := incidentClient(*o.kubeconfig)
	if err != nil {
		return nil, err
	}
	return &clusterStore{c: c, namespace: *o.namespace, know: know}, nil
}

// incidentClient is an uncached client that knows Incident: a command makes
// a handful of requests, nothing is watched.
func incidentClient(kubeconfig string) (client.Client, error) {
	cfg, err := clientConfig(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("load Kubernetes client configuration: %w", err)
	}
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	return client.New(cfg, client.Options{Scheme: scheme})
}

// positional parses args for a command whose arguments and flags may come in
// any order (`brief inc --namespace x`, `brief --namespace x inc`) and
// returns the arguments. ok is false when a flag was refused; the flag set
// has then said why.
func positional(fs *flag.FlagSet, args []string) (words []string, ok bool) {
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return nil, false
		}
		if fs.NArg() == 0 {
			return words, true
		}
		words, rest = append(words, fs.Arg(0)), fs.Args()[1:]
	}
}

// incidentName parses the arguments of a command that takes exactly one
// incident name. code is 0, or the exit code to stop with.
func incidentName(fs *flag.FlagSet, args []string, stderr io.Writer) (name string, code int) {
	names, ok := positional(fs, args)
	switch {
	case !ok:
		return "", 2
	case len(names) == 0:
		_, _ = fmt.Fprintf(stderr, "an incident name is required\n%s", usage)
		return "", 2
	case len(names) > 1:
		_, _ = fmt.Fprintf(stderr, "unexpected argument %q\n%s", names[1], usage)
		return "", 2
	}
	return names[0], 0
}

// listPage is how many Incidents one list request asks for.
const listPage = 500

// clusterStore reads the Incidents of one namespace through the API server
// and renders them with the knowledge on disk. It is what the commands read
// through and what `olorin mcp` serves (mcp.Store), so both show the same
// brief and the same report.
//
// Its errors wrap what the client returned (%w) and are not reworded: the
// MCP server tells an incident that does not exist from a cluster without
// incidents by the API server's status details, and an incident without an
// investigation by investigate.ErrNoInvestigation. A command words them for
// a person with worded.
type clusterStore struct {
	c         client.Client
	namespace string
	know      *investigate.Knowledge
	pageSize  int64 // 0 means listPage
}

// List returns every Incident of the namespace, newest first: by the time
// the alert started firing, then by name so that the order is stable.
func (s *clusterStore) List(ctx context.Context) ([]v1alpha1.Incident, error) {
	size := s.pageSize
	if size <= 0 {
		size = listPage
	}
	var all []v1alpha1.Incident
	for next := ""; ; {
		var page v1alpha1.IncidentList
		if err := s.c.List(ctx, &page, client.InNamespace(s.namespace), client.Limit(size), client.Continue(next)); err != nil {
			return nil, fmt.Errorf("list incidents: %w", err)
		}
		all = append(all, page.Items...)
		if next = page.Continue; next == "" {
			break
		}
	}
	slices.SortStableFunc(all, func(a, b v1alpha1.Incident) int {
		if c := b.Spec.StartsAt.Compare(a.Spec.StartsAt.Time); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return all, nil
}

// Get returns one Incident by name.
func (s *clusterStore) Get(ctx context.Context, name string) (*v1alpha1.Incident, error) {
	var inc v1alpha1.Incident
	if err := s.c.Get(ctx, client.ObjectKey{Namespace: s.namespace, Name: name}, &inc); err != nil {
		return nil, fmt.Errorf("read incident %q: %w", name, err)
	}
	return &inc, nil
}

// Brief renders the stored brief of an Incident as text.
func (s *clusterStore) Brief(ctx context.Context, name string) (string, error) {
	inc, err := s.Get(ctx, name)
	if err != nil {
		return "", err
	}
	b, err := investigate.Brief(inc, s.know)
	if err != nil {
		return "", fmt.Errorf("incident %s: %w", name, err)
	}
	return brief.Render(b)
}

// Report renders the Markdown report of an Incident. One without an
// investigation still has a report: of what the alert itself said.
func (s *clusterStore) Report(ctx context.Context, name string) (string, error) {
	inc, err := s.Get(ctx, name)
	if err != nil {
		return "", err
	}
	if inc.Status.Investigation == nil {
		return report.Markdown(inc, nil)
	}
	b, err := investigate.Brief(inc, s.know)
	if err != nil {
		return "", fmt.Errorf("incident %s: %w", name, err)
	}
	return report.Markdown(inc, &b)
}

// worded is err as a command prints it: the two answers a person is likely
// to get, an unknown name and an Incident not investigated yet, in plain
// words; anything else as it is.
func (s *clusterStore) worded(name string, err error) error {
	switch {
	case apierrors.IsNotFound(err):
		return fmt.Errorf("incident %q not found in namespace %q", name, s.namespace)
	case errors.Is(err, investigate.ErrNoInvestigation):
		return fmt.Errorf("incident %s has no investigation yet", name)
	}
	return err
}
