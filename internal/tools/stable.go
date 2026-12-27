package tools

import (
	"context"
	"time"
)

// Variables pour les tests.
var (
	stablePollInterval = 500 * time.Millisecond
	// stableFor : durée sans changement du DOM qui vaut « page prête ».
	stableFor = time.Second
)

// waitStableHTML relit la page jusqu'à ce que son DOM ne change plus pendant
// stableFor sans requête de données en cours, au plus browserRenderBudget.
// Une page de défi anti-bot attend le budget entier : elle reste immobile
// pendant son calcul avant de rediriger.
func waitStableHTML(ctx context.Context, probe func() (html string, busy bool, err error)) (string, error) {
	start := time.Now()
	var last string
	since := start
	for {
		select {
		case <-time.After(stablePollInterval):
		case <-ctx.Done():
			return "", ctx.Err()
		}
		html, busy, err := probe()
		now := time.Now()
		if now.Sub(start) >= browserRenderBudget {
			return html, err
		}
		// Une erreur en cours de route (redirection JS qui détruit le contexte
		// d'exécution) remet le compteur à zéro.
		if err != nil || busy || html != last {
			last, since = html, now
			continue
		}
		if now.Sub(since) >= stableFor && !looksLikeBotChallenge(html) {
			return html, nil
		}
	}
}
