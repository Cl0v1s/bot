package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"bot/internal/skills"
)

// LoadSkillTool charge une skill déclarée (son mode d'emploi complet). C'est
// la voie normale pour lire une skill : le harnais sait alors qu'elle est
// lue et reconstruit le plan d'action à la lumière de ses instructions (voir
// agent.Run). Les skills viennent du contexte (skills.WithContext) ; aucun
// accès de répertoire n'est requis, elles sont déclarées par l'utilisateur.
type LoadSkillTool struct{}

func (t *LoadSkillTool) Name() string { return "load_skill" }

func (t *LoadSkillTool) Description() string {
	return "Loads a skill (detailed instructions for a task) by name and returns its full instructions. Call it BEFORE acting when the request falls under a skill; the action plan is then rebuilt from what the skill prescribes — then follow the new plan."
}

func (t *LoadSkillTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"name": {"type": "string", "description": "Exact name of the skill to load (see the skill:<name> states in schema)."}
		},
		"required": ["name"],
		"additionalProperties": false
	}`)
}

type loadSkillArgs struct {
	Name string `json:"name"`
}

func (t *LoadSkillTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var args loadSkillArgs
	if err := decodeArgs(argsJSON, &args); err != nil {
		return "", err
	}
	name := strings.TrimSpace(args.Name)
	if name == "" {
		return "", fmt.Errorf(`parameter "name" required`)
	}
	list := skills.FromContext(ctx)
	for _, s := range list {
		if !strings.EqualFold(s.Name, name) {
			continue
		}
		data, err := os.ReadFile(s.Path)
		if err != nil {
			return "", fmt.Errorf("reading skill %q: %w", s.Name, err)
		}
		// Entière, sans coupure : une skill tronquée ferait inventer la suite.
		return fmt.Sprintf("Skill \"%s\" loaded (%s):\n\n%s", s.Name, s.Path, string(data)), nil
	}
	names := make([]string, len(list))
	for i, s := range list {
		names[i] = s.Name
	}
	if len(names) == 0 {
		return "", fmt.Errorf("no skill declared")
	}
	return "", fmt.Errorf("unknown skill %q; available skills: %s", name, strings.Join(names, ", "))
}
