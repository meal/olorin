package investigate

import (
	"fmt"
	"strings"

	"github.com/go-logr/logr"

	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/playbook"
)

// CheckApplicable decides at start-up what knowledge and configuration alone
// can tell. It refuses playbooks that are ambiguous (the runtime matcher
// would set every one of them aside) and a playbook whose action target is
// the configured target of none of the services its match names (it could
// never be applied). A target that matches one source's service but not
// another source's service of the same name is logged: incidents from that
// source get NoProcedure at run time. A playbook whose service no source
// configures is allowed. The number of playbooks is logged.
//
// It also refuses a catalogue that reads pods, rollouts or autoscalers
// (evidence.IsWorkloadRead) while triage is disabled: the chart grants the
// permissions those reads need only with triage, so every one of them would
// fail as forbidden.
func CheckApplicable(k *Knowledge, cfg *config.Config, log logr.Logger) error {
	if cfg.Triage == nil && k.Catalog != nil {
		if qs := k.Catalog.WorkloadQueries(); len(qs) > 0 {
			return fmt.Errorf("catalogue query %q reads %s, which needs triage.enabled: true in the configuration: "+
				"the permissions to list pods, ReplicaSets and autoscalers are granted only with triage",
				qs[0].ID, qs[0].Read)
		}
	}
	for _, pb := range k.Playbooks {
		if _, err := playbook.Match(k.Playbooks, pb.Match.Alert, pb.Match.Service); err != nil {
			return fmt.Errorf("%s: %w; none of them would ever be applied", pb.Path, err)
		}
	}
	for _, pb := range k.Playbooks {
		type configured struct{ source, target string }
		var applies bool
		var others []configured
		for _, src := range cfg.Sources {
			svc, ok := src.Service(pb.Match.Service)
			if !ok {
				continue
			}
			if target := svc.Namespace + "/" + svc.Deployment; target == pb.Action.Target {
				applies = true
			} else {
				others = append(others, configured{src.Name, target})
			}
		}
		if !applies && len(others) > 0 {
			var targets []string
			for _, o := range others {
				targets = append(targets, o.source+": "+o.target)
			}
			return fmt.Errorf("%s: playbook %q can never be applied: its action target %s is not the configured target of service %q in any source (%s)",
				pb.Path, pb.ID, pb.Action.Target, pb.Match.Service, strings.Join(targets, ", "))
		}
		for _, o := range others {
			log.Info("playbook does not apply to this source's incidents: its action target is not the service's configured target",
				"playbook", pb.ID, "source", o.source, "actionTarget", pb.Action.Target, "configuredTarget", o.target)
		}
	}
	log.Info("playbooks loaded", "playbooks", len(k.Playbooks))
	return nil
}
