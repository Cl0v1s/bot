package agent

import "context"

// ToolGate contrôle les appels d'outils d'une boucle Run : filtre structurel
// imposé par le harnais (voir internal/plan), pas une consigne au modèle.
// Transmis par le contexte (WithToolGate), comme les skills (WithSkills).
type ToolGate interface {
	// Before est appelée avant chaque appel d'outil. "" = autorisé ; sinon le
	// texte est renvoyé au modèle À LA PLACE du résultat, et l'outil n'est
	// pas exécuté.
	Before(ctx context.Context, tool, argsJSON string) string
	// After est appelée après un appel autorisé et exécuté, avec son résultat
	// brut et son erreur éventuelle. Retourne une note ajoutée au résultat
	// (sauf en cas d'erreur) ; "" = rien.
	After(ctx context.Context, tool, argsJSON, result string, callErr error) string
}

type toolGateKey struct{}

// WithToolGate transmet g à Run (et à toute boucle lancée avec ce contexte).
func WithToolGate(ctx context.Context, g ToolGate) context.Context {
	return context.WithValue(ctx, toolGateKey{}, g)
}

// WithoutToolGate retire le filtre du contexte : pour les sous-boucles lancées
// par un outil (ex : vérification d'un fait), qui ne doivent pas être jugées
// ni comptées comme des étapes du plan actif.
func WithoutToolGate(ctx context.Context) context.Context {
	return context.WithValue(ctx, toolGateKey{}, nil)
}

func toolGateFromContext(ctx context.Context) ToolGate {
	g, _ := ctx.Value(toolGateKey{}).(ToolGate)
	return g
}

// refusedError : appel d'outil refusé par le ToolGate (jamais exécuté).
type refusedError struct{ msg string }

func (e *refusedError) Error() string { return e.msg }

// ShellCallFailed : un résultat/erreur de run_shell correspond-il à un échec ?
// Exposé pour les ToolGate qui n'enregistrent les effets d'une étape qu'en cas
// de succès.
func ShellCallFailed(result string, err error) bool { return shellCallFailed(result, err) }
