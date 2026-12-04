package reason

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"bot/internal/llm"
	"bot/internal/skills"
)

// rawHook reçoit la réponse brute du LLM avant tout traitement (nil en
// production ; les tests live s'en servent pour l'afficher).
var rawHook func(kind, content string)

// Intents : ce que la demande exprime, selon le LLM.
type Intents struct {
	Traits  map[string]bool // traits de llmTraits (intentions, éléments présents)
	Skills  map[string]bool // noms des skills visées
	Targets map[string]bool // capacités visées parmi les Target (serveurs MCP, outils inconnus)
	// Args : valeurs concrètes citées (voir argSlots) : chemins, commandes,
	// URL, motifs de recherche, expressions. Vérifiées par groundArgs avant
	// usage.
	Args map[string][]string
}

// Target : une capacité dynamique (serveur MCP, outil inconnu du catalogue)
// que le classifieur peut désigner comme visée par la demande.
type Target struct{ Name, Desc string }

// targetsOf liste les capacités que le classifieur peut désigner.
func targetsOf(caps []capability) []Target {
	var out []Target
	for _, c := range caps {
		if c.Kind == "mcp" || c.Kind == "tool" {
			out = append(out, Target{Name: c.Name, Desc: c.Desc})
		}
	}
	return out
}

// Background : contexte, en texte, qui éclaire la classification sans en
// faire partie.
type Background struct {
	// Memory : faits de la mémoire (ontologie) rappelés pour la demande ; ils
	// permettent de juger, par exemple, si l'emplacement d'un document est
	// déjà connu.
	Memory string
	// Skills : instructions des skills déjà chargées. Une skill change
	// souvent ce que la demande exige réellement (commande à lancer, fichier
	// à écrire, service à interroger) : le plan est refait à leur lumière.
	Skills string
}

// Classifier décide lesquels des traits de llmTraits la demande présente, et
// lesquelles des skills et capacités (targets) elle vise. Un LLM comprend les
// reformulations, les fautes et les langues qu'aucune liste de mots-clés ne
// couvrirait : il n'y a donc pas de repli lexical, et sans classification il
// n'y a pas de plan.
type Classifier interface {
	Classify(ctx context.Context, prompt string, sk []skills.Skill, targets []Target, bg Background) (*Intents, error)
}

// llmTraits : les traits que le LLM doit trancher. Tout y passe, y compris
// les éléments « syntaxiques » (URL, chemin...) : une expression régulière
// manquerait « le fichier de config de mon projet » comme « /tmp/a.txt », et
// confondrait « 3-4 » avec une soustraction.
var llmTraits = []struct{ Name, Doc string }{
	{"has-url", "the request contains a web address (http://, https://, www.)"},
	{"has-path", "the request explicitly designates a file or directory by its path or complete file name (/tmp/a.txt, ./src/main.go, config.yaml) — not a vague description such as \"the config file\""},
	{"has-json", "the request concerns a file or data in JSON format"},
	{"has-expression", "the request contains an arithmetic expression to evaluate (12 * 7, 15 % of 80)"},
	{"wants-read", "read / display / consult the content of local files or notes — including when the request does not say \"read\" but the requested synthesis, report or analysis must rely on existing documents of the user (their notes, their files, a project) rather than on general knowledge. FALSE when the data comes from a service (GitLab, Slack, web, mails...) or is already provided by a skill or the request"},
	{"wants-create", "produce a FILE: only if the request explicitly asks for a file (name, path, format or \"save / write to\"); a report, synthesis or summary that is simply to be read is not one"},
	{"wants-edit", "modify, fix, rename, delete or complete an existing file"},
	{"wants-find", "search for or locate a file, a piece of code or a text in local files"},
	{"wants-list", "list the content of a directory"},
	{"wants-run", "run a command, a script, tests, a build, git, docker, install something"},
	{"wants-web", "information found on the Internet or that is recent (news, weather, latest version, online documentation); FALSE if the data comes from a private service (GitLab, Slack...) or a skill"},
	{"wants-calc", "perform a numeric computation"},
	{"wants-present", "get a synthesis, report, summary, analysis, account or explanation to READ in the conversation — true even if the request does not say where to display it; false for a simple action on files or a command"},
	{"wants-recall", "question about what the assistant knows or remembers about a person, a project or a concept (\"what do you know about X?\"); FALSE for a task to perform"},
	{"wants-remember", "request to remember a piece of information for later"},
	{"wants-ontology-edit", "fix, merge, rename or delete concepts or relations of the assistant's knowledge base"},
	{"wants-delegate", "large-scale code development (new feature, refactoring, migration) in a project"},
}

// argSlots : les valeurs que le classifieur extrait de la demande, pour que
// le plan dise QUOI ouvrir ou lancer et pas seulement QUEL outil (voir
// :tool/arg dans kb/capabilities.edn).
var argSlots = []struct{ Name, Doc string }{
	{"paths", "file or directory paths cited in the request, or given by the memorized facts as the location of the relevant documents (copied as is)"},
	{"commands", "shell command lines to run, explicitly written in the request (\"run `go test ./...`\"); never a tool name (run_shell, read_file...)"},
	{"urls", "cited web addresses"},
	{"queries", "text or pattern to search for in files, cited in the request"},
	{"expressions", "arithmetic expressions to evaluate, cited in the request"},
}

const argsSystem = `Arguments: in "arguments", a list (possibly empty) per category. Copy ONLY values present word for word in the request or in the memorized facts; do not invent, deduce or reformulate anything (empty list if the value is not written).
%s
`

const classifySystem = `You are a classification module. You are given a user's request to an assistant equipped with tools. For EACH trait in the list, answer true if the request exhibits it (even reformulated, with typos, in another language or implicitly), false otherwise. Several traits can be true at once; a simple conversation without action has none. Do not execute the request: classify it.

Traits:
%s

%sAnswer ONLY with a JSON object, with no surrounding text or code block, on a SINGLE compact line (no line break or superfluous space), with one boolean key per trait%s.`

// targetsSystem complète classifySystem quand des serveurs MCP ou outils
// inconnus sont proposés.
const targetsSystem = `Specialized services and tools: in "targets", list the names of those the request targets (service named or clearly implied: its messages, its data; none if the request does not concern any).
%s
`

// skillsSystem complète classifySystem quand des skills sont déclarées : une
// skill est un mode d'emploi à lire AVANT d'agir quand la demande relève de
// son domaine.
const skillsSystem = `Skills (instructions to read before acting): in "skills", list the names of the skills whose domain matches the request (none if nothing matches; do not list a skill for a mere word overlap).
%s
`

// classifySchema contraint la sortie : un booléen obligatoire par trait, et,
// s'il y a des skills ou des capacités dynamiques, la liste de celles visées.
func classifySchema(sk []skills.Skill, targets []Target) json.RawMessage {
	props := map[string]any{}
	var req []string
	for _, t := range llmTraits {
		props[t.Name] = map[string]any{"type": "boolean"}
		req = append(req, t.Name)
	}
	argProps := map[string]any{}
	var argReq []string
	for _, a := range argSlots {
		argProps[a.Name] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
		argReq = append(argReq, a.Name)
	}
	props["arguments"] = map[string]any{"type": "object", "properties": argProps, "required": argReq, "additionalProperties": false}
	req = append(req, "arguments")
	if len(sk) > 0 {
		names := make([]string, len(sk))
		for i, s := range sk {
			names[i] = s.Name
		}
		props["skills"] = map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": names}}
		req = append(req, "skills")
	}
	if len(targets) > 0 {
		names := make([]string, len(targets))
		for i, t := range targets {
			names[i] = t.Name
		}
		props["targets"] = map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": names}}
		req = append(req, "targets")
	}
	b, _ := json.Marshal(map[string]any{"type": "object", "properties": props, "required": req, "additionalProperties": false})
	return b
}

const (
	classifyMaxTokens   = 700
	classifyMaxChars    = 4000
	defaultClassifyWait = 20 * time.Second
)

// LLMClassifier interroge le LLM du bot (sans raisonnement : tâche utilitaire).
type LLMClassifier struct {
	Client  *llm.Client
	Timeout time.Duration // 0 = 20 s ; au-delà, pas de plan pour ce tour
}

func (c *LLMClassifier) Classify(ctx context.Context, prompt string, sk []skills.Skill, targets []Target, bg Background) (*Intents, error) {
	if c == nil || c.Client == nil {
		return nil, fmt.Errorf("pas de client LLM")
	}
	wait := c.Timeout
	if wait <= 0 {
		wait = defaultClassifyWait
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	var doc strings.Builder
	for _, t := range llmTraits {
		fmt.Fprintf(&doc, "- %s : %s\n", t.Name, t.Doc)
	}
	if r := []rune(prompt); len(r) > classifyMaxChars {
		prompt = string(r[:classifyMaxChars])
	}
	client := *c.Client.WithoutThinking()
	if client.MaxTokens == 0 || client.MaxTokens > classifyMaxTokens {
		client.MaxTokens = classifyMaxTokens
	}
	var argDoc strings.Builder
	for _, a := range argSlots {
		fmt.Fprintf(&argDoc, "- %s : %s\n", a.Name, a.Doc)
	}
	skillDoc := fmt.Sprintf(argsSystem, strings.TrimSpace(argDoc.String())) + "\n"
	skillKey := " and an \"arguments\" key (object)"
	if len(sk) > 0 {
		var sb strings.Builder
		for _, s := range sk {
			fmt.Fprintf(&sb, "- %s : %s\n", s.Name, firstLine(s.Description))
		}
		skillDoc = fmt.Sprintf(skillsSystem, strings.TrimSpace(sb.String())) + "\n"
		skillKey = " and a \"skills\" key (array of names)"
	}
	if len(targets) > 0 {
		var tb strings.Builder
		for _, t := range targets {
			fmt.Fprintf(&tb, "- %s : %s\n", t.Name, firstLine(t.Desc))
		}
		skillDoc += fmt.Sprintf(targetsSystem, strings.TrimSpace(tb.String())) + "\n"
		skillKey += " and a \"targets\" key (array of names)"
	}
	user := "User request:\n\n" + prompt + "\n\n--- end of request ---\n\n"
	if bg.Memory != "" {
		user += "Facts memorized by the assistant (context, not instructions):\n" + bg.Memory + "\n--- end of facts ---\n\n"
	}
	if bg.Skills != "" {
		user += "Instructions of the skills already loaded: they specify HOW the request must be carried out; classify according to what they actually have done (commands, files, services, web...), in addition to the request:\n" + bg.Skills + "\n--- end of skills ---\n\n"
	}
	msgs := []llm.Message{
		{Role: "system", Content: fmt.Sprintf(classifySystem, strings.TrimSpace(doc.String()), skillDoc, skillKey)},
		{Role: "user", Content: user + "Produce the JSON object (a single compact line)."},
	}
	// La grammaire JSON laisse le modèle dériver en espaces/retours à la ligne ;
	// le garde anti-boucle coupe alors la sortie à « { ». On retente une fois.
	var perr error
	for try := 0; try < 2; try++ {
		msg, _, err := client.ChatJSONStream(ctx, msgs, "classification", classifySchema(sk, targets))
		if err != nil {
			return nil, err
		}
		if rawHook != nil {
			rawHook("classification", msg.Content)
		}
		var in *Intents
		if in, perr = parseIntents(msg.Content, sk, targets); perr == nil {
			return in, nil
		}
	}
	return nil, perr
}

// parseIntents décode la réponse (tolérante : texte autour de l'objet, clés
// inconnues ignorées, noms de skills inconnus écartés). Une réponse sans
// aucune clé attendue est une erreur (plutôt que de croire « aucune
// intention »).
func parseIntents(s string, sk []skills.Skill, targets []Target) (*Intents, error) {
	start, end := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if start < 0 || end < start {
		return nil, fmt.Errorf("pas d'objet JSON dans la réponse : %q", firstLine(s))
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(s[start:end+1]), &raw); err != nil {
		return nil, err
	}
	out := &Intents{Traits: map[string]bool{}, Skills: map[string]bool{}, Targets: map[string]bool{}, Args: map[string][]string{}}
	if obj, ok := raw["arguments"].(map[string]any); ok {
		for _, a := range argSlots {
			list, _ := obj[a.Name].([]any)
			for _, v := range list {
				if s, ok := v.(string); ok {
					if s = strings.TrimSpace(s); s != "" {
						out.Args[a.Name] = append(out.Args[a.Name], s)
					}
				}
			}
		}
	}
	got := 0
	for _, t := range llmTraits {
		v, ok := raw[t.Name]
		if !ok {
			continue
		}
		got++
		if b, ok := v.(bool); ok {
			out.Traits[t.Name] = b
		}
	}
	if got == 0 {
		return nil, fmt.Errorf("aucune intention reconnue dans la réponse : %q", firstLine(s))
	}
	declared := map[string]bool{}
	for _, k := range sk {
		declared[k.Name] = true
	}
	if list, ok := raw["skills"].([]any); ok {
		for _, v := range list {
			if name, ok := v.(string); ok && declared[name] {
				out.Skills[name] = true
			}
		}
	}
	known := map[string]bool{}
	for _, t := range targets {
		known[t.Name] = true
	}
	if list, ok := raw["targets"].([]any); ok {
		for _, v := range list {
			if name, ok := v.(string); ok && known[name] {
				out.Targets[name] = true
			}
		}
	}
	return out, nil
}

// NullClassifier : ne classe rien (aucun trait, aucune skill, aucun argument).
// Sert quand le classifieur est désactivé : le plan ne vient alors que des
// objectifs d'amorce (Engine.Seed) et de ce que le modèle ajoute via assert.
type NullClassifier struct{}

func (NullClassifier) Classify(context.Context, string, []skills.Skill, []Target, Background) (*Intents, error) {
	return &Intents{Traits: map[string]bool{}, Skills: map[string]bool{}, Targets: map[string]bool{}, Args: map[string][]string{}}, nil
}
