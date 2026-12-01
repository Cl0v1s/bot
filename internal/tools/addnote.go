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
	return "Consigne une NOTE durable dans ta mémoire (l'ontologie), rattachée à un concept : une préférence, une contrainte, une correction ou un fait de l'utilisateur qui doit survivre à cette conversation (ex: concept \"Synapse\", note \"déploiement uniquement le jeudi\"). À utiliser quand l'utilisateur te demande de retenir quelque chose, ou quand il te corrige — jamais pour le détail de la tâche en cours ni pour un fait éphémère. Une note n'est jamais modifiée : pour corriger ou mettre à jour une note existante, ajoute la nouvelle et cite l'id de l'ancienne dans \"supersedes\" (les ids \"nX\" figurent dans ton bloc de mémoire et dans les résultats de query_ontology) ; l'ancienne est alors conservée dans l'historique mais plus présentée. Les notes actives d'un concept sont rappelées automatiquement quand l'utilisateur le mentionne."
}

func (t *AddNoteTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"concept": {"type": "string", "description": "Nom du concept concerné (un seul), ex: \"Synapse\", \"Préférences de rédaction\". Créé s'il n'existe pas encore."},
			"note": {"type": "string", "description": "Texte de la note : une phrase autonome et précise (500 caractères max), compréhensible sans le contexte de cette conversation."},
			"supersedes": {"type": "array", "items": {"type": "string"}, "description": "Optionnel : ids (\"n1\"...) des notes actives de CE concept que la nouvelle remplace ; \"*\" pour remplacer toutes ses notes actives."}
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
	out := fmt.Sprintf("Note %s ajoutée au concept %q.", note.ID, strings.TrimSpace(args.Concept))
	for _, r := range replaced {
		out += fmt.Sprintf("\nRemplacée : %s (« %s »), conservée dans l'historique.", r.ID, r.Text)
	}
	return out, nil
}
