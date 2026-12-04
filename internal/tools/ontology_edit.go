package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"bot/internal/ontology"
)

// Noms des tools de modification de l'ontologie.
const (
	UpdateConceptToolName   = "update_concept"
	DeleteConceptToolName   = "delete_concept"
	UpdateRelationToolName  = "update_relation"
	DeleteRelationToolName  = "delete_relation"
	ConfirmRelationToolName = "confirm_relation"
	InfirmRelationToolName  = "infirm_relation"
)

// Ces tools modifient la base locale du workspace sans permission ni
// confirmation (comme add_note). Ils ne sont proposés qu'en mode chat : un
// mail non fiable ne doit pas pouvoir faire effacer la mémoire.

type UpdateConceptTool struct{ Store *ontology.Store }

func (t *UpdateConceptTool) Name() string { return UpdateConceptToolName }
func (t *UpdateConceptTool) Description() string {
	return "Update a concept in your knowledge base (ontology): rename it (\"new_name\"), change its type (\"type\", e.g. \"Projet\") and/or its description. Use when the user corrects you or query_ontology reveals an error. Only the fields provided change; links and notes are kept."
}
func (t *UpdateConceptTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"name": {"type": "string", "description": "Current name of the concept (case-insensitive)."},
			"new_name": {"type": "string", "description": "Optional: new name (rejected if a concept with that name already exists)."},
			"type": {"type": "string", "description": "Optional: new type (Personne, Projet, Outil...)."},
			"description": {"type": "string", "description": "Optional: new description (300 characters max, replaces the old one; empty string to clear it)."}
		},
		"required": ["name"],
		"additionalProperties": false
	}`)
}

type updateConceptArgs struct {
	Name        string  `json:"name"`
	NewName     *string `json:"new_name"`
	Type        *string `json:"type"`
	Description *string `json:"description"`
}

func (t *UpdateConceptTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var a updateConceptArgs
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	name, err := t.Store.UpdateConcept(ctx, a.Name, ontology.ConceptUpdate{NewName: a.NewName, Type: a.Type, Description: a.Description})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Concept %q updated.", name), nil
}

type DeleteConceptTool struct{ Store *ontology.Store }

func (t *DeleteConceptTool) Name() string { return DeleteConceptToolName }
func (t *DeleteConceptTool) Description() string {
	return "Permanently delete a concept from your knowledge base (ontology), with all its relations and notes. Irreversible: reserve it for wrong or noisy concepts, or ones the user asks you to forget. For a simple duplicate, prefer renaming it or fixing its links."
}
func (t *DeleteConceptTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"name": {"type": "string", "description": "Name of the concept to delete (case-insensitive)."}
		},
		"required": ["name"],
		"additionalProperties": false
	}`)
}

func (t *DeleteConceptTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var a struct {
		Name string `json:"name"`
	}
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	n, err := t.Store.DeleteConcept(ctx, a.Name)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Concept %q deleted (%d relation(s) deleted).", a.Name, n), nil
}

type UpdateRelationTool struct{ Store *ontology.Store }

func (t *UpdateRelationTool) Name() string { return UpdateRelationToolName }
func (t *UpdateRelationTool) Description() string {
	return "Modify an existing relation in your knowledge base (ontology), identified by source, relation and target: change its type (\"new_relation\") and/or its endpoints (\"new_source\", \"new_target\", which must be existing concepts). New relations are learned automatically from conversations."
}
func (t *UpdateRelationTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"source": {"type": "string", "description": "Current source concept."},
			"relation": {"type": "string", "description": "Current type of the relation, e.g. \"appartient à\"."},
			"target": {"type": "string", "description": "Current target concept."},
			"new_source": {"type": "string", "description": "Optional: new source concept."},
			"new_relation": {"type": "string", "description": "Optional: new relation type."},
			"new_target": {"type": "string", "description": "Optional: new target concept."}
		},
		"required": ["source", "relation", "target"],
		"additionalProperties": false
	}`)
}

func (t *UpdateRelationTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var a struct {
		Source      string `json:"source"`
		Relation    string `json:"relation"`
		Target      string `json:"target"`
		NewSource   string `json:"new_source"`
		NewRelation string `json:"new_relation"`
		NewTarget   string `json:"new_target"`
	}
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	res, err := t.Store.UpdateRelation(ctx, a.Source, a.Relation, a.Target, ontology.RelationUpdate{NewSource: a.NewSource, NewRelation: a.NewRelation, NewTarget: a.NewTarget})
	if err != nil {
		return "", err
	}
	return "Relation updated: " + res, nil
}

type DeleteRelationTool struct{ Store *ontology.Store }

func (t *DeleteRelationTool) Name() string { return DeleteRelationToolName }
func (t *DeleteRelationTool) Description() string {
	return "Delete a relation from your knowledge base (ontology), identified by source, relation and target (the concepts are kept). Use for a wrong or outdated link."
}
func (t *DeleteRelationTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"source": {"type": "string", "description": "Source concept."},
			"relation": {"type": "string", "description": "Type of the relation, e.g. \"appartient à\"."},
			"target": {"type": "string", "description": "Target concept."}
		},
		"required": ["source", "relation", "target"],
		"additionalProperties": false
	}`)
}

func (t *DeleteRelationTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var a struct {
		Source   string `json:"source"`
		Relation string `json:"relation"`
		Target   string `json:"target"`
	}
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	if err := t.Store.DeleteRelation(ctx, a.Source, a.Relation, a.Target); err != nil {
		return "", err
	}
	return "Relation deleted.", nil
}

// confirm_relation / infirm_relation : fiabilité des relations. Une relation
// garde la date de sa dernière confirmation ; sa confiance décroît avec le
// temps depuis. Infirmer la met à 0 ; confirmer ensuite annule l'infirmation.
type relationConfTool struct {
	Store   *ontology.Store
	confirm bool
}

// NewConfirmRelationTool / NewInfirmRelationTool construisent les tools.
func NewConfirmRelationTool(s *ontology.Store) Tool {
	return &relationConfTool{Store: s, confirm: true}
}
func NewInfirmRelationTool(s *ontology.Store) Tool { return &relationConfTool{Store: s} }

func (t *relationConfTool) Name() string {
	if t.confirm {
		return ConfirmRelationToolName
	}
	return InfirmRelationToolName
}
func (t *relationConfTool) Description() string {
	if t.confirm {
		return "Confirm a relation in your knowledge base (ontology): the user or a recent fact validates it. Its last-confirmation date is set to now (its confidence, which decays over time, goes back up to 100%) and any earlier invalidation is cancelled."
	}
	return "Invalidate a relation in your knowledge base (ontology): it is wrong or no longer true. Its confidence drops to 0 (it is no longer recalled) but it stays in the base until possibly confirmed again. To erase it, use delete_relation."
}
func (t *relationConfTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"source": {"type": "string", "description": "Source concept."},
			"relation": {"type": "string", "description": "Type of the relation, e.g. \"appartient à\"."},
			"target": {"type": "string", "description": "Target concept."}
		},
		"required": ["source", "relation", "target"],
		"additionalProperties": false
	}`)
}
func (t *relationConfTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var a struct{ Source, Relation, Target string }
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	if t.confirm {
		r, err := t.Store.ConfirmRelation(ctx, a.Source, a.Relation, a.Target)
		if err != nil {
			return "", err
		}
		return "Relation confirmed: " + r, nil
	}
	r, err := t.Store.InfirmRelation(ctx, a.Source, a.Relation, a.Target)
	if err != nil {
		return "", err
	}
	return "Relation invalidated (confidence 0): " + r, nil
}

// AddConceptToolName : ajout immédiat d'un concept, sans attendre
// l'extraction automatique (faite à la compaction du contexte).
const AddConceptToolName = "add_concept"

type AddConceptTool struct{ Store *ontology.Store }

func (t *AddConceptTool) Name() string { return AddConceptToolName }
func (t *AddConceptTool) Description() string {
	return "Immediately add a concept to your knowledge base (ontology), without waiting for the automatic extraction done at context compaction. Use when the user explicitly tells you to remember something (person, project, tool, preference...). If the concept already exists (case-insensitive), its description is enriched and its type is not overwritten by the default type. To link concepts, relations are learned from conversations."
}
func (t *AddConceptTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"name": {"type": "string", "description": "Name of the concept (short, singular, as the user calls it)."},
			"type": {"type": "string", "description": "Optional: type (Personne, Projet, Outil...). Defaults to \"Concept\"."},
			"description": {"type": "string", "description": "Optional: short description (300 characters max)."}
		},
		"required": ["name"],
		"additionalProperties": false
	}`)
}
func (t *AddConceptTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var a struct{ Name, Type, Description string }
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	if strings.TrimSpace(a.Name) == "" {
		return "", fmt.Errorf("empty concept name")
	}
	st, err := t.Store.Apply(ctx, ontology.Extraction{Entities: []ontology.Entity{{Name: a.Name, Type: a.Type, Description: a.Description}}})
	if err != nil {
		return "", err
	}
	if st.NewEntities > 0 {
		return fmt.Sprintf("Concept %q added.", a.Name), nil
	}
	return fmt.Sprintf("Concept %q already existed: updated.", a.Name), nil
}
