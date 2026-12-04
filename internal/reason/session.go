package reason

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"bot/internal/ontology"

	"github.com/wbrown/janus-datalog/datalog"
	"github.com/wbrown/janus-datalog/datalog/edn"
	"github.com/wbrown/janus-datalog/datalog/parser"
)

// IsFactTool : les outils que le modèle a pour toute action — ceux de la base de
// faits (schema, assert, query). Jamais planifiés ni comptés « hors plan ».
func IsFactTool(name string) bool {
	switch name {
	case "schema", "assert", "query", "explain":
		return true
	}
	return false
}

// Session : la base de faits d'un tour, ouverte au modèle. Deux régimes :
//
//   - le NOYAU (kb/*.edn : capacités, arbre, règles de planification), en
//     lecture seule pour le modèle ;
//   - la couche du modèle : des FAITS d'un vocabulaire fermé (llmAttrs) et des
//     RÈGLES dont la tête commence par « llm- ». Rien d'autre.
//
// Les faits OBSERVÉS (nature des chemins, retours d'outils) sont écrits par le
// harnais seul (harnessAttrs) : le modèle ne peut pas affirmer ce qu'il ne
// peut pas constater. Un chemin qu'il cite (:path/value) est constaté par le
// code (os.Stat), jamais déclaré par lui.
type Session struct {
	mu    sync.Mutex
	k     *kb
	caps  []capability
	feats Features
	onto  ontology.Facts
	stat  func(string) string
	// always : outils appelables en permanence, hors plan (voir Engine.Always).
	always []string

	labels map[string]string // identité Janus → nom lisible
	facts  []sfact           // faits du modèle (rejoués si la session est reconstruite)
	rules  []string          // règles du modèle
	obs    []observation     // retours d'outils (idem)
	nfacts int

	// Dernier état affiché (voir Update).
	seenGoals map[string]string
	seenSteps map[string]bool
	seenDone  int

	trace []string // journal d'explicabilité du tour (voir trace.go)
	past  []string // journaux des tours précédents
}

type sfact struct {
	ent, attr string
	val       any
}

type observation struct {
	tool, args, result string
	ok                 bool
	// satisfied : l'appel a réussi ET rapporté quelque chose. Une recherche sans
	// résultat ou un dossier vide n'accomplit pas l'étape : elle reste à faire
	// (avec d'autres paramètres).
	satisfied bool
}

// emptyResult : le retour d'outil dit qu'il n'y a rien.
func emptyResult(result string) bool {
	r := strings.TrimSpace(result)
	return r == "" || strings.HasPrefix(r, "[no results") || strings.HasPrefix(r, "[empty directory")
}

// Attributs que le modèle peut poser.
var llmAttrs = map[string]string{
	":goal/state": "a goal of the request (a world state, see the schema)",
	":goal/why":   "its reason (same entity as :goal/state)",
	":feat/name":  "a feature of the request (e.g. \"wants-read\")",
	":path/value": "a cited path; its nature (:path/kind) is observed by the harness, never declared",
	":file/dir":   "directory of a file",
	":file/name":  "name of a file",
	":file/note":  "what you infer from it",
}

// Attributs écrits par le harnais seul.
var harnessAttrs = map[string]string{
	":path/kind":    "observed nature of a path (file, dir, missing, unknown)",
	":file/isdir":   "directory entry that is a subdirectory (from list_dir)",
	":goal/dropped": "goal dropped by the model (assert drop)",
	":obs/seq":      "sequence number of a tool call",
	":obs/tool":     "tool called",
	":obs/args":     "JSON arguments of the call",
	":obs/ok":       "the call succeeded (true/false)",
	":obs/result":   "beginning of the call result",
}

const (
	maxSessionFacts = 2000
	maxSessionRules = 60
	maxQueryRows    = 100
	queryTimeout    = 5 * time.Second
	maxObsResult    = 2000
)

func newSession(k *kb, caps []capability, feats Features, onto ontology.Facts, stat func(string) string) *Session {
	if stat == nil {
		stat = osPathKind
	}
	return &Session{k: k, caps: caps, feats: feats, onto: onto, stat: stat, labels: map[string]string{}}
}

// Close libère la base.
func (s *Session) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.k != nil {
		s.k.Close()
		s.k = nil
	}
}

// Inherit rejoue dans s ce que le modèle et le harnais avaient posé dans prev
// (la session est reconstruite quand le plan l'est).
func (s *Session) Inherit(prev *Session) {
	if s == nil || prev == nil {
		return
	}
	prev.mu.Lock()
	facts := append([]sfact(nil), prev.facts...)
	rules := append([]string(nil), prev.rules...)
	obs := append([]observation(nil), prev.obs...)
	extra := append([]string(nil), prev.always...)
	trace := append([]string(nil), prev.trace...)
	past := append([]string(nil), prev.past...)
	prev.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range facts {
		s.addFactLocked(f)
	}
	s.rules = append(s.rules, rules...)
	for _, t := range extra {
		s.allowLocked(t)
	}
	s.trace = append(trace, "[plan] plan rebuilt (facts, goals and observations kept)")
	s.past = past
	_ = s.reparseLocked()
	for _, o := range obs {
		s.observeLocked(o)
		s.obs = append(s.obs, o) // sans cela, les étapes faites redeviendraient « à faire »
	}
}

func (s *Session) ent(prefix, name string) datalog.Identity {
	id := datalog.NewIdentity(prefix + name)
	s.labels[fmt.Sprint(id)] = strings.TrimPrefix(name, ":")
	return id
}

func (s *Session) addFactLocked(f sfact) {
	tx := s.k.d.NewTransaction()
	tx.Add(s.ent("llm", f.ent), datalog.NewKeyword(f.attr), f.val)
	if _, err := tx.Commit(); err != nil {
		return
	}
	s.facts = append(s.facts, f)
	s.nfacts++
	if f.attr == ":path/value" {
		if p, ok := f.val.(string); ok {
			s.setKindLocked(s.ent("llm", f.ent), p)
		}
	}
}

// setKindLocked : nature CONSTATÉE du chemin, attachée à la même entité.
func (s *Session) setKindLocked(id datalog.Identity, p string) {
	tx := s.k.d.NewTransaction()
	tx.Add(id, datalog.NewKeyword(":path/kind"), s.stat(p))
	if _, err := tx.Commit(); err == nil {
		s.nfacts++
	}
}

func (s *Session) reparseLocked() error {
	_, dtext := ontologyRules(s.onto, map[string]bool{})
	rs, err := parser.ParseRules("[" + kbText("rules.edn") + dtext + strings.Join(s.rules, "\n") + "]")
	if err != nil {
		return err
	}
	s.k.rules = rs
	return nil
}

func (s *Session) allowLocked(tool string) {
	for _, t := range s.always {
		if t == tool {
			return
		}
	}
	s.always = append(s.always, tool)
}

// Allow rend des outils appelables pour la suite du tour (ex. ceux que le texte
// d'une skill chargée nomme), hors plan.
func (s *Session) Allow(tools ...string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range tools {
		s.allowLocked(t)
	}
	if len(tools) > 0 {
		s.traceLocked("unlock", "tools unlocked outside the plan by the loaded skill's text: "+strings.Join(tools, ", "))
	}
}

// PathIsFile : le chemin désigne un fichier existant (constaté par le harnais,
// jamais déclaré par le modèle).
func (s *Session) PathIsFile(p string) bool {
	if s == nil || strings.TrimSpace(p) == "" {
		return false
	}
	return s.stat(p) == kindFile
}

// Drop abandonne des objectifs POSÉS PAR LE MODÈLE (par état) : ils quittent le
// plan, et les outils qu'ils justifiaient se rebloquent. Les objectifs d'amorce
// et ceux de la demande ne peuvent pas être retirés. Tout ou rien.
func (s *Session) Drop(states []string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.k == nil {
		return "", fmt.Errorf("session closed")
	}
	dropped := map[string]bool{}
	for _, f := range s.facts {
		if f.attr == ":goal/dropped" {
			dropped[f.ent] = true
		}
	}
	var ents []string
	var own []string
	for _, st := range states {
		st = strings.TrimSpace(st)
		found := false
		for _, f := range s.facts {
			if f.attr == ":goal/state" && fmt.Sprint(f.val) == st && !dropped[f.ent] {
				ents = append(ents, f.ent)
				found = true
			}
		}
		if !found {
			for _, f := range s.facts {
				if f.attr == ":goal/state" && fmt.Sprint(f.val) == st {
					return "", fmt.Errorf("goal %q already dropped", st)
				}
			}
			for _, f := range s.facts {
				if f.attr == ":goal/state" && !dropped[f.ent] {
					own = append(own, fmt.Sprint(f.val))
				}
			}
			msg := fmt.Sprintf("goal %q: you did not set it (seed goals and request goals cannot be dropped).", st)
			if len(own) > 0 {
				msg += " Your goals: " + strings.Join(own, ", ") + "."
			} else {
				msg += " You have set no goals."
			}
			return "", fmt.Errorf("%s", msg)
		}
	}
	for _, e := range ents {
		s.addFactLocked(sfact{ent: e, attr: ":goal/dropped", val: true})
	}
	s.traceLocked("goal", "the model dropped goal(s): "+strings.Join(states, ", "))
	return fmt.Sprintf("%d goal(s) dropped: %s.", len(states), strings.Join(states, ", ")), nil
}

// Assert ajoute des faits (une ligne [:entité :attribut valeur] chacun) et des
// règles ([(llm-nom ?x) [...] ...]). Tout ou rien : à la première erreur rien
// n'est ajouté et le message dit quoi corriger.
func (s *Session) Assert(factsText, rulesText string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.k == nil {
		return "", fmt.Errorf("session closed")
	}
	var facts []sfact
	for _, line := range strings.Split(factsText, "\n") {
		line = strings.TrimSpace(strings.Trim(strings.TrimSpace(line), "`"))
		if line == "" || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "(aucun") {
			continue
		}
		f, err := parseFact(line)
		if err != nil {
			return "", err
		}
		facts = append(facts, f)
	}
	// Reposer un objectif abandonné : nouvelle entité (l'ancienne reste marquée).
	{
		gone := map[string]bool{}
		for _, f := range s.facts {
			if f.attr == ":goal/dropped" {
				gone[f.ent] = true
			}
		}
		for i := range facts {
			if gone[facts[i].ent] {
				facts[i].ent += fmt.Sprintf("-r%d", s.nfacts)
			}
		}
	}
	// Un objectif sans raison n'est pas retenu par le noyau (voir (goal ?g ?why)) :
	// le harnais la complète plutôt que de laisser l'objectif silencieusement ignoré.
	hasWhy := map[string]bool{}
	for _, f := range facts {
		if f.attr == ":goal/why" {
			hasWhy[f.ent] = true
		}
	}
	for _, f := range append([]sfact(nil), facts...) {
		if f.attr == ":goal/state" && !hasWhy[f.ent] {
			hasWhy[f.ent] = true
			facts = append(facts, sfact{ent: f.ent, attr: ":goal/why", val: "goal added by the model"})
		}
	}
	// Un objectif est un ÉTAT DU MONDE (voir le schéma), pas un nom d'outil ni une
	// phrase : sinon la base ne peut rien en déduire.
	states, provides := s.stateInfoLocked()
	haveGoal := map[string]bool{}
	droppedEnt := map[string]bool{}
	for _, f := range s.facts {
		if f.attr == ":goal/dropped" {
			droppedEnt[f.ent] = true
		}
	}
	for _, f := range s.facts {
		if f.attr == ":goal/state" && !droppedEnt[f.ent] {
			haveGoal[fmt.Sprint(f.val)] = true
		}
	}
	var dup []string
	var kept []sfact
	skipEnt := map[string]bool{}
	for _, f := range facts {
		if f.attr != ":goal/state" {
			continue
		}
		st := fmt.Sprint(f.val)
		if !states[st] {
			msg := fmt.Sprintf("unknown goal %q: a goal is a world STATE among: %s.", st, strings.Join(sortedBool(states), ", "))
			if p := provides[strings.ReplaceAll(st, "-", "_")]; len(p) > 0 {
				msg += fmt.Sprintf(" %s is a tool, not a state: it provides %s.", st, strings.Join(p, ", "))
			}
			return "", fmt.Errorf("%s", msg)
		}
		if haveGoal[st] {
			dup = append(dup, st)
			skipEnt[f.ent] = true
		}
	}
	for _, f := range facts {
		if skipEnt[f.ent] && (f.attr == ":goal/state" || f.attr == ":goal/why") {
			continue
		}
		kept = append(kept, f)
	}
	facts = kept
	rules, err := parseLLMRules(rulesText)
	if err != nil {
		return "", err
	}
	if s.nfacts+len(facts) > maxSessionFacts {
		return "", fmt.Errorf("trop de faits (%d au plus par tour)", maxSessionFacts)
	}
	if len(s.rules)+len(rules) > maxSessionRules {
		return "", fmt.Errorf("too many rules (at most %d per turn)", maxSessionRules)
	}
	// Règles d'abord (sur une copie) : si elles ne s'analysent pas, rien n'est posé.
	prev := s.rules
	s.rules = append(append([]string(nil), prev...), rules...)
	if err := s.reparseLocked(); err != nil {
		s.rules = prev
		_ = s.reparseLocked()
		return "", fmt.Errorf("rules: %v", err)
	}
	for _, f := range facts {
		s.addFactLocked(f)
	}
	whyOf := map[string]string{}
	for _, f := range facts {
		if f.attr == ":goal/why" {
			whyOf[f.ent] = fmt.Sprint(f.val)
		}
	}
	for _, f := range facts {
		if f.attr == ":goal/state" {
			s.traceLocked("goal", fmt.Sprintf("the model added goal %v — %s", f.val, whyOf[f.ent]))
		}
	}
	if len(rules) > 0 {
		s.traceLocked("rule", fmt.Sprintf("the model added %d rule(s)", len(rules)))
	}
	msg := fmt.Sprintf("%d fact(s) and %d rule(s) added (total: %d facts, %d model rules).", len(facts), len(rules), s.nfacts, len(s.rules))
	if len(dup) > 0 {
		msg += " Goal(s) already present, ignored: " + strings.Join(dup, ", ") + "."
	}
	return msg, nil
}

func parseFact(line string) (sfact, error) {
	root, err := edn.Parse(line)
	if err != nil || root.Type != edn.NodeVector || len(root.Nodes) != 3 {
		hint := ""
		if err == nil && root.Type == edn.NodeVector && len(root.Nodes) == 2 {
			if a, aerr := root.Nodes[0].AsKeyword(); aerr == nil && strings.Contains(a, "/") {
				hint = fmt.Sprintf(" — the entity is missing at the start: [:g1 %s %s] (a fact has THREE elements; the facts of one goal share the same entity, e.g. [:g1 :goal/state \"dir-listing\"] then [:g1 :goal/why \"…\"])", a, root.Nodes[1].String())
			}
		}
		return sfact{}, fmt.Errorf("invalid fact %q: a vector [:entity :attribute value] is expected%s", line, hint)
	}
	ent, err := root.Nodes[0].AsKeyword()
	if err != nil {
		return sfact{}, fmt.Errorf("fact %q: the entity must be a keyword (e.g. :g1)", line)
	}
	attr, err := root.Nodes[1].AsKeyword()
	if err != nil {
		return sfact{}, fmt.Errorf("fact %q: the attribute must be a keyword", line)
	}
	if _, ok := llmAttrs[attr]; !ok {
		if _, h := harnessAttrs[attr]; h {
			return sfact{}, fmt.Errorf("fact %q: %s is reserved for the harness (%s); you cannot assert it", line, attr, harnessAttrs[attr])
		}
		sugg := ""
		short := strings.TrimPrefix(attr, ":")
		for _, k := range sortedKeys(llmAttrs) {
			if strings.HasSuffix(k, "/"+short) {
				sugg = fmt.Sprintf(" (did you mean %s? a fact is [:entity :attribute value], e.g. [:g1 %s %s])", k, k, root.Nodes[2].String())
			}
		}
		return sfact{}, fmt.Errorf("fact %q: attribute %s unknown%s; allowed attributes: %s", line, attr, sugg, strings.Join(sortedKeys(llmAttrs), ", "))
	}
	val, err := goValue(root.Nodes[2])
	if err != nil {
		return sfact{}, fmt.Errorf("fait %q : %v", line, err)
	}
	return sfact{ent: ent, attr: attr, val: val}, nil
}

// parseLLMRules : chaque règle est un vecteur dont la tête commence par llm-.
func parseLLMRules(text string) ([]string, error) {
	text = strings.TrimSpace(strings.ReplaceAll(text, "```", ""))
	if text == "" || strings.HasPrefix(text, "(aucun") {
		return nil, nil
	}
	root, err := edn.Parse("[" + text + "]")
	if err != nil {
		return nil, fmt.Errorf("unreadable rules: %v", err)
	}
	var out []string
	for _, r := range root.Nodes {
		if r.Type != edn.NodeVector || len(r.Nodes) < 2 || r.Nodes[0].Type != edn.NodeList || len(r.Nodes[0].Nodes) == 0 {
			return nil, fmt.Errorf("rule %q: the form is [(llm-name ?x) [?e :attr ?x] ...]", r.String())
		}
		name, err := r.Nodes[0].Nodes[0].AsSymbol()
		if err != nil || !strings.HasPrefix(name, "llm-") {
			return nil, fmt.Errorf("rule %q: the head name must start with llm- (the core cannot be modified)", r.String())
		}
		out = append(out, r.String())
	}
	return out, nil
}

// Query exécute une requête ([:find ... :in $ % :where ...]) contre le noyau et
// la couche du modèle. Résultat plafonné ; durée bornée.
func (s *Session) Query(q string) (string, error) {
	q = strings.TrimSpace(strings.Trim(strings.TrimSpace(q), "`"))
	if !strings.HasPrefix(q, "[:find") {
		return "", fmt.Errorf("a query [:find ?x :in $ %% :where (rule ?x) ...] is expected")
	}
	type out struct {
		rows [][]any
		err  error
	}
	s.mu.Lock()
	if s.k == nil {
		s.mu.Unlock()
		return "", fmt.Errorf("session closed")
	}
	k := s.k
	s.mu.Unlock()
	ch := make(chan out, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				ch <- out{err: fmt.Errorf("query failed: %v", r)}
			}
		}()
		rows, err := k.rows(q)
		ch <- out{rows, err}
	}()
	var res out
	select {
	case res = <-ch:
	case <-time.After(queryTimeout):
		return "", fmt.Errorf("query interrupted: more than %s (recursive rule too broad?)", queryTimeout)
	}
	if res.err != nil {
		return "", res.err
	}
	if len(res.rows) == 0 {
		return "(no results)", nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	lines := make([]string, 0, len(res.rows))
	for _, r := range res.rows {
		cells := make([]string, len(r))
		for i, v := range r {
			cells[i] = s.display(v)
		}
		lines = append(lines, strings.Join(cells, " | "))
	}
	sort.Strings(lines)
	total := len(lines)
	if total > maxQueryRows {
		lines = append(lines[:maxQueryRows], fmt.Sprintf("[... %d more line(s), refine the query]", total-maxQueryRows))
	}
	return fmt.Sprintf("%d result(s):\n%s", total, strings.Join(lines, "\n")), nil
}

func (s *Session) display(v any) string {
	if id, ok := v.(datalog.Identity); ok {
		if l, ok := s.labels[fmt.Sprint(id)]; ok {
			return l
		}
	}
	return fmt.Sprint(v)
}

// pathArgs : paramètres d'outil qui désignent un chemin.
var pathArgs = []string{"path", "directory", "file", "dir"}

// Observe enregistre un appel d'outil et son résultat (écrit par le harnais :
// le modèle ne peut pas le falsifier). Les chemins passés en argument sont
// constatés (os.Stat) ; le retour de list_dir devient des faits :file/*.
func (s *Session) Observe(tool, args, result string, callErr error) {
	if s == nil {
		return
	}
	o := observation{tool: tool, args: args, result: result, ok: callErr == nil, satisfied: callErr == nil && !emptyResult(result)}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.k == nil {
		return
	}
	s.observeLocked(o)
	s.obs = append(s.obs, o)
	status := "ok"
	switch {
	case callErr != nil:
		status = "error: " + callErr.Error()
	case !o.satisfied:
		status = "ok but empty result (does not count as done)"
	}
	s.traceLocked("call", fmt.Sprintf("%s %s → %s", tool, args, status))
}

func (s *Session) observeLocked(o observation) {
	seq := len(s.obs) + 1
	id := s.ent("obs:call:", fmt.Sprint(seq))
	if len(o.result) > maxObsResult {
		o.result = o.result[:maxObsResult]
	}
	tx := s.k.d.NewTransaction()
	tx.Add(id, datalog.NewKeyword(":obs/seq"), int64(seq))
	tx.Add(id, datalog.NewKeyword(":obs/tool"), o.tool)
	tx.Add(id, datalog.NewKeyword(":obs/args"), o.args)
	tx.Add(id, datalog.NewKeyword(":obs/ok"), o.ok)
	tx.Add(id, datalog.NewKeyword(":obs/result"), o.result)
	_, _ = tx.Commit()
	s.nfacts += 5
	args := decodeArgs(o.args)
	for _, k := range pathArgs {
		if p := args[k]; p != "" {
			s.setKindLocked(s.ent("obs:path:", p), p)
			tx := s.k.d.NewTransaction()
			tx.Add(s.ent("obs:path:", p), datalog.NewKeyword(":path/value"), p)
			_, _ = tx.Commit()
		}
	}
	if o.tool == "list_dir" && o.ok {
		dir := args["path"]
		for _, name := range strings.Split(o.result, "\n") {
			name = strings.TrimSpace(name)
			if name == "" || strings.HasPrefix(name, "[") {
				continue
			}
			isDir := strings.HasSuffix(name, "/")
			name = strings.TrimSuffix(name, "/")
			e := s.ent("obs:file:", dir+"/"+name)
			tx := s.k.d.NewTransaction()
			tx.Add(e, datalog.NewKeyword(":file/dir"), dir)
			tx.Add(e, datalog.NewKeyword(":file/name"), name)
			if isDir {
				tx.Add(e, datalog.NewKeyword(":file/isdir"), true)
			}
			_, _ = tx.Commit()
			s.nfacts += 2
		}
	}
}

// Schema : ce que le modèle peut poser et demander.
func (s *Session) Schema() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	b.WriteString("Datalog fact base (Janus syntax). You describe the situation, the base deduces the tools; you do not choose them.\n\n")
	b.WriteString("FACTS you can set (assert, one line each, THREE elements: [:entity :attribute value]; the entity is a name of your choice, shared by the facts of one object):\n")
	for _, a := range sortedKeys(llmAttrs) {
		b.WriteString("  " + a + " : " + llmAttrs[a] + "\n")
	}
	b.WriteString("Example: [:g1 :goal/state \"dir-listing\"] then [:g1 :goal/why \"list the directory\"] (two lines, same entity :g1).\n")
	b.WriteString("Reserved for the harness (you read them, you do not write them): ")
	b.WriteString(strings.Join(sortedKeys(harnessAttrs), ", ") + "\n\n")
	b.WriteString("RULES (assert): [(llm-name ?x) [?e :attr ?x] (other-rule ?x) ...] — the head starts with llm-; you can read all core rules but not redefine them.\n\n")
	b.WriteString("QUESTIONS (query): [:find ?a ?b :in $ % :where (rule ?a ?b) [?e :attr ?a]]. Core rules:\n")
	b.WriteString("  (goal ?state ?reason)  retained goals\n  (todo ?state)  states to reach\n  (step ?tool ?state)  tools to use for each state\n  (dep ?a ?b)  ?a must precede ?b\n  (unmet ?state)  states without a provider\n  (known ?state)  states already acquired\n  (visit ?node)  decision tree nodes visited\n\n")
	states, _ := s.k.rows(`[:find ?s ?l :in $ % :where (state-label ?s ?l)]`)
	var sts []string
	for _, r := range states {
		sts = append(sts, fmt.Sprintf("%s (%s)", r[0], r[1]))
	}
	sort.Strings(sts)
	b.WriteString("World states: " + strings.Join(sts, " ; ") + "\n")
	if len(s.rules) > 0 {
		b.WriteString("\nYour current rules:\n  " + strings.Join(s.rules, "\n  ") + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Action : la prochaine étape à exécuter, telle que la base la dérive.
type Action struct {
	Tool string    // outil réel à appeler
	Args []StepArg // paramètres connus (tirés de la demande, de la mémoire, des skills)
	Line string    // l'étape telle que le plan la montre
}

// planItem : une étape du plan courant, avec son état d'avancement.
type planItem struct {
	step  Step
	label string // forme courte, pour l'affichage
	done  bool
	ready bool // prérequis faits (et pas encore faite)
}

// current calcule le plan sur la base COURANTE (faits du modèle, observations
// comprises) et l'état d'avancement de chaque étape : une étape est faite quand
// un appel réussi du même outil (même skill, pour load_skill) l'a réalisée.
// L'étape « reply » n'est jamais « faite » : elle conclut le plan.
func (s *Session) current() ([]planItem, *Result, error) {
	if s.k == nil {
		return nil, nil, fmt.Errorf("session closed")
	}
	r, err := s.k.solve(s.caps, s.feats, s.onto)
	if err != nil {
		return nil, nil, err
	}
	okCount := map[string]int{}
	for _, o := range s.obs {
		if o.satisfied {
			okCount[actionKey(o.tool, o.args)]++
		}
	}
	var items []planItem
	seen := map[string]int{}
	for _, st := range r.Steps {
		it := planItem{step: st, label: st.short()}
		if st.Kind != "reply" {
			tool, args := stepCall(st)
			key := actionKey(tool, argsJSON(args))
			it.done = seen[key] < okCount[key]
			seen[key]++
		}
		items = append(items, it)
	}
	doneTool := func(name string) bool {
		for _, it := range items {
			if it.step.Tool == name && !it.done {
				return false
			}
		}
		return true
	}
	for i := range items {
		it := &items[i]
		if it.done || it.step.Kind == "reply" {
			continue
		}
		it.ready = true
		for _, a := range it.step.After {
			if !doneTool(a) {
				it.ready = false
			}
		}
	}
	return items, r, nil
}

// Gate : ce que le plan autorise MAINTENANT. Le modèle voit tous les outils (liste
// stable, le cache du serveur n'est pas invalidé) mais n'a le droit d'appeler
// que ceux des étapes dont les prérequis sont faits — y compris une étape déjà
// faite, qu'il peut refaire avec d'autres paramètres — et ceux de la base de faits.
type Gate struct {
	Unlocked []string           // outils appelables, dans l'ordre du plan
	Actions  map[string]*Action // outil → étape correspondante (paramètres connus)
	Blocked  map[string]string  // outil du plan non encore débloqué → prérequis manquant
	Unmet    []string           // états que rien ne fournit
	View     string             // avancement du plan (voir Update)
}

// Gate calcule les outils débloqués sur la base COURANTE.
func (s *Session) Gate() (*Gate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	items, r, err := s.current()
	if err != nil {
		return nil, err
	}
	doneTool := func(n string) bool {
		for _, it := range items {
			if it.step.Tool == n && !it.done {
				return false
			}
		}
		return true
	}
	g := &Gate{Actions: map[string]*Action{}, Blocked: map[string]string{}, Unmet: r.Unmet, View: strings.TrimRight(renderProgress(items, r), "\n")}
	for _, it := range items {
		if it.step.Kind == "reply" {
			continue
		}
		tool, args := stepCall(it.step)
		missing := ""
		for _, a := range it.step.After {
			if !doneTool(a) {
				missing = a
				break
			}
		}
		if missing != "" {
			if g.Actions[tool] == nil {
				g.Blocked[tool] = missing
			}
			continue
		}
		delete(g.Blocked, tool)
		act := &Action{Tool: tool, Args: args, Line: it.step.line(r)}
		if prev := g.Actions[tool]; prev == nil {
			g.Unlocked = append(g.Unlocked, tool)
			g.Actions[tool] = act
		} else if !it.done {
			g.Actions[tool] = act // l'étape à faire prime sur celle déjà faite
		}
	}
	have := map[string]bool{}
	for _, c := range s.caps {
		have[c.Name] = true
	}
	for _, t := range s.always {
		if g.Actions[t] == nil && have[t] {
			g.Unlocked = append(g.Unlocked, t)
			g.Actions[t] = &Action{Tool: t, Line: t}
			delete(g.Blocked, t)
		}
	}
	return g, nil
}

// short : l'étape en une ligne lisible (outil et paramètres, sans le « pour : »).
func (st Step) short() string {
	switch st.Kind {
	case "reply":
		return "answer to the user"
	case "skill":
		return "load_skill name=" + strings.TrimPrefix(st.Tool, "skill:")
	}
	var b strings.Builder
	b.WriteString(st.Tool)
	for _, a := range st.Args {
		b.WriteString(" " + a.Param + "=" + quoteArg(a.Value))
	}
	return b.String()
}

// Update retourne la vue d'avancement du plan (✓ fait, → en cours, · à venir)
// précédée, si le plan a changé depuis le dernier appel, de ce qui a changé
// (objectifs et étapes ajoutés, par le modèle notamment). "" : rien de nouveau.
// Le premier appel pose la référence et ne retourne rien.
func (s *Session) Update() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	items, r, err := s.current()
	if err != nil {
		return ""
	}
	goals := map[string]string{}
	for _, g := range r.Goals {
		goals[g.State] = r.label(g.State) + " (" + g.Why + ")"
	}
	steps := map[string]bool{}
	doneN := 0
	for _, it := range items {
		steps[it.label] = true
		if it.done {
			doneN++
		}
	}
	first := s.seenGoals == nil
	var added []string
	var newGoals []string
	for st, label := range goals {
		if !first && s.seenGoals[st] == "" {
			newGoals = append(newGoals, label)
		}
	}
	sort.Strings(newGoals)
	for _, it := range items {
		if !first && !s.seenSteps[it.label] && it.step.Kind != "reply" {
			added = append(added, it.label)
		}
	}
	changed := len(newGoals) > 0 || len(added) > 0 || doneN != s.seenDone
	s.seenGoals, s.seenSteps, s.seenDone = goals, steps, doneN
	if first || !changed {
		return ""
	}
	for _, g := range newGoals {
		s.traceLocked("plan", "goal now in the plan: "+g)
	}
	if len(added) > 0 {
		s.traceLocked("unlock", "new steps (their tools unlock in order): "+strings.Join(added, ", "))
	}
	var b strings.Builder
	for _, g := range newGoals {
		b.WriteString("the plan changes: goal added — " + g + "\n")
	}
	if len(added) > 0 {
		b.WriteString("new steps: " + strings.Join(added, ", ") + "\n")
	}
	b.WriteString(renderProgress(items, r))
	return strings.TrimRight(b.String(), "\n")
}

// View : la vue d'avancement du plan courant, sans condition (affichage initial).
func (s *Session) View() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	items, r, err := s.current()
	if err != nil {
		return ""
	}
	return strings.TrimRight(renderProgress(items, r), "\n")
}

func renderProgress(items []planItem, r *Result) string {
	var b strings.Builder
	arrow := false
	for _, it := range items {
		mark := "·"
		switch {
		case it.done:
			mark = "✓"
		case it.ready && !arrow:
			mark, arrow = "→", true
		case it.step.Kind == "reply" && !arrow && allDone(items):
			mark, arrow = "→", true
		}
		b.WriteString(mark + " " + it.label + "\n")
	}
	for _, u := range r.Unmet {
		b.WriteString("✗ no tool for: " + r.label(u) + "\n")
	}
	return b.String()
}

// allDone : toutes les étapes d'outil sont faites (reste la réponse).
func allDone(items []planItem) bool {
	for _, it := range items {
		if it.step.Kind != "reply" && !it.done {
			return false
		}
	}
	return true
}

// stepCall : l'appel d'outil réel qui réalise l'étape (une skill se charge par
// load_skill, ou se lit si l'outil est absent).
func stepCall(st Step) (string, []StepArg) {
	if st.Kind == "skill" {
		name := strings.TrimPrefix(st.Tool, "skill:")
		if st.Path == "" {
			return "load_skill", []StepArg{{"name", name}}
		}
		return "read_file", []StepArg{{"path", st.Path}}
	}
	return st.Tool, st.Args
}

func argsJSON(args []StepArg) string {
	m := map[string]string{}
	for _, a := range args {
		m[a.Param] = a.Value
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// actionKey identifie un appel : l'outil, et pour load_skill la skill visée
// (charger deux skills n'est pas la même étape).
func actionKey(tool, args string) string {
	if tool == "load_skill" {
		return tool + ":" + strings.ToLower(strings.TrimSpace(decodeArgs(args)["name"]))
	}
	return tool
}

// stateInfoLocked : les états du monde connus de la base, et pour chaque outil
// les états qu'il fournit (pour expliquer qu'un nom d'outil n'est pas un état).
func (s *Session) stateInfoLocked() (map[string]bool, map[string][]string) {
	states := map[string]bool{}
	provides := map[string][]string{}
	rows, _ := s.k.rows(`[:find ?s :in $ % :where (state-label ?s ?l)]`)
	for _, r := range rows {
		states[fmt.Sprint(r[0])] = true
	}
	prow, _ := s.k.rows(`[:find ?n ?s :in $ % :where [?t :tool/name ?n] [?t :tool/provides ?s]]`)
	for _, r := range prow {
		provides[fmt.Sprint(r[0])] = append(provides[fmt.Sprint(r[0])], fmt.Sprint(r[1]))
	}
	return states, provides
}

func sortedBool(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
