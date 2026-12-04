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
	return "Charge une skill (mode d'emploi détaillé d'une tâche) par son nom et en retourne les instructions complètes. À appeler AVANT d'agir quand la demande relève d'une skill ; le plan d'action est ensuite reconstruit d'après ce que la skill prescrit — suis alors le nouveau plan."
}

func (t *LoadSkillTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"name": {"type": "string", "description": "Nom exact de la skill à charger (voir la liste des skills du prompt système)."}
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
		return "", fmt.Errorf(`paramètre "name" requis`)
	}
	list := skills.FromContext(ctx)
	for _, s := range list {
		if !strings.EqualFold(s.Name, name) {
			continue
		}
		data, err := os.ReadFile(s.Path)
		if err != nil {
			return "", fmt.Errorf("lecture de la skill %q: %w", s.Name, err)
		}
		// Entière, sans coupure : une skill tronquée ferait inventer la suite.
		return fmt.Sprintf("Skill « %s » chargée (%s) :\n\n%s", s.Name, s.Path, string(data)), nil
	}
	names := make([]string, len(list))
	for i, s := range list {
		names[i] = s.Name
	}
	if len(names) == 0 {
		return "", fmt.Errorf("aucune skill déclarée")
	}
	return "", fmt.Errorf("skill %q inconnue ; skills disponibles : %s", name, strings.Join(names, ", "))
}
