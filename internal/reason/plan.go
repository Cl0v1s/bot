package reason

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"bot/internal/ontology"
)

// Goal : un objectif et pourquoi il a été retenu.
type Goal struct{ State, Why string }

// Step : une étape du plan.
type Step struct {
	Tool   string
	Kind   string
	Cost   int64
	Serves []string // états que cette étape sert (objectifs ou prérequis)
	After  []string // outils directement requis avant celui-ci
	Desc   string
	Path   string    // skills : fichier à lire
	Args   []StepArg // paramètres connus de l'outil, tirés de la demande
}

// StepArg : une valeur connue pour un paramètre de l'outil (voir :tool/arg).
type StepArg struct{ Param, Value string }

// Result : ce que le raisonnement conclut.
type Result struct {
	// Session : la base de faits ouverte au modèle (Input.KeepBase), sinon nil.
	Session *Session

	Features []string
	Args     map[string][]string // valeurs extraites de la demande (vérifiées)
	// PathKinds : nature observée des chemins cités (fichier, dossier...).
	PathKinds map[string]string
	// Procedure : appels prescrits par les skills lues ; ProcedureErr : pourquoi
	// elle n'a pas pu être extraite (le plan reste alors celui des états).
	Procedure    []Call
	ProcedureErr string
	Visited      []string // nœuds de l'arbre de décision parcourus
	Goals        []Goal
	Steps        []Step
	Unmet        []string // états visés sans outil disponible
	Verify       bool     // une étape modifie des fichiers : contrôle final à prévoir
	Prefer       []string // outils préférés d'après l'ontologie
	Avoid        []string // outils à éviter d'après l'ontologie
	Context      []string // liens « concept → outil » du voisinage ontologique

	Facts, Rules       int // taille de la base (faits) et des règles
	Concepts, Relation int
	Derived            []string               // prédicats de règles dérivées de l'ontologie
	OntoConcepts       []ontology.FactConcept // concepts exportés vers la base de faits
	OntoEdges          []ontology.FactEdge    // relations exportées

	labels map[string]string // libellé de chaque état (base : state-label)
}

// solve interroge la base : objectifs, étapes, ordre.
func (k *kb) solve(caps []capability, feats Features, onto ontology.Facts) (*Result, error) {
	r := &Result{Features: feats.Names(), Args: feats.Args, PathKinds: feats.PathKinds, Facts: k.facts, Rules: k.rulesText, Concepts: len(onto.Concepts), Relation: len(onto.Edges), Derived: k.derivedRules, OntoConcepts: onto.Concepts, OntoEdges: onto.Edges}
	var err error

	if r.Visited, err = k.strs(`[:find ?n :in $ % :where (visit ?n)]`); err != nil {
		return nil, err
	}
	rows, err := k.rows(`[:find ?g ?w :in $ % :where (goal ?g ?w)]`)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		r.Goals = append(r.Goals, Goal{State: fmt.Sprint(row[0]), Why: fmt.Sprint(row[1])})
	}
	sort.Slice(r.Goals, func(i, j int) bool { return r.Goals[i].State < r.Goals[j].State })
	if r.Unmet, err = k.strs(`[:find ?s :in $ % :where (unmet ?s)]`); err != nil {
		return nil, err
	}
	if r.Prefer, err = k.strs(`[:find ?n :in $ % :where (prefer ?n)]`); err != nil {
		return nil, err
	}
	if r.Avoid, err = k.strs(`[:find ?n :in $ % :where (avoid ?n)]`); err != nil {
		return nil, err
	}
	ctxRows, err := k.rows(`[:find ?n ?k :in $ % :where (ctx-tool ?n ?k)]`)
	if err != nil {
		return nil, err
	}
	for _, row := range ctxRows {
		r.Context = append(r.Context, fmt.Sprintf("%s → %s", row[1], row[0]))
	}
	sort.Strings(r.Context)

	// Étapes : outil → états servis.
	serves := map[string][]string{}
	stepRows, err := k.rows(`[:find ?n ?s :in $ % :where (step ?n ?s)]`)
	if err != nil {
		return nil, err
	}
	for _, row := range stepRows {
		n := fmt.Sprint(row[0])
		serves[n] = append(serves[n], fmt.Sprint(row[1]))
	}
	after := map[string][]string{}
	depRows, err := k.rows(`[:find ?a ?b :in $ % :where (dep ?a ?b)]`)
	if err != nil {
		return nil, err
	}
	for _, row := range depRows {
		b := fmt.Sprint(row[1])
		after[b] = append(after[b], fmt.Sprint(row[0]))
	}
	// Métadonnées des outils retenus, lues dans la base (catalogue EDN ou
	// faits dynamiques) : type, coût, risque, description.
	type meta struct {
		kind, risk, desc string
		cost             int64
	}
	metas := map[string]meta{}
	metaRows, err := k.rows(`[:find ?n ?k ?c ?r :in $ % :where [?t :tool/name ?n] [?t :tool/kind ?k] [?t :tool/cost ?c] [?t :tool/risk ?r]]`)
	if err != nil {
		return nil, err
	}
	for _, row := range metaRows {
		metas[fmt.Sprint(row[0])] = meta{kind: fmt.Sprint(row[1]), cost: asInt(row[2]), risk: fmt.Sprint(row[3])}
	}
	descRows, err := k.rows(`[:find ?n ?d :in $ % :where [?a :avail/name ?n] [?a :avail/desc ?d]]`)
	if err != nil {
		return nil, err
	}
	pathRows, err := k.rows(`[:find ?n ?p :in $ % :where [?a :avail/name ?n] [?a :avail/path ?p]]`)
	if err != nil {
		return nil, err
	}
	paths := map[string]string{}
	for _, row := range pathRows {
		paths[fmt.Sprint(row[0])] = fmt.Sprint(row[1])
	}
	for _, row := range descRows {
		m := metas[fmt.Sprint(row[0])]
		m.desc = fmt.Sprint(row[1])
		metas[fmt.Sprint(row[0])] = m
	}
	labelRows, err := k.rows(`[:find ?s ?l :in $ % :where (state-label ?s ?l)]`)
	if err != nil {
		return nil, err
	}
	r.labels = map[string]string{}
	for _, row := range labelRows {
		r.labels[fmt.Sprint(row[0])] = fmt.Sprint(row[1])
	}
	mut, err := k.strs(`[:find ?n :in $ % :where (mutates ?n)]`)
	if err != nil {
		return nil, err
	}
	r.Verify = len(mut) > 0
	argRows, err := k.rows(`[:find ?n ?a :in $ % :where (avail ?n) [?t :tool/name ?n] [?t :tool/arg ?a]]`)
	if err != nil {
		return nil, err
	}
	argSpecs := map[string][]string{}
	for _, row := range argRows {
		argSpecs[fmt.Sprint(row[0])] = append(argSpecs[fmt.Sprint(row[0])], fmt.Sprint(row[1]))
	}
	for n := range argSpecs {
		sort.Strings(argSpecs[n])
	}
	for n, sv := range serves {
		m := metas[n]
		sort.Strings(sv)
		af := after[n]
		sort.Strings(af)
		r.Steps = append(r.Steps, Step{Tool: n, Kind: m.kind, Cost: m.cost, Serves: sv, After: af, Desc: m.desc, Path: paths[n], Args: stepArgs(argSpecs[n], feats.Args)})
	}
	r.Steps = topoOrder(r.Steps)
	r.Procedure = feats.Procedure
	r.Steps = mergeProcedure(r.Steps, feats.Procedure)
	return r, nil
}

func asInt(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	}
	return 0
}

// label : libellé d'un état (l'état lui-même s'il n'en a pas).
func (r *Result) label(state string) string {
	if l, ok := r.labels[state]; ok {
		return l
	}
	return state
}

func (r *Result) labelList(states []string) string {
	out := make([]string, len(states))
	for i, s := range states {
		out[i] = r.label(s)
	}
	return strings.Join(out, ", ")
}

// stepLine : « outil — pour : … (après : …) ».
func (s Step) line(r *Result) string {
	var b strings.Builder
	switch s.Kind {
	case "reply":
		b.WriteString("answer directly in your final reply (displayed in the conversation): write NO file to present this content")
		return b.String()
	case "procedure":
		b.WriteString(s.Tool)
		for _, a := range s.Args {
			b.WriteString(" " + a.Param + "=" + quoteArg(a.Value))
		}
		b.WriteString(" — prescribed by the skill")
		return b.String()
	case "skill":
		name := strings.TrimPrefix(s.Tool, "skill:")
		if s.Path == "" {
			b.WriteString("load_skill name=" + name + " (skill \"" + name + "\": load it, apply it; the plan will be rebuilt from its instructions)")
		} else {
			b.WriteString("read_file " + s.Path + " (skill \"" + name + "\": read it and apply it)")
		}
	default:
		b.WriteString(s.Tool)
		for _, a := range s.Args {
			b.WriteString(" " + a.Param + "=" + quoteArg(a.Value))
		}
	}
	b.WriteString(" — for: " + r.labelList(s.Serves))
	if len(s.After) > 0 {
		b.WriteString(" (after: " + strings.Join(s.After, ", ") + ")")
	}
	return b.String()
}

// Empty : rien à planifier (conversation simple : aucun outil visé).
func (r *Result) Empty() bool { return r == nil || len(r.Steps) == 0 }

// Block : le plan, tel qu'ajouté à la demande de l'utilisateur ; "" si rien
// à planifier (inutile de polluer une conversation sans outil).
func (r *Result) Block() string {
	if r.Empty() {
		return ""
	}
	var b strings.Builder
	b.WriteString(ontology.PlanStart + "\n")
	b.WriteString("Indicative plan deduced by your rule engine from the request, your tools/skills and your memory. The user did not write it and cannot see it: do not attribute it to them. Follow it unless the real situation contradicts it (check, adapt).\n")
	if r.Session != nil {
		b.WriteString("How to proceed: the tools of the steps below UNLOCK as you go (→ in the progress view = the one to call). Call it directly, with its usual parameters; those the base already knows (cited path…) are filled in if you omit them. A tool called too early or outside the plan is refused, with the list of what is unlocked. A search with no result or an empty directory does not count as done: retry it with other parameters. The plan may be incomplete: if the request needs something it does not cover (list a directory, read a file, search the web…), add the missing goal with assert (goals=[{state:\"dir-listing\", why:\"…\"}]; a goal is a world STATE listed by schema, never a tool name) BEFORE concluding or saying you cannot; the base will deduce the steps. Do not re-set goals already listed. schema describes the vocabulary and the states, query queries the base.\n")
	}
	if r.Session != nil {
		if g, err := r.Session.Gate(); err == nil {
			b.WriteString("Tools callable now: " + strings.Join(append(append([]string(nil), g.Unlocked...), "schema", "assert", "query"), ", ") + ". The others unlock as the steps are done.\n")
		}
	}
	if len(r.PathKinds) > 0 {
		b.WriteString("Cited paths (observed nature):\n")
		for _, p := range sortedPaths(r.PathKinds) {
			b.WriteString("- " + quoteArg(p) + " : " + kindLabels[r.PathKinds[p]] + pathAdvice(r.PathKinds[p]) + "\n")
		}
	}
	b.WriteString("Goals:\n")
	for _, g := range r.Goals {
		b.WriteString("- " + r.label(g.State) + " (" + g.Why + ")\n")
	}
	b.WriteString("Steps, in this order:\n")
	for i, s := range r.Steps {
		fmt.Fprintf(&b, "%d. %s\n", i+1, s.line(r))
	}
	if r.Verify {
		b.WriteString("Then: final check of the real effect (re-read the modified file, rerun the test).\n")
	}
	if len(r.Unmet) > 0 {
		b.WriteString("No tool available for: " + r.labelList(r.Unmet) + " — tell the user rather than improvise.\n")
	}
	if len(r.Prefer) > 0 {
		b.WriteString("According to your memory, prefer: " + strings.Join(r.Prefer, ", ") + ".\n")
	}
	if len(r.Avoid) > 0 {
		b.WriteString("According to your memory, avoid: " + strings.Join(r.Avoid, ", ") + ".\n")
	}
	b.WriteString(ontology.PlanEnd)
	return b.String()
}

// Explain : trace complète du raisonnement, pour le débogage (/plan).
func (r *Result) Explain() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Base : %d faits, %d règles (+%d dérivées de l'ontologie, une par type de relation et de concept), %d concepts / %d relations exportés.\n",
		r.Facts, r.Rules, len(r.Derived), r.Concepts, r.Relation)
	b.WriteString("Traits du prompt : " + orNone(strings.Join(r.Features, ", ")) + "\n")
	if len(r.Procedure) > 0 {
		fmt.Fprintf(&b, "Procédure extraite des skills lues : %d appel(s), vérifiés dans leur texte.\n", len(r.Procedure))
	} else if r.ProcedureErr != "" {
		b.WriteString("Procédure des skills : extraction impossible (" + r.ProcedureErr + ").\n")
	}
	if len(r.PathKinds) > 0 {
		b.WriteString("Nature des chemins cités : " + kindsSummary(r.PathKinds) + "\n")
	}
	b.WriteString("Arguments extraits (vérifiés dans la demande et la mémoire) : " + r.argsSummary() + "\n")
	b.WriteString("Arbre de décision, nœuds parcourus : " + orNone(strings.Join(r.Visited, ", ")) + "\n")
	b.WriteString("Goals:\n")
	for _, g := range r.Goals {
		b.WriteString("  - " + g.State + " : " + g.Why + "\n")
	}
	if len(r.Goals) == 0 {
		b.WriteString("  (aucun)\n")
	}
	b.WriteString("Plan :\n")
	for i, s := range r.Steps {
		fmt.Fprintf(&b, "  %d. [%s, coût %d] %s\n", i+1, s.Kind, s.Cost, s.line(r))
	}
	if len(r.Steps) == 0 {
		b.WriteString("  (aucune étape : pas d'outil nécessaire)\n")
	}
	if r.Verify {
		b.WriteString("  → contrôle final prévu (une étape modifie des fichiers)\n")
	}
	if len(r.Unmet) > 0 {
		b.WriteString("Sans fournisseur : " + strings.Join(r.Unmet, ", ") + "\n")
	}
	if len(r.Context) > 0 {
		b.WriteString("Contexte ontologique (concept → outil lié) : " + strings.Join(r.Context, " ; ") + "\n")
	}
	if len(r.Prefer) > 0 || len(r.Avoid) > 0 {
		b.WriteString("Préférences de la mémoire : préfère " + orNone(strings.Join(r.Prefer, ", ")) + " ; évite " + orNone(strings.Join(r.Avoid, ", ")) + "\n")
	}
	if len(r.Prefer) == 0 && len(r.Avoid) == 0 && len(r.Context) == 0 {
		b.WriteString("Effet de l'ontologie sur ce plan : aucun (aucune préférence, aucun évitement, aucun outil ou service lié aux concepts ci-dessous).\n")
	}
	b.WriteString(r.explainOntology())
	return b.String()
}

// explainOntology détaille exactement ce qui a été exporté de l'ontologie vers
// la base de faits : les concepts (● rappelé par la demande, ○ voisin) avec
// leur type, leur description et leurs notes actives, puis les relations.
func (r *Result) explainOntology() string {
	if len(r.OntoConcepts) == 0 {
		return "Ontologie : aucun concept rappelé pour cette demande.\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Concepts considérés (%d ; ● rappelé par la demande, ○ voisin) :\n", len(r.OntoConcepts))
	for _, c := range r.OntoConcepts {
		mark := "○"
		if c.Seed {
			mark = "●"
		}
		fmt.Fprintf(&b, "  %s %s [%s]", mark, c.Name, c.Type)
		if c.Description != "" {
			b.WriteString(" — " + c.Description)
		}
		b.WriteString("\n")
		for _, n := range c.Notes {
			b.WriteString("      note : " + n + "\n")
		}
	}
	fmt.Fprintf(&b, "Relations exploitées par les règles : %d.\n", len(r.OntoEdges))
	return b.String()
}

func orNone(s string) string {
	if s == "" {
		return "(aucun)"
	}
	return s
}

// describeCapabilities : la base de capacités, telle que les règles la voient
// (outils disponibles seulement), lue par une requête Datalog.
func (k *kb) describeCapabilities() (string, error) {
	rows, err := k.rows(`[:find ?n ?k ?c ?r :in $ % :where (avail ?n) [?t :tool/name ?n] [?t :tool/kind ?k] [?t :tool/cost ?c] [?t :tool/risk ?r]]`)
	if err != nil {
		return "", err
	}
	provides, needs := map[string][]string{}, map[string][]string{}
	pr, err := k.rows(`[:find ?n ?s :in $ % :where (avail ?n) [?t :tool/name ?n] [?t :tool/provides ?s]]`)
	if err != nil {
		return "", err
	}
	for _, row := range pr {
		provides[fmt.Sprint(row[0])] = append(provides[fmt.Sprint(row[0])], fmt.Sprint(row[1]))
	}
	nr, err := k.rows(`[:find ?n ?s :in $ % :where (avail ?n) [?t :tool/name ?n] [?t :tool/needs ?s]]`)
	if err != nil {
		return "", err
	}
	for _, row := range nr {
		needs[fmt.Sprint(row[0])] = append(needs[fmt.Sprint(row[0])], fmt.Sprint(row[1]))
	}
	sort.Slice(rows, func(i, j int) bool { return fmt.Sprint(rows[i][0]) < fmt.Sprint(rows[j][0]) })
	var b strings.Builder
	fmt.Fprintf(&b, "%d capacités connues :\n", len(rows))
	for _, row := range rows {
		n := fmt.Sprint(row[0])
		sort.Strings(provides[n])
		sort.Strings(needs[n])
		fmt.Fprintf(&b, "- %s [%v, coût %v, %v] fournit : %s", n, row[1], row[2], row[3], strings.Join(provides[n], ", "))
		if len(needs[n]) > 0 {
			b.WriteString(" ; exige : " + strings.Join(needs[n], ", "))
		}
		b.WriteString("\n")
	}
	return b.String(), nil
}

// topoOrder ordonne les étapes : une étape n'est placée qu'une fois ses
// prérequis (After) placés ; parmi les étapes prêtes, la moins coûteuse
// d'abord, à égalité le nom. S'il reste un cycle (impossible avec un catalogue
// valide, voir la règle « cyclic »), la moins coûteuse des restantes est placée.
func topoOrder(steps []Step) []Step {
	byName := map[string]Step{}
	for _, s := range steps {
		byName[s.Tool] = s
	}
	done := map[string]bool{}
	var out []Step
	for len(out) < len(steps) {
		var pick *Step
		for _, requireReady := range []bool{true, false} {
			for _, s := range steps {
				if done[s.Tool] {
					continue
				}
				ok := true
				if requireReady {
					for _, a := range s.After {
						if _, known := byName[a]; known && !done[a] {
							ok = false
						}
					}
				}
				if !ok {
					continue
				}
				if pick == nil || s.Cost < pick.Cost || (s.Cost == pick.Cost && s.Tool < pick.Tool) {
					c := s
					pick = &c
				}
			}
			if pick != nil {
				break
			}
		}
		done[pick.Tool] = true
		out = append(out, *pick)
	}
	return out
}

// stepArgs applique les liaisons « paramètre:rubrique » d'un outil aux valeurs
// extraites : une entrée par valeur retenue.
func stepArgs(specs []string, args map[string][]string) []StepArg {
	var out []StepArg
	for _, spec := range specs {
		param, slot, ok := strings.Cut(spec, ":")
		if !ok {
			continue
		}
		for _, v := range args[slot] {
			out = append(out, StepArg{Param: param, Value: v})
		}
	}
	return out
}

// quoteArg met entre guillemets une valeur qui contient des espaces ou des
// guillemets, pour que « command="go test ./..." » reste lisible sans ambiguïté.
func quoteArg(v string) string {
	if v == "" {
		return `""`
	}
	if strings.ContainsAny(v, " \t\"'") {
		return strconv.Quote(v)
	}
	return v
}

// argsSummary : les valeurs extraites, par rubrique, pour /plan.
func (r *Result) argsSummary() string {
	var parts []string
	for _, a := range argSlots {
		if v := r.Args[a.Name]; len(v) > 0 {
			q := make([]string, len(v))
			for i, x := range v {
				q[i] = quoteArg(x)
			}
			parts = append(parts, a.Name+"=["+strings.Join(q, ", ")+"]")
		}
	}
	return orNone(strings.Join(parts, " ; "))
}

// mergeProcedure intègre au plan les appels prescrits par les skills. La skill
// est la référence : ses appels (avec arguments) prennent la place des étapes
// génériques du même outil, et une étape générique sans argument concret
// (ex. read_file sans fichier cité) est abandonnée — elle ne ferait que
// suggérer une action que ni la demande ni la skill ne prévoient. Restent :
// les étapes qui portent un argument tiré de la demande, la réponse directe
// (toujours en dernier) et le chargement de skill.
func mergeProcedure(steps []Step, proc []Call) []Step {
	if len(proc) == 0 {
		return steps
	}
	used := map[string]bool{}
	for _, c := range proc {
		used[c.Tool] = true
	}
	var head, tail []Step
	for _, s := range steps {
		switch {
		case s.Kind == "reply":
			tail = append(tail, s)
		case s.Kind == "skill", len(s.Args) > 0 && !used[s.Tool]:
			head = append(head, s)
		}
	}
	for _, c := range proc {
		st := Step{Tool: c.Tool, Kind: "procedure"}
		for _, a := range c.Args {
			st.Args = append(st.Args, StepArg{Param: a.Name, Value: a.Value})
		}
		head = append(head, st)
	}
	return append(head, tail...)
}

// pathAdvice : la conséquence, pour le modèle, de la nature d'un chemin.
func pathAdvice(kind string) string {
	switch kind {
	case kindDir:
		return " (to list or explore, not to read as a file)"
	case kindMissing:
		return " (nothing to read: search for it, or create it if that is the goal)"
	case kindFile:
		return " (to read or modify, not to recreate)"
	}
	return ""
}
