package chat

import (
	"context"
	"fmt"
	"io"
	"strings"

	"bot/internal/agent"
	"bot/internal/ontology"
	"bot/internal/tools"
)

// isPlanCommand : "/plan" seul ou suivi d'arguments.
func isPlanCommand(line string) bool {
	f := strings.Fields(line)
	return len(f) > 0 && f[0] == "/plan"
}

// runPlanCommand traite /plan, sans rien envoyer au modèle de conversation :
//
//	/plan          tous les plans du dernier tour (initial, puis reconstruits
//	               après chaque skill chargée), raisonnement complet
//	/plan kb       la base de capacités (outils, serveurs MCP, skills)
//	/plan <texte>  le raisonnement complet pour cette demande : traits,
//	               arbre de décision, objectifs, étapes, contexte ontologique
func runPlanCommand(ctx context.Context, out io.Writer, registry *tools.Registry, store *ontology.Store, log *agent.PlanLog, args []string) error {
	if registry.Empty() {
		fmt.Fprintln(out, "[aucun outil : rien à planifier]")
		return nil
	}
	if len(args) == 0 {
		entries := log.Entries()
		if len(entries) == 0 {
			fmt.Fprintln(out, "[aucun plan pour l'instant. /plan kb : base de capacités ; /plan <demande> : raisonnement sur cette demande]")
			return nil
		}
		fmt.Fprintf(out, "Plans du dernier tour : %d (le dernier est celui qui fait foi)\n\n", len(entries))
		fmt.Fprintln(out, strings.Join(entries, "\n\n"))
		return nil
	}
	if len(args) == 1 && args[0] == "kb" {
		text, err := agent.Capabilities(ctx, registry)
		if err != nil {
			return err
		}
		fmt.Fprint(out, text)
		return nil
	}
	prompt := strings.Join(args, " ")
	// Mêmes concepts rappelés que pour une vraie demande.
	_, recalled := store.AnnotateNames(ctx, prompt)
	res, err := agent.PlanFor(agent.WithRecalled(ctx, recalled), registry, prompt)
	if err != nil {
		return err
	}
	fmt.Fprint(out, res.Explain())
	if b := res.Block(); b != "" {
		fmt.Fprintln(out, "\nBloc ajouté à la demande :\n"+b)
	} else {
		fmt.Fprintln(out, "\n[aucun bloc ajouté : pas d'outil à planifier]")
	}
	return nil
}

// isWhyCommand : "/why" seul.
func isWhyCommand(line string) bool { return strings.TrimSpace(line) == "/why" }

// runWhyCommand affiche l'explication du dernier tour (objectifs et leur
// origine, étapes, événements dans l'ordre), sans rien envoyer au modèle.
func runWhyCommand(out io.Writer, log *agent.PlanLog) {
	text := log.Explanation()
	if text == "" {
		fmt.Fprintln(out, "[aucune explication : le moteur de raisonnement n'a pas tourné pendant le dernier tour]")
		return
	}
	fmt.Fprintln(out, text)
}
