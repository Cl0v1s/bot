package ontology

import (
	"context"
	"fmt"
	"strings"

	graph "github.com/justintout/go-sqlite-graph"
	"zombiezen.com/go/sqlite"
)

// ConceptUpdate : champs à modifier d'un concept (nil = inchangé).
type ConceptUpdate struct {
	NewName     *string
	Type        *string
	Description *string
}

// RelationUpdate : champs à modifier d'une relation (vide = inchangé).
type RelationUpdate struct {
	NewSource   string
	NewRelation string
	NewTarget   string
}

func (s *Store) mustFind(ctx context.Context, name string) (*graph.Node, error) {
	key := entityKey(name)
	if key == "" {
		return nil, fmt.Errorf("nom de concept vide")
	}
	n, err := s.findByKey(ctx, key)
	if err != nil {
		return nil, err
	}
	if n == nil {
		return nil, fmt.Errorf("concept %q introuvable", cleanName(name))
	}
	return n, nil
}

// UpdateConcept modifie le nom, le type et/ou la description d'un concept.
// Un renommage vers le nom d'un autre concept est refusé.
func (s *Store) UpdateConcept(ctx context.Context, name string, u ConceptUpdate) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u.NewName == nil && u.Type == nil && u.Description == nil {
		return "", fmt.Errorf("rien à modifier : donne new_name, type ou description")
	}
	node, err := s.mustFind(ctx, name)
	if err != nil {
		return "", err
	}
	props := node.Properties
	if props == nil {
		props = map[string]any{}
	}
	if u.NewName != nil {
		nn := cleanName(*u.NewName)
		nk := entityKey(nn)
		if nk == "" {
			return "", fmt.Errorf("nouveau nom vide")
		}
		if other, err := s.findByKey(ctx, nk); err != nil {
			return "", err
		} else if other != nil && other.ID != node.ID {
			return "", fmt.Errorf("le concept %q existe déjà : un renommage créerait un doublon", other.Name)
		}
		node.Name = nn
		props["key"] = nk
	}
	if u.Description != nil {
		props["description"] = truncateRunes(joinFields(*u.Description), maxDescriptionLen)
	}
	node.Properties = props
	if err := s.g.UpdateNode(ctx, node); err != nil {
		return "", err
	}
	if u.Type != nil {
		typ := cleanType(*u.Type)
		for _, l := range node.Labels {
			if l != conceptLabel && l != typ {
				if err := s.g.RemoveLabels(ctx, node.ID, l); err != nil {
					return "", err
				}
			}
		}
		if typ != defaultType {
			if err := s.g.AddLabels(ctx, node.ID, typ); err != nil {
				return "", err
			}
		}
	}
	return node.Name, nil
}

// DeleteConcept supprime un concept, ses notes et toutes ses relations
// (retourne le nombre de relations supprimées).
func (s *Store) DeleteConcept(ctx context.Context, name string) (relations int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	node, err := s.mustFind(ctx, name)
	if err != nil {
		return 0, err
	}
	err = s.query(ctx, `SELECT COUNT(*) FROM edges WHERE source_id = ?1 OR target_id = ?1`, []any{node.ID},
		func(st *sqlite.Stmt) error { relations = int(st.ColumnInt64(0)); return nil })
	if err != nil {
		return 0, err
	}
	return relations, s.g.DeleteNode(ctx, node.ID)
}

// findEdge retrouve l'arête source --relation--> target.
func (s *Store) findEdge(ctx context.Context, source, relation, target string) (id, src, dst int64, typ string, err error) {
	sn, err := s.mustFind(ctx, source)
	if err != nil {
		return
	}
	tn, err := s.mustFind(ctx, target)
	if err != nil {
		return
	}
	typ = canonicalRelation(cleanRelation(relation))
	if typ == "" {
		err = fmt.Errorf("type de relation vide")
		return
	}
	id = -1
	err = s.query(ctx, `SELECT id FROM edges WHERE source_id = ?1 AND target_id = ?2 AND type = ?3 LIMIT 1`,
		[]any{sn.ID, tn.ID, typ}, func(st *sqlite.Stmt) error { id = st.ColumnInt64(0); return nil })
	if err == nil && id < 0 {
		err = fmt.Errorf("relation %s --%s--> %s introuvable", sn.Name, typ, tn.Name)
	}
	return id, sn.ID, tn.ID, typ, err
}

// DeleteRelation supprime la relation source --relation--> target.
func (s *Store) DeleteRelation(ctx context.Context, source, relation, target string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, _, _, _, err := s.findEdge(ctx, source, relation, target)
	if err != nil {
		return err
	}
	return s.g.DeleteEdge(ctx, id)
}

// UpdateRelation change le type et/ou les extrémités de la relation
// source --relation--> target. Retourne sa description après modification.
func (s *Store) UpdateRelation(ctx context.Context, source, relation, target string, u RelationUpdate) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u.NewSource == "" && u.NewRelation == "" && u.NewTarget == "" {
		return "", fmt.Errorf("rien à modifier : donne new_source, new_relation ou new_target")
	}
	id, src, dst, typ, err := s.findEdge(ctx, source, relation, target)
	if err != nil {
		return "", err
	}
	if u.NewSource != "" {
		n, err := s.mustFind(ctx, u.NewSource)
		if err != nil {
			return "", err
		}
		src = n.ID
	}
	if u.NewTarget != "" {
		n, err := s.mustFind(ctx, u.NewTarget)
		if err != nil {
			return "", err
		}
		dst = n.ID
	}
	if u.NewRelation != "" {
		t := canonicalRelation(cleanRelation(u.NewRelation))
		if t == "" {
			return "", fmt.Errorf("nouveau type de relation vide")
		}
		typ = t
	}
	if src == dst {
		return "", fmt.Errorf("une relation ne peut pas relier un concept à lui-même")
	}
	if exists, err := s.edgeExists(ctx, src, dst, typ); err != nil {
		return "", err
	} else if exists {
		return "", fmt.Errorf("cette relation existe déjà")
	}
	// UpdateEdge ne modifie pas les extrémités : recréation (la confiance
	// de la relation est conservée).
	old, err := s.g.GetEdge(ctx, id)
	if err != nil {
		return "", err
	}
	tx, err := s.g.BeginTx(ctx)
	if err != nil {
		return "", err
	}
	if err := tx.DeleteEdge(ctx, id); err != nil {
		tx.Rollback()
		return "", err
	}
	if err := tx.CreateEdge(ctx, &graph.Edge{SourceID: src, TargetID: dst, Type: typ, Properties: old.Properties}); err != nil {
		tx.Rollback()
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	sn, _ := s.g.GetNode(ctx, src)
	tn, _ := s.g.GetNode(ctx, dst)
	if sn == nil || tn == nil {
		return typ, nil
	}
	return fmt.Sprintf("%s --%s--> %s", sn.Name, typ, tn.Name), nil
}

func joinFields(s string) string {
	out := ""
	for i, f := range strings.Fields(s) {
		if i > 0 {
			out += " "
		}
		out += f
	}
	return out
}

// MergeConcepts fusionne le concept drop dans keep (relations et notes
// reportées sur keep, drop supprimé). Les deux doivent exister.
func (s *Store) MergeConcepts(ctx context.Context, keep, drop string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, err := s.mustFind(ctx, keep)
	if err != nil {
		return err
	}
	d, err := s.mustFind(ctx, drop)
	if err != nil {
		return err
	}
	return s.merge(ctx, k.ID, d.ID)
}
