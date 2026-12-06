package logic

// Filtre structurel de divulgation. Il est écrit en Prolog (may_reveal/2 dans
// rules.pl, reveal_gate/2 déclaré par chaque extension) : un fait qui divulgue
// du contenu (« listed » : les noms d'un répertoire) n'est lu que si une action
// déclarée qui le cause est réalisable (can_do/1). Le LLM ne peut donc pas
// contourner le diagnostic en sondant directement. Le Go ne fait que poser la
// question et, en cas de refus, rassembler le diagnostic pour l'expliquer.

// Gate : verdict du filtre pour une lecture.
type Gate struct {
	Allowed bool
	Gated   bool     // le fait est soumis au filtre (reveal_gate/2)
	Causers []string // actions déclarées qui causent le fait (refus seulement)
	Blocked []Report // diagnostic de ces actions (refus seulement)
}

// CanReveal dit si le contenu de « id est dans l'état state » peut être lu :
// verdict de may_reveal/2. Les faits non soumis au filtre sont autorisés.
func (e *Engine) CanReveal(id, state string) (Gate, error) {
	en, err := parseEntity(id)
	if err != nil {
		return Gate{}, err
	}
	state = Norm(state)
	e.mu.Lock()
	if e.qs(`reveal_gate(`+en.tmpl()+`, ?).`, en.name, state).Err() != nil {
		e.mu.Unlock()
		return Gate{Allowed: true}, nil
	}
	g := Gate{Gated: true}
	// may_reveal évalue can_do, donc mesure les prérequis (providers).
	g.Allowed = e.qs(`may_reveal(`+en.tmpl()+`, ?).`, en.name, state).Err() == nil
	e.emit()
	if g.Allowed {
		e.mu.Unlock()
		return g, nil
	}
	// Refus : diagnostic pour l'expliquer (n'influe pas sur le verdict).
	sols, qerr := e.q(`findall(A, causes(A, status(`+en.tmpl()+`, ?)), L), sort(L, S), member(A, S).`, en.name, state)
	if qerr == nil {
		for sols.Next() {
			var m struct{ A string }
			if sols.Scan(&m) == nil {
				g.Causers = append(g.Causers, m.A)
			}
		}
		sols.Close()
	}
	e.mu.Unlock()
	for _, a := range g.Causers {
		g.Blocked = append(g.Blocked, e.Check(a))
	}
	return g, nil
}
