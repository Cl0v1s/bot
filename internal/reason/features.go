package reason

import (
	"sort"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Du prompt aux faits : TOUT ce que la demande exprime — intentions (lire,
// modifier, exécuter...), éléments qu'elle contient (URL, chemin, JSON,
// expression), skills, services et outils visés — est tranché par le LLM
// (voir classify.go). Le résultat devient des « traits » puis des faits
// Datalog ; l'arbre de décision (kb/tree.edn) ne raisonne que sur eux. Ni mot-clé
// ni expression régulière : aucune liste ne couvrirait les formulations réelles.

// fold met s en minuscules et retire les accents (« Écris » → « ecris »), pour
// comparer noms de concepts, alias et clés sans souci de casse ni d'accent.
func fold(s string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(strings.ToLower(s)) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Features : traits de la demande, états acquis et objectifs directs.
type Features struct {
	Set   map[string]bool     // traits présents (voir kb/tree.edn pour leur usage)
	Known []string            // états déjà acquis grâce à la demande (ex. path-known)
	Goals []baseGoal          // objectifs directs (skills, services, outils génériques)
	Args  map[string][]string // valeurs extraites de la demande (voir argSlots), vérifiées
	// PathKinds : nature observée de chaque chemin cité (kindFile, kindDir...).
	PathKinds map[string]string
	// Procedure : appels prescrits par les skills déjà lues, vérifiés (voir
	// procedure.go).
	Procedure []Call
}

// baseGoal : objectif ajouté en plus de l'arbre de décision, pour ce qui est
// dynamique (une skill, un service ou un outil connus seulement à l'exécution).
type baseGoal struct{ State, Why string }

// Names retourne les noms des traits présents, triés.
func (f Features) Names() []string {
	var out []string
	for k, v := range f.Set {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// extractFeatures traduit la classification du LLM en traits, états acquis et
// objectifs. caps donne la correspondance capacité → état visé ; intents (nil
// = rien reconnu) porte la réponse du classifieur.
func extractFeatures(caps []capability, in Input, intents *Intents) Features {
	f := Features{Set: map[string]bool{}}
	if intents == nil {
		intents = &Intents{}
	}
	for _, t := range llmTraits {
		f.Set[t.Name] = intents.Traits[t.Name]
	}
	f.Set["ctx-concept"] = len(in.Recalled) > 0
	f.Args = intents.Args
	// Skills : une skill visée devient l'objectif « skill:<nom> », que le
	// planificateur place en tête du plan ; déjà lue dans la conversation,
	// c'est un état acquis.
	read := map[string]bool{}
	for _, n := range in.SkillsRead {
		read[n] = true
	}
	for _, s := range in.Skills {
		if !intents.Skills[s.Name] {
			continue
		}
		f.Set["has-skill-hit"] = true
		if read[s.Name] {
			f.Known = append(f.Known, "skill:"+s.Name)
		}
		f.Goals = append(f.Goals, baseGoal{State: "skill:" + s.Name, Why: "the request falls under the skill \"" + s.Name + "\""})
	}

	// Serveurs MCP et outils inconnus du catalogue.
	for _, c := range caps {
		if !intents.Targets[c.Name] {
			continue
		}
		switch c.Kind {
		case "mcp":
			f.Set["has-service"] = true
			f.Goals = append(f.Goals, baseGoal{State: c.Provides[0], Why: "the request falls under the service \"" + strings.TrimSuffix(strings.TrimPrefix(c.Name, "mcp_"), "_*") + "\""})
		case "tool":
			f.Goals = append(f.Goals, baseGoal{State: c.Provides[0], Why: "the request falls under the tool \"" + c.Name + "\""})
		}
	}
	return f
}
