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

const extractionSystemPrompt = `You are a knowledge-extraction module. From an excerpt of a conversation between a user and an assistant, you identify the durable CONCEPTS and the LINKS between them, to feed a knowledge graph.

Concepts to keep: people and roles, organizations, projects, tools/software/servers, technologies, methods, places, decisions, user preferences, notions from their domain. Each has a short canonical name, a type (one word: Person, Organization, Project, Tool, Technology, Method, Place, Decision, Preference, Notion...) and a description of at most one sentence.

Links: source -> relation -> target triplets between two concepts, the relation being a short verb or verb phrase (e.g. "belongs to", "uses", "is a subcategory of", "works on", "depends on", "hosts", "prefers"). Use "is a subcategory of" for hierarchies (React -> Frontend Framework).

Notes: DURABLE information about a concept that its description and links do not convey — a user preference, a constraint to follow systematically, a correction the user makes to the assistant's behavior, a working rule, a detail that will be useful in a future conversation unrelated to this one. Each note is attached to a concept (the EXACT name of a concept in "entities" or an already known one), in ONE self-contained sentence, understandable without the context of the conversation. They come from what the USER says or asks, never from what the assistant claims. Never: the content or progress of the current task, a one-off result, what a description or link already says, nor a duplicate of an existing note. When an existing note (list provided, with its id "nX") is contradicted or updated by the excerpt, propose the new note with the old one's id in "supersedes"; otherwise "supersedes" is empty. The normal case is NO note.

Rules:
- Only keep what is said or clearly established in the excerpt, never invent. Ignore chit-chat, ephemeral details (a one-off command, a transient error) and temporary file paths.
- Reuse EXACTLY the name of an already known concept (list provided) when it is the same one, rather than creating a variant.
- The source/target names of a relation must designate concepts from "entities" or already known concepts.
- If nothing deserves to be kept, return empty lists.
- Write names, descriptions and notes in the language used by the user in the excerpt.

Respond ONLY with a JSON object, with no surrounding text or code block, of the form:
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
		known = "Already known concepts: " + strings.Join(names, " ; ") + "\n\n"
	}
	if digest, err := d.Store.activeNotesDigest(ctx); err == nil && digest != "" {
		known += "Active notes already recorded (concept, then id and text):\n" + digest + "\n\n"
	}
	req := []llm.Message{
		{Role: "system", Content: extractionSystemPrompt},
		{Role: "user", Content: known + "Conversation excerpt:\n\n" + text + "\n\n--- end of excerpt ---\n\nProduce the JSON object."},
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
