package plan

import (
	"context"
	"fmt"
	"strings"

	"bot/internal/llm"
	"bot/internal/logic"
)

const converterSystem = `You turn a procedure or a request into a PLAN that a logic engine (Prolog) validates BEFORE anything is executed. Answer with ONE JSON object: {"title", "steps", "goal"}.

A fact is {"id", "state", "negated"}: "id is in state" (negated=true: id is NOT in that state). Entities (id) are short snake_case names ("repo", "service_web", "user_confirmation") or, for a file or directory, "file:<absolute path>" ("~" accepted). For a file entity the engine itself measures these states: exists, is_dir, is_file, readable, writable — use them as prerequisites ONLY for a file or directory that must ALREADY exist when the step starts (an input it reads, lists or runs). NEVER require them for a file the step itself creates or overwrites (request files, temporary files, outputs): it does not exist yet, so the step would be blocked forever. EVERY OTHER fact is checked later by a verifier that can run tools: write states that can be CHECKED BY OBSERVATION, as short snake_case words (repo/clean, service/running, branch_main/up_to_date).

Each step has: "action" (unique snake_case id), "description" (what to do, concrete: commands, paths and arguments taken from the text), "tools" (names of the tools that carry it out, among: %s; use [] ONLY for a step done by talking to the user or reasoning, without any tool — e.g. asking a question, presenting results: such a step is recorded as done when the plan moves past it), "requires" (facts that must hold BEFORE the step), "causes" (facts that hold AFTER it: its effects).

Order the steps as they must be executed, and make every dependency explicit: a step that needs the result of an earlier one must require a fact that this earlier step causes. A step that destroys or changes something should require a confirmation or a check when the text calls for one. Be FAITHFUL to the source: include only the steps it asks for, in its order. NEVER invent a step, and NEVER add a step that asks the user something unless the source explicitly says to ask (or to confirm). Information that the user's request already contains, or that can be derived from it, must not be asked again. Do not invent facts nothing needs. Usually 3 to 12 steps, never more than 30. "goal": the facts that must hold when everything is done. Write descriptions in the language of the source text.`

func (m *Manager) convertWithClient(ctx context.Context, system, user string) (string, error) {
	if m.cfg.Client == nil {
		return "", fmt.Errorf("no LLM client configured")
	}
	client := *m.cfg.Client
	msg, _, err := client.ChatJSONStream(ctx, []llm.Message{
		{Role: "system", Content: system},
		{Role: "user", Content: user},
	}, "plan", specSchema)
	if err != nil {
		return "", err
	}
	return msg.Content, nil
}

// Build transforme source (texte d'une skill, ou demande) en plan, le charge
// dans Prolog, le valide (les faits inconnus sont demandés au vérificateur),
// l'active pour le contrôle des appels d'outils, et retourne le rapport.
func (m *Manager) Build(ctx context.Context, kind, title, source string) (string, error) {
	if m.eng == nil {
		return "", fmt.Errorf("plan: moteur logique absent")
	}
	m.setCtx(ctx)
	m.mu.Lock()
	m.active, m.pending, m.asks = nil, nil, 0
	m.mu.Unlock()

	known := m.toolNames()
	toolList := "any tool"
	if known != nil {
		toolList = strings.Join(sortedKeys(known), ", ")
	}
	system := fmt.Sprintf(converterSystem, toolList)
	user := fmt.Sprintf("%s: %s\n\n--- begin source ---\n%s\n--- end source ---\n\nProduce the JSON plan.", kind, title, source)

	key := cacheKey(kind, title, source, toolList)
	const maxRepairs = 2
	for repair := 0; ; repair++ {
		var spec Spec
		var warnings []string
		var lastErr error
		fromCache := false
		if repair == 0 && kind == "Skill" {
			if cs, ok := m.cacheGet(key); ok {
				var err error
				m.eng.Quietly(func() { err = cs.load(m.eng) })
				if err == nil {
					spec, fromCache = cs, true
					m.trace(TraceLLM, "📦 plan de « %s » repris du cache", title)
				}
			}
		}
		if !fromCache {
			for attempt := 0; attempt < 2; attempt++ {
				retry := ""
				if attempt > 0 || repair > 0 {
					retry = fmt.Sprintf(" (essai %d)", attempt+1+repair)
				}
				m.trace(TraceLLM, "⏳ conversion en plan : « %s »%s…", title, retry)
				reply, err := m.convert(ctx, system, user)
				if err != nil {
					return "", fmt.Errorf("conversion en plan : %w", err)
				}
				s, err := parseSpec(reply)
				if err == nil {
					warnings, err = s.normalize(known)
				}
				if err == nil {
					m.eng.Quietly(func() { err = s.load(m.eng) })
				}
				if err == nil {
					spec, lastErr = s, nil
					break
				}
				m.trace(TraceLLM, "⚠️ plan rejeté (%v) → nouvel essai", err)
				lastErr = err
				user += "\n\nYour previous answer was rejected: " + err.Error() + "\nFix it and answer again with the complete JSON object."
			}
			if lastErr != nil {
				m.eng.ClearRules()
				return "", fmt.Errorf("conversion en plan : %w", lastErr)
			}
		}

		p := &activePlan{title: spec.Title, kind: kind, goal: spec.Goal}
		if p.title == "" {
			p.title = title
		}
		for _, st := range spec.Steps {
			p.steps = append(p.steps, &planStep{Step: st})
		}
		m.mu.Lock()
		m.active = p // activé avant la validation : le vérificateur voit le contexte du plan
		m.mu.Unlock()

		m.mu.Lock()
		sink := m.progSink
		m.mu.Unlock()
		if sink != nil {
			sink(p.title, m.eng.Program())
		}

		report, blocked := m.validate(p)
		if len(warnings) > 0 {
			report += "\nWarnings: " + strings.Join(warnings, "; ")
		}
		if len(blocked) == 0 {
			if kind == "Skill" && !fromCache {
				m.cachePut(key, spec)
			}
			return report, nil
		}
		if fromCache {
			m.cacheDelete(key) // l'environnement a changé : plan périmé
		}
		if repair < maxRepairs {
			// Plan impossible : le LLM le refait en voyant pourquoi (souvent, un
			// prérequis sur un fichier que l'étape crée elle-même).
			m.trace(TraceLLM, "🔁 plan impossible (%d étape(s) bloquée(s)) → le LLM le refait (%d/%d)", len(blocked), repair+1, maxRepairs)
			user += "\n\nYour plan was validated by the logic engine and cannot work: " + strings.Join(blocked, " | ") +
				"\nA step is BLOCKED when a prerequisite is false and no step of the plan makes it true — typically a prerequisite on a file/directory that the step itself creates (remove it), or a missing fact that an earlier step should cause (add that step/cause). Fix the plan and answer again with the complete JSON object."
			continue
		}
		// Toujours impossible après les réparations : ne pas l'imposer (il
		// bloquerait tout), le modèle suit la skill à la main.
		m.Clear()
		m.eng.ClearRules()
		m.trace(TraceLLM, "⚠️ plan toujours impossible → non imposé, la skill est suivie à la main")
		return report + "\nThis plan stays BLOCKED after " + fmt.Sprint(maxRepairs) + " repair attempts, so it is NOT enforced: follow the instructions by hand and, if the obstacle is real, tell the user what is missing.", nil
	}
}

// validate évalue chaque étape avec Prolog (les prérequis inconnus sont
// mesurés ou demandés au vérificateur) et rend le rapport.
func (m *Manager) validate(p *activePlan) (string, []string) {
	var blocked []string
	index := map[string]int{}
	causedBy := map[string]int{} // "id|state" -> index de la première étape qui le cause
	for i, s := range p.steps {
		index[s.Action] = i
		for _, f := range s.Causes {
			if _, ok := causedBy[f.ID+"|"+f.State]; !ok {
				causedBy[f.ID+"|"+f.State] = i
			}
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "PLAN « %s » — %d steps, validated by the logic engine. It is ENFORCED: while it is active, a tool call is only accepted if it belongs to a step whose prerequisites hold.\n", p.title, len(p.steps))
	for i, s := range p.steps {
		rep := m.eng.Check(s.Action)
		status, detail := classify(i, rep, index, causedBy)
		m.mu.Lock()
		s.status, s.detail = status, detail
		m.mu.Unlock()
		if status == "BLOCKED" || status == "ORDER" {
			blocked = append(blocked, fmt.Sprintf("step %q is %s (%s)", s.Action, status, detail))
		}
		fmt.Fprintf(&b, "%d. [%s] %s — %s\n", i+1, status, s.Action, s.Description)
		if len(s.Tools) > 0 {
			fmt.Fprintf(&b, "     tools: %s\n", strings.Join(s.Tools, ", "))
		} else {
			b.WriteString("     (no tool: done in conversation, recorded when the plan moves past it)\n")
		}
		if detail != "" {
			fmt.Fprintf(&b, "     %s\n", detail)
		}
	}
	if len(p.goal) > 0 {
		b.WriteString("Goal:\n")
		for _, f := range p.goal {
			if j, ok := causedBy[f.ID+"|"+f.State]; ok && !f.Negated {
				fmt.Fprintf(&b, "  - %s: will hold after step %d (%s)\n", f, j+1, p.steps[j].Action)
				continue
			}
			g, plan, err := m.eng.PlanGoal(f.ID, f.State, f.Negated)
			switch {
			case err != nil:
				fmt.Fprintf(&b, "  - %s: invalid (%v)\n", f, err)
			case g.Value == logic.True:
				fmt.Fprintf(&b, "  - %s: already true\n", f)
			default:
				fmt.Fprintf(&b, "  - %s: %s (%s)\n", f, g.Value, summarizeSteps(plan))
			}
		}
	}
	var view strings.Builder
	fmt.Fprintf(&view, "📋 Plan « %s » (%d étapes)\n   %s", p.title, len(p.steps), m.chain(p))
	for _, s := range p.steps {
		if s.status == "BLOCKED" || s.status == "ORDER" || s.status == "NEEDS CHECK" {
			fmt.Fprintf(&view, "\n   %s %s : %s", stepIcon(s.status), s.Action, s.detail)
		}
	}
	m.trace(TracePlan, "%s", view.String())
	return strings.TrimRight(b.String(), "\n"), blocked
}

func summarizeSteps(steps []logic.Step) string {
	var parts []string
	for _, s := range steps {
		switch s.Kind {
		case "do":
			parts = append(parts, "do "+s.Action)
		case "verify":
			parts = append(parts, "verify "+s.Cond.String())
		case "blocked":
			parts = append(parts, "BLOCKED "+s.Cond.String())
		}
	}
	if len(parts) == 0 {
		return "nothing to do"
	}
	return strings.Join(parts, " → ")
}

// classify : verdict d'une étape à partir du diagnostic Prolog. Priorité :
// BLOCKED > ORDER > AFTER > NEEDS CHECK > READY.
func classify(i int, rep logic.Report, index map[string]int, causedBy map[string]int) (status, detail string) {
	if rep.Possible {
		return "READY", ""
	}
	var blocked, unknown, order, after []string
	for _, st := range rep.Plan {
		switch st.Kind {
		case "blocked":
			blocked = append(blocked, st.Cond.String())
		case "verify":
			// Un fait que produit une autre étape du plan n'est pas « à
			// vérifier » : il sera vrai une fois cette étape exécutée.
			if j, ok := causedBy[st.Cond.ID+"|"+st.Cond.State]; ok && !st.Cond.Neg && j != i {
				if j < i {
					after = append(after, fmt.Sprintf("step %d (%s)", j+1, st.Cond.ID+"/"+st.Cond.State))
				} else {
					order = append(order, st.Cond.ID+"/"+st.Cond.State)
				}
				continue
			}
			unknown = append(unknown, st.Cond.String())
		case "do":
			if j, ok := index[st.Action]; ok && j < i {
				after = append(after, fmt.Sprintf("step %d (%s)", j+1, st.Action))
			} else {
				order = append(order, st.Action)
			}
		}
	}
	switch {
	case len(blocked) > 0:
		return "BLOCKED", "missing, and nothing in the plan makes it true: " + strings.Join(blocked, "; ")
	case len(order) > 0:
		return "ORDER", "needs " + strings.Join(order, ", ") + " first, which is not placed before it"
	case len(after) > 0:
		return "AFTER", "waits for " + strings.Join(after, ", ")
	default:
		return "NEEDS CHECK", "could not be verified: " + strings.Join(unknown, "; ")
	}
}

func warnSuffix(w []string) string {
	if len(w) == 0 {
		return ""
	}
	return " (avertissements : " + strings.Join(w, "; ") + ")"
}
