package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"bot/internal/world"
)

// PolicyOf dit comment le monde du harnais (voir package world) traite un
// outil : s'il dédoublonne ses appels identiques, et ce qu'un appel réussi
// périme (résultats d'autres appels qui partagent un argument avec lui).
//
//   - Outils de lecture (read_file, list_dir, search_files, math,
//     query_ontology) : dédoublonnés, ne périment rien.
//   - Outils modifiant des fichiers ou des droits (create_file, edit_file,
//     edit_json, request_directory_access) : dédoublonnés aussi (un append
//     rejoué dupliquerait le texte), périment les résultats aux arguments
//     communs (même valeur, ou chemin parent/enfant).
//   - Outils de l'ontologie (notes, concepts, relations) : idem, et périment
//     en plus tous les résultats de query_ontology.
//   - run_shell et run_claude : jamais dédoublonnés (non idempotents, échecs
//     parfois passagers). Les fichiers qu'ils modifient sont détectés par leur
//     etag (voir world.Etag) ; seuls les résultats de search_files, qui
//     dépendent d'une arborescence entière, sont périmés d'office.
//   - query_world et invalidate_calls : jamais consignés (Skip).
//   - browser_fetch et outils MCP : jamais dédoublonnés (l'extérieur change)
//     et ne périment rien (effets inconnus, pas de chemin partagé).
func PolicyOf(name string) world.Policy {
	switch name {
	case "read_file", "list_dir", "search_files", "math", QueryOntologyToolName:
		return world.Policy{Dedupe: true}
	case "create_file", "edit_file", "edit_json", "request_directory_access":
		return world.Policy{Dedupe: true, Mutates: world.ScopeArgs}
	case AddNoteToolName, AddConceptToolName, UpdateConceptToolName, DeleteConceptToolName, MergeConceptsToolName,
		UpdateRelationToolName, DeleteRelationToolName, ConfirmRelationToolName, InfirmRelationToolName:
		return world.Policy{Dedupe: true, Mutates: world.ScopeArgs, Also: []string{QueryOntologyToolName}}
	case "run_shell", "run_claude":
		return world.Policy{Also: []string{"search_files"}}
	case "browser_fetch":
		return world.Policy{}
	case QueryWorldToolName, InvalidateCallsToolName:
		return world.Policy{Skip: true}
	}
	if strings.HasPrefix(name, "mcp_") {
		return world.Policy{}
	}
	return world.Policy{}
}

// callWithWorld exécute l'outil sous le regard du monde : un appel identique
// à un appel déjà réalisé (arguments égaux, résultat non périmé) n'est pas
// ré-exécuté, le modèle reçoit l'explication et le résultat conservé ; sinon
// l'issue (succès ou erreur) est consignée.
func callWithWorld(ctx context.Context, w *world.World, t Tool, name, argsJSON string) (string, error) {
	pol := PolicyOf(name)
	if pol.Skip {
		return callRecovering(ctx, t, name, argsJSON)
	}
	call := w.Begin(name, argsJSON)
	if pol.Dedupe {
		if msg, failed, ok := w.Repeat(call); ok {
			if h := w.Hint(call); h != "" {
				msg += "\n" + h
			}
			if failed {
				return "", errors.New(msg)
			}
			return msg, nil
		}
	}
	result, err := callRecovering(ctx, t, name, argsJSON)
	if err != nil && ctx.Err() != nil {
		w.Abort(call) // interruption : l'appel n'a rien appris
		return result, err
	}
	if note := w.Done(call, pol, result, err); note != "" && err == nil {
		result += "\n" + note
	}
	if err != nil {
		if h := w.Hint(call); h != "" {
			err = fmt.Errorf("%w\n%s", err, h)
		}
	}
	return result, err
}

// callRecovering appelle l'outil en transformant un panic en erreur, pour que
// le monde puisse consigner l'échec.
func callRecovering(ctx context.Context, t Tool, name, argsJSON string) (result string, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			result, err = "", fmt.Errorf("panic dans l'outil %q: %v", name, rec)
		}
	}()
	return t.Call(ctx, argsJSON)
}
