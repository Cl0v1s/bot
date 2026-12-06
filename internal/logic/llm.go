package logic

import (
	_ "embed"

	"github.com/ichiban/prolog/engine"
)

//go:embed ext_llm.pl
var extLLMSrc string

// AskFunc répond à « l'entité (forme canonique : nom ou type:nom) est-elle dans
// l'état state ? » : true, false ou unknown (avec une justification courte).
// Typiquement un sous-agent LLM qui peut appeler des outils.
type AskFunc func(entity, state string) (Value, string)

// WithAsker configure le demandeur du provider « LLM » (ext_llm.pl). Sans lui,
// les faits qu'aucune autre extension ne mesure restent inconnus.
func WithAsker(fn AskFunc) Option { return func(e *Engine) { e.asker = fn } }

// registerLLM branche llm_probe/3 : llm_probe(+Entité, +État, -Valeur).
// Échoue si aucun demandeur n'est configuré ou si les termes sont mal formés.
func (e *Engine) registerLLM() {
	e.p.Register3(engine.NewAtom("llm_probe"), func(vm *engine.VM, ent, state, val engine.Term, k engine.Cont, env *engine.Env) *engine.Promise {
		if e.asker == nil {
			return engine.Bool(false)
		}
		name, ok1 := termEntity(env, ent)
		st, ok2 := env.Resolve(state).(engine.Atom)
		if !ok1 || !ok2 {
			return engine.Bool(false)
		}
		// Une même opération (Check, plan...) évalue souvent plusieurs fois la
		// même condition : on ne demande qu'une fois par opération (la
		// mémoire est remise à zéro en fin d'opération, voir endOp).
		key := name + "\x00" + st.String()
		v, seen := e.askMemo[key]
		if !seen {
			v, _ = e.asker(name, st.String())
			switch v {
			case True, False, Unknown:
			default:
				v = Unknown
			}
			if e.askMemo == nil {
				e.askMemo = map[string]Value{}
			}
			e.askMemo[key] = v
		}
		return engine.Unify(vm, val, engine.NewAtom(string(v)), k, env)
	})
}

// termEntity lit une entité Prolog (atome ou type(Nom)) sous forme canonique.
func termEntity(env *engine.Env, t engine.Term) (string, bool) {
	switch v := env.Resolve(t).(type) {
	case engine.Atom:
		return v.String(), true
	case engine.Compound:
		if v.Arity() == 1 {
			if a, ok := env.Resolve(v.Arg(0)).(engine.Atom); ok {
				return v.Functor().String() + ":" + a.String(), true
			}
		}
	}
	return "", false
}

// CanDo : can_do/1 de rules.pl — l'action est déclarée et tous ses prérequis
// sont vrais (les inconnus sont d'abord mesurés ou demandés par les providers).
func (e *Engine) CanDo(action string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.emit()
	return e.qs(`can_do(?).`, Norm(action)).Err() == nil
}

// ClearRules retire toutes les règles (requires, causes, fact_provider) : pour
// remplacer un plan. Les faits status/not_status sont conservés (connaissance
// du monde).
func (e *Engine) ClearRules() {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.emit()
	_ = e.goal(`retractall(requires(_, _)), retractall(causes(_, _)), retractall(fact_provider(_, _)).`)
}

// Forget oublie un fait (retour à « inconnu »).
func (e *Engine) Forget(id, state string) error { return e.SetStatus(id, state, Unknown) }
