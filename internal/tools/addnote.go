package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"bot/internal/ontology"
)

// AddNoteToolName : nom du tool (voir QueryOntologyToolName).
const AddNoteToolName = "add_note"

// AddNoteTool ajoute une note durable à un concept de l'ontologie, ou en
// remplace d'anciennes (« supersede ») : l'ancienne note reste dans
// l'historique mais n'est plus présentée au modèle. Écrit dans une base locale
// du workspace : aucune permission requise. Proposé aussi en mode mail, à la
// demande de l'opérateur, bien que le contenu d'un mail soit non fiable : un
// expéditeur autorisé (MAIL_ALLOW_FROM) peut pousser le modèle à consigner une
// note persistante, rappelée ensuite aussi en mode chat (base partagée).
type AddNoteTool struct {
	Store *ontology.Store
}

func (t *AddNoteTool) Name() string { return AddNoteToolName }

func (t *AddNoteTool) Description() string {
	return "Records a durable NOTE in your memory (the ontology), attached to a concept: a preference, constraint, correction or fact from the user that must survive this conversation (e.g. concept \"Synapse\", note \"deploy only on Thursdays\"). Use it when the user asks you to remember something, or when they correct you — never for details of the current task or an ephemeral fact. A note is never modified: to correct or update an existing note, add the new one and cite the old one's id in \"supersedes\" (the \"nX\" ids appear in your memory block and in query_ontology results); the old one is then kept in the history but no longer presented. A concept's active notes are recalled automatically when the user mentions it."
}

func (t *AddNoteTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"concept": {"type": "string", "description": "Name of the concept concerned (just one), e.g. \"Synapse\", \"Writing preferences\". Created if it does not exist yet."},
			"note": {"type": "string", "description": "Text of the note: a self-contained, precise sentence (500 characters max), understandable without the context of this conversation."},
			"supersedes": {"type": "array", "items": {"type": "string"}, "description": "Optional: ids (\"n1\"...) of the active notes of THIS concept that the new one replaces; \"*\" to replace all its active notes."}
		},
		"required": ["concept", "note"],
		"additionalProperties": false
	}`)
}

type addNoteArgs struct {
	Concept    string   `json:"concept"`
	Note       string   `json:"note"`
	Supersedes []string `json:"supersedes"`
}

func (t *AddNoteTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var args addNoteArgs
	if err := decodeArgs(argsJSON, &args); err != nil {
		return "", err
	}
	note, replaced, err := t.Store.AddNote(ctx, args.Concept, args.Note, args.Supersedes)
	if err != nil {
		return "", err
	}
	out := fmt.Sprintf("Note %s added to concept %q.", note.ID, strings.TrimSpace(args.Concept))
	for _, r := range replaced {
		out += fmt.Sprintf("\nSuperseded: %s (\"%s\"), kept in the history.", r.ID, r.Text)
	}
	return out, nil
}
