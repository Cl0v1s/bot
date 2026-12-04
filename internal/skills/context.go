package skills

import "context"

type ctxKey struct{}

// WithContext attache la liste des skills déclarées à ctx, pour les outils
// (load_skill) et la boucle d'agent, qui n'ont pas d'autre moyen de la
// recevoir.
func WithContext(ctx context.Context, list []Skill) context.Context {
	if len(list) == 0 {
		return ctx
	}
	return context.WithValue(ctx, ctxKey{}, list)
}

// FromContext retourne les skills attachées par WithContext.
func FromContext(ctx context.Context) []Skill {
	l, _ := ctx.Value(ctxKey{}).([]Skill)
	return l
}
