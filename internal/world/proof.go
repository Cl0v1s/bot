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

// CalledTools retourne les outils appelés (réussis ou non : les échecs sont
// l'affaire d'Unresolved) depuis since, d'après le journal seul.
func (w *World) CalledTools(since int) map[string]bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := map[string]bool{}
	for _, r := range w.recs {
		if r.id > since {
			out[r.tool] = true
		}
	}
	return out
}

const maxUnresolvedListed = 8

// mayFail : outils dont l'échec est un résultat normal (URL morte, hôte
// inconnu, page refusée) — l'exploration continue ailleurs, rien à refaire.
var mayFail = map[string]bool{"browser_fetch": true}

// Unresolved liste, d'après le journal seul (jamais d'après ce que dit le
// modèle), les appels faits depuis since qui ont échoué sans qu'un appel
// identique ait réussi ensuite : une ligne « #id outil args → raison » par
// appel. "" s'il n'y en a pas.
func (w *World) Unresolved(since int) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var lines []string
	for _, r := range w.recs {
		if r.id <= since || r.err == "" || r.dupOf > 0 || mayFail[r.tool] {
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

// TurnTree dessine, d'après le journal seul, les appels faits depuis since
// sous forme d'arbre : un appel répété (dupOf) est rangé sous l'appel dont il
// reprend le résultat, un appel dont le résultat a été périmé porte la marque
// « périmé par #n ». "" s'il n'y a eu aucun appel.
func (w *World) TurnTree(since int) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	children := map[int][]*rec{}
	var roots []*rec
	inTurn := map[int]bool{}
	for _, r := range w.recs {
		if r.id > since {
			inTurn[r.id] = true
		}
	}
	for _, r := range w.recs {
		if r.id <= since {
			continue
		}
		if r.dupOf > 0 && inTurn[r.dupOf] {
			children[r.dupOf] = append(children[r.dupOf], r)
		} else {
			roots = append(roots, r)
		}
	}
	if len(roots) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("appels d'outils\n")
	var walk func(r *rec, prefix string, last bool)
	walk = func(r *rec, prefix string, last bool) {
		branch, next := "├─ ", "│  "
		if last {
			branch, next = "└─ ", "   "
		}
		outcome := "en cours"
		switch {
		case r.dupOf > 0:
			outcome = fmt.Sprintf("↻ répétition de #%d", r.dupOf)
		case r.err != "":
			outcome = "✗ " + shorten(r.err, 80)
		case r.done:
			outcome = "✓"
		}
		if r.stale {
			if r.staleBy > 0 {
				outcome += fmt.Sprintf(" (périmé par #%d)", r.staleBy)
			} else {
				outcome += " (périmé)"
			}
		}
		fmt.Fprintf(&b, "%s%s#%d %s %s %s\n", prefix, branch, r.id, r.tool, shorten(strings.Join(r.args, " "), 60), outcome)
		kids := children[r.id]
		for i, k := range kids {
			walk(k, prefix+next, i == len(kids)-1)
		}
	}
	for i, r := range roots {
		walk(r, "", i == len(roots)-1)
	}
	return strings.TrimRight(b.String(), "\n")
}
