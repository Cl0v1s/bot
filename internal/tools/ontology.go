package tools

import (
	"context"
	"encoding/json"

	"bot/internal/ontology"
)

// QueryOntologyToolName : nom du tool, exposé pour que d'autres paquets
// (prompts, mode mail) puissent savoir s'il est proposé.
const QueryOntologyToolName = "query_ontology"

// QueryOntologyTool interroge le graphe de connaissances (concepts et liens
// extraits automatiquement des conversations, voir internal/ontology).
// Lecture seule, sur une base locale du workspace : aucune permission ni
// confirmation requise.
type QueryOntologyTool struct {
	Store *ontology.Store
}

func (t *QueryOntologyTool) Name() string { return QueryOntologyToolName }

func (t *QueryOntologyTool) Description() string {
	return "Query your knowledge base (ontology): a graph of concepts (people, projects, tools, methods, preferences...) and the links between them (\"appartient à\", \"utilise\", \"est une sous-catégorie de\"...), built automatically from past conversations with the user. Consult it while reasoning whenever a question touches the user's context (their projects, team, tools, habits): faster and more reliable than rereading the history or guessing. \"query\" = regular expression (RE2, case-insensitive, unanchored: a simple fragment of a name works too) matched against concept names and their aliases. Names are not always what you expect (language, abbreviation, singular/plural, different wording; concepts may be stored under French names): also search for synonyms, neighbouring terms and related concepts, combining them with alternatives, e.g. \"llm|language model|modèle de langage\" or \"api|rest|http\", and retry with other terms if the first search finds nothing; the links in the results (depth) also lead you to related concepts. The response gives its description and links, and those of its neighbours up to \"depth\" hops. Without \"query\": global overview (relation types, most connected concepts). The base may be incomplete: the absence of a concept does not prove it does not exist."
}

func (t *QueryOntologyTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"query": {"type": "string", "description": "RE2 regular expression (case-insensitive, unanchored) on concept names: a fragment (\"synap\"), or alternatives to cover synonyms and related terms (\"mail|courriel|e-?mail\"). Use ^ and $ for an exact match. Empty or absent: global overview."},
			"depth": {"type": "integer", "minimum": 1, "maximum": 3, "description": "Number of hops to follow from the concepts found (default 1: their direct links)."},
			"relation": {"type": "string", "description": "Optional: only show links of this type, e.g. \"appartient à\" (case and spaces ignored)."}
		},
		"additionalProperties": false
	}`)
}

type queryOntologyArgs struct {
	Query    string `json:"query"`
	Depth    int    `json:"depth"`
	Relation string `json:"relation"`
}

func (t *QueryOntologyTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var args queryOntologyArgs
	if err := decodeArgs(argsJSON, &args); err != nil {
		return "", err
	}
	return t.Store.Describe(ctx, args.Query, args.Depth, args.Relation)
}
