package world

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ichiban/prolog/engine"
)

// Schema décrit les faits et prédicats interrogeables (pour le modèle).
const Schema = `Faits (un par appel d'outil) :
  call_tool(Id, Outil)          appel numéro Id
  call_arg(Id, Nom, Valeur)     argument de l'appel (chemins canoniques ; empreinte si valeur longue)
  success(Id, Outil, Ref)       l'appel a réussi
  error(Id, Outil, Raison)      l'appel a échoué
  stale(Id)                     résultat périmé ; stale_by(Id, M) : par l'appel modifiant M (ou manuel)
  invalidated(Id, Raison)       péremption demandée par le modèle (invalidate_calls), avec sa raison
  dup(Id, Ancien)               Id répétait l'appel Ancien (non ré-exécuté)
  etag(Id, Chemin, Etag)        état du chemin à la fin de l'appel
Règles :
  outcome(Id)                   l'appel a une issue (succès ou erreur)
  same_args(A, B)               mêmes arguments
  commun(A, B)                  au moins un argument en commun (valeur égale, ou chemin parent/enfant)
  changed(Id)                   un chemin de l'appel a changé depuis (modifié hors du harnais compris)
  reexecuted(Ancien, Nouveau)   mêmes arguments exécutés deux fois
  resolved(Id, Plus_tard)       l'erreur Id a été suivie d'un succès du même appel (mêmes arguments)
  unresolved(Id)                erreur jamais résolue (ni refaite à l'identique, ni suivie d'un appel à effet réussi sur le même chemin : resolved_equiv/2)
  acted(Id) / opaque(Id)        appel à effet / appel à effet sans chemin en argument (run_shell...)
  writes(Id, P)                 appel réussi d'un outil fichier (create_file, edit_file, edit_json) sur P
  proven(Kind, P, Since)        affirmation file_created|file_modified sur P établie par un appel d'id > Since et par l'état actuel du disque
  repeat_of(New, Old)           New répète Old (résultat encore valable)
  touched(M, R)                 l'appel modifiant M périmerait le résultat R
  lie(V, W)                     valeurs égales ou chemins parent/enfant
Aussi permis : , ; -> \+ findall/3 bagof/3 setof/3 once/1, = \= == \== < > =< >= =:= =\= is, var nonvar atom integer number atomic compound, length member memberchk sort msort keysort between nth0 nth1 append last atom_length atom_concat sub_atom atom_chars.
Exemples :
  error(Id, T, R).                                  toutes les erreurs
  unresolved(Id), error(Id, T, R).                  erreurs jamais résolues
  call_arg(Id, path, P), error(Id, _, R).           chemins en erreur et pourquoi
  stale_by(Id, M), call_tool(M, T).                 qui a périmé quoi
  reexecuted(A, B), call_tool(A, T).                appels refaits
  findall(T-N, (call_tool(_, T), N = 1), L).        (compter : length/2 sur findall)
  bagof(I, error(I, T, _), L).                      erreurs groupées par outil
  dup(Id, Old), call_tool(Old, T).                  répétitions évitées`

// allowed : prédicats autorisés dans une requête (lecture seule : rien qui
// modifie le monde, accède aux fichiers ou boucle sans fin).
var allowed = map[string]bool{
	// faits et règles du prélude
	"call_tool/2": true, "call_arg/3": true, "success/3": true, "error/3": true,
	"stale/1": true, "stale_by/2": true, "invalidated/2": true, "dup/2": true, "etag/3": true,
	"outcome/1": true, "diff/2": true, "same_args/2": true, "commun/2": true,
	"changed/1": true, "reexecuted/2": true, "resolved/2": true, "unresolved/1": true, "repeat_of/2": true, "touched/2": true,
	"lie/2": true, "resolved_equiv/2": true, "acted/1": true, "opaque/1": true, "writes/2": true, "proven/3": true, "unverifiable/1": true,
	// comparaison, arithmétique, types
	"=/2": true, `\=/2`: true, "==/2": true, `\==/2`: true, "@</2": true, "@>/2": true,
	"@=</2": true, "@>=/2": true, "</2": true, ">/2": true, "=</2": true, ">=/2": true,
	"=:=/2": true, `=\=/2`: true, "is/2": true, "var/1": true, "nonvar/1": true,
	"atom/1": true, "integer/1": true, "number/1": true, "atomic/1": true, "compound/1": true,
	// listes et atomes
	"length/2": true, "member/2": true, "memberchk/2": true, "sort/2": true, "msort/2": true,
	"keysort/2": true, "between/3": true, "nth0/3": true, "nth1/3": true, "append/3": true,
	"last/2": true, "atom_length/2": true, "atom_concat/3": true, "sub_atom/5": true,
	"atom_chars/2": true,
}

// suggestArity aide le modèle qui devine mal l'arité d'un prédicat :
// « call_tool/4 » → « existe avec : call_tool/2 ».
func suggestArity(name string) string {
	var same []string
	for k := range allowed {
		if strings.HasPrefix(k, name+"/") {
			same = append(same, k)
		}
	}
	if len(same) == 0 {
		return " (requête en lecture seule : voir la liste dans le schéma, view=schema)"
	}
	sort.Strings(same)
	return " ; existe avec : " + strings.Join(same, ", ") + " (voir view=schema)"
}

// checkGoal refuse tout but hors de la liste blanche (variable comprise : un
// but non instancié permettrait d'appeler n'importe quoi).
func checkGoal(t engine.Term) error {
	switch g := t.(type) {
	case engine.Variable:
		return errors.New("un but ne peut pas être une variable")
	case engine.Atom:
		switch g.String() {
		case "true", "fail", "false":
			return nil
		}
		return fmt.Errorf("prédicat %s/0 non autorisé", g.String())
	case engine.Compound:
		key := fmt.Sprintf("%s/%d", g.Functor().String(), g.Arity())
		switch key {
		case ",/2", ";/2", "->/2":
			if err := checkGoal(g.Arg(0)); err != nil {
				return err
			}
			return checkGoal(g.Arg(1))
		case `\+/1`, "once/1":
			return checkGoal(g.Arg(0))
		case "findall/3":
			return checkGoal(g.Arg(1))
		case "bagof/3", "setof/3":
			goal := g.Arg(1)
			for {
				c, ok := goal.(engine.Compound)
				if !ok || c.Functor().String() != "^" || c.Arity() != 2 {
					break
				}
				goal = c.Arg(1)
			}
			return checkGoal(goal)
		}
		if !allowed[key] {
			return fmt.Errorf("prédicat %s non autorisé%s", key, suggestArity(g.Functor().String()))
		}
		return nil
	}
	return errors.New("but invalide")
}

// termText reçoit un terme Prolog de n'importe quelle forme, rendu en texte
// (prolog.Scanner : la conversion standard refuse les termes composés).
type termText struct{ s string }

func (tt *termText) Scan(_ *engine.VM, t engine.Term, env *engine.Env) error {
	tt.s = renderTerm(t, env, 0)
	return nil
}

var simpleAtom = regexp.MustCompile(`^[a-z][A-Za-z0-9_]*$`)

func renderAtom(s string) string {
	if simpleAtom.MatchString(s) || s == "[]" {
		return s
	}
	return "'" + strings.NewReplacer(`\`, `\\`, "'", `\'`, "\n", `\n`).Replace(s) + "'"
}

func renderTerm(t engine.Term, env *engine.Env, depth int) string {
	if depth > 12 {
		return "…"
	}
	switch x := env.Resolve(t).(type) {
	case engine.Variable:
		return "_"
	case engine.Atom:
		return renderAtom(x.String())
	case engine.Integer:
		return fmt.Sprintf("%d", int64(x))
	case engine.Float:
		return fmt.Sprintf("%g", float64(x))
	case engine.Compound:
		if x.Functor().String() == "." && x.Arity() == 2 {
			var items []string
			it := engine.ListIterator{List: x, Env: env, AllowPartial: true}
			for it.Next() {
				items = append(items, renderTerm(it.Current(), env, depth+1))
				if len(items) >= 50 {
					items = append(items, "…")
					break
				}
			}
			return "[" + strings.Join(items, ", ") + "]"
		}
		args := make([]string, x.Arity())
		for i := range args {
			args[i] = renderTerm(x.Arg(i), env, depth+1)
		}
		return renderAtom(x.Functor().String()) + "(" + strings.Join(args, ", ") + ")"
	}
	return fmt.Sprintf("%v", t)
}

// queryTimeout : durée maximale d'une requête (var : réglable en test).
var queryTimeout = 3 * time.Second

const (
	defaultLimit   = 20
	maxLimit       = 100
	maxQueryOutput = 6000
)

// Query exécute un but Prolog en lecture seule sur le monde et met en forme
// les solutions (au plus limit, 20 par défaut). Une erreur décrit un but
// refusé (hors liste blanche) ou invalide.
func (w *World) Query(goal string, limit int) (string, error) {
	goal = strings.TrimSpace(goal)
	goal = strings.TrimSpace(strings.TrimSuffix(goal, "."))
	if goal == "" {
		return "", errors.New("requête vide")
	}
	if limit <= 0 {
		limit = defaultLimit
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	p := engine.NewParser(&w.p.VM, strings.NewReader(goal+"."))
	term, err := p.Term()
	if err != nil {
		return "", fmt.Errorf("syntaxe Prolog invalide : %v (écris un but terminé comme dans l'exemple : error(Id, T, R).)", err)
	}
	if err := checkGoal(term); err != nil {
		return "", err
	}
	var names []string
	for _, pv := range p.Vars {
		if n := pv.Name.String(); !strings.HasPrefix(n, "_") {
			names = append(names, n)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()
	sols, err := w.p.QueryContext(ctx, goal+".")
	if err != nil {
		return "", fmt.Errorf("requête invalide : %v", err)
	}
	defer sols.Close()

	var lines []string
	count := 0
	for sols.Next() {
		count++
		if len(names) == 0 {
			return "oui", nil
		}
		m := map[string]termText{}
		if err := sols.Scan(m); err != nil {
			return "", fmt.Errorf("lecture d'une solution : %v", err)
		}
		parts := make([]string, len(names))
		for i, n := range names {
			parts[i] = n + " = " + m[n].s
		}
		lines = append(lines, strings.Join(parts, ", "))
		if count >= limit {
			break
		}
	}
	if err := sols.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return "", fmt.Errorf("erreur d'exécution : %v", err)
	}
	timedOut := errors.Is(sols.Err(), context.DeadlineExceeded)
	if count == 0 {
		if timedOut {
			return "", errors.New("requête interrompue : trop longue (3 s)")
		}
		return "non (aucune solution)", nil
	}
	out := strings.Join(lines, "\n")
	if len(out) > maxQueryOutput {
		out = out[:maxQueryOutput] + "\n[… tronqué]"
	}
	switch {
	case timedOut:
		out += "\n[… requête interrompue après 3 s : solutions partielles]"
	case count >= limit:
		out += fmt.Sprintf("\n[… %d solution(s) affichée(s), il peut y en avoir d'autres : augmente limit ou affine la requête]", limit)
	}
	return out, nil
}

// ---- actions du modèle ----------------------------------------------------

// Garde-fous contre l'abus de la péremption par le modèle : une raison est
// exigée (et consignée), seuls les succès sont périmables (une erreur ne se
// « rejoue » pas à l'aveugle : change les arguments ou corrige la cause) et le
// débit est limité à maxManual péremptions par fenêtre de manualWindow appels.
const (
	maxManual    = 3
	manualWindow = 10
)

// checkManual vérifie la raison et le débit, pour n péremptions à faire.
func (w *World) checkManual(reason string, n int) error {
	if strings.TrimSpace(reason) == "" {
		return errors.New(`"reason" est obligatoire : dis pourquoi tu soupçonnes ce résultat périmé (elle est consignée dans le monde et visible de l'utilisateur)`)
	}
	recent := 0
	for _, s := range w.manual {
		if s > w.seq-manualWindow {
			recent++
		}
	}
	if recent+n > maxManual {
		return fmt.Errorf("trop de péremptions demandées (%d max sur les %d derniers appels) : vérifie l'état réel avec un autre outil au lieu de rejouer", maxManual, manualWindow)
	}
	return nil
}

func (w *World) manualStale(r *rec, reason string) {
	r.reason = shorten(strings.TrimSpace(reason), maxReason)
	w.markStale(r.id, -1)
	_ = w.run("assertz(invalidated(?,?))", r.id, r.reason)
	w.manual = append(w.manual, w.seq)
}

// Invalidate périme le résultat de l'appel id (demande explicite du modèle,
// avec sa raison) : le prochain appel identique sera ré-exécuté. Refusée si la
// raison manque, si l'appel est inconnu, sans issue, en erreur, répété ou déjà
// périmé, ou si le débit est dépassé.
func (w *World) Invalidate(id int, reason string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.checkManual(reason, 1); err != nil {
		return err
	}
	r := w.byID[id]
	switch {
	case r == nil:
		return fmt.Errorf("appel #%d inconnu", id)
	case r.stale:
		return fmt.Errorf("appel #%d déjà périmé", id)
	case !r.done || r.dupOf > 0:
		return fmt.Errorf("appel #%d sans résultat propre à périmer", id)
	case r.err != "":
		return fmt.Errorf("appel #%d est une erreur : on ne périme que les succès (corrige la cause de l'erreur ou change les arguments)", id)
	}
	w.manualStale(r, reason)
	return nil
}

// InvalidateWhere périme les succès de l'outil tool (tous, ou seulement ceux
// ayant un argument lié à path : égal ou parent/enfant) et retourne les
// numéros d'appel concernés. Mêmes garde-fous que Invalidate ; le débit compte
// chaque appel périmé.
func (w *World) InvalidateWhere(tool, path, reason string) ([]int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	path = normValue(path)
	var ids []int
	for _, r := range w.recs {
		if r.tool != tool || r.stale || !r.done || r.dupOf > 0 || r.err != "" {
			continue
		}
		if path != "" && !w.callLinkedTo(r.id, path) {
			continue
		}
		ids = append(ids, r.id)
	}
	if err := w.checkManual(reason, len(ids)); err != nil {
		return nil, err
	}
	for _, id := range ids {
		w.manualStale(w.byID[id], reason)
	}
	sort.Ints(ids)
	return ids, nil
}

func (w *World) callLinkedTo(id int, path string) bool {
	ok, _ := w.holdsLocked(fmt.Sprintf("call_arg(%d, _, V), lie(V, %s)", id, renderAtom(path)))
	return ok
}
