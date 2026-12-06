package logic

import (
	"fmt"
	"sort"
)

// Observation : le moteur peut signaler, en Prolog, ce que chaque opération a
// changé dans la base (clauses ajoutées « + » ou retirées « - »), y compris
// les faits status/not_status écrits par les providers pendant une
// évaluation. Sert à l'affichage du REPL ; le LLM ne le reçoit pas.

// SetObserver enregistre fn, appelée (verrou du moteur pris : ne pas rappeler
// le moteur depuis fn) avec les lignes « + clause. » / « - clause. » de chaque
// opération qui a modifié la base. nil désactive l'observation.
func (e *Engine) SetObserver(fn func(lines []string)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.observer = fn
	e.prev = nil
	if fn != nil {
		e.prev = e.snapshot()
	}
}

// emit calcule la différence avec l'instantané précédent et la signale.
// Verrou pris.
func (e *Engine) emit() {
	e.endOp()
	if e.observer == nil || e.hold > 0 {
		return
	}
	cur := e.snapshot()
	var removed, added []string
	for l := range e.prev {
		if !cur[l] {
			removed = append(removed, "- "+l)
		}
	}
	for l := range cur {
		if !e.prev[l] {
			added = append(added, "+ "+l)
		}
	}
	e.prev = cur
	if len(removed)+len(added) == 0 {
		return
	}
	sort.Strings(removed)
	sort.Strings(added)
	e.observer(append(removed, added...))
}

// endOp marque la fin d'une opération du moteur : la mémoire des réponses du
// provider LLM (askMemo) est oubliée, la suivante redemandera. Verrou pris.
func (e *Engine) endOp() { e.askMemo = nil }

// snapshot : toutes les clauses dynamiques de la base, en texte Prolog.
// Verrou pris.
func (e *Engine) snapshot() map[string]bool {
	out := map[string]bool{}
	for _, k := range []string{"requires", "causes"} {
		for _, r := range e.ruleRows(k) {
			out[ruleLine(k, r)] = true
		}
	}
	for _, p := range e.providerRows() {
		out[providerLine(p)] = true
	}
	for _, pred := range []string{"status", "not_status"} {
		sols, err := e.q(`findall(E-S, ` + pred + `(E, S), L), member(E-S, L), entity_parts(E, T, N).`)
		if err != nil {
			continue
		}
		for sols.Next() {
			var m struct{ T, N, S string }
			if sols.Scan(&m) == nil {
				out[fmt.Sprintf("%s(%s, %s).", pred, quoteEntity(entityFrom(m.T, m.N)), quote(m.S))] = true
			}
		}
		sols.Close()
	}
	return out
}

// ruleLine : clause requires/causes en texte Prolog.
func ruleLine(kind string, r ruleRow) string {
	t := fmt.Sprintf("status(%s, %s)", quoteEntity(r.ent), quote(r.state))
	if r.neg {
		t = "not(" + t + ")"
	}
	return fmt.Sprintf("%s(%s, %s).", kind, quote(r.action), t)
}

func providerLine(p providerRow) string {
	return fmt.Sprintf("fact_provider(%s, %s).", quoteEntity(p.ent), quote(p.hint))
}

// Quietly exécute fn sans notifier l'observateur de chaque modification
// (l'appelant affiche lui-même le résultat, voir Program) ; l'instantané de
// référence est remis à jour ensuite.
func (e *Engine) Quietly(fn func()) {
	e.mu.Lock()
	e.hold++
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.hold--
		if e.hold == 0 && e.observer != nil {
			e.prev = e.snapshot()
		}
		e.mu.Unlock()
	}()
	fn()
}

// Program : toute la base courante en texte Prolog (règles requires/causes,
// providers déclarés, faits status/not_status), une clause par ligne, triée.
func (e *Engine) Program() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	lines := make([]string, 0)
	for l := range e.snapshot() {
		lines = append(lines, l)
	}
	sort.Strings(lines)
	return lines
}
