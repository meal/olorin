package investigate

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/meal/olorin/api/v1alpha1"
	"github.com/meal/olorin/internal/evidence"
)

func tableEvidence() evidence.Evidence {
	return evidence.Evidence{
		ID: "E9", Source: evidence.SourcePrometheus, QueryID: "database.pool_connections_by_client", Unit: "connections",
		State: evidence.StateAvailable, ObservedAt: briefWindow.Add(-10 * time.Second),
		Rows:      []evidence.Row{{Label: "worker-2", Value: 31}, {Label: "api", Value: 0.1}},
		Truncated: true,
	}
}

// storedWith is a stored investigation holding the given records.
func storedWith(recs ...v1alpha1.EvidenceRecord) *v1alpha1.Investigation {
	return &v1alpha1.Investigation{
		Target:   &v1alpha1.InvestigationTarget{Namespace: "ns", Deployment: "d"},
		Window:   &v1alpha1.TimeWindow{Start: mtime(briefStart), End: mtime(briefWindow)},
		Evidence: recs,
	}
}

func TestTableRecordRoundTrip(t *testing.T) {
	e := tableEvidence()
	rec := record(e)
	if rec.Value != "" || rec.Truncated != true || len(rec.Rows) != 2 || rec.Rows[1] != (v1alpha1.EvidenceRow{Label: "api", Value: "0.1"}) {
		t.Fatalf("record = %+v, want rows only, values formatted like scalars", rec)
	}
	got, err := evidenceOf(storedWith(rec))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !reflect.DeepEqual(got[0].Rows, e.Rows) || !got[0].Truncated || got[0].Value != 0 ||
		!got[0].ObservedAt.Equal(e.ObservedAt) || got[0].State != evidence.StateAvailable {
		t.Errorf("evidenceOf(record(e)) = %+v, want %+v", got, e)
	}
}

func TestEvidenceOfRefusesBadTables(t *testing.T) {
	good := record(tableEvidence())
	mutate := func(f func(r *v1alpha1.EvidenceRecord)) v1alpha1.EvidenceRecord {
		r := good
		r.Rows = append([]v1alpha1.EvidenceRow(nil), good.Rows...)
		f(&r)
		return r
	}
	cases := map[string]v1alpha1.EvidenceRecord{
		"value and rows": mutate(func(r *v1alpha1.EvidenceRecord) { r.Value = "5" }),
		"eleven rows": mutate(func(r *v1alpha1.EvidenceRecord) {
			r.Rows = nil
			for i := 0; i < 11; i++ {
				r.Rows = append(r.Rows, v1alpha1.EvidenceRow{Label: "c" + strconv.Itoa(i), Value: "1"})
			}
		}),
		"NaN row value":          mutate(func(r *v1alpha1.EvidenceRecord) { r.Rows[0].Value = "NaN" }),
		"infinite row value":     mutate(func(r *v1alpha1.EvidenceRecord) { r.Rows[0].Value = "+Inf" }),
		"text row value":         mutate(func(r *v1alpha1.EvidenceRecord) { r.Rows[0].Value = "many" }),
		"neither":                mutate(func(r *v1alpha1.EvidenceRecord) { r.Rows, r.Truncated = nil, false }),
		"truncated without rows": mutate(func(r *v1alpha1.EvidenceRecord) { r.Rows = nil }),
		"empty row label":        mutate(func(r *v1alpha1.EvidenceRecord) { r.Rows[0].Label = "" }),
		"64-byte label":          mutate(func(r *v1alpha1.EvidenceRecord) { r.Rows[0].Label = strings.Repeat("a", 64) }),
		"label with a space":     mutate(func(r *v1alpha1.EvidenceRecord) { r.Rows[0].Label = "a b" }),
		"label with comma":       mutate(func(r *v1alpha1.EvidenceRecord) { r.Rows[0].Label = "a,b" }),
		"label with newline":     mutate(func(r *v1alpha1.EvidenceRecord) { r.Rows[0].Label = "a\nb" }),
		"label with equals":      mutate(func(r *v1alpha1.EvidenceRecord) { r.Rows[0].Label = "a=b" }),
		"non-ASCII label":        mutate(func(r *v1alpha1.EvidenceRecord) { r.Rows[0].Label = "é" }),
	}
	for name, rec := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := evidenceOf(storedWith(rec)); err == nil || !strings.Contains(err.Error(), "E9") {
				t.Errorf("err = %v, want an error naming E9", err)
			}
		})
	}
	// Rows on a record that is not available are as wrong as a value there.
	missing := mutate(func(r *v1alpha1.EvidenceRecord) { r.State = "missing" })
	if _, err := evidenceOf(storedWith(missing)); err == nil {
		t.Error("rows on a missing record: want an error")
	}
}
