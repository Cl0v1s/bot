package reason

import (
	"fmt"
	"strings"
)

// Journal d'explicabilité : ce que le harnais a vu et décidé pendant le tour
// (objectifs ajoutés ou retirés, appels exécutés ou refusés, outils débloqués,
// reconstructions du plan). L'outil « explain » le restitue au modèle, qui
// répond alors « pourquoi as-tu fait ça ? » d'après les faits et non d'après
// sa mémoire.

const maxTrace = 300

func (s *Session) traceLocked(kind, text string) {
	if len(s.trace) >= maxTrace {
		s.trace = s.trace[1:]
	}
	s.trace = append(s.trace, fmt.Sprintf("[%s] %s", kind, oneLine(text, 220)))
}

// Trace consigne un événement (kind : refused, allowed, ...).
func (s *Session) Trace(kind, text string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.traceLocked(kind, text)
}

// SetPast pose les journaux des tours précédents (le plus récent en dernier).
func (s *Session) SetPast(past []string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.past = append([]string(nil), past...)
}

// TraceText : le journal du tour, une ligne numérotée par événement ("" si vide).
func (s *Session) TraceText() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.traceTextLocked()
}

func (s *Session) traceTextLocked() string {
	var b strings.Builder
	for i, l := range s.trace {
		fmt.Fprintf(&b, "%d. %s\n", i+1, l)
	}
	return strings.TrimRight(b.String(), "\n")
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

// Explain : pourquoi le plan et les appels en sont là. scope : "now" (ce tour,
// défaut), "previous" (tours précédents) ou "all". about : ne garde que les
// lignes du journal qui le mentionnent (outil, objectif…).
func (s *Session) Explain(scope, about string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.k == nil {
		return "", fmt.Errorf("session closed")
	}
	scope = strings.ToLower(strings.TrimSpace(scope))
	if scope == "" {
		scope = "now"
	}
	if scope != "now" && scope != "previous" && scope != "all" {
		return "", fmt.Errorf(`scope must be "now", "previous" or "all"`)
	}
	about = strings.ToLower(strings.TrimSpace(about))
	filter := func(text string) string {
		if about == "" {
			return text
		}
		var keep []string
		for _, l := range strings.Split(text, "\n") {
			if strings.Contains(strings.ToLower(l), about) {
				keep = append(keep, l)
			}
		}
		return strings.Join(keep, "\n")
	}
	var b strings.Builder
	if scope == "now" || scope == "all" {
		items, r, err := s.current()
		if err != nil {
			return "", err
		}
		model := map[string]string{}
		dropped := map[string]bool{}
		for _, f := range s.facts {
			if f.attr == ":goal/dropped" {
				dropped[f.ent] = true
			}
		}
		why := map[string]string{}
		for _, f := range s.facts {
			if f.attr == ":goal/why" {
				why[f.ent] = fmt.Sprint(f.val)
			}
		}
		for _, f := range s.facts {
			if f.attr == ":goal/state" && !dropped[f.ent] {
				model[fmt.Sprint(f.val)] = why[f.ent]
			}
		}
		seed := map[string]bool{}
		for _, g := range s.feats.Goals {
			seed[g.State] = true
		}
		b.WriteString("GOALS now (and where each comes from):\n")
		for _, g := range r.Goals {
			origin := "decision tree (deduced from the request)"
			switch {
			case model[g.State] != "" || (func() bool { _, ok := model[g.State]; return ok })():
				origin = "added by the model"
			case seed[g.State]:
				origin = "seed / request"
			}
			fmt.Fprintf(&b, "- %s (%s) — %s: %s\n", g.State, r.label(g.State), origin, g.Why)
		}
		b.WriteString("\nSTEPS (what each serves; done = a successful call observed):\n")
		for _, it := range items {
			st := "todo"
			if it.done {
				st = "done"
			}
			serves := strings.Join(it.step.Serves, ", ")
			fmt.Fprintf(&b, "- %s [%s] serves: %s", it.label, st, serves)
			if len(it.step.After) > 0 {
				b.WriteString("; after: " + strings.Join(it.step.After, ", "))
			}
			b.WriteString("\n")
		}
		if len(s.always) > 0 {
			b.WriteString("\nALWAYS callable (outside the plan): " + strings.Join(s.always, ", ") + "\n")
		}
		text := filter(s.traceTextLocked())
		b.WriteString("\nEVENTS this turn, in order:\n")
		if text == "" {
			b.WriteString("(none")
			if about != "" {
				b.WriteString(" matching " + about)
			}
			b.WriteString(")\n")
		} else {
			b.WriteString(text + "\n")
		}
	}
	if scope == "previous" || scope == "all" {
		if len(s.past) == 0 {
			b.WriteString("\nPREVIOUS turns: no record.\n")
		}
		for i, p := range s.past {
			text := filter(p)
			if text == "" {
				continue
			}
			fmt.Fprintf(&b, "\nPREVIOUS turn (-%d), events in order:\n%s\n", len(s.past)-i, text)
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}
