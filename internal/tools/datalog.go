package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// Datalog : la base de faits du tour en cours (voir reason.Session). Les
// outils de la base de faits ne font que lui relayer les appels du modèle.
type Datalog interface {
	Assert(facts, rules string) (string, error)
	Drop(states []string) (string, error)
	Explain(scope, about string) (string, error)
	Query(q string) (string, error)
	Schema() string
}

// DatalogRef : référence partagée, que l'agent met à jour quand le plan (et
// donc la base) est reconstruit. Passée par le contexte (WithDatalog).
type DatalogRef struct {
	mu sync.Mutex
	d  Datalog
}

// Set remplace la base courante et retourne l'ancienne.
func (r *DatalogRef) Set(d Datalog) Datalog {
	r.mu.Lock()
	defer r.mu.Unlock()
	old := r.d
	r.d = d
	return old
}

// Get : la base courante (nil si le moteur n'en a pas ouvert).
func (r *DatalogRef) Get() Datalog {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.d
}

type datalogCtxKey struct{}

// WithDatalog place la référence dans le contexte des appels d'outils.
func WithDatalog(ctx context.Context, r *DatalogRef) context.Context {
	return context.WithValue(ctx, datalogCtxKey{}, r)
}

// DatalogRefFrom : la référence du contexte (nil si aucune).
func DatalogRefFrom(ctx context.Context) *DatalogRef {
	r, _ := ctx.Value(datalogCtxKey{}).(*DatalogRef)
	return r
}

func datalogFrom(ctx context.Context) (Datalog, error) {
	r, _ := ctx.Value(datalogCtxKey{}).(*DatalogRef)
	if d := r.Get(); d != nil {
		return d, nil
	}
	return nil, fmt.Errorf("no fact base for this request (reasoning engine inactive)")
}

// DatalogSchemaTool : le vocabulaire de la base.
type DatalogSchemaTool struct{}

func (t *DatalogSchemaTool) Name() string { return "schema" }
func (t *DatalogSchemaTool) Description() string {
	return "Describes the bot's Datalog fact base: facts you can assert, rules you can write, possible questions, world states. Read it before assert / query."
}
func (t *DatalogSchemaTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)
}
func (t *DatalogSchemaTool) Call(ctx context.Context, _ string) (string, error) {
	d, err := datalogFrom(ctx)
	if err != nil {
		return "", err
	}
	return d.Schema(), nil
}

// DatalogAssertTool : ajoute des faits et des règles.
type DatalogAssertTool struct{}

func (t *DatalogAssertTool) Name() string { return "assert" }
func (t *DatalogAssertTool) Description() string {
	return "Adds GOALS to the plan, or removes them with drop=[\"state\"] (only those you set: the plan is recomputed and the tools they justified are blocked again). Adding: goals=[{state:\"dir-listing\", why:\"…\"}] (simple way, no syntax; the base deduces the tools). Advanced: facts ([:g1 :goal/state \"file-content\"], one per line) and rules ([(llm-to-read ?f) [?f :file/name ?n] ...], head starting with llm-). All or nothing: on error nothing is added and the message says what to fix. Path kinds and tool results are recorded by the harness, not by you."
}
func (t *DatalogAssertTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"goals": {
				"type": "array",
				"description": "Goals to add to the plan, without Datalog syntax: the base deduces the tools. This is the simple way.",
				"items": {
					"type": "object",
					"properties": {
						"state": {"type": "string", "description": "Targeted world state (see schema), e.g. dir-listing, file-content, web-content, number."},
						"why": {"type": "string", "description": "Pourquoi (courte phrase)."}
					},
					"required": ["state"],
					"additionalProperties": false
				}
			},
			"drop": {"type": "array", "items": {"type": "string"}, "description": "Goal states you had set and are abandoning (e.g. a wrong goal). Does not remove the initial goals nor those of the request."},
			"facts": {"type": "string", "description": "Advanced facts, one [:entity :attribute value] vector per line."},
			"rules": {"type": "string", "description": "Advanced rules, one [(llm-name ?x) body...] vector per line."}
		},
		"additionalProperties": false
	}`)
}
func (t *DatalogAssertTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var a struct {
		Goals []struct {
			State string `json:"state"`
			Why   string `json:"why"`
		} `json:"goals"`
		Drop  []string `json:"drop"`
		Facts string   `json:"facts"`
		Rules string   `json:"rules"`
	}
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	if len(a.Drop) > 0 && len(a.Goals) == 0 && strings.TrimSpace(a.Facts) == "" && strings.TrimSpace(a.Rules) == "" {
		d, err := datalogFrom(ctx)
		if err != nil {
			return "", err
		}
		return d.Drop(a.Drop)
	}
	if len(a.Goals) == 0 && strings.TrimSpace(a.Facts) == "" && strings.TrimSpace(a.Rules) == "" {
		return "", fmt.Errorf(`"goals", "drop", "facts" or "rules" required`)
	}
	// Objectifs : transcrits en faits par le harnais (une entité par objectif).
	var lines []string
	for i, g := range a.Goals {
		state := strings.TrimSpace(g.State)
		if state == "" {
			return "", fmt.Errorf("goal %d: \"state\" required", i+1)
		}
		why := strings.TrimSpace(g.Why)
		if why == "" {
			why = "goal added by the model"
		}
		ent := ":goal-" + sanitizeID(state)
		lines = append(lines, fmt.Sprintf("[%s :goal/state %q]", ent, state), fmt.Sprintf("[%s :goal/why %q]", ent, why))
	}
	if len(lines) > 0 {
		a.Facts = strings.TrimSpace(strings.Join(lines, "\n") + "\n" + a.Facts)
	}
	d, err := datalogFrom(ctx)
	if err != nil {
		return "", err
	}
	// drop + ajout dans le même appel : on retire d'abord (remplacement d'un objectif).
	var pre string
	if len(a.Drop) > 0 {
		if pre, err = d.Drop(a.Drop); err != nil {
			return "", err
		}
		pre += " "
	}
	out, err := d.Assert(a.Facts, a.Rules)
	return pre + out, err
}

// DatalogQueryTool : pose une question à la base.
type DatalogQueryTool struct{}

func (t *DatalogQueryTool) Name() string { return "query" }
func (t *DatalogQueryTool) Description() string {
	return "Queries the Datalog fact base. To know which tools to use and in what order: [:find ?n ?s :in $ % :where (step ?n ?s)]; the order: (dep ?a ?b); what is missing: (unmet ?s). Can also query your llm-… rules and the observed facts."
}
func (t *DatalogQueryTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"query": {"type": "string", "description": "Query [:find ?x :in $ % :where (rule ?x) ...]."}
		},
		"required": ["query"],
		"additionalProperties": false
	}`)
}
func (t *DatalogQueryTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var a struct {
		Query string `json:"query"`
	}
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	d, err := datalogFrom(ctx)
	if err != nil {
		return "", err
	}
	return d.Query(a.Query)
}

// sanitizeID : un nom d'entité sûr (lettres, chiffres, tirets) tiré d'un état.
func sanitizeID(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// DatalogExplainTool : explique, d'après le journal du harnais, comment le plan
// et les appels en sont arrivés là.
type DatalogExplainTool struct{}

func (t *DatalogExplainTool) Name() string { return "explain" }
func (t *DatalogExplainTool) Description() string {
	return "Explains, from the harness's own record, how the plan and the tool calls got to the current state: goals and where each comes from (decision tree, model, seed), steps and what they serve, and the chronological events (calls run or refused, goals added or dropped, tools unlocked, plan rebuilt). Call it when asked \"why did you do that?\" and answer from its result, not from memory."
}
func (t *DatalogExplainTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"scope": {"type": "string", "enum": ["now", "previous", "all"], "description": "now (default): this turn; previous: earlier turns; all: both."},
			"about": {"type": "string", "description": "Optional: only the events that mention this (a tool name, a goal state...)."}
		},
		"additionalProperties": false
	}`)
}
func (t *DatalogExplainTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var a struct {
		Scope string `json:"scope"`
		About string `json:"about"`
	}
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	d, err := datalogFrom(ctx)
	if err != nil {
		return "", err
	}
	return d.Explain(a.Scope, a.About)
}
