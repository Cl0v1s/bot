package ontology

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"zombiezen.com/go/sqlite"
)

// Notes : textes libres rattachés à un concept (préférence, contrainte,
// correction, précision que les liens du graphe ne savent pas dire). Une note
// n'est jamais supprimée ni modifiée : une note plus récente peut la
// REMPLACER (« superseded »). L'ancienne reste dans l'historique (marquée
// SupersededBy), mais n'est plus présentée au modèle (Describe, Recall).
//
// Stockées dans la propriété "notes" du nœud du concept : elles suivent
// ainsi le concept (fusion, sauvegarde) sans table supplémentaire.

const (
	maxNoteChars       = 500
	maxNotesPerConcept = 40 // actives + remplacées
	// SupersedeAll, passé dans supersedes, remplace toutes les notes actives
	// du concept.
	SupersedeAll = "*"
)

// Note est une note rattachée à un concept.
type Note struct {
	ID           string `json:"id"` // "n1", "n2"... unique dans le concept
	Text         string `json:"text"`
	Created      string `json:"created"`                 // RFC 3339
	SupersededBy string `json:"superseded_by,omitempty"` // id de la note qui la remplace
	SupersededAt string `json:"superseded_at,omitempty"` // RFC 3339
}

// Active : la note n'a pas été remplacée.
func (n Note) Active() bool { return n.SupersededBy == "" }

// notesOf décode la propriété "notes" d'un concept (absente ou illisible :
// aucune note).
func notesOf(props map[string]any) []Note {
	raw, ok := props["notes"]
	if !ok {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var notes []Note
	if json.Unmarshal(b, &notes) != nil {
		return nil
	}
	return notes
}

func activeNotes(notes []Note) []Note {
	var out []Note
	for _, n := range notes {
		if n.Active() {
			out = append(out, n)
		}
	}
	return out
}

func nextNoteID(notes []Note) string {
	max := 0
	for _, n := range notes {
		if v, err := strconv.Atoi(strings.TrimPrefix(n.ID, "n")); err == nil && v > max {
			max = v
		}
	}
	return "n" + strconv.Itoa(max+1)
}

// AddNote ajoute une note au concept `concept` (retrouvé par son nom ou un
// alias ; créé, sans type ni lien, s'il n'existe pas encore) et retourne la
// nouvelle note ainsi que celles qu'elle remplace. supersedes : ids de notes
// ACTIVES du même concept à remplacer, ou SupersedeAll.
func (s *Store) AddNote(ctx context.Context, concept, text string, supersedes []string) (Note, []Note, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addNoteLocked(ctx, concept, text, supersedes, false)
}

// addNoteLocked : AddNote avec s.mu déjà tenu (aussi appelé par Apply).
// lenient (extraction automatique) : un id à remplacer inconnu ou déjà
// remplacé est ignoré au lieu de faire échouer l'ajout, et une note dont le
// texte est identique à une note active du concept est ignorée (retourne une
// Note vide, sans erreur) — le modèle d'extraction voit le même extrait de
// conversation à plusieurs passages.
func (s *Store) addNoteLocked(ctx context.Context, concept, text string, supersedes []string, lenient bool) (Note, []Note, error) {
	text = truncateRunes(strings.Join(strings.Fields(text), " "), maxNoteChars)
	key := entityKey(concept)
	if text == "" || key == "" {
		return Note{}, nil, fmt.Errorf("concept et texte de la note requis")
	}

	node, err := s.findByKey(ctx, key)
	if err != nil {
		return Note{}, nil, err
	}
	if node == nil {
		if len(supersedes) > 0 && !lenient {
			return Note{}, nil, fmt.Errorf("le concept %q n'existe pas : aucune note à remplacer", cleanName(concept))
		}
		id, _, err := s.upsertEntity(ctx, concept, "", "", time.Now().UTC().Format(time.RFC3339))
		if err != nil {
			return Note{}, nil, err
		}
		if node, err = s.g.GetNode(ctx, id); err != nil {
			return Note{}, nil, err
		}
	}
	props := node.Properties
	if props == nil {
		props = map[string]any{}
	}
	notes := notesOf(props)

	if lenient {
		for _, n := range activeNotes(notes) {
			if strings.EqualFold(n.Text, text) {
				return Note{}, nil, nil
			}
		}
	}

	// Notes à remplacer : validées AVANT toute modification.
	replace := map[string]bool{}
	for _, id := range supersedes {
		id = strings.TrimSpace(id)
		switch {
		case id == "":
		case id == SupersedeAll:
			for _, n := range activeNotes(notes) {
				replace[n.ID] = true
			}
		default:
			found := false
			for _, n := range notes {
				if n.ID == id {
					found = true
					if !n.Active() && lenient {
						found = false // ignoré
					} else if !n.Active() {
						return Note{}, nil, fmt.Errorf("la note %s de %q est déjà remplacée (par %s)", id, node.Name, n.SupersededBy)
					}
				}
			}
			if !found && lenient {
				continue
			}
			if !found {
				return Note{}, nil, fmt.Errorf("note %q inconnue pour le concept %q", id, node.Name)
			}
			replace[id] = true
		}
	}

	// Plafond : on élague d'abord les plus anciennes notes déjà remplacées.
	for len(notes) >= maxNotesPerConcept {
		dropped := false
		for i, n := range notes {
			if !n.Active() {
				notes = append(notes[:i], notes[i+1:]...)
				dropped = true
				break
			}
		}
		if !dropped {
			return Note{}, nil, fmt.Errorf("le concept %q a déjà %d notes actives : remplace-en (supersedes) plutôt que d'en ajouter", node.Name, len(notes))
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	note := Note{ID: nextNoteID(notes), Text: text, Created: now}
	var replaced []Note
	for i := range notes {
		if replace[notes[i].ID] {
			notes[i].SupersededBy, notes[i].SupersededAt = note.ID, now
			replaced = append(replaced, notes[i])
		}
	}
	notes = append(notes, note)
	props["notes"] = notes
	props["last_seen"] = now
	node.Properties = props
	if err := s.g.UpdateNode(ctx, node); err != nil {
		return Note{}, nil, err
	}
	return note, replaced, nil
}

// NoteHistory retourne toutes les notes du concept (actives et remplacées),
// de la plus ancienne à la plus récente. Concept inconnu : nil.
func (s *Store) NoteHistory(ctx context.Context, concept string) ([]Note, error) {
	node, err := s.findByKey(ctx, entityKey(concept))
	if err != nil || node == nil {
		return nil, err
	}
	return notesOf(node.Properties), nil
}

// mergeNotes réunit les notes de deux concepts fusionnés (keep, drop) : celles
// de drop sont renumérotées à la suite pour que les ids restent uniques, et
// leurs renvois « remplacée par » suivent.
func mergeNotes(keep, drop []Note) []Note {
	out := append([]Note(nil), keep...)
	remap := map[string]string{}
	for _, n := range drop {
		id := nextNoteID(out)
		remap[n.ID] = id
		n.ID = id
		out = append(out, n)
	}
	for i := len(keep); i < len(out); i++ {
		if out[i].SupersededBy != "" {
			out[i].SupersededBy = remap[out[i].SupersededBy]
		}
	}
	return out
}

// activeNotesDigest : notes actives des concepts qui en portent (les plus
// récemment mis à jour d'abord), une ligne par concept puis une par note,
// bornées en nombre et en taille. "" s'il n'y en a aucune.
func (s *Store) activeNotesDigest(ctx context.Context) (string, error) {
	var ids []int64
	err := s.query(ctx, `SELECT id FROM nodes
		WHERE json_array_length(properties, '$.notes') > 0
		ORDER BY updated_at DESC, id DESC LIMIT ?1`, []any{digestConcepts}, func(st *sqlite.Stmt) error {
		ids = append(ids, st.ColumnInt64(0))
		return nil
	})
	if err != nil {
		return "", err
	}
	var b strings.Builder
	cache := map[int64]nodeInfo{}
	for _, id := range ids {
		info, err := s.node(ctx, cache, id)
		if err != nil {
			return "", err
		}
		lines := formatActiveNotes(info.notes, "  ", digestNotes)
		if len(lines) == 0 {
			continue
		}
		b.WriteString("- " + info.name + "\n" + strings.Join(lines, "\n") + "\n")
		if b.Len() > digestChars {
			break
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// formatActiveNotes : lignes "note nX : texte" des notes actives (les plus
// récentes d'abord, limit au plus), indentées de indent.
func formatActiveNotes(notes []Note, indent string, limit int) []string {
	act := activeNotes(notes)
	var lines []string
	for i := len(act) - 1; i >= 0 && len(lines) < limit; i-- {
		lines = append(lines, fmt.Sprintf("%snote %s : %s", indent, act[i].ID, act[i].Text))
	}
	if extra := len(act) - len(lines); extra > 0 {
		lines = append(lines, fmt.Sprintf("%s(+%d autre(s) note(s))", indent, extra))
	}
	return lines
}
