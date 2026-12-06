// Package logic : moteur Prolog (ichiban/prolog, Go pur) qui valide les
// actions avant exécution. Le monde est une base de faits dynamique
// (status/2) que le LLM enrichit ; les règles requires/2 et causes/2
// décrivent les actions ; Prolog calcule ce qui est possible, ce qui manque
// et le plan multi-étapes (voir rules.pl).
//
// Trois valeurs pour un fait : vrai (status), faux (not_status, état connu
// négatif) ou inconnu (pas encore vérifié) — jamais de « faux par défaut ».
package logic

import (
	_ "embed"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/ichiban/prolog"
)

//go:embed rules.pl
var rulesSrc string

// prelude est ajouté en tête de CHAQUE texte Prolog chargé (extensions). Sans lui, ichiban rend statiques les prédicats définis
// par un chargement (assertz impossible ensuite : permission_error
// static_procedure) et un second chargement REMPLACE leurs clauses au lieu de
// s'y ajouter. dynamic + multifile dans le même texte règle les deux.
const prelude = `:- dynamic(status/2).  :- multifile(status/2).
:- dynamic(not_status/2).  :- multifile(not_status/2).
:- dynamic(requires/2).  :- multifile(requires/2).
:- dynamic(causes/2).  :- multifile(causes/2).
:- dynamic(fact_provider/2).  :- multifile(fact_provider/2).
:- dynamic(provider/3).  :- multifile(provider/3).
:- dynamic(reveal_gate/2).  :- multifile(reveal_gate/2).
`

// load charge un texte Prolog (clauses : les extensions) en préservant le
// caractère dynamique et additif des prédicats de la base.
func (e *Engine) load(src string) error { return e.p.Exec(prelude + src) }

// Extensions : fichiers .pl chargés après le noyau (rules.pl), qui s'y
// branchent par ses points d'extension. register fournit leurs prédicats
// natifs Go.
type extension struct {
	name     string
	src      string
	register func(*Engine)
}

//go:embed ext_fs.pl
var extFSSrc string

var extensions = []extension{
	{name: "fs", src: extFSSrc, register: (*Engine).registerFS},
	// Après fs : les états mesurés sur le disque passent avant le repli LLM.
	{name: "llm", src: extLLMSrc, register: (*Engine).registerLLM},
}

// Value : valeur d'une condition.
type Value string

const (
	True    Value = "true"
	False   Value = "false"
	Unknown Value = "unknown"
)

// Cond : condition « Id est (ou n'est pas, si Neg) dans l'état State ».
type Cond struct {
	Neg       bool
	ID        string
	State     string
	Value     Value
	Providers []string // indices de vérification (fact_provider), si inconnue
}

func (c Cond) String() string {
	disp := c.ID
	if i := strings.Index(c.ID, ":"); i > 0 && entityTypes[c.ID[:i]] {
		disp = c.ID[:i] + "(" + c.ID[i+1:] + ")"
	}
	s := fmt.Sprintf("status(%s, %s)", disp, c.State)
	if c.Neg {
		s = "not " + s
	}
	return s
}

// Step : étape d'un plan. Kind = "do" (Action), "verify" ou "blocked" (Cond).
type Step struct {
	Kind   string
	Action string
	Cond   Cond
}

// Report : diagnostic d'une action.
type Report struct {
	Action   string
	Known    bool
	Possible bool
	Requires []Cond // tous les prérequis directs, avec leur valeur
	Causes   []Cond
	Plan     []Step // étapes préalables à l'action (vide si possible)
}

// Engine est la base de faits + règles. Sûr pour un usage concurrent.
type Engine struct {
	mu       sync.Mutex
	p        *prolog.Interpreter
	asker    AskFunc          // provider « LLM » : voir llm.go
	hold     int              // >0 : notifications de l'observateur suspendues (Quietly)
	askMemo  map[string]Value // réponses de asker pendant l\'opération en cours
	observer func([]string)   // voir trace.go
	prev     map[string]bool
	fs       fsProbe // providers natifs (fs_probe/3) : voir fsprobe.go
}

// New crée un moteur. Tout est en mémoire : règles et faits vivent le temps du
// processus (aucune persistance : un état ou une règle périmés seraient pires
// qu'une base vide).
func New(opts ...Option) (*Engine, error) {
	p := prolog.New(nil, nil)
	// Les string Go passés via « ? » deviennent des listes de codes par
	// défaut : avec double_quotes=atom ce sont de vrais atomes, qui
	// s'unifient avec ceux d'un fichier chargé.
	if err := p.Exec(`:- set_prolog_flag(double_quotes, atom).`); err != nil {
		return nil, fmt.Errorf("logic: flag: %w", err)
	}
	if err := p.Exec(rulesSrc); err != nil {
		return nil, fmt.Errorf("logic: règles: %w", err)
	}
	e := &Engine{p: p}
	for _, o := range opts {
		o(e)
	}
	for _, x := range extensions {
		x.register(e)
		if err := e.load(x.src); err != nil {
			return nil, fmt.Errorf("logic: extension %s: %w", x.name, err)
		}
	}
	return e, nil
}

// Norm normalise un identifiant : minuscules, espaces → « _ ».
func Norm(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(s))), "_")
}

func validName(s string) error {
	if s == "" {
		return fmt.Errorf("identifiant vide")
	}
	if len(s) > 120 {
		return fmt.Errorf("identifiant trop long (120 max) : %.30q…", s)
	}
	return nil
}

// quote : atome Prolog entre apostrophes (affichage des clauses, trace.go).
func quote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`)
	return "'" + r.Replace(s) + "'"
}

// condTerm : condition status(Entité, État) ; ent = en.tmpl().
func condTerm(neg bool, ent string) string {
	t := "status(" + ent + ", ?)"
	if neg {
		return "not(" + t + ")"
	}
	return t
}

// SetStatus enregistre un fait. v = True : status(id,state) ; False :
// not_status(id,state) (l'état est connu négatif) ; Unknown : oublie ce qu'on
// savait (retour à « pas vérifié »). Un fait remplace son contraire.
func (e *Engine) SetStatus(id, state string, v Value) error {
	en, err := parseEntity(id)
	if err != nil {
		return err
	}
	state = Norm(state)
	if err := validName(state); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.emit()
	t := en.tmpl()
	if err := e.goal(`retractall(status(`+t+`, ?)), retractall(not_status(`+t+`, ?)).`, en.name, state, en.name, state); err != nil {
		return err
	}
	switch v {
	case True:
		return e.goal(`assertz(status(`+t+`, ?)).`, en.name, state)
	case False:
		return e.goal(`assertz(not_status(`+t+`, ?)).`, en.name, state)
	case Unknown:
		return nil
	}
	return fmt.Errorf("valeur inconnue %q (true, false ou unknown)", v)
}

// AddRule ajoute (sans doublon) requires/causes : action, condition
// (id,state,neg).
func (e *Engine) AddRule(kind, action, id, state string, neg bool) (added bool, err error) {
	if kind != "requires" && kind != "causes" {
		return false, fmt.Errorf("kind %q invalide (requires ou causes)", kind)
	}
	en, err := parseEntity(id)
	if err != nil {
		return false, err
	}
	action, state = Norm(action), Norm(state)
	for _, s := range []string{action, state} {
		if err := validName(s); err != nil {
			return false, err
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.emit()
	t := condTerm(neg, en.tmpl())
	sol := e.qs(kind+`(?, `+t+`).`, action, en.name, state)
	if sol.Err() == nil {
		return false, nil // déjà présent
	}
	if err := e.goal(`assertz(`+kind+`(?, `+t+`)).`, action, en.name, state); err != nil {
		return false, err
	}
	return true, nil
}

// AddProvider ajoute (sans doublon) un fact_provider : indice pour vérifier
// l'état de id.
func (e *Engine) AddProvider(id, hint string) (added bool, err error) {
	en, err := parseEntity(id)
	if err != nil {
		return false, err
	}
	hint = strings.TrimSpace(hint)
	if hint == "" || len(hint) > 300 {
		return false, fmt.Errorf("indice vide ou trop long (300 max)")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.emit()
	if e.qs(`fact_provider(`+en.tmpl()+`, ?).`, en.name, hint).Err() == nil {
		return false, nil
	}
	if err := e.goal(`assertz(fact_provider(`+en.tmpl()+`, ?)).`, en.name, hint); err != nil {
		return false, err
	}
	return true, nil
}

type ruleRow struct {
	action, state string
	ent           entity
	neg           bool
}

type providerRow struct {
	ent  entity
	hint string
}

// ruleRows : toutes les règles de kind (verrou pris).
func (e *Engine) ruleRows(kind string) []ruleRow {
	var out []ruleRow
	sols, err := e.q(`findall(A-C, ` + kind + `(A, C), L), member(A-C, L), cond_parts(C, Neg, T, I, S).`)
	if err != nil {
		return nil
	}
	defer sols.Close()
	for sols.Next() {
		var m struct {
			A, T, I, S, Neg string
		}
		if sols.Scan(&m) == nil {
			out = append(out, ruleRow{action: m.A, state: m.S, ent: entityFrom(m.T, m.I), neg: m.Neg == "true"})
		}
	}
	return out
}

func (e *Engine) providerRows() []providerRow {
	var out []providerRow
	sols, err := e.q(`fact_provider(E, H), entity_parts(E, T, I).`)
	if err != nil {
		return nil
	}
	defer sols.Close()
	for sols.Next() {
		var m struct{ T, I, H string }
		if sols.Scan(&m) == nil {
			out = append(out, providerRow{entityFrom(m.T, m.I), m.H})
		}
	}
	return out
}

func (e *Engine) providersFor(canon string) []string {
	en, perr := parseEntity(canon)
	if perr != nil {
		return nil
	}
	var out []string
	sols, err := e.q(`fact_provider(`+en.tmpl()+`, H).`, en.name)
	if err != nil {
		return nil
	}
	defer sols.Close()
	for sols.Next() {
		var m struct{ H string }
		if sols.Scan(&m) == nil {
			out = append(out, m.H)
		}
	}
	return out
}

// condsOf : conditions d'une action pour kind (requires/causes), avec valeur.
func (e *Engine) condsOf(kind, action string) []Cond {
	var out []Cond
	// Les prérequis sont évalués (donc mesurés par les providers). Les effets
	// (causes) NE le sont PAS : les afficher ne doit rien mesurer ni lire sur
	// le disque.
	eval := "cond_value(C, V), "
	if kind == "causes" {
		eval = ""
	}
	sols, err := e.q(`findall(C, `+kind+`(?, C), L), member(C, L), `+eval+`cond_parts(C, Neg, T, I, S).`, action)
	if err != nil {
		return nil
	}
	defer sols.Close()
	for sols.Next() {
		var m struct{ V, Neg, T, I, S string }
		if sols.Scan(&m) == nil {
			c := Cond{Neg: m.Neg == "true", ID: entityFrom(m.T, m.I).canon(), State: m.S, Value: Value(m.V)}
			if c.Value == Unknown {
				c.Providers = e.providersFor(c.ID)
			}
			out = append(out, c)
		}
	}
	return out
}

// toSteps lit le plan unifié dans la variable Steps de la requête q.
func (e *Engine) planSteps(planQuery string, args ...any) []Step {
	var out []Step
	for n := 1; n < 200; n++ {
		var m struct{ K, T, I, S, Neg, A, V string }
		q := fmt.Sprintf(`%s, step_row(Steps, %d, K, Arg), ( K == do -> A = Arg, T = '', I = '', S = '', Neg = false, V = '' ; cond_value(Arg, V), cond_parts(Arg, Neg, T, I, S), A = '' ).`, planQuery, n)
		sol := e.qs(q, args...)
		if sol.Err() != nil || sol.Scan(&m) != nil {
			break
		}
		st := Step{Kind: m.K, Action: m.A, Cond: Cond{Neg: m.Neg == "true", ID: entityFrom(m.T, m.I).canon(), State: m.S, Value: Value(m.V)}}
		if st.Kind == "verify" {
			st.Cond.Providers = e.providersFor(st.Cond.ID)
		}
		out = append(out, st)
	}
	return out
}

// Check diagnostique une action : prérequis et leur valeur, effets, possible
// ou non, et plan des étapes préalables.
func (e *Engine) Check(action string) Report {
	action = Norm(action)
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.emit()
	r := Report{Action: action}
	r.Requires = e.condsOf("requires", action)
	r.Causes = e.condsOf("causes", action)
	r.Known = len(r.Requires) > 0 || len(r.Causes) > 0
	if !r.Known {
		return r
	}
	r.Possible = true
	for _, c := range r.Requires {
		if c.Value != True {
			r.Possible = false
		}
	}
	if !r.Possible {
		r.Plan = e.planSteps(`plan_for_action(?, Steps)`, action)
	}
	return r
}

// PlanGoal : plan pour atteindre « id est dans l'état state ».
func (e *Engine) PlanGoal(id, state string, neg bool) (Cond, []Step, error) {
	en, err := parseEntity(id)
	if err != nil {
		return Cond{}, nil, err
	}
	state = Norm(state)
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.emit()
	t := condTerm(neg, en.tmpl())
	goal := Cond{Neg: neg, ID: en.canon(), State: state, Value: Unknown}
	var m struct{ V string }
	if e.qs(`cond_value(`+t+`, V).`, en.name, state).Scan(&m) == nil {
		goal.Value = Value(m.V)
	}
	return goal, e.planSteps(`plan_for_goal(`+t+`, Steps)`, en.name, state), nil
}

// Actions sépare les actions déclarées en possibles (tous prérequis vrais)
// et bloquées (avec ce qui manque). Les bloquées ne doivent PAS être
// présentées comme réalisables.
func (e *Engine) Actions() (possible []string, blocked map[string][]Cond) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.emit()
	blocked = map[string][]Cond{}
	var all []string
	sols, err := e.q(`known_actions(As), member(A, As).`)
	if err != nil {
		return nil, blocked
	}
	for sols.Next() {
		var m struct{ A string }
		if sols.Scan(&m) == nil {
			all = append(all, m.A)
		}
	}
	sols.Close()
	sort.Strings(all)
	for _, a := range all {
		var missing []Cond
		for _, c := range e.condsOf("requires", a) {
			if c.Value != True {
				missing = append(missing, c)
			}
		}
		if len(missing) == 0 {
			possible = append(possible, a)
		} else {
			blocked[a] = missing
		}
	}
	return possible, blocked
}

// goal exécute un but (assertz, retractall...) : Exec ne convient pas, il
// charge son texte comme un programme (clauses) au lieu de l'exécuter.
func (e *Engine) goal(q string, args ...any) error {
	return e.qs(q, args...).Err()
}

func (e *Engine) qs(q string, args ...any) *prolog.Solution {
	return e.p.QuerySolution(q, args...)
}

func (e *Engine) q(q string, args ...any) (*prolog.Solutions, error) {
	return e.p.Query(q, args...)
}
