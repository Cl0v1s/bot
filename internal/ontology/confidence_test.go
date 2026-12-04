package ontology

import (
	"testing"
	"time"
)

func TestRelationConfidence(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	at := func(d time.Duration) map[string]any {
		return map[string]any{propConfirmedAt: now.Add(-d).Format(time.RFC3339)}
	}
	if c := relationConfidence(at(0), "", now); c != 1 {
		t.Fatalf("frais = %v", c)
	}
	if c := relationConfidence(at(relationHalfLife), "", now); c < 0.49 || c > 0.51 {
		t.Fatalf("demi-vie = %v", c)
	}
	if c := relationConfidence(at(2*relationHalfLife), "", now); c >= relationConfidence(at(relationHalfLife), "", now) {
		t.Fatal("doit décroître")
	}
	p := at(0)
	p[propInfirmedAt] = now.Format(time.RFC3339)
	if c := relationConfidence(p, "", now); c != 0 {
		t.Fatalf("infirmée = %v", c)
	}
	// Relation ancienne sans confirmed_at : created_at fait foi.
	if c := relationConfidence(nil, now.Add(-relationHalfLife).Format(time.RFC3339), now); c < 0.49 || c > 0.51 {
		t.Fatalf("legacy = %v", c)
	}
}
