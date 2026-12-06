package plan

import (
	"context"
	"fmt"
	"strings"

	"bot/internal/agent"
	"bot/internal/logic"
)

// readOnlyTools : outils jamais filtrés par le plan — observer ne doit pas
// être bloqué (il faut pouvoir vérifier), et les outils du plan lui-même ne
// sont pas des étapes.
var readOnlyTools = map[string]bool{
	"read_file": true, "list_dir": true, "search_files": true, "math": true,
	"query_ontology": true, "browser_fetch": true, "request_directory_access": true,
	LoadSkillToolName: true, ComplexTaskToolName: true,
}

// conversational : étape sans outil (demander à l'utilisateur, raisonner,
// rédiger la réponse). Aucun appel d'outil ne la réalise : elle est
// enregistrée comme faite quand le plan passe devant elle (settle).
func (s *planStep) conversational() bool { return len(s.Tools) == 0 }

func (s *planStep) allows(tool string) bool {
	for _, t := range s.Tools {
		if t == tool {
			return true
		}
	}
	return false
}

// Before : filtre structurel. Tant qu'un plan est actif, un outil qui a des
// effets n'est accepté que s'il appartient à une étape non terminée dont
// Prolog dit que les prérequis sont réunis (can_do/1). Sinon l'appel n'est
// pas exécuté et le modèle reçoit ce qui manque.
func (m *Manager) Before(ctx context.Context, tool, argsJSON string) string {
	m.setCtx(ctx)
	m.mu.Lock()
	p := m.active
	m.pending = nil
	m.mu.Unlock()
	if p == nil || m.eng == nil || readOnlyTools[tool] {
		return ""
	}

	var cands []*planStep
	m.mu.Lock()
	for _, s := range p.steps {
		if !s.done && !s.conversational() && s.allows(tool) {
			cands = append(cands, s)
		}
	}
	m.mu.Unlock()
	if len(cands) == 0 {
		m.trace(TraceGate, "🔒 %s refusé : hors plan", tool)
		return fmt.Sprintf("REFUSED by the active plan « %s »: no remaining step uses the tool %q. Remaining steps:\n%s\nFollow the plan, or if it no longer fits the situation call complex_task again to rebuild it (or tell the user).", p.title, tool, m.remaining(p))
	}
	for _, c := range cands {
		m.settle(p, c) // étapes conversationnelles qui précèdent c
		if m.eng.CanDo(c.Action) {
			m.trace(TraceGate, "🔓 %s ➜ %s", tool, c.Action)
			m.mu.Lock()
			m.pending = c
			m.mu.Unlock()
			return ""
		}
	}
	// Aucune étape candidate n'est possible : diagnostic de la première.
	c := cands[0]
	rep := m.eng.Check(c.Action)
	var missing []string
	for _, r := range rep.Requires {
		if r.Value != logic.True {
			missing = append(missing, r.ID+"/"+r.State)
		}
	}
	m.trace(TraceGate, "🔒 %s refusé : « %s » attend %s", tool, c.Action, strings.Join(missing, ", "))
	var b strings.Builder
	fmt.Fprintf(&b, "REFUSED by the active plan « %s »: step %q (%s) is not possible yet.\n", p.title, c.Action, c.Description)
	b.WriteString("Prerequisites:\n")
	for _, r := range rep.Requires {
		fmt.Fprintf(&b, "  - %s = %s\n", r, r.Value)
	}
	if len(rep.Plan) > 0 {
		b.WriteString("What to do or verify first: " + summarizeSteps(rep.Plan) + "\n")
	}
	b.WriteString("Do that first (steps of the plan, or ask the user), then retry. If a prerequisite can never be satisfied (e.g. it requires a file that this very step creates), the PLAN is wrong: do NOT keep retrying — tell the user, who can abandon it with /plan off.")
	return b.String()
}

// After : enregistre les effets (causes) de l'étape réussie comme faits, et
// signale l'avancement au modèle.
func (m *Manager) After(ctx context.Context, tool, argsJSON, result string, callErr error) string {
	m.mu.Lock()
	st, p := m.pending, m.active
	m.pending = nil
	m.mu.Unlock()
	if p == nil {
		return ""
	}
	if callErr != nil || (tool == "run_shell" && agent.ShellCallFailed(result, callErr)) {
		return "" // échec : l'étape reste à faire, ses effets ne sont pas enregistrés
	}
	if st == nil {
		// Outil d'observation (jamais filtré) : il réalise l'étape dont tous
		// les outils sont des outils d'observation (ex : interroger l'ontologie).
		if !readOnlyTools[tool] {
			return ""
		}
		st = m.observationStep(p, tool)
		if st == nil {
			return ""
		}
	}
	for _, f := range st.Causes {
		v := logic.True
		if f.Negated {
			v = logic.False
		}
		_ = m.eng.SetStatus(f.ID, f.State, v)
	}
	m.mu.Lock()
	st.done = true
	toolLeft := 0
	for _, s := range p.steps {
		if !s.done && !s.conversational() {
			toolLeft++
		}
	}
	m.mu.Unlock()
	if toolLeft == 0 {
		m.settle(p, nil) // étapes finales sans outil (ex : rapporter le résultat)
	}
	m.mu.Lock()
	left := 0
	for _, s := range p.steps {
		if !s.done {
			left++
		}
	}
	m.mu.Unlock()
	if left == 0 {
		m.trace(TracePlan, "🏁 Plan « %s » terminé : %s", p.title, m.chain(p))
		m.Clear()
		return fmt.Sprintf("[plan « %s »: step %q done — plan COMPLETE, tool calls are no longer filtered]", p.title, st.Action)
	}
	m.trace(TracePlan, "📋 %s", m.chain(p))
	return fmt.Sprintf("[plan « %s »: step %q done — %d left, next: %s]", p.title, st.Action, left, m.remainingNames(p))
}

func (m *Manager) remaining(p *activePlan) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var b strings.Builder
	for i, s := range p.steps {
		if !s.done {
			fmt.Fprintf(&b, "  %d. %s — %s\n", i+1, s.Action, s.Description)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// settle enregistre comme faites les étapes conversationnelles non faites qui
// précèdent upTo (toutes si upTo est nil) et dont Prolog juge les prérequis
// réunis : leurs effets deviennent des faits, ce qui débloque les étapes
// suivantes. Une étape conversationnelle dont les prérequis manquent reste à
// faire (et bloque donc la suite).
func (m *Manager) settle(p *activePlan, upTo *planStep) {
	for _, s := range p.steps {
		if s == upTo {
			return
		}
		m.mu.Lock()
		skip := s.done || !s.conversational()
		m.mu.Unlock()
		if skip || !m.eng.CanDo(s.Action) {
			continue
		}
		for _, f := range s.Causes {
			v := logic.True
			if f.Negated {
				v = logic.False
			}
			_ = m.eng.SetStatus(f.ID, f.State, v)
		}
		m.mu.Lock()
		s.done = true
		m.mu.Unlock()
	}
}

// observationStep : première étape non faite qui autorise tool, dont TOUS les
// outils sont des outils d'observation, et dont les prérequis sont réunis.
func (m *Manager) observationStep(p *activePlan, tool string) *planStep {
	for _, s := range p.steps {
		m.mu.Lock()
		ok := !s.done && !s.conversational() && s.allows(tool)
		for _, t := range s.Tools {
			if !readOnlyTools[t] {
				ok = false
			}
		}
		m.mu.Unlock()
		if !ok {
			continue
		}
		m.settle(p, s)
		if m.eng.CanDo(s.Action) {
			return s
		}
	}
	return nil
}

func (m *Manager) remainingNames(p *activePlan) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var names []string
	for _, s := range p.steps {
		if !s.done {
			names = append(names, s.Action)
		}
	}
	return strings.Join(names, ", ")
}
