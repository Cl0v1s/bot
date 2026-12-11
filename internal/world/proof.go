package world

import (
	"fmt"
	"strings"
)

// Mark retourne le numéro du dernier appel consigné : à passer à Unresolved
// en fin de tour pour ne couvrir que les appels de ce tour.
func (w *World) Mark() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.seq
}

const maxUnresolvedListed = 8

// Unresolved liste, d'après le journal seul (jamais d'après ce que dit le
// modèle), les appels faits depuis since qui ont échoué sans qu'un appel
// identique ait réussi ensuite : une ligne « #id outil args → raison » par
// appel. "" s'il n'y en a pas.
func (w *World) Unresolved(since int) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var lines []string
	for _, r := range w.recs {
		if r.id <= since || r.err == "" || r.dupOf > 0 {
			continue
		}
		if ok, _ := w.holdsLocked(fmt.Sprintf("unresolved(%d)", r.id)); !ok {
			continue
		}
		lines = append(lines, fmt.Sprintf("- #%d %s %s → %s", r.id, r.tool, shorten(strings.Join(r.args, " "), 90), shorten(r.err, 120)))
	}
	if len(lines) > maxUnresolvedListed {
		lines = lines[len(lines)-maxUnresolvedListed:]
	}
	return strings.Join(lines, "\n")
}

// TurnLog résume les appels faits depuis since (une ligne par appel : numéro,
// outil, arguments, issue), pour la vérification de fin de tour.
func (w *World) TurnLog(since int) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var lines []string
	for _, r := range w.recs {
		if r.id <= since {
			continue
		}
		outcome := "pending"
		switch {
		case r.dupOf > 0:
			outcome = fmt.Sprintf("repeat of #%d (not re-executed)", r.dupOf)
		case r.err != "":
			outcome = "ERROR: " + shorten(r.err, 100)
		case r.done:
			outcome = "ok"
		}
		lines = append(lines, fmt.Sprintf("#%d %s %s → %s", r.id, r.tool, shorten(strings.Join(r.args, " "), 90), outcome))
	}
	if len(lines) > maxLogLines {
		lines = append([]string{fmt.Sprintf("… %d earlier call(s) omitted", len(lines)-maxLogLines)}, lines[len(lines)-maxLogLines:]...)
	}
	return strings.Join(lines, "\n")
}

const maxLogLines = 40

// Claim : affirmation structurée du modèle sur ce qu'il a fait (turn_status).
// Kind : "file_created" ou "file_modified".
type Claim struct {
	Kind string
	Path string
}

// Unproven vérifie chaque affirmation contre le journal (appel réussi sur ce
// chemin exact depuis since) ET contre l'état actuel du disque. Retourne une
// ligne par affirmation non prouvée, "" si tout est établi. Une affirmation
// non prouvée est tolérée quand un appel opaque (run_shell, run_claude) a
// réussi depuis since : le fichier peut être son effet, non vérifiable.
func (w *World) Unproven(since int, claims []Claim) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	opaque := false
	if err := w.p.QuerySolution("unverifiable(?).", since).Err(); err == nil {
		opaque = true
	}
	var lines []string
	for _, c := range claims {
		path := Canon(c.Path)
		if c.Kind != "file_created" && c.Kind != "file_modified" {
			lines = append(lines, fmt.Sprintf("- unknown claim kind %q (expected file_created or file_modified)", c.Kind))
			continue
		}
		if !isPath(path) {
			lines = append(lines, fmt.Sprintf("- %s %q: not an absolute path", c.Kind, c.Path))
			continue
		}
		if err := w.p.QuerySolution("proven(?,?,?).", c.Kind, path, since).Err(); err == nil {
			continue
		}
		if opaque {
			continue
		}
		lines = append(lines, fmt.Sprintf("- %s %s: no successful create_file/edit_file/edit_json call on this exact path in this turn, or the file does not exist now", c.Kind, path))
	}
	return strings.Join(lines, "\n")
}
