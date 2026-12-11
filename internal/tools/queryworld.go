package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"bot/internal/world"
)

// Noms des outils qui interrogent le monde du harnais (voir PolicyOf : leurs
// appels ne sont pas consignés, ils fausseraient le diagnostic).
const (
	QueryWorldToolName      = "query_world"
	InvalidateCallsToolName = "invalidate_calls"
)

// QueryWorldTool donne au modèle accès au journal du monde (voir
// internal/world) : de quoi diagnostiquer une session qui a coincé (« pourquoi
// as-tu galéré ? ») ou comprendre un refus avant de corriger. Lecture seule.
type QueryWorldTool struct{}

func (*QueryWorldTool) Name() string { return QueryWorldToolName }

func (*QueryWorldTool) Description() string {
	return "Query the harness's log of this conversation's tool calls with read-only Prolog (facts call_tool/2, call_arg/3, success/3, error/3, stale/1, dup/2...). Use it before answering when asked why something went wrong or what you already tried, or when a result looks inconsistent. " +
		"query: a Prolog goal ending with a dot, e.g. \"unresolved(Id), error(Id, T, R).\". Call view=schema first if you do not know the available facts and predicates; view=journal lists recent calls, view=call (with call_id) shows one call and its kept result. Your own calls to this tool are not logged."
}

func (*QueryWorldTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"view": {"type": "string", "enum": ["schema", "journal", "call"], "description": "Default: schema."},
			"call_id": {"type": "integer", "minimum": 1, "description": "With view=call."},
			"query": {"type": "string", "description": "Read-only Prolog goal; takes precedence over view."},
			"limit": {"type": "integer", "minimum": 1, "maximum": 100, "description": "Max solutions (default 20) or journal lines (default 30)."}
		},
		"additionalProperties": false
	}`)
}

type queryWorldArgs struct {
	View   string `json:"view"`
	CallID int    `json:"call_id"`
	Query  string `json:"query"`
	Limit  int    `json:"limit"`
}

func (*QueryWorldTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var a queryWorldArgs
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	w := world.From(ctx)
	if w == nil {
		return "", errors.New("le monde du harnais est désactivé (WORLD_ENABLED=false) : aucun journal à interroger")
	}
	if strings.TrimSpace(a.Query) != "" {
		return w.Query(a.Query, a.Limit)
	}
	switch a.View {
	case "", "schema":
		return world.Schema, nil
	case "journal":
		return w.JournalText(a.Limit), nil
	case "call":
		if a.CallID <= 0 {
			return "", errors.New(`view=call exige "call_id"`)
		}
		txt, ok := w.CallText(a.CallID)
		if !ok {
			return "", fmt.Errorf("appel #%d inconnu (journal : view=journal)", a.CallID)
		}
		return txt, nil
	}
	return "", fmt.Errorf("view %q inconnue (schema, journal, call)", a.View)
}

// InvalidateCallsTool permet au modèle de périmer des résultats conservés par
// le monde quand il soupçonne qu'ils ne sont plus valables : le prochain appel
// identique est alors ré-exécuté au lieu de rejouer l'ancien résultat.
type InvalidateCallsTool struct{}

func (*InvalidateCallsTool) Name() string { return InvalidateCallsToolName }

func (*InvalidateCallsTool) Description() string {
	return "Expire kept SUCCESSFUL results so the next identical call is re-run instead of answered with \"identical call already made\". Only when you have a concrete reason to think a result is stale (state changed in a way the harness cannot see); \"reason\" is required, logged and shown to the user. Errors cannot be expired; at most 3 expirations per 10 calls. Target one call (call_id) or all successes of a tool (tool), optionally limited to a path (path: that path, a parent or a child)."
}

func (*InvalidateCallsTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"reason": {"type": "string", "description": "Why you suspect the result is stale (logged and visible)."},
			"call_id": {"type": "integer", "minimum": 1, "description": "A specific call number."},
			"tool": {"type": "string", "description": "Tool name: expires all its kept successes."},
			"path": {"type": "string", "description": "With tool: only calls with an argument at this path, a parent or a child."}
		},
		"required": ["reason"],
		"additionalProperties": false
	}`)
}

type invalidateArgs struct {
	Reason string `json:"reason"`
	CallID int    `json:"call_id"`
	Tool   string `json:"tool"`
	Path   string `json:"path"`
}

func (*InvalidateCallsTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var a invalidateArgs
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	w := world.From(ctx)
	if w == nil {
		return "", errors.New("le monde du harnais est désactivé (WORLD_ENABLED=false)")
	}
	switch {
	case a.CallID > 0:
		if err := w.Invalidate(a.CallID, a.Reason); err != nil {
			return "", err
		}
		return fmt.Sprintf("résultat de l'appel #%d périmé : le prochain appel identique sera ré-exécuté", a.CallID), nil
	case a.Tool != "":
		ids, err := w.InvalidateWhere(a.Tool, a.Path, a.Reason)
		if err != nil {
			return "", err
		}
		if len(ids) == 0 {
			return "aucun succès à périmer pour ces critères (déjà périmés, ou aucun appel correspondant)", nil
		}
		parts := make([]string, len(ids))
		for i, id := range ids {
			parts[i] = fmt.Sprintf("#%d", id)
		}
		return fmt.Sprintf("%d résultat(s) périmé(s) : %s — les prochains appels identiques seront ré-exécutés", len(ids), strings.Join(parts, ", ")), nil
	}
	return "", errors.New(`précise "call_id" ou "tool"`)
}
