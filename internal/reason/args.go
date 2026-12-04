package reason

import "strings"

// maxArgValues : valeurs retenues par rubrique et par étape (le plan reste
// lisible ; au-delà, le modèle retrouvera le reste dans la demande).
const maxArgValues = 3

// squash met s en minuscules, sans accents, espaces compactés : la forme sous
// laquelle on compare une valeur extraite au texte d'origine.
func squash(s string) string { return strings.Join(strings.Fields(fold(s)), " ") }

// groundArgs ne garde que les valeurs que le classifieur a réellement
// recopiées : celles qui figurent dans la demande ou dans les textes de
// contexte (faits mémorisés, skills lues). Un LLM local invente volontiers un
// chemin ou une commande plausibles ; une valeur introuvable dans les sources
// est écartée plutôt que présentée au modèle comme un fait. Doublons retirés,
// ordre conservé, maxArgValues par rubrique.
func groundArgs(args map[string][]string, sources ...string) map[string][]string {
	hay := make([]string, 0, len(sources))
	for _, s := range sources {
		hay = append(hay, squash(s))
	}
	out := map[string][]string{}
	for slot, values := range args {
		seen := map[string]bool{}
		for _, v := range values {
			key := squash(v)
			if key == "" || seen[key] || len(out[slot]) >= maxArgValues {
				continue
			}
			for _, h := range hay {
				if strings.Contains(h, key) {
					seen[key] = true
					out[slot] = append(out[slot], strings.TrimSpace(v))
					break
				}
			}
		}
	}
	return out
}
