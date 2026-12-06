// Package plan : plans validés par Prolog (internal/logic) à partir d'un texte
// (SKILL.md d'une skill, ou demande complexe de l'utilisateur).
//
// Pipeline : un sous-appel LLM transforme le texte en règles (étapes avec
// requires/causes) ; Prolog les charge, calcule ce qui est prêt, ce qui manque
// et l'ordre ; les faits inconnus sont demandés à un vérificateur LLM qui peut
// faire des appels d'outils ; le plan validé est renvoyé au modèle, et son
// exécution est ensuite contrôlée dans la boucle d'agent (agent.ToolGate) :
// une étape ne s'exécute que si ses prérequis sont vrais.
package plan

import (
	"encoding/json"
	"fmt"
	"strings"

	"bot/internal/logic"
)

// Fact : « ID est dans l'état State » (ou n'y est PAS, si Negated).
type Fact struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	Negated bool   `json:"negated"`
}

func (f Fact) String() string {
	c := logic.Cond{Neg: f.Negated, ID: f.ID, State: f.State}
	return c.String()
}

// Step : une étape du plan.
type Step struct {
	Action      string   `json:"action"`
	Description string   `json:"description"`
	Tools       []string `json:"tools"`
	Requires    []Fact   `json:"requires"`
	Causes      []Fact   `json:"causes"`
}

// Spec : sortie de la conversion texte → plan.
type Spec struct {
	Title string `json:"title"`
	Steps []Step `json:"steps"`
	Goal  []Fact `json:"goal"`
}

const (
	maxSteps = 30
	maxFacts = 12 // requires/causes par étape
)

var factSchema = `{
	"type": "object",
	"properties": {
		"id": {"type": "string"},
		"state": {"type": "string"},
		"negated": {"type": "boolean"}
	},
	"required": ["id", "state", "negated"],
	"additionalProperties": false
}`

// specSchema : JSON Schema de la sortie de conversion.
var specSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"title": {"type": "string"},
		"steps": {
			"type": "array",
			"items": {
				"type": "object",
				"properties": {
					"action": {"type": "string"},
					"description": {"type": "string"},
					"tools": {"type": "array", "items": {"type": "string"}},
					"requires": {"type": "array", "items": ` + factSchema + `},
					"causes": {"type": "array", "items": ` + factSchema + `}
				},
				"required": ["action", "description", "tools", "requires", "causes"],
				"additionalProperties": false
			}
		},
		"goal": {"type": "array", "items": ` + factSchema + `}
	},
	"required": ["title", "steps", "goal"],
	"additionalProperties": false
}`)

// parseSpec décode la réponse du modèle (tolérant : clôtures ```, texte autour).
func parseSpec(text string) (Spec, error) {
	t := strings.TrimSpace(text)
	if i, j := strings.Index(t, "{"), strings.LastIndex(t, "}"); i >= 0 && j > i {
		t = t[i : j+1]
	}
	var s Spec
	if err := json.Unmarshal([]byte(t), &s); err != nil {
		return Spec{}, fmt.Errorf("plan JSON invalide : %w", err)
	}
	return s, nil
}

// normalize valide et nettoie s : noms d'actions uniques, entités valides
// (logic.NormEntity), outils ramenés à ceux qui existent. Retourne les
// avertissements non bloquants.
func (s *Spec) normalize(knownTools map[string]bool) (warnings []string, err error) {
	if len(s.Steps) == 0 {
		return nil, fmt.Errorf("le plan n'a aucune étape")
	}
	if len(s.Steps) > maxSteps {
		return nil, fmt.Errorf("plan trop long (%d étapes, %d max)", len(s.Steps), maxSteps)
	}
	s.Title = strings.TrimSpace(s.Title)
	seen := map[string]int{}
	fix := func(where string, fs []Fact) ([]Fact, error) {
		if len(fs) > maxFacts {
			return nil, fmt.Errorf("%s : trop de faits (%d, %d max)", where, len(fs), maxFacts)
		}
		out := make([]Fact, 0, len(fs))
		for _, f := range fs {
			id, err := logic.NormEntity(f.ID)
			if err != nil {
				return nil, fmt.Errorf("%s : %w", where, err)
			}
			st := logic.Norm(f.State)
			if st == "" {
				return nil, fmt.Errorf("%s : état vide pour %q", where, f.ID)
			}
			out = append(out, Fact{ID: id, State: st, Negated: f.Negated})
		}
		return out, nil
	}
	for i := range s.Steps {
		st := &s.Steps[i]
		a := logic.Norm(st.Action)
		if a == "" {
			return nil, fmt.Errorf("étape %d : action vide", i+1)
		}
		if n := seen[a]; n > 0 {
			seen[a] = n + 1
			a = fmt.Sprintf("%s_%d", a, n+1)
		} else {
			seen[a] = 1
		}
		st.Action = a
		st.Description = strings.TrimSpace(st.Description)
		var tools []string
		for _, t := range st.Tools {
			t = strings.Trim(strings.TrimSpace(t), "[]\"' ")
			if t == "" {
				continue // « [] » écrit comme nom d'outil : aucun outil
			}
			if knownTools == nil || knownTools[t] {
				tools = append(tools, t)
			} else {
				warnings = append(warnings, fmt.Sprintf("étape %q : outil inconnu %q ignoré", a, t))
			}
		}
		st.Tools = tools
		var err error
		if st.Requires, err = fix(fmt.Sprintf("étape %q requires", a), st.Requires); err != nil {
			return warnings, err
		}
		if st.Causes, err = fix(fmt.Sprintf("étape %q causes", a), st.Causes); err != nil {
			return warnings, err
		}
	}
	g, err := fix("goal", s.Goal)
	if err != nil {
		return warnings, err
	}
	s.Goal = g
	return warnings, nil
}

// load remplace les règles du moteur par celles de s.
func (s Spec) load(e *logic.Engine) error {
	e.ClearRules()
	for _, st := range s.Steps {
		for _, kind := range []string{"requires", "causes"} {
			fs := st.Requires
			if kind == "causes" {
				fs = st.Causes
			}
			for _, f := range fs {
				if _, err := e.AddRule(kind, st.Action, f.ID, f.State, f.Negated); err != nil {
					return fmt.Errorf("étape %q %s %s : %w", st.Action, kind, f, err)
				}
			}
		}
		// Une étape sans aucun fait n'existerait pas pour Prolog (ni requires
		// ni causes) : on déclare au moins un effet neutre pour la connaître.
		if len(st.Requires) == 0 && len(st.Causes) == 0 {
			if _, err := e.AddRule("causes", st.Action, "plan_"+st.Action, "done", false); err != nil {
				return err
			}
		}
	}
	return nil
}
