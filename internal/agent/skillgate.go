package agent

import (
	"context"
	"encoding/json"
	"strings"

	"bot/internal/llm"
	"bot/internal/ontology"
	"bot/internal/skills"
)

// skillAlreadyRead : la skill a déjà été lue dans l'historique courant.
func skillAlreadyRead(sk skills.Skill, history []llm.Message) bool {
	for _, m := range history {
		for _, tc := range m.ToolCalls {
			switch tc.Function.Name {
			case "read_file":
				if strings.Contains(tc.Function.Arguments, sk.Path) {
					return true
				}
			case "load_skill":
				var a struct {
					Name string `json:"name"`
				}
				if json.Unmarshal([]byte(tc.Function.Arguments), &a) == nil && strings.EqualFold(strings.TrimSpace(a.Name), sk.Name) {
					return true
				}
			}
		}
	}
	return false
}

// lastUserMessage : contenu du dernier message "user" de l'historique.
func lastUserMessage(history []llm.Message) string {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == "user" {
			return ontology.StripRecall(history[i].Content)
		}
	}
	return ""
}

// WithSkills transmet à Run la liste des skills déclarées (le plan les traite
// comme des capacités). Passée par le contexte pour ne pas alourdir la
// signature de Run (appelée depuis le REPL et le mailbot).
func WithSkills(ctx context.Context, list []skills.Skill) context.Context {
	if len(list) == 0 {
		return ctx
	}
	return skills.WithContext(ctx, list)
}

func skillsFromContext(ctx context.Context) []skills.Skill {
	return skills.FromContext(ctx)
}
