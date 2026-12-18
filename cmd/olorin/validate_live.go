package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/meal/olorin/internal/collect/kube"
	"github.com/meal/olorin/internal/config"
	"github.com/meal/olorin/internal/evidence"
	"github.com/meal/olorin/internal/investigate"
	"github.com/meal/olorin/internal/playbook"
)

// liveDeadline bounds all reads of one `olorin validate --prometheus` run.
const liveDeadline = 2 * time.Minute

// readLive reads, from src, the Prometheus queries of every playbook that
// applies to a configured service, as an investigation starting at now would:
// the same window, the same request and the same rules for what counts as a
// value. It returns the lines to add to the report.
//
// The error is non-nil when a query a playbook lists as evidence did not give
// one fresh value (the playbook would then propose nothing), when any query
// failed, or when nothing could be read at all. The report is empty when
// Prometheus did not answer the first query: there is then nothing to show.
// Once it stops answering later (or one query times out), what was read is
// kept and the remaining queries are not sent, as in an investigation.
func readLive(ctx context.Context, k *investigate.Knowledge, cfg *config.Config, src evidence.LiveSource, now time.Time) (string, error) {
	w := investigate.Window(now, now)
	var b strings.Builder
	fmt.Fprintf(&b, "read from Prometheus over %s to %s:\n", w.Start.UTC().Format(time.RFC3339), w.End.UTC().Format(time.RFC3339))
	read, unusable := 0, 0
	down := "" // set once Prometheus stopped answering: the query that found out
	for _, pb := range k.Playbooks {
		target, ok := liveTarget(pb, cfg)
		if !ok {
			fmt.Fprintf(&b, "playbook %s: no query read, no source configures service %q\n", pb.ID, pb.Match.Service)
			continue
		}
		fmt.Fprintf(&b, "playbook %s, as namespace %s, service %s, deployment %s:\n", pb.ID, target.Namespace, target.Service, target.Deployment)
		listed := make(map[string]bool, len(pb.Evidence))
		ids := append([]string(nil), pb.Evidence...)
		for _, id := range pb.Evidence {
			listed[id] = true
		}
		seen := make(map[string]bool, len(ids))
		for _, c := range pb.Conditions {
			if c.Otherwise != nil && !listed[c.Otherwise.Query] && !seen[c.Otherwise.Query] {
				seen[c.Otherwise.Query] = true
				ids = append(ids, c.Otherwise.Query)
			}
		}
		for _, id := range ids {
			q, _ := k.Catalog.Query(id) // loading checked that it exists
			if q.Source != evidence.SourcePrometheus {
				fmt.Fprintf(&b, "  %s: not read, answered by Kubernetes\n", id)
				continue
			}
			if down != "" {
				unusable++
				fmt.Fprintf(&b, "  %s: not attempted, Prometheus did not answer query %s\n", id, down)
				continue
			}
			ev := src.Collect(ctx, q, target, w)
			if ev.State == evidence.StateError && (ev.ErrorClass == evidence.ClassUnreachable || ev.ErrorClass == evidence.ClassTimeout) {
				if read == 0 {
					return "", fmt.Errorf("no answer from Prometheus to the first query, %q (%s): %s", id, ev.ErrorClass, kube.Printable(ev.Detail))
				}
				down = id
			}
			read++
			line, usable := liveLine(q, ev, listed[id])
			if !usable {
				unusable++
			}
			fmt.Fprintf(&b, "  %s: %s\n", id, line)
		}
	}
	switch {
	case unusable > 0:
		return b.String(), fmt.Errorf("%s cannot be read as evidence; the report above names them", count(unusable, "query", "queries"))
	case read == 0:
		return b.String(), fmt.Errorf("no query read: no playbook has a Prometheus query for a configured service")
	}
	return b.String(), nil
}

// liveTarget is the configured service pb is applied to. Start-up checks
// have already refused a playbook whose target is no source's, so the first
// source that gives the service the playbook's target decides.
func liveTarget(pb *playbook.Playbook, cfg *config.Config) (evidence.Target, bool) {
	for _, src := range cfg.Sources {
		svc, ok := src.Service(pb.Match.Service)
		if ok && svc.Namespace+"/"+svc.Deployment == pb.Action.Target {
			return evidence.Target{Namespace: svc.Namespace, Service: svc.Name, Deployment: svc.Deployment}, true
		}
	}
	return evidence.Target{}, false
}

// liveLine describes one read and says whether the playbook can use it.
// Evidence a playbook lists must be one fresh value; a query read only when a
// condition fails may be empty now.
func liveLine(q evidence.Query, ev evidence.Evidence, listed bool) (line string, usable bool) {
	switch ev.State {
	case evidence.StateAvailable:
		if !q.IsTable() {
			return fmt.Sprintf("available, %s %s", number(ev.Value), q.Unit), true
		}
		rows := make([]string, 0, len(ev.Rows))
		for _, r := range ev.Rows {
			rows = append(rows, r.Label+" "+number(r.Value))
		}
		more := ""
		if ev.Truncated {
			more = ", more not shown"
		}
		// A table read of the Kubernetes source names its rows itself and
		// has no by.
		by := ""
		if q.By != "" {
			by = " by " + q.By
		}
		return fmt.Sprintf("available, %s%s (%s%s)", count(len(ev.Rows), "row", "rows"), by, strings.Join(rows, ", "), more), true
	case evidence.StateMissing:
		if !listed {
			return "missing now; read only when a condition fails", true
		}
		return fmt.Sprintf("missing: no sample in the window, or the newest is older than maxAge %s; the playbook would propose nothing", q.MaxAge), false
	}
	hint := ""
	if ev.ErrorClass == evidence.ClassMultipleSeries {
		hint = "; aggregate the expression to one series"
	}
	return fmt.Sprintf("error %s: %s%s", ev.ErrorClass, kube.Printable(ev.Detail), hint), false
}

// number prints v with at most six significant digits and never as an
// exponent: a brief prints plain decimals, and so does this report.
func number(v float64) string {
	rounded, err := strconv.ParseFloat(strconv.FormatFloat(v, 'g', 6, 64), 64)
	if err != nil {
		rounded = v
	}
	return strconv.FormatFloat(rounded, 'f', -1, 64)
}

// count is "1 query" or "3 queries".
func count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}
