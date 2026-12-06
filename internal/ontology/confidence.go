package ontology

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"time"
	"zombiezen.com/go/sqlite"
)

// Confiance des relations. Chaque relation garde la date de sa dernière
// confirmation (propriété "confirmed_at", initialisée à la création et
// rafraîchie quand une conversation la réaffirme ou via ConfirmRelation).
// Sa confiance décroît avec le temps écoulé depuis (demi-vie
// relationHalfLife) ; une infirmation ("infirmed_at") la met à 0 jusqu'à
// la prochaine confirmation explicite. La confiance est calculée à la
// lecture, jamais stockée.
const (
	relationHalfLife = 30 * 24 * time.Hour

	propConfirmedAt = "confirmed_at"
	propInfirmedAt  = "infirmed_at"
)

// relationProps retourne les propriétés d'une relation créée maintenant.
func newRelationProps(now time.Time) map[string]any {
	return map[string]any{propConfirmedAt: now.UTC().Format(time.RFC3339)}
}

// relationConfidence calcule la confiance (0..1) d'une relation. Les
// relations antérieures au mécanisme (sans confirmed_at) comptent comme
// confirmées à leur création (createdAt).
func relationConfidence(props map[string]any, createdAt string, now time.Time) float64 {
	if s, _ := props[propInfirmedAt].(string); s != "" {
		return 0
	}
	ts, _ := props[propConfirmedAt].(string)
	if ts == "" {
		ts = createdAt
	}
	t, err := parseTime(ts)
	if err != nil {
		return 1
	}
	age := now.Sub(t)
	if age <= 0 {
		return 1
	}
	return math.Pow(0.5, float64(age)/float64(relationHalfLife))
}

func parseTime(s string) (time.Time, error) {
	for _, l := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(l, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("date invalide %q", s)
}

func parseProps(raw string) map[string]any {
	m := map[string]any{}
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &m)
	}
	return m
}

// confidenceSuffix : annotation de confiance affichée après chaque relation.
func confidenceSuffix(c float64) string {
	switch {
	case c <= 0:
		return " [refuted]"
	}
	return fmt.Sprintf(" [confidence %d%%]", int(c*100+0.5))
}

// refreshEdge rafraîchit la confirmation d'une relation ré-observée, sauf
// si elle a été infirmée (seule une confirmation explicite la rétablit).
func (s *Store) refreshEdge(ctx context.Context, src, dst int64, typ string, now time.Time) error {
	var id int64 = -1
	if err := s.query(ctx, `SELECT id FROM edges WHERE source_id = ?1 AND target_id = ?2 AND type = ?3 LIMIT 1`,
		[]any{src, dst, typ}, func(st *sqlite.Stmt) error { id = st.ColumnInt64(0); return nil }); err != nil || id < 0 {
		return err
	}
	e, err := s.g.GetEdge(ctx, id)
	if err != nil {
		return err
	}
	if s, _ := e.Properties[propInfirmedAt].(string); s != "" {
		return nil
	}
	if e.Properties == nil {
		e.Properties = map[string]any{}
	}
	e.Properties[propConfirmedAt] = now.UTC().Format(time.RFC3339)
	return s.g.UpdateEdge(ctx, e)
}

// ConfirmRelation marque la relation comme confirmée à l'instant (confiance
// remise à 1, y compris après une infirmation). Retourne sa description.
func (s *Store) ConfirmRelation(ctx context.Context, source, relation, target string) (string, error) {
	return s.setConfirmation(ctx, source, relation, target, true)
}

// InfirmRelation infirme la relation : sa confiance passe à 0. Elle reste
// en base (pour ne pas être réapprise) jusqu'à confirmation ou suppression.
func (s *Store) InfirmRelation(ctx context.Context, source, relation, target string) (string, error) {
	return s.setConfirmation(ctx, source, relation, target, false)
}

func (s *Store) setConfirmation(ctx context.Context, source, relation, target string, confirm bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, src, dst, typ, err := s.findEdge(ctx, source, relation, target)
	if err != nil {
		return "", err
	}
	e, err := s.g.GetEdge(ctx, id)
	if err != nil {
		return "", err
	}
	if e.Properties == nil {
		e.Properties = map[string]any{}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if confirm {
		e.Properties[propConfirmedAt] = now
		delete(e.Properties, propInfirmedAt)
	} else {
		e.Properties[propInfirmedAt] = now
	}
	if err := s.g.UpdateEdge(ctx, e); err != nil {
		return "", err
	}
	sn, _ := s.g.GetNode(ctx, src)
	tn, _ := s.g.GetNode(ctx, dst)
	if sn == nil || tn == nil {
		return typ, nil
	}
	return fmt.Sprintf("%s --%s--> %s", sn.Name, typ, tn.Name), nil
}
