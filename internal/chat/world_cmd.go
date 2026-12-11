package chat

import (
	"fmt"
	"io"
	"strings"

	"bot/internal/world"
)

// isWorldCommand : "/world" seul.
func isWorldCommand(line string) bool {
	f := strings.Fields(line)
	return len(f) == 1 && f[0] == "/world"
}

// runWorldCommand affiche le journal du monde : les derniers appels d'outils,
// leurs arguments et leur issue (succès, erreur, répétition non ré-exécutée,
// résultat périmé). w peut être nil (monde désactivé).
func runWorldCommand(out io.Writer, w *world.World) {
	if w == nil {
		fmt.Fprintln(out, "[monde désactivé (WORLD_ENABLED=false) ou aucun outil]")
		return
	}
	j := w.Journal(30)
	if len(j) == 0 {
		fmt.Fprintln(out, "Monde : aucun appel d'outil pour l'instant")
		return
	}
	fmt.Fprintf(out, "Monde : %d dernier(s) appel(s) d'outil\n", len(j))
	for _, e := range j {
		fmt.Fprintf(out, "  #%d %s(%s) — %s", e.ID, e.Tool, strings.Join(e.Args, ", "), e.Outcome)
		if e.DupOf > 0 {
			fmt.Fprintf(out, " de #%d", e.DupOf)
		}
		if e.Detail != "" {
			fmt.Fprintf(out, " : %s", e.Detail)
		}
		if e.Stale {
			if e.Reason != "" {
				fmt.Fprintf(out, " [périmé à la demande du modèle : %s]", e.Reason)
			} else {
				fmt.Fprint(out, " [périmé]")
			}
		} else if e.Changed {
			fmt.Fprint(out, " [périmé : modifié hors du harnais]")
		}
		fmt.Fprintln(out)
	}
}
