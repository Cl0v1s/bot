package agent

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"bot/internal/reason"
	"bot/internal/tools"
)

// Quand le moteur de raisonnement est actif, le modèle voit TOUS les outils (la
// liste reste stable : le cache du serveur n'est pas invalidé) mais ne peut
// appeler que ceux que le plan débloque (reason.Session.Gate) : ceux des
// étapes dont les prérequis sont faits, plus ceux de la base de faits. Un appel
// trop tôt, ou hors plan, est refusé avec ce qui est débloqué. Les paramètres
// que la base connaît déjà (chemin cité, commande d'une skill…) complètent ceux
// que le modèle omet.

// isDatalogTool : outil de la base de faits (toujours appelable).
func isDatalogTool(name string) bool { return reason.IsFactTool(name) }

// gateCall décide si l'appel est permis. Permis : args, complétés des paramètres
// connus de la base, et refusal vide. Refusé : refusal explique ce qui est
// débloqué.
func gateCall(registry *tools.Registry, sess *reason.Session, name, args string) (newArgs, refusal string) {
	if sess == nil {
		return args, "[harness] no fact base for this request (the engine could not reason): no tool is callable. Answer with what you know."
	}
	g, err := sess.Gate()
	if err != nil {
		return args, "[harness] unable to compute the unlocked tools: " + err.Error()
	}
	act := g.Actions[name]
	// Un fichier dont le chemin exact est donné et qui existe n'a pas à être
	// cherché d'abord : le prérequis « search_files » est levé.
	if act == nil && g.Blocked[name] == "search_files" {
		var a struct {
			Path string `json:"path"`
		}
		if json.Unmarshal([]byte(args), &a) == nil && sess.PathIsFile(a.Path) {
			sess.Trace("allowed", name+" allowed without search_files: "+a.Path+" is an existing file")
			return args, ""
		}
	}
	if act == nil {
		var b strings.Builder
		fmt.Fprintf(&b, "[harness] %s is blocked for now — nothing was executed. ", name)
		if missing, ok := g.Blocked[name]; ok {
			fmt.Fprintf(&b, "It is in the plan but first requires: %s. ", missing)
			if missing == "search_files" {
				b.WriteString("(Or give the exact path of an existing file in \"path\" and it is allowed directly.) ")
			}
		} else {
			b.WriteString("It is not in the plan: if the request requires it, add the matching goal with assert (world states: see schema). ")
		}
		if len(g.Unlocked) > 0 {
			b.WriteString("Callable now: " + strings.Join(g.Unlocked, ", ") + ", schema, assert, query.")
		} else {
			b.WriteString("No more steps to run: answer the user from the results obtained.")
			if len(g.Unmet) > 0 {
				b.WriteString(" No tool for: " + strings.Join(g.Unmet, ", ") + " (say so rather than improvise).")
			}
		}
		if g.View != "" {
			b.WriteString("\nPlan:\n" + g.View)
		}
		sess.Trace("refused", name+" refused: "+strings.SplitN(b.String(), "\n", 2)[0])
		return args, b.String()
	}
	return withKnownArgs(registry, name, args, act.Args), ""
}

// withKnownArgs complète args (JSON du modèle) avec les paramètres connus de la
// base que le modèle n'a pas donnés. Ce que le modèle donne prime.
func withKnownArgs(registry *tools.Registry, tool, args string, known []reason.StepArg) string {
	if len(known) == 0 {
		return args
	}
	vals := map[string]json.RawMessage{}
	if strings.TrimSpace(args) != "" {
		if json.Unmarshal([]byte(args), &vals) != nil {
			return args // illisible : l'outil le dira
		}
	}
	types := paramTypes(registry, tool)
	for _, a := range known {
		if v, ok := vals[a.Param]; ok && strings.TrimSpace(string(v)) != `""` && string(v) != "null" {
			continue
		}
		vals[a.Param] = typedValue(types[a.Param], a.Value)
	}
	b, _ := json.Marshal(vals)
	return string(b)
}

// paramTypes : type JSON de chaque paramètre de l'outil.
func paramTypes(registry *tools.Registry, tool string) map[string]string {
	types := map[string]string{}
	for _, s := range registry.Specs() {
		if s.Function.Name != tool {
			continue
		}
		var sc struct {
			Properties map[string]struct {
				Type string `json:"type"`
			} `json:"properties"`
		}
		if json.Unmarshal(s.Function.Parameters, &sc) == nil {
			for n, p := range sc.Properties {
				types[n] = p.Type
			}
		}
	}
	return types
}

// typedValue : la valeur du plan (toujours du texte) dans le type que l'outil
// attend ; texte tel quel si elle ne s'y convertit pas.
func typedValue(typ, v string) json.RawMessage {
	switch typ {
	case "boolean":
		if b, err := strconv.ParseBool(v); err == nil {
			return json.RawMessage(strconv.FormatBool(b))
		}
	case "integer", "number":
		if n, err := strconv.ParseFloat(v, 64); err == nil {
			return json.RawMessage(strconv.FormatFloat(n, 'f', -1, 64))
		}
	case "array", "object":
		if json.Valid([]byte(v)) {
			return json.RawMessage(v)
		}
	}
	b, _ := json.Marshal(v)
	return b
}

// unlockedNote : ce que le modèle peut appeler maintenant, à joindre à un résultat.
func unlockedNote(s *reason.Session) string {
	g, err := s.Gate()
	if err != nil {
		return ""
	}
	if len(g.Unlocked) == 0 {
		return "\n\n[harness] tools callable now: schema, assert, query (no more tool steps: answer the user)."
	}
	return "\n\n[harness] tools callable now: " + strings.Join(g.Unlocked, ", ") + ", schema, assert, query. The others are blocked until their prerequisites are done."
}

// skillTools : les outils du registre que le texte d'une skill chargée nomme
// (mot entier). Ils deviennent appelables sans objectif : la skill les prescrit.
// Les suppressions de l'ontologie restent soumises à un objectif explicite.
func skillTools(text string, registry *tools.Registry) []string {
	var out []string
	for _, sp := range registry.Specs() {
		n := sp.Function.Name
		if isDatalogTool(n) || n == "load_skill" || strings.HasPrefix(n, "delete_") {
			continue
		}
		re, err := regexp.Compile(`(^|[^A-Za-z0-9_])` + regexp.QuoteMeta(n) + `([^A-Za-z0-9_]|$)`)
		if err == nil && re.MatchString(text) {
			out = append(out, n)
		}
	}
	return out
}
