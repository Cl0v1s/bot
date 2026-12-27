package agent

import (
	"context"
	"fmt"
	"strings"

	"bot/internal/intent"
	"bot/internal/llm"
	"bot/internal/tools"
)

// StartupTask : une vérification ou un entretien lancé au démarrage des
// modes chat et mail (nettoyage de l'ontologie, onboarding du détecteur
// d'annonces d'outil...). Le mode chat montre Explain avant de l'exécuter et
// le résumé après ; le mode mail les journalise.
type StartupTask struct {
	// Label : libellé court (anglais) affiché sur la ligne d'état animée
	// pendant l'exécution (c'est elle qui explique ce qui se passe).
	Label string
	// Explain : une courte ligne pour le journal (mode mail).
	Explain string
	// Pending : optionnel ; false = rien à faire cette fois (la tâche est
	// alors silencieuse). nil = toujours exécutée.
	Pending func() bool
	// Run fait le travail et retourne un court résumé, "" si rien à dire.
	Run func(ctx context.Context) (string, error)
}

// RunnableStartupTasks retourne les tâches de tasks à exécuter (Pending), plus
// l'onboarding du détecteur d'annonces d'outil s'il y a des exemples à générer
// pour les outils de registry.
func RunnableStartupTasks(client *llm.Client, registry *tools.Registry, tasks []StartupTask) []StartupTask {
	var out []StartupTask
	for _, t := range tasks {
		if t.Pending == nil || t.Pending() {
			out = append(out, t)
		}
	}
	if t := actionOnboardingTask(client, registry); t != nil {
		out = append(out, *t)
	}
	return out
}

func toolDescriptions(specs []llm.Tool) map[string]string {
	m := make(map[string]string, len(specs))
	for _, sp := range specs {
		m[sp.Function.Name] = intent.FirstSentence(sp.Function.Description)
	}
	return m
}

func actionOnboardingTask(client *llm.Client, registry *tools.Registry) *StartupTask {
	dp := actionDetector.Load()
	if dp == nil || client == nil || registry.Empty() {
		return nil
	}
	d := *dp
	descs := toolDescriptions(registry.Specs())
	todo := d.Pending(descs)
	if len(todo) == 0 {
		return nil
	}
	return &StartupTask{
		Label:   "learning tools",
		Explain: fmt.Sprintf("generating tool-announcement examples for %d tool(s): %s", len(todo), strings.Join(todo, ", ")),
		Run: func(ctx context.Context) (string, error) {
			n, err := d.Onboard(ctx, llmGenerator(client), descs)
			if err != nil {
				return fmt.Sprintf("%d tool(s) learned, rest failed (retry next start): %v", n, err), nil
			}
			return "tools learned", nil
		},
	}
}
