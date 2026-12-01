package ontology

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"bot/internal/llm"
)

const (
	// maxTranscriptChars borne la taille de la conversation soumise à
	// l'extraction (on garde la fin, la plus récente).
	maxTranscriptChars = 24000
	maxMessageChars    = 2000
	knownNamesInPrompt = 80
	// Notes actives montrées au modèle d'extraction (pour qu'il les remplace
	// ou les évite en doublon) : concepts les plus récemment touchés d'abord.
	digestConcepts = 30
	digestNotes    = 6
	digestChars    = 6000
	// maxExtractionTokens : plafond de génération d'une extraction (raisonnement
	// compris sur les serveurs qui le comptent).
	maxExtractionTokens = 8192
)

const extractionSystemPrompt = `Tu es un module d'extraction de connaissances. À partir d'un extrait de conversation entre un utilisateur et un assistant, tu identifies les CONCEPTS durables et les LIENS entre eux, pour alimenter un graphe de connaissances.

Concepts à retenir : personnes et rôles, organisations, projets, outils/logiciels/serveurs, technologies, méthodes, lieux, décisions, préférences de l'utilisateur, notions de son domaine. Chacun a un nom court et canonique, un type (un mot : Personne, Organisation, Projet, Outil, Technologie, Methode, Lieu, Decision, Preference, Notion...) et une description d'une phrase au plus.

Liens : triplets source -> relation -> cible entre deux concepts, relation en verbe/groupe verbal court (ex: "appartient à", "utilise", "est une sous-catégorie de", "travaille sur", "dépend de", "héberge", "préfère"). Utilise "est une sous-catégorie de" pour les hiérarchies (React -> Framework Frontend).

Notes : informations DURABLES sur un concept que sa description et ses liens ne disent pas — préférence de l'utilisateur, contrainte à respecter systématiquement, correction qu'il fait au comportement de l'assistant, règle de travail, précision qui servira dans une conversation future sans rapport avec celle-ci. Chaque note est rattachée à un concept (nom EXACT d'un concept de "entities" ou déjà connu), en UNE phrase autonome, compréhensible sans le contexte de la conversation. Elles viennent de ce que l'UTILISATEUR dit ou demande, jamais de ce que l'assistant affirme. Jamais : le contenu ou le déroulé de la tâche en cours, un résultat ponctuel, ce qui est déjà dit par une description ou un lien, ni le doublon d'une note déjà existante. Quand une note existante (liste fournie, avec son id « nX ») est contredite ou mise à jour par l'extrait, propose la nouvelle note avec l'id de l'ancienne dans "supersedes" ; sinon "supersedes" est vide. Le cas normal est AUCUNE note.

Règles :
- Ne retiens que ce qui est dit ou clairement établi dans l'extrait, jamais d'invention. Ignore le bavardage, les détails éphémères (une commande ponctuelle, une erreur passagère) et les chemins de fichiers temporaires.
- Réutilise EXACTEMENT le nom d'un concept déjà connu (liste fournie) quand c'est le même, plutôt que d'en créer une variante.
- Les noms de source/cible d'une relation doivent désigner des concepts de "entities" ou des concepts déjà connus.
- Si rien ne mérite d'être retenu, renvoie des listes vides.

Réponds UNIQUEMENT par un objet JSON, sans texte autour ni bloc de code, de la forme :
{"entities":[{"name":"...","type":"...","description":"..."}],"relations":[{"source":"...","relation":"...","target":"..."}],"notes":[{"concept":"...","text":"...","supersedes":["n1"]}]}`

// extractionSchema contraint la sortie de l'extraction (response_format).
var extractionSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "entities": {"type": "array", "items": {"type": "object",
      "properties": {"name": {"type": "string"}, "type": {"type": "string"}, "description": {"type": "string"}},
      "required": ["name", "type", "description"], "additionalProperties": false}},
    "relations": {"type": "array", "items": {"type": "object",
      "properties": {"source": {"type": "string"}, "relation": {"type": "string"}, "target": {"type": "string"}},
      "required": ["source", "relation", "target"], "additionalProperties": false}},
    "notes": {"type": "array", "items": {"type": "object",
      "properties": {"concept": {"type": "string"}, "text": {"type": "string"}, "supersedes": {"type": "array", "items": {"type": "string"}}},
      "required": ["concept", "text", "supersedes"], "additionalProperties": false}}
  },
  "required": ["entities", "relations", "notes"],
  "additionalProperties": false
}`)

// transcript sérialise les messages utilisateur/assistant (texte
// uniquement : ni system prompt, ni appels d'outils et leurs résultats,
// bruyants et hors sujet pour un graphe de concepts).
func transcript(messages []llm.Message) string {
	var parts []string
	for _, m := range messages {
		text := strings.TrimSpace(m.Content)
		if m.Role == "user" {
			// Le bloc « mémoire » ajouté par Annotate n'est pas un propos de
			// l'utilisateur : le réextraire ferait se nourrir le graphe de
			// lui-même.
			text = StripRecall(text)
		}
		if text == "" {
			continue
		}
		var who string
		switch m.Role {
		case "user":
			who = "Utilisateur"
		case "assistant":
			who = "Assistant"
		default:
			continue
		}
		parts = append(parts, who+" : "+truncateRunes(text, maxMessageChars))
	}
	out := strings.Join(parts, "\n\n")
	if r := []rune(out); len(r) > maxTranscriptChars {
		out = "[...]\n" + string(r[len(r)-maxTranscriptChars:])
	}
	return out
}

// parseExtraction décode la réponse du modèle, en tolérant un bloc de code
// markdown ou du texte autour de l'objet JSON.
func parseExtraction(content string) (Extraction, error) {
	var ext Extraction
	s := strings.TrimSpace(content)
	start, end := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if start < 0 || end < start {
		return ext, fmt.Errorf("pas d'objet JSON dans la réponse : %q", truncateRunes(s, 200))
	}
	if err := json.Unmarshal([]byte(s[start:end+1]), &ext); err != nil {
		return ext, fmt.Errorf("JSON invalide : %w", err)
	}
	return ext, nil
}

// Since retourne les messages postérieurs à last (le dernier message déjà
// traité, ou nil). Si last n'est plus dans messages (nouvelle conversation,
// compaction qui l'a résumé), retourne tout : l'extraction étant idempotente,
// retraiter est sans danger, contrairement à sauter des messages.
func Since(messages []llm.Message, last *llm.Message) []llm.Message {
	if last == nil {
		return messages
	}
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Role == last.Role && m.Content == last.Content && m.ToolCallID == last.ToolCallID && len(m.ToolCalls) == len(last.ToolCalls) {
			return messages[i+1:]
		}
	}
	return messages
}

// Distiller extrait concepts et liens d'une conversation via le LLM et les
// fusionne dans Store.
type Distiller struct {
	Store  *Store
	Client *llm.Client
}

// Run analyse messages. Ne fait rien (Stats vide, pas d'appel LLM) s'il n'y
// a aucun texte à analyser.
func (d *Distiller) Run(ctx context.Context, messages []llm.Message) (Stats, error) {
	text := transcript(messages)
	if text == "" {
		return Stats{}, nil
	}

	var known string
	if names, err := d.Store.KnownNames(ctx, knownNamesInPrompt); err == nil && len(names) > 0 {
		known = "Concepts déjà connus : " + strings.Join(names, " ; ") + "\n\n"
	}
	if digest, err := d.Store.activeNotesDigest(ctx); err == nil && digest != "" {
		known += "Notes actives déjà enregistrées (concept, puis id et texte) :\n" + digest + "\n\n"
	}
	req := []llm.Message{
		{Role: "system", Content: extractionSystemPrompt},
		{Role: "user", Content: known + "Extrait de conversation :\n\n" + text + "\n\n--- fin de l'extrait ---\n\nProduis l'objet JSON."},
	}
	// La sortie attendue est un petit objet JSON : borner max_tokens évite
	// qu'une limite réglée sur toute la fenêtre de contexte (LLM_MAX_TOKENS)
	// n'excède celle-ci une fois le prompt d'extraction compté, et qu'un
	// modèle qui divague ne monopolise le serveur.
	client := *d.Client
	if client.MaxTokens == 0 || client.MaxTokens > maxExtractionTokens {
		client.MaxTokens = maxExtractionTokens
	}
	// En streaming : le serveur ne remarque l'annulation (nouveau message de
	// l'utilisateur) qu'à l'écriture du token suivant ; une requête non
	// streamée continue de générer et retarde la requête de l'utilisateur.
	msg, _, err := client.ChatJSONStream(ctx, req, "extraction", extractionSchema)
	if err != nil {
		return Stats{}, fmt.Errorf("extraction: %w", err)
	}
	ext, err := parseExtraction(msg.Content)
	if err != nil {
		return Stats{}, fmt.Errorf("extraction: %w", err)
	}
	return d.Store.Apply(ctx, ext)
}
