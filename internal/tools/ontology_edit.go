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
	MergeConceptsToolName   = "merge_concepts"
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
	return "Met à jour un concept de ta base de connaissances (ontologie) : le renommer (\"new_name\"), changer son type (\"type\", ex: \"Projet\") et/ou sa description. À utiliser quand l'utilisateur te corrige ou que query_ontology révèle une erreur. Seuls les champs fournis changent ; les liens et notes sont conservés."
}
func (t *UpdateConceptTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"name": {"type": "string", "description": "Nom actuel du concept (insensible à la casse)."},
			"new_name": {"type": "string", "description": "Optionnel : nouveau nom (refusé s'il existe déjà un concept de ce nom)."},
			"type": {"type": "string", "description": "Optionnel : nouveau type (Personne, Projet, Outil...)."},
			"description": {"type": "string", "description": "Optionnel : nouvelle description (300 caractères max, remplace l'ancienne ; chaîne vide pour l'effacer)."}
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
	return fmt.Sprintf("Concept %q mis à jour.", name), nil
}

type DeleteConceptTool struct{ Store *ontology.Store }

func (t *DeleteConceptTool) Name() string { return DeleteConceptToolName }
func (t *DeleteConceptTool) Description() string {
	return "Supprime définitivement un concept de ta base de connaissances (ontologie), avec toutes ses relations et ses notes. Irréversible : à réserver aux concepts faux, parasites ou que l'utilisateur te demande d'oublier. Pour un doublon, utilise merge_concepts."
}
func (t *DeleteConceptTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"name": {"type": "string", "description": "Nom du concept à supprimer (insensible à la casse)."}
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
	return fmt.Sprintf("Concept %q supprimé (%d relation(s) supprimée(s)).", a.Name, n), nil
}

type UpdateRelationTool struct{ Store *ontology.Store }

func (t *UpdateRelationTool) Name() string { return UpdateRelationToolName }
func (t *UpdateRelationTool) Description() string {
	return "Modifie une relation existante de ta base de connaissances (ontologie), identifiée par source, relation et cible : change son type (\"new_relation\") et/ou ses extrémités (\"new_source\", \"new_target\", qui doivent être des concepts existants). Pour créer une relation, elle s'apprend automatiquement des conversations. Pour déplacer les liens d'un concept vers un autre, utilise merge_concepts."
}
func (t *UpdateRelationTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"source": {"type": "string", "description": "Concept source actuel."},
			"relation": {"type": "string", "description": "Type actuel de la relation, ex: \"appartient à\"."},
			"target": {"type": "string", "description": "Concept cible actuel."},
			"new_source": {"type": "string", "description": "Optionnel : nouveau concept source."},
			"new_relation": {"type": "string", "description": "Optionnel : nouveau type de relation."},
			"new_target": {"type": "string", "description": "Optionnel : nouveau concept cible."}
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
	return "Relation mise à jour : " + res, nil
}

type DeleteRelationTool struct{ Store *ontology.Store }

func (t *DeleteRelationTool) Name() string { return DeleteRelationToolName }
func (t *DeleteRelationTool) Description() string {
	return "Supprime une relation de ta base de connaissances (ontologie), identifiée par source, relation et cible (les concepts sont conservés). À utiliser pour un lien faux ou périmé."
}
func (t *DeleteRelationTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"source": {"type": "string", "description": "Concept source."},
			"relation": {"type": "string", "description": "Type de la relation, ex: \"appartient à\"."},
			"target": {"type": "string", "description": "Concept cible."}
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
	return "Relation supprimée.", nil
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
		return "Confirme une relation de ta base de connaissances (ontologie) : l'utilisateur ou un fait récent la valide. Sa date de dernière confirmation passe à maintenant (sa confiance, qui décroît avec le temps, remonte à 100 %) et toute infirmation antérieure est annulée."
	}
	return "Infirme une relation de ta base de connaissances (ontologie) : elle est fausse ou n'est plus vraie. Sa confiance passe à 0 (elle n'est plus rappelée) mais elle reste en base jusqu'à une éventuelle confirmation. Pour l'effacer, utilise delete_relation."
}
func (t *relationConfTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"source": {"type": "string", "description": "Concept source."},
			"relation": {"type": "string", "description": "Type de la relation, ex: \"appartient à\"."},
			"target": {"type": "string", "description": "Concept cible."}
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
		return "Relation confirmée : " + r, nil
	}
	r, err := t.Store.InfirmRelation(ctx, a.Source, a.Relation, a.Target)
	if err != nil {
		return "", err
	}
	return "Relation infirmée (confiance 0) : " + r, nil
}

// AddConceptToolName : ajout immédiat d'un concept, sans attendre
// l'extraction automatique (faite à la compaction du contexte).
const AddConceptToolName = "add_concept"

type AddConceptTool struct{ Store *ontology.Store }

func (t *AddConceptTool) Name() string { return AddConceptToolName }
func (t *AddConceptTool) Description() string {
	return "Ajoute tout de suite un concept à ta base de connaissances (ontologie), sans attendre l'extraction automatique faite à la compaction du contexte. À utiliser quand l'utilisateur te dit explicitement de retenir un élément (personne, projet, outil, préférence...). Si le concept existe déjà (insensible à la casse), sa description est enrichie et son type n'est pas écrasé par le type par défaut. Pour relier des concepts, les relations s'apprennent des conversations."
}
func (t *AddConceptTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"name": {"type": "string", "description": "Nom du concept (court, au singulier, tel que l'utilisateur le nomme)."},
			"type": {"type": "string", "description": "Optionnel : type (Personne, Projet, Outil...). Par défaut \"Concept\"."},
			"description": {"type": "string", "description": "Optionnel : description courte (300 caractères max)."}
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
		return "", fmt.Errorf("nom de concept vide")
	}
	st, err := t.Store.Apply(ctx, ontology.Extraction{Entities: []ontology.Entity{{Name: a.Name, Type: a.Type, Description: a.Description}}})
	if err != nil {
		return "", err
	}
	if st.NewEntities > 0 {
		return fmt.Sprintf("Concept %q ajouté.", a.Name), nil
	}
	return fmt.Sprintf("Le concept %q existait déjà : mis à jour.", a.Name), nil
}

type MergeConceptsTool struct{ Store *ontology.Store }

func (t *MergeConceptsTool) Name() string { return MergeConceptsToolName }
func (t *MergeConceptsTool) Description() string {
	return "Fusionne deux concepts de ta base de connaissances (ontologie) qui désignent la même chose : toutes les relations et notes de \"drop\" sont reportées sur \"keep\", puis \"drop\" est supprimé. À utiliser pour les doublons (variantes de nom, traductions) au lieu de recréer les liens à la main. Un appel par paire ; vérifie le résultat avec query_ontology."
}
func (t *MergeConceptsTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"keep": {"type": "string", "description": "Concept à conserver (insensible à la casse)."},
			"drop": {"type": "string", "description": "Concept à absorber puis supprimer."}
		},
		"required": ["keep", "drop"],
		"additionalProperties": false
	}`)
}

func (t *MergeConceptsTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var a struct {
		Keep string `json:"keep"`
		Drop string `json:"drop"`
	}
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	if err := t.Store.MergeConcepts(ctx, a.Keep, a.Drop); err != nil {
		return "", err
	}
	return fmt.Sprintf("Concept %q fusionné dans %q.", a.Drop, a.Keep), nil
}
