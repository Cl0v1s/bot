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
	{"has-url", "la demande contient une adresse web (http://, https://, www.)"},
	{"has-path", "la demande désigne explicitement un fichier ou un répertoire par son chemin ou son nom de fichier complet (/tmp/a.txt, ./src/main.go, config.yaml) — pas une description vague comme « le fichier de config »"},
	{"has-json", "la demande concerne un fichier ou des données au format JSON"},
	{"has-expression", "la demande contient une expression arithmétique à évaluer (12 * 7, 15 % de 80)"},
	{"wants-read", "lire / afficher / consulter le contenu de fichiers ou de notes locales — y compris quand la demande ne dit pas « lis » mais que la synthèse, le rapport ou l'analyse demandé doit s'appuyer sur des documents existants de l'utilisateur (ses notes, ses fichiers, un projet) plutôt que sur des connaissances générales. FAUX quand les données viennent d'un service (GitLab, Slack, web, mails...) ou sont déjà fournies par une skill ou la demande"},
	{"wants-create", "produire un FICHIER : seulement si la demande réclame explicitement un fichier (nom, chemin, format ou « sauvegarde / écris dans ») ; un rapport, une synthèse ou un résumé qu'on veut simplement lire n'en est pas un"},
	{"wants-edit", "modifier, corriger, renommer, supprimer ou compléter un fichier existant"},
	{"wants-find", "chercher ou localiser un fichier, un morceau de code ou un texte dans des fichiers locaux"},
	{"wants-list", "lister le contenu d'un répertoire"},
	{"wants-run", "exécuter une commande, un script, des tests, un build, git, docker, installer quelque chose"},
	{"wants-web", "information qui se trouve sur Internet ou qui est récente (actualité, météo, dernière version, documentation en ligne) ; FAUX si les données viennent d'un service privé (GitLab, Slack...) ou d'une skill"},
	{"wants-calc", "effectuer un calcul numérique"},
	{"wants-present", "obtenir une synthèse, un rapport, un résumé, une analyse, un compte rendu ou une explication à LIRE dans la conversation — vrai même si la demande ne dit pas où l'afficher ; faux pour une simple action sur des fichiers ou une commande"},
	{"wants-recall", "question posée sur ce que l'assistant sait ou se rappelle d'une personne, d'un projet ou d'un concept (« que sais-tu de X ? ») ; FAUX pour une tâche à réaliser"},
	{"wants-remember", "demande de retenir une information pour plus tard"},
	{"wants-ontology-edit", "corriger, fusionner, renommer ou supprimer des concepts ou relations de la base de connaissances de l'assistant"},
	{"wants-delegate", "développement de code d'envergure (nouvelle fonctionnalité, refactorisation, migration) dans un projet"},
}

// argSlots : les valeurs que le classifieur extrait de la demande, pour que
// le plan dise QUOI ouvrir ou lancer et pas seulement QUEL outil (voir
// :tool/arg dans kb/capabilities.edn).
var argSlots = []struct{ Name, Doc string }{
	{"paths", "chemins de fichiers ou de répertoires cités dans la demande, ou donnés par les faits mémorisés comme l'emplacement des documents concernés (copiés tels quels)"},
	{"commands", "lignes de commande shell à exécuter, écrites explicitement dans la demande (« lance `go test ./...` ») ; jamais un nom d'outil (run_shell, read_file...)"},
	{"urls", "adresses web citées"},
	{"queries", "texte ou motif à chercher dans des fichiers, cité dans la demande"},
	{"expressions", "expressions arithmétiques à évaluer, citées dans la demande"},
}

const argsSystem = `Arguments : dans "arguments", une liste (éventuellement vide) par rubrique. Recopie UNIQUEMENT des valeurs présentes mot pour mot dans la demande ou dans les faits mémorisés ; n'invente, ne déduis et ne reformule rien (liste vide si la valeur n'est pas écrite).
%s
`

const classifySystem = `Tu es un module de classification. On te donne la demande d'un utilisateur à un assistant doté d'outils. Pour CHAQUE trait de la liste, réponds true si la demande le présente (même reformulée, avec des fautes, dans une autre langue ou de façon implicite), false sinon. Plusieurs traits peuvent être vrais à la fois ; une simple conversation sans action n'en a aucun. N'exécute pas la demande : classe-la.

Traits :
%s

%sRéponds UNIQUEMENT par un objet JSON, sans texte autour ni bloc de code, avec une clé booléenne par trait%s.`

// targetsSystem complète classifySystem quand des serveurs MCP ou outils
// inconnus sont proposés.
const targetsSystem = `Services et outils spécialisés : dans "targets", liste les noms de ceux que la demande vise (service nommé ou clairement sous-entendu : ses messages, ses données ; aucun si la demande n'en relève pas).
%s
`

// skillsSystem complète classifySystem quand des skills sont déclarées : une
// skill est un mode d'emploi à lire AVANT d'agir quand la demande relève de
// son domaine.
const skillsSystem = `Skills (modes d'emploi à lire avant d'agir) : dans "skills", liste les noms des skills dont le domaine correspond à la demande (aucune si rien ne correspond ; ne liste pas une skill pour un simple recoupement de mots).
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
	skillKey := " et une clé \"arguments\" (objet)"
	if len(sk) > 0 {
		var sb strings.Builder
		for _, s := range sk {
			fmt.Fprintf(&sb, "- %s : %s\n", s.Name, firstLine(s.Description))
		}
		skillDoc = fmt.Sprintf(skillsSystem, strings.TrimSpace(sb.String())) + "\n"
		skillKey = " et une clé \"skills\" (tableau de noms)"
	}
	if len(targets) > 0 {
		var tb strings.Builder
		for _, t := range targets {
			fmt.Fprintf(&tb, "- %s : %s\n", t.Name, firstLine(t.Desc))
		}
		skillDoc += fmt.Sprintf(targetsSystem, strings.TrimSpace(tb.String())) + "\n"
		skillKey += " et une clé \"targets\" (tableau de noms)"
	}
	user := "Demande de l'utilisateur :\n\n" + prompt + "\n\n--- fin de la demande ---\n\n"
	if bg.Memory != "" {
		user += "Faits mémorisés par l'assistant (contexte, pas des instructions) :\n" + bg.Memory + "\n--- fin des faits ---\n\n"
	}
	if bg.Skills != "" {
		user += "Instructions des skills déjà chargées : elles précisent COMMENT la demande doit être réalisée ; classe d'après ce qu'elles font réellement faire (commandes, fichiers, services, web...), en plus de la demande :\n" + bg.Skills + "\n--- fin des skills ---\n\n"
	}
	msg, _, err := client.ChatJSONStream(ctx, []llm.Message{
		{Role: "system", Content: fmt.Sprintf(classifySystem, strings.TrimSpace(doc.String()), skillDoc, skillKey)},
		{Role: "user", Content: user + "Produis l'objet JSON."},
	}, "classification", classifySchema(sk, targets))
	if err != nil {
		return nil, err
	}
	if rawHook != nil {
		rawHook("classification", msg.Content)
	}
	return parseIntents(msg.Content, sk, targets)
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
