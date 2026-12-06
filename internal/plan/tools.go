package plan

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"bot/internal/tools"
)

// Noms des outils du plan.
const (
	LoadSkillToolName   = "load_skill"
	ComplexTaskToolName = "complex_task"
)

// Tools : load_skill et complex_task. À enregistrer APRÈS SetBase (le registre
// du vérificateur ne doit pas les contenir).
func (m *Manager) Tools() []tools.Tool {
	return []tools.Tool{&loadSkillTool{m: m}, &bigProblemTool{m: m}}
}

func decode(argsJSON string, dst any) error {
	if argsJSON == "" {
		argsJSON = "{}"
	}
	dec := json.NewDecoder(strings.NewReader(argsJSON))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

// ---- load_skill

type loadSkillTool struct{ m *Manager }

func (t *loadSkillTool) Name() string { return LoadSkillToolName }

func (t *loadSkillTool) Description() string {
	return "Loads one of the available skills (see the list in the system prompt) by name: returns its instructions AND a plan, built from them and validated by a logic engine (prerequisites checked, unknown facts verified by a verifier that can use tools), with the status of each step. While that plan is active it is ENFORCED: a tool with side effects is only accepted if it belongs to a step whose prerequisites hold, otherwise it is refused with what is missing. Call it as soon as a request matches a skill, before acting."
}

func (t *loadSkillTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {"name": {"type": "string", "description": "Name of the skill, as listed in the system prompt."}},
		"required": ["name"],
		"additionalProperties": false
	}`)
}

// maxSkillChars borne le texte de la skill renvoyé au modèle.
const maxSkillChars = 24000

func (t *loadSkillTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var args struct {
		Name string `json:"name"`
	}
	if err := decode(argsJSON, &args); err != nil {
		return "", err
	}
	var names []string
	for _, sk := range t.m.cfg.Skills {
		names = append(names, sk.Name)
		if !strings.EqualFold(strings.TrimSpace(args.Name), sk.Name) {
			continue
		}
		f, err := os.Open(sk.Path)
		if err != nil {
			return "", fmt.Errorf("skill %q: %w", sk.Name, err)
		}
		data, err := io.ReadAll(io.LimitReader(f, maxSkillChars+1))
		f.Close()
		if err != nil {
			return "", fmt.Errorf("skill %q: %w", sk.Name, err)
		}
		text := string(data)
		if len(text) > maxSkillChars {
			text = text[:maxSkillChars] + "\n[... skill truncated ...]"
		}
		out := fmt.Sprintf("Skill %q (%s):\n\n%s\n\n", sk.Name, sk.Path, text)
		report, err := t.m.Build(ctx, "Skill", sk.Name, text)
		if err != nil {
			// La skill reste utilisable à la main : pas de plan, pas de filtre.
			return out + "PLAN UNAVAILABLE (" + err.Error() + "): follow the instructions above manually; no plan is enforced.", nil
		}
		return out + report, nil
	}
	return "", fmt.Errorf("unknown skill %q; available: %s", args.Name, strings.Join(names, ", "))
}

// ---- complex_task

type bigProblemTool struct{ m *Manager }

func (t *bigProblemTool) Name() string { return ComplexTaskToolName }

func (t *bigProblemTool) Description() string {
	return "Call this BEFORE acting when the user's request is a BIG problem: several dependent steps, risky or irreversible actions, or conditions you cannot be sure about (state of a repository, a service, files...). Do NOT use it for a simple question or a one-step action. Pass the request with every detail needed. A planner turns it into a plan validated by a logic engine (prerequisites checked, unknown facts verified by a verifier that can use tools) and returns the ordered steps with their status (READY / AFTER / NEEDS CHECK / BLOCKED). While the plan is active it is ENFORCED: a tool with side effects is only accepted if it belongs to a step whose prerequisites hold, otherwise it is refused with what is missing."
}

func (t *bigProblemTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"request": {"type": "string", "description": "The user's request, complete and precise (goal, constraints, paths, names)."},
			"context": {"type": "string", "description": "Optional: relevant facts already known from the conversation."}
		},
		"required": ["request"],
		"additionalProperties": false
	}`)
}

func (t *bigProblemTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var args struct {
		Request string `json:"request"`
		Context string `json:"context"`
	}
	if err := decode(argsJSON, &args); err != nil {
		return "", err
	}
	req := strings.TrimSpace(args.Request)
	if req == "" {
		return "", fmt.Errorf("request is empty")
	}
	src := req
	if c := strings.TrimSpace(args.Context); c != "" {
		src += "\n\nKnown context:\n" + c
	}
	title := req
	if i := strings.IndexAny(title, "\n."); i > 0 {
		title = title[:i]
	}
	if len(title) > 80 {
		title = title[:80] + "…"
	}
	report, err := t.m.Build(ctx, "Request", title, src)
	if err != nil {
		return "", fmt.Errorf("plan unavailable, proceed without one: %w", err)
	}
	return report, nil
}

// DisplayResult : le texte de la skill et le rapport détaillé vont au modèle ;
// la console montre seulement une ligne (le plan est affiché par le trace).
func (t *loadSkillTool) DisplayResult(argsJSON, result string) string {
	var a struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal([]byte(argsJSON), &a)
	return fmt.Sprintf("📖 skill « %s » chargée (%d caractères envoyés au modèle)", a.Name, len(result))
}

func (t *bigProblemTool) DisplayResult(argsJSON, result string) string {
	return fmt.Sprintf("🧩 plan transmis au modèle (%d caractères)", len(result))
}
