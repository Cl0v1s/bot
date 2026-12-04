package reason

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"bot/internal/llm"
)

// Procédure d'une skill. Une skill dit précisément QUOI appeler et avec quels
// arguments (la commande exacte à lancer, les filtres d'une recherche Slack...)
// : c'est là que se trouvent les arguments d'un plan, pas dans la demande de
// l'utilisateur (« fais-moi mon rapport d'hier »). Une fois la skill lue, un
// appel au LLM en extrait la liste ordonnée des appels d'outils, que le moteur
// vérifie contre le texte de la skill avant de les mettre au plan.

// CallArg : un argument d'appel ; la valeur est toujours du texte (« true »,
// « [] », « from:<@U1> »), recopiée de la skill.
type CallArg struct{ Name, Value string }

// Call : un appel d'outil prescrit par une skill.
type Call struct {
	Tool string
	Args []CallArg
}

// ProcedureExtractor est implémenté par les classifieurs capables d'extraire
// la procédure d'une skill (LLMClassifier). Optionnel : sans lui, le plan
// reste celui des états à atteindre.
type ProcedureExtractor interface {
	Procedure(ctx context.Context, prompt, skillText string, tools []ToolSpec) ([]Call, error)
}

const (
	maxProcCalls = 8
	maxCallArgs  = 6
	procMaxToken = 700
)

const procedureSystem = `Tu es un module d'extraction. On te donne la demande d'un utilisateur et les instructions de skills déjà lues par un assistant. Liste, dans l'ordre, les appels d'outils que ces instructions prescrivent pour traiter CETTE demande, chacun avec ses arguments EXACTS, recopiés mot pour mot des instructions (commande complète, filtres, options booléennes comme as_real_user : "true"...).

Règles :
- "tool" est l'un des outils disponibles (liste imposée) et chaque "name" d'argument est l'un des PARAMÈTRES de cet outil, tels qu'indiqués entre parenthèses (jamais le nom de l'outil lui-même). Exemple : run_shell(command, as_real_user) → {"name": "command", "value": "<la commande complète écrite dans les instructions>"} ; ignore les étapes de pure rédaction ou de réflexion, qui n'appellent aucun outil.
- N'invente aucun argument : un argument que les instructions ne donnent pas est omis. Les valeurs sont du texte (true, false, [] , une chaîne...).
- Ne liste que ce qui concerne la demande. Une étape optionnelle ou conditionnelle de la skill est INCLUSE quand la demande la déclenche (ex. : l'utilisateur précise une période ou un nombre de jours → l'étape qui écrit ce paramètre dans un fichier, AVANT la commande qui le lit) et omise sinon.
- Quand une instruction est un modèle (« {"days": 7} »), reprends-le en y mettant les valeurs de la demande (« {"days": 3} » pour « 3 derniers jours »).
- Si la skill nomme un outil absent de la liste (write_file...), prends l'outil équivalent de la liste (create_file pour écrire un fichier).
- Aucun appel prescrit : liste vide.
Réponds UNIQUEMENT par un objet JSON {"calls": [...]}, sans texte autour.`

func procedureSchema(tools []ToolSpec) json.RawMessage {
	var names, params []string
	seen := map[string]bool{}
	for _, t := range tools {
		names = append(names, t.Name)
		for _, p := range t.Params {
			if !seen[p] {
				seen[p] = true
				params = append(params, p)
			}
		}
	}
	nameSchema := map[string]any{"type": "string"}
	if len(params) > 0 {
		nameSchema["enum"] = params
	}
	arg := map[string]any{"type": "object", "properties": map[string]any{
		"name": nameSchema, "value": map[string]any{"type": "string"},
	}, "required": []string{"name", "value"}, "additionalProperties": false}
	call := map[string]any{"type": "object", "properties": map[string]any{
		"tool":      map[string]any{"type": "string", "enum": names},
		"arguments": map[string]any{"type": "array", "items": arg},
	}, "required": []string{"tool", "arguments"}, "additionalProperties": false}
	b, _ := json.Marshal(map[string]any{"type": "object", "properties": map[string]any{
		"calls": map[string]any{"type": "array", "items": call},
	}, "required": []string{"calls"}, "additionalProperties": false})
	return b
}

// Procedure interroge le LLM sur les appels que skillText prescrit.
func (c *LLMClassifier) Procedure(ctx context.Context, prompt, skillText string, tools []ToolSpec) ([]Call, error) {
	if c == nil || c.Client == nil {
		return nil, fmt.Errorf("pas de client LLM")
	}
	if len(tools) == 0 || strings.TrimSpace(skillText) == "" {
		return nil, nil
	}
	wait := c.Timeout
	if wait <= 0 {
		wait = defaultClassifyWait
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if r := []rune(prompt); len(r) > classifyMaxChars {
		prompt = string(r[:classifyMaxChars])
	}
	client := *c.Client.WithoutThinking()
	if client.MaxTokens == 0 || client.MaxTokens > procMaxToken {
		client.MaxTokens = procMaxToken
	}
	user := "Demande de l'utilisateur :\n\n" + prompt + "\n\n--- fin de la demande ---\n\nInstructions des skills lues :\n" + skillText + "\n\n--- fin des instructions ---\n\nOutils disponibles (paramètres entre parenthèses) :\n" + describeTools(tools) + "\nProduis l'objet JSON."
	msg, _, err := client.ChatJSONStream(ctx, []llm.Message{
		{Role: "system", Content: procedureSystem},
		{Role: "user", Content: user},
	}, "procedure", procedureSchema(tools))
	if err != nil {
		return nil, err
	}
	if rawHook != nil {
		rawHook("procédure", msg.Content)
	}
	return parseCalls(msg.Content, specNames(tools))
}

// parseCalls décode la réponse ; un outil hors liste est écarté.
func parseCalls(s string, tools []string) ([]Call, error) {
	start, end := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if start < 0 || end < start {
		return nil, fmt.Errorf("pas d'objet JSON dans la réponse : %q", firstLine(s))
	}
	var raw struct {
		Calls []struct {
			Tool      string `json:"tool"`
			Arguments []struct {
				Name  string `json:"name"`
				Value any    `json:"value"`
			} `json:"arguments"`
		} `json:"calls"`
	}
	if err := json.Unmarshal([]byte(s[start:end+1]), &raw); err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, t := range tools {
		known[t] = true
	}
	var out []Call
	for _, rc := range raw.Calls {
		if !known[rc.Tool] {
			continue
		}
		call := Call{Tool: rc.Tool}
		for _, a := range rc.Arguments {
			name := strings.TrimSpace(a.Name)
			if name == "" {
				continue
			}
			call.Args = append(call.Args, CallArg{Name: name, Value: strings.TrimSpace(fmt.Sprint(a.Value))})
		}
		out = append(out, call)
	}
	return out, nil
}

// groundCalls ne garde des appels extraits que ce que les sources confirment :
// le nom de chaque argument figure dans la skill, et sa valeur aussi (sauf
// true/false, que la skill écrit sous la forme "nom": true), ou dans la
// demande / la mémoire. Un LLM local invente volontiers une option plausible :
// elle est écartée plutôt que présentée comme prescrite. Un appel sans
// argument vérifié reste (l'outil est prescrit), nom d'outil hors liste exclu.
func groundCalls(calls []Call, tools []ToolSpec, skillText string, others ...string) []Call {
	known := map[string]bool{}
	params := map[string]map[string]bool{}
	for _, t := range tools {
		known[t.Name] = true
		if len(t.Params) > 0 {
			params[t.Name] = map[string]bool{}
			for _, p := range t.Params {
				params[t.Name][p] = true
			}
		}
	}
	skill := squash(skillText)
	hay := []string{skill}
	for _, o := range others {
		hay = append(hay, squash(o))
	}
	var out []Call
	for _, c := range calls {
		if !known[c.Tool] || len(out) >= maxProcCalls {
			continue
		}
		g := Call{Tool: c.Tool}
		for _, a := range c.Args {
			if len(g.Args) >= maxCallArgs {
				break
			}
			// Nom : un vrai paramètre de l'outil quand on les connaît, sinon un
			// mot de la skill.
			if ps := params[c.Tool]; ps != nil {
				if !ps[a.Name] {
					continue
				}
			} else if !strings.Contains(skill, squash(a.Name)) {
				continue
			}
			v := squash(a.Value)
			ok := v == "true" || v == "false"
			for _, h := range hay {
				if ok || v == "" || strings.Contains(h, v) {
					ok = true
					break
				}
			}
			// Modèle instancié : la skill donne `{"days": 7}`, la demande dit
			// « 3 jours » et l'appel porte `{"days": 3}`. Recopie impossible mot
			// pour mot : la valeur est admise si, nombres mis de côté, elle
			// figure dans un texte, et si chacun de ses nombres figure lui aussi
			// dans la demande, la skill ou la mémoire (un nombre inventé reste
			// écarté).
			if !ok && templateGrounded(v, hay) {
				ok = true
			}
			// Valeur vide : liste ou chaîne vide prescrite (« keywords: [] »).
			if ok || a.Value == "" || a.Value == "[]" {
				g.Args = append(g.Args, a)
			}
		}
		out = append(out, g)
	}
	return dedupeCalls(out)
}

// dedupeCalls retire les appels identiques et l'appel sans argument d'un outil
// dont un autre appel porte des arguments (le modèle en émet parfois un « à
// vide » avant le vrai).
func dedupeCalls(calls []Call) []Call {
	withArgs := map[string]bool{}
	for _, c := range calls {
		if len(c.Args) > 0 {
			withArgs[c.Tool] = true
		}
	}
	seen := map[string]bool{}
	var out []Call
	for _, c := range calls {
		if len(c.Args) == 0 && withArgs[c.Tool] {
			continue
		}
		key := c.Tool
		for _, a := range c.Args {
			key += "\x00" + a.Name + "=" + a.Value
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, c)
	}
	return out
}

func specNames(tools []ToolSpec) []string {
	out := make([]string, len(tools))
	for i, t := range tools {
		out[i] = t.Name
	}
	return out
}

func describeTools(tools []ToolSpec) string {
	var b strings.Builder
	for _, t := range tools {
		b.WriteString("- " + t.Name)
		if len(t.Params) > 0 {
			b.WriteString("(" + strings.Join(t.Params, ", ") + ")")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// templateGrounded : v, une fois ses nombres remplacés par « # », est un
// extrait d'un des textes (eux aussi normalisés) ET chaque nombre de v figure
// dans l'un des textes.
func templateGrounded(v string, hay []string) bool {
	shape, nums := numbersApart(v)
	if len(nums) == 0 || strings.TrimSpace(shape) == "" {
		return false
	}
	found := false
	for _, h := range hay {
		if sh, _ := numbersApart(h); strings.Contains(sh, shape) {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	for _, n := range nums {
		in := false
		for _, h := range hay {
			if _, hn := numbersApart(h); hasString(hn, n) {
				in = true
				break
			}
		}
		if !in {
			return false
		}
	}
	return true
}

// numbersApart remplace chaque suite de chiffres de s par « # » et retourne
// la forme obtenue et les nombres, dans l'ordre.
func numbersApart(s string) (string, []string) {
	var shape strings.Builder
	var nums []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			nums = append(nums, cur.String())
			cur.Reset()
			shape.WriteByte('#')
		}
	}
	for _, r := range s {
		if r >= '0' && r <= '9' {
			cur.WriteRune(r)
			continue
		}
		flush()
		shape.WriteRune(r)
	}
	flush()
	return shape.String(), nums
}

func hasString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
