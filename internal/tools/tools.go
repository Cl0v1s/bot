// Package tools fournit des tools (function calling) exécutables localement
// et exposables au LLM : shell, lecture/écriture de fichiers, requête HTTP.
//
// Les arguments de chaque appel arrivent du LLM sous forme d'une chaîne JSON
// (le champ "arguments" d'un tool_call). Ils sont systématiquement décodés
// via encoding/json dans une struct typée, jamais par découpage de chaîne :
// cela gère nativement guillemets doubles, apostrophes, échappements et
// unicode sans code de parsing fragile.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"bot/internal/llm"
)

// Tool est un outil exécutable localement et exposable au LLM.
type Tool interface {
	Name() string
	Description() string
	// ParametersSchema retourne le JSON Schema (objet) décrivant les
	// arguments attendus, tel qu'exigé par l'API "function tools".
	ParametersSchema() json.RawMessage
	// Call exécute l'outil avec les arguments bruts (JSON sérialisé en
	// chaîne, exactement comme fourni par le LLM) et retourne un texte à
	// renvoyer au modèle.
	Call(ctx context.Context, argsJSON string) (string, error)
}

// ResultDisplayer : outil dont le résultat est trop verbeux pour l'affichage
// console (ex : texte complet d'une skill) — DisplayResult rend une version
// courte, affichée à la place ; le modèle reçoit toujours le résultat complet.
type ResultDisplayer interface {
	DisplayResult(argsJSON, result string) string
}

// Registry regroupe les tools disponibles pour un appel de conversation donné.
type Registry struct {
	tools map[string]Tool
	order []string
}

func NewRegistry(tools ...Tool) *Registry {
	r := &Registry{tools: make(map[string]Tool, len(tools))}
	for _, t := range tools {
		r.tools[t.Name()] = t
		r.order = append(r.order, t.Name())
	}
	return r
}

// DisplayResult : texte à afficher pour le résultat de l'outil name (result
// tel quel si l'outil n'implémente pas ResultDisplayer).
func (r *Registry) DisplayResult(name, argsJSON, result string) string {
	if r == nil {
		return result
	}
	if d, ok := r.tools[name].(ResultDisplayer); ok {
		return d.DisplayResult(argsJSON, result)
	}
	return result
}

func (r *Registry) Empty() bool {
	return r == nil || len(r.tools) == 0
}

// Has indique si un outil de ce nom est enregistré.
func (r *Registry) Has(name string) bool {
	if r == nil {
		return false
	}
	_, ok := r.tools[name]
	return ok
}

// Specs retourne les descriptions des tools au format attendu par l'API
// (champ "tools" de la requête chat completions).
func (r *Registry) Specs() []llm.Tool {
	if r.Empty() {
		return nil
	}
	specs := make([]llm.Tool, 0, len(r.order))
	for _, name := range r.order {
		t := r.tools[name]
		specs = append(specs, llm.Tool{
			Type: "function",
			Function: llm.ToolFunction{
				Name:        t.Name(),
				Description: t.Description(),
				Parameters:  t.ParametersSchema(),
			},
		})
	}
	return specs
}

// Call exécute l'outil nommé name avec les arguments JSON bruts.
func (r *Registry) Call(ctx context.Context, name, argsJSON string) (result string, err error) {
	// Un panic dans un outil ne doit pas tuer tout le programme (ni laisser le
	// terminal en mode brut) : il devient une erreur d'outil, que le modèle voit.
	defer func() {
		if rec := recover(); rec != nil {
			result, err = "", fmt.Errorf("panic in tool %q: %v", name, rec)
		}
	}()
	if r == nil {
		return "", fmt.Errorf("unknown tool %q (no tool registered)", name)
	}
	t, ok := r.tools[name]
	if !ok {
		return "", fmt.Errorf("unknown tool %q", name)
	}
	return t.Call(ctx, argsJSON)
}

// decodeArgs décode strictement les arguments JSON d'un tool_call dans dst.
// L'utilisation systématique de encoding/json garantit que guillemets,
// apostrophes et caractères échappés dans les valeurs (chemins, contenus,
// commandes...) sont interprétés correctement, quels que soient les
// caractères qu'ils contiennent.
func decodeArgs(argsJSON string, dst any) error {
	if argsJSON == "" {
		argsJSON = "{}"
	}
	dec := json.NewDecoder(strings.NewReader(argsJSON))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

// requireAbsolutePath retourne une erreur si path n'est pas un chemin
// absolu. Les tools fichiers (read_file, write_file, list_dir,
// request_directory_access) n'acceptent jamais de chemin relatif : un
// chemin relatif serait résolu contre le répertoire de travail du
// processus, qui n'est ni garanti ni connu du modèle, source d'ambiguïté et
// d'erreurs (ex: accès au mauvais fichier) plutôt que d'un simple refus
// explicite.
func requireAbsolutePath(paramName, path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("invalid parameter %q: %q is not an absolute path (relative paths are not accepted)", paramName, path)
	}
	return nil
}

// cleanModelPath normalise un chemin produit par un modèle : retire les
// guillemets/apostrophes englobants et les espaces de bord, et déséchappe les
// "\ " façon shell (Mon\ fichier.txt) — mais seulement si le chemin littéral
// n'existe pas, pour ne jamais déformer un vrai nom contenant un antislash.
func cleanModelPath(p string) string {
	p = strings.TrimSpace(p)
	if len(p) >= 2 {
		if q := p[0]; (q == '"' || q == '\'') && p[len(p)-1] == q {
			p = strings.TrimSpace(p[1 : len(p)-1])
		}
	}
	if strings.Contains(p, `\ `) {
		if _, err := os.Lstat(p); err != nil {
			p = strings.ReplaceAll(p, `\ `, " ")
		}
	}
	return p
}
