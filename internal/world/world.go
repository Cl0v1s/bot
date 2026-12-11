// Package world tient le « monde » des commandes réalisées par le LLM : un
// petit programme Prolog (github.com/ichiban/prolog) dont les faits décrivent
// chaque appel d'outil (call_tool/2, call_arg/3) et son issue (success/3,
// error/3). Le harnais s'en sert pour reconnaître qu'un appel répète un appel
// déjà réalisé, avec les mêmes arguments et un résultat toujours valable, et
// l'expliquer au modèle au lieu de le ré-exécuter ; un appel qui modifie
// quelque chose périme (stale/1) les résultats qui partagent un argument avec
// lui.
package world

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/ichiban/prolog"
	"github.com/ichiban/prolog/engine"
)

//go:embed prelude.pl
var prelude string

// Scope : ce qu'un appel modifiant périme.
type Scope int

const (
	// ScopeNone : l'appel ne modifie rien.
	ScopeNone Scope = iota
	// ScopeArgs : périme les résultats qui partagent un argument avec lui.
	ScopeArgs
	// ScopeAll : périme tous les résultats (effet de bord imprévisible).
	ScopeAll
)

// Policy dit comment le monde traite un outil.
type Policy struct {
	// Dedupe : un appel identique à un appel déjà réalisé (et non périmé) est
	// expliqué au modèle plutôt que ré-exécuté.
	Dedupe bool
	// Mutates : ce que l'appel périme quand il réussit.
	Mutates Scope
	// Also : outils dont tous les résultats sont périmés quand il réussit
	// (ex. les notes périment query_ontology), en plus de Mutates.
	Also []string
	// Skip : l'appel n'est pas consigné (outils qui interrogent le monde
	// lui-même : ils fausseraient le diagnostic).
	Skip bool
}

// Call identifie un appel d'outil.
type Call struct {
	ID   int
	Tool string
	Args map[string]string // valeurs brutes, telles que reçues
}

type rec struct {
	id      int
	tool    string
	args    []string // nom=valeur, trié
	result  string
	err     string
	done    bool
	dupOf   int
	stale   bool
	staleBy int    // appel modifiant qui l'a périmé ; -1 : demande du modèle
	reason  string // raison donnée par le modèle (péremption demandée)
	hash    string // empreinte du résultat (succès)
	useless bool   // péremption demandée dont le ré-appel a donné le même résultat
	act     bool   // outil à effet (modifiant, shell, notes) : compte dans la preuve de travail
}

// Entry est une ligne du journal pour l'affichage (/world).
type Entry struct {
	ID      int
	Tool    string
	Args    []string
	Outcome string // "succès", "erreur", "en cours"
	Detail  string
	Stale   bool
	Reason  string // raison de la péremption demandée par le modèle
	Changed bool   // un chemin de l'appel a changé depuis (etag différent)
	DupOf   int
}

// maxCalls : nombre d'appels gardés dans le monde (var : réglable en test).
var maxCalls = 500

const (
	longValue  = 256
	maxReason  = 300
	maxPathLen = 1024
)

// World est l'état d'une conversation (ou d'un fil de mail). Sûr pour un
// usage concurrent.
type World struct {
	mu   sync.Mutex
	p    *prolog.Interpreter
	seq  int
	recs []*rec
	byID map[int]*rec
	// manual : numéro de séquence des péremptions demandées par le modèle
	// (limitation du débit).
	manual []int
	// lastHint : numéro du dernier appel qui a reçu l'astuce d'autodiagnostic.
	lastHint int
}

// hintStreak : nombre d'échecs ou de répétitions évitées d'affilée à partir
// duquel on rappelle au modèle qu'il peut s'autodiagnostiquer ; hintEvery :
// écart minimal (en appels) entre deux rappels.
const (
	hintStreak = 2
	hintEvery  = 6
)

// Hint retourne, quand les derniers appels (dont c) ont tous échoué ou été
// des répétitions évitées, un rappel que query_world permet de voir ce qui
// coince ; vide sinon, et au plus une fois tous les hintEvery appels.
func (w *World) Hint(c *Call) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.lastHint != 0 && c.ID-w.lastHint < hintEvery {
		return ""
	}
	streak := 0
	for i := len(w.recs) - 1; i >= 0; i-- {
		r := w.recs[i]
		if r.err == "" && r.dupOf == 0 {
			break
		}
		streak++
	}
	if streak < hintStreak {
		return ""
	}
	w.lastHint = c.ID
	return fmt.Sprintf("[Astuce : %d appels d'affilée en échec ou répétés. Avant de réessayer, interroge le journal avec query_world (view=schema pour les prédicats ; ex. « unresolved(Id), error(Id, T, R). ») pour comprendre ce qui coince.]", streak)
}

// New crée un monde vierge.
func New() *World {
	w := &World{byID: map[int]*rec{}}
	w.p = prolog.New(nil, nil)
	// Les valeurs Go passées en `?` doivent devenir des atomes.
	mustExec(w.p, `:- set_prolog_flag(double_quotes, atom).`)
	w.p.Register2(engine.NewAtom("lie"), func(_ *engine.VM, a, b engine.Term, k engine.Cont, env *engine.Env) *engine.Promise {
		x, ok1 := atomStr(env, a)
		y, ok2 := atomStr(env, b)
		if !ok1 || !ok2 || !Linked(x, y) {
			return engine.Bool(false)
		}
		return k(env)
	})
	w.p.Register1(engine.NewAtom("is_path"), func(_ *engine.VM, a engine.Term, k engine.Cont, env *engine.Env) *engine.Promise {
		x, ok := atomStr(env, a)
		if !ok || !isPath(x) {
			return engine.Bool(false)
		}
		return k(env)
	})
	w.p.Register2(engine.NewAtom("etag_now"), func(vm *engine.VM, a, b engine.Term, k engine.Cont, env *engine.Env) *engine.Promise {
		p, ok := atomStr(env, a)
		if !ok {
			return engine.Bool(false)
		}
		return engine.Unify(vm, b, engine.NewAtom(Etag(p)), k, env)
	})
	mustExec(w.p, prelude)
	return w
}

func mustExec(p *prolog.Interpreter, src string) {
	if err := p.Exec(src); err != nil {
		panic("world: " + err.Error())
	}
}

func atomStr(env *engine.Env, t engine.Term) (string, bool) {
	switch x := env.Resolve(t).(type) {
	case engine.Atom:
		return x.String(), true
	case engine.Integer:
		return strconv.FormatInt(int64(x), 10), true
	}
	return "", false
}

// run exécute un but pour son effet (w.mu tenu).
func (w *World) run(q string, args ...any) error {
	err := w.p.QuerySolution(q+".", args...).Err()
	if errors.Is(err, prolog.ErrNoSolutions) {
		return nil
	}
	return err
}

// ParseArgs décode les arguments JSON d'un tool_call en valeurs textuelles.
// Les arguments absents ou null n'apparaissent pas.
func ParseArgs(argsJSON string) map[string]string {
	out := map[string]string{}
	if strings.TrimSpace(argsJSON) == "" {
		return out
	}
	dec := json.NewDecoder(strings.NewReader(argsJSON))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return out
	}
	for k, v := range m {
		switch x := v.(type) {
		case nil:
		case string:
			out[k] = x
		case json.Number:
			out[k] = x.String()
		case bool:
			out[k] = strconv.FormatBool(x)
		default:
			if b, err := json.Marshal(x); err == nil {
				out[k] = string(b)
			}
		}
	}
	return out
}

// normValue donne la forme stockée d'une valeur d'argument : chemin
// canonique si elle en a l'allure, empreinte si elle est longue.
func normValue(v string) string {
	if strings.HasPrefix(v, "/") && len(v) < maxPathLen && !strings.ContainsAny(v, "\n\r") {
		return Canon(v)
	}
	if len(v) > longValue {
		h := sha256.Sum256([]byte(v))
		return "sha256:" + hex.EncodeToString(h[:8])
	}
	return v
}

// Begin ouvre un appel : numérotation et enregistrement de ses arguments
// (call_tool/2, call_arg/3).
func (w *World) Begin(tool, argsJSON string) *Call {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seq++
	c := &Call{ID: w.seq, Tool: tool, Args: ParseArgs(argsJSON)}
	r := &rec{id: c.ID, tool: tool}
	_ = w.run("assertz(call_tool(?,?))", c.ID, tool)
	for name, v := range c.Args {
		nv := normValue(v)
		_ = w.run("assertz(call_arg(?,?,?))", c.ID, name, nv)
		r.args = append(r.args, name+"="+shorten(nv, 120))
	}
	sort.Strings(r.args)
	w.recs = append(w.recs, r)
	w.byID[r.id] = r
	w.trim()
	return c
}

func shorten(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// trim oublie les appels les plus anciens au-delà de maxCalls.
func (w *World) trim() {
	for len(w.recs) > maxCalls {
		old := w.recs[0]
		w.recs = w.recs[1:]
		delete(w.byID, old.id)
		w.forget(old.id)
	}
}

func (w *World) forget(id int) {
	for _, q := range []string{
		"retractall(call_tool(?,_))", "retractall(call_arg(?,_,_))",
		"retractall(success(?,_,_))", "retractall(error(?,_,_))",
		"retractall(stale(?))", "retractall(stale_by(?,_))", "retractall(dup(?,_))", "retractall(dup(_,?))",
		"retractall(etag(?,_,_))", "retractall(invalidated(?,_))",
	} {
		_ = w.run(q, id)
	}
}

// Repeat dit si l'appel répète un appel déjà réalisé, aux mêmes arguments et
// au résultat encore valable. Si oui, retourne l'explication à donner au
// modèle et failed=true quand l'appel d'origine avait échoué (l'explication
// est alors à présenter comme une erreur). L'appel c n'est alors pas à
// exécuter ; il est consigné comme répétition (dup/2).
func (w *World) Repeat(c *Call) (explanation string, failed, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var sol struct{ Old int }
	if err := w.p.QuerySolution("repeat_of(?, Old).", c.ID).Scan(&sol); err != nil {
		return "", false, false
	}
	old := w.byID[sol.Old]
	if old == nil {
		return "", false, false
	}
	_ = w.run("assertz(dup(?,?))", c.ID, old.id)
	if r := w.byID[c.ID]; r != nil {
		r.dupOf, r.done = old.id, true
	}
	if old.err != "" {
		return fmt.Sprintf("appel identique déjà tenté (appel #%d) et en erreur : %s. Rien n'a changé depuis qui puisse modifier ce résultat : ne le rejoue pas à l'identique, corrige la cause ou change d'approche.", old.id, old.err), true, true
	}
	return fmt.Sprintf("[appel identique déjà réalisé (appel #%d) : résultat conservé, rien n'a été ré-exécuté ; rien de ce qu'il touche n'a changé depuis. Si tu attendais un autre résultat, change tes arguments.]\n%s", old.id, old.result), false, true
}

// Abort retire un appel interrompu avant son issue (il n'a rien appris).
func (w *World) Abort(c *Call) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.forget(c.ID)
	delete(w.byID, c.ID)
	for i, r := range w.recs {
		if r.id == c.ID {
			w.recs = append(w.recs[:i], w.recs[i+1:]...)
			break
		}
	}
}

// Done consigne l'issue d'un appel exécuté : success/3 ou error/3 ; sur
// succès d'un appel modifiant, périme les résultats concernés (stale/1).
func (w *World) Done(c *Call, pol Policy, result string, callErr error) (note string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	r := w.byID[c.ID]
	if r == nil {
		return ""
	}
	r.done = true
	r.act = pol.Mutates != ScopeNone || len(pol.Also) > 0
	if r.act {
		_ = w.run("assertz(acted(?))", c.ID)
		if pol.Mutates == ScopeNone {
			_ = w.run("assertz(opaque(?))", c.ID)
		}
	}
	if pol.Dedupe {
		// État des chemins en argument à la fin de l'appel : un changement
		// ultérieur (même hors du harnais) périmera ce résultat.
		for _, v := range c.Args {
			if nv := normValue(v); isPath(nv) {
				_ = w.run("assertz(etag(?,?,?))", c.ID, nv, Etag(nv))
			}
		}
	}
	if callErr != nil {
		r.err = shorten(callErr.Error(), maxReason)
		_ = w.run("assertz(error(?,?,?))", c.ID, c.Tool, r.err)
		return ""
	}
	r.result = result
	h := sha256.Sum256([]byte(result))
	r.hash = hex.EncodeToString(h[:])
	note = w.checkUseless(r)
	_ = w.run("assertz(success(?,?,?))", c.ID, c.Tool, "r:"+hex.EncodeToString(h[:6]))
	if pol.Mutates != ScopeNone || len(pol.Also) > 0 {
		w.invalidate(c, pol)
	}
	return note
}

// checkUseless : si l'appel r refait un appel dont le modèle avait demandé la
// péremption et donne exactement le même résultat, la péremption était inutile
// : on le consigne et on retourne une note pour le modèle.
func (w *World) checkUseless(r *rec) string {
	for _, o := range w.recs {
		if o.id >= r.id || !o.stale || o.staleBy >= 0 || o.reason == "" || o.useless || o.tool != r.tool || o.hash != r.hash || strings.Join(o.args, "\x00") != strings.Join(r.args, "\x00") {
			continue
		}
		o.useless = true
		return fmt.Sprintf("[note du harnais : tu avais fait périmer l'appel #%d (%q) mais ce ré-appel donne exactement le même résultat : la péremption était inutile, fie-toi au résultat.]", o.id, o.reason)
	}
	return ""
}

// ids retourne les valeurs de la variable R pour chaque solution du but.
func (w *World) ids(q string, args ...any) []int {
	sols, err := w.p.Query(q, args...)
	if err != nil {
		return nil
	}
	defer sols.Close()
	var out []int
	for sols.Next() {
		var s struct{ R int }
		if sols.Scan(&s) == nil {
			out = append(out, s.R)
		}
	}
	return out
}

func (w *World) invalidate(c *Call, pol Policy) {
	todo := map[int]bool{}
	switch pol.Mutates {
	case ScopeArgs:
		for _, id := range w.ids("touched(?, R).", c.ID) {
			todo[id] = true
		}
	case ScopeAll:
		for _, id := range w.ids("outcome(R), R \\== ?, \\+ stale(R).", c.ID) {
			todo[id] = true
		}
	}
	for _, tool := range pol.Also {
		for _, id := range w.ids("call_tool(R, ?), R \\== ?, outcome(R), \\+ stale(R).", tool, c.ID) {
			todo[id] = true
		}
	}
	for id := range todo {
		w.markStale(id, c.ID)
	}
}

// markStale périme le résultat de l'appel id, périmé par l'appel by (-1 :
// demande explicite du modèle).
func (w *World) markStale(id, by int) {
	r := w.byID[id]
	if r == nil || r.stale {
		return
	}
	r.stale, r.staleBy = true, by
	_ = w.run("assertz(stale(?))", id)
	if by < 0 {
		_ = w.run("assertz(stale_by(?,manuel))", id)
	} else {
		_ = w.run("assertz(stale_by(?,?))", id, by)
	}
}

// Journal retourne les n derniers appels (tous si n <= 0), du plus ancien au
// plus récent.
func (w *World) Journal(n int) []Entry {
	w.mu.Lock()
	defer w.mu.Unlock()
	recs := w.recs
	if n > 0 && len(recs) > n {
		recs = recs[len(recs)-n:]
	}
	out := make([]Entry, len(recs))
	for i, r := range recs {
		e := Entry{ID: r.id, Tool: r.tool, Args: r.args, Stale: r.stale, Reason: r.reason, DupOf: r.dupOf, Outcome: "en cours"}
		if !r.stale && r.done && r.dupOf == 0 {
			if ok, _ := w.holdsLocked("changed(" + strconv.Itoa(r.id) + ")"); ok {
				e.Changed = true
			}
		}
		switch {
		case r.dupOf > 0:
			e.Outcome = "répétition"
		case r.err != "":
			e.Outcome, e.Detail = "erreur", r.err
		case r.done:
			e.Outcome, e.Detail = "succès", shorten(strings.ReplaceAll(r.result, "\n", " ⏎ "), 80)
		}
		out[i] = e
	}
	return out
}

// Holds exécute un but Prolog sur le monde (raisonnement du harnais ; les
// prédicats sont ceux du prélude).
func (w *World) Holds(goal string) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.holdsLocked(goal)
}

func (w *World) holdsLocked(goal string) (bool, error) {
	err := w.p.QuerySolution(strings.TrimRight(goal, ". ") + ".").Err()
	if err == nil {
		return true, nil
	}
	if errors.Is(err, prolog.ErrNoSolutions) {
		return false, nil
	}
	return false, err
}

// ---- contexte -------------------------------------------------------------

type ctxKey struct{}

// WithWorld attache un monde au contexte d'un appel d'agent.
func WithWorld(ctx context.Context, w *World) context.Context {
	return context.WithValue(ctx, ctxKey{}, w)
}

// From retourne le monde du contexte, ou nil.
func From(ctx context.Context) *World {
	w, _ := ctx.Value(ctxKey{}).(*World)
	return w
}
