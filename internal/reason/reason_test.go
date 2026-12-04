package reason

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/wbrown/janus-datalog/datalog"

	"bot/internal/ontology"
	"bot/internal/skills"
)

var testTools = []ToolSpec{
	{Name: "read_file"}, {Name: "list_dir"}, {Name: "search_files"}, {Name: "create_file"},
	{Name: "edit_file"}, {Name: "edit_json"}, {Name: "browser_fetch"}, {Name: "run_shell"},
	{Name: "run_claude"}, {Name: "math"}, {Name: "request_directory_access"}, {Name: "query_ontology"}, {Name: "add_note"},
	{Name: "update_concept"},
	{Name: "mcp_slack_post", Description: `[serveur MCP "slack"] poste un message`},
	{Name: "mcp_slack_read", Description: `[serveur MCP "slack"] lit un canal`},
}

// fake : un classifieur qui répond ce que le LLM répondrait pour la demande.
func fake(traits ...string) fakeClassifier {
	m := map[string]bool{}
	for _, w := range traits {
		if !strings.Contains(w, "-") {
			w = "wants-" + w
		}
		m[w] = true
	}
	return fakeClassifier{traits: m}
}

func engineWith(c Classifier) *Engine {
	e := New(nil)
	e.Classifier = c
	// Par défaut, nature des chemins « non vérifiée » : les tests ne dépendent pas
	// du système de fichiers (voir les tests de nature de chemin).
	e.Stat = func(string) string { return kindUnknown }
	return e
}

func reasonOn(t *testing.T, in Input, c Classifier) *Result {
	t.Helper()
	if in.Tools == nil {
		in.Tools = testTools
	}
	r, err := engineWith(c).Reason(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func toolNames(r *Result) []string {
	var out []string
	for _, s := range r.Steps {
		out = append(out, s.Tool)
	}
	return out
}

func eq(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestPlans(t *testing.T) {
	cases := []struct {
		name, prompt string
		classified   []string // les traits que le LLM trouve dans la demande
		targets      []string // capacités qu'il juge visées
		want         []string
		verify       bool
	}{
		{"lecture avec chemin", "Lis le fichier /etc/hosts", []string{"read", "has-path"}, nil, []string{"request_directory_access", "read_file"}, false},
		{"lecture sans chemin : on le cherche", "montre moi le contenu du fichier de config", []string{"read"}, nil, []string{"request_directory_access", "search_files", "read_file"}, false},
		{"édition : lire puis éditer", "Modifie /tmp/a.go pour renommer la fonction", []string{"edit", "has-path"}, nil, []string{"request_directory_access", "read_file", "edit_file"}, true},
		{"édition JSON", "modifie /tmp/conf.json et ajoute une clé", []string{"edit", "has-path", "has-json"}, nil, []string{"request_directory_access", "edit_json"}, true},
		{"création : vérifier le répertoire", "crée le fichier /tmp/notes.txt", []string{"create", "has-path"}, nil, []string{"list_dir", "request_directory_access", "create_file"}, true},
		{"URL", "résume https://example.com/page", []string{"has-url"}, nil, []string{"browser_fetch"}, false},
		{"web sans URL", "cherche sur le web la dernière version de go", []string{"web"}, nil, []string{"browser_fetch"}, false},
		{"calcul", "calcule 12 * 7", []string{"calc"}, nil, []string{"math"}, false},
		{"expression arithmétique seule", "12 * 7 ?", []string{"has-expression"}, nil, []string{"math"}, false},
		{"commande", "lance les tests", []string{"run"}, nil, []string{"run_shell"}, false},
		{"mémoire", "retiens que je préfère les tabulations", []string{"remember"}, nil, []string{"add_note"}, false},
		{"service MCP", "envoie un message à l'équipe", nil, []string{"mcp_slack_*"}, []string{"mcp_slack_*"}, false},
		{"délégation", "implémente une nouvelle fonctionnalité dans le projet", []string{"delegate"}, nil, []string{"run_claude"}, false},
		{"plusieurs objectifs", "lis /tmp/a.txt puis lance les tests", []string{"read", "run", "has-path"}, nil, []string{"request_directory_access", "read_file", "run_shell"}, false},
		{"modifier puis tester", "modifie /tmp/a.go puis lance les tests", []string{"edit", "run", "has-path"}, nil, []string{"request_directory_access", "read_file", "edit_file", "run_shell"}, true},
		// Présenter un contenu = répondre dans la conversation, JAMAIS un fichier.
		{"rapport à lire : réponse directe, pas de fichier", "fais-moi un rapport de management pour mon supérieur", []string{"present"}, nil, []string{"reply"}, false},
		{"synthèse d'un fichier : lire puis répondre", "lis /tmp/a.txt et fais-en une synthèse", []string{"read", "present", "has-path"}, nil, []string{"request_directory_access", "read_file", "reply"}, false},
		{"fichier explicitement réclamé", "écris le rapport dans /tmp/r.md", []string{"create", "present", "has-path"}, nil, []string{"list_dir", "request_directory_access", "create_file", "reply"}, true},
		{"bavardage : aucun outil", "bonjour, ça va ?", nil, nil, nil, false},
		// « chercher » + « web » : ce n'est pas une recherche de fichier.
		{"cherche sur internet n'est pas une recherche de fichier", "cherche sur internet la météo", []string{"find", "web"}, nil, []string{"browser_fetch"}, false},
		{"recherche locale", "trouve où est défini Foo", []string{"find"}, nil, []string{"request_directory_access", "search_files"}, false},
		{"formulation libre", "jette un oeil à /tmp/a.txt", []string{"read", "has-path"}, nil, []string{"request_directory_access", "read_file"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cl := fake(c.classified...)
			cl.targets = c.targets
			// « has-path » : le classifieur doit aussi EXTRAIRE le chemin cité (il
			// n'est tenu pour connu que s'il est extrait et vérifié dans la demande).
			for _, tr := range c.classified {
				if tr == "has-path" {
					for _, w := range strings.Fields(c.prompt) {
						if strings.HasPrefix(w, "/") {
							cl = cl.withArgs("paths", w)
						}
					}
				}
			}
			r := reasonOn(t, Input{Prompt: c.prompt}, cl)
			eq(t, toolNames(r), c.want)
			if r.Verify != c.verify {
				t.Errorf("Verify = %v, want %v", r.Verify, c.verify)
			}
			if len(c.want) == 0 && r.Block() != "" {
				t.Errorf("bloc non vide pour une demande sans outil : %q", r.Block())
			}
		})
	}
}

// Sans run_shell, la lecture passe toujours par read_file ; sans read_file,
// run_shell (coût 4) prend le relais : le plan suit les capacités réellement
// disponibles.
func TestPlanFollowsAvailableTools(t *testing.T) {
	var noRead []ToolSpec
	for _, tl := range testTools {
		if tl.Name != "read_file" {
			noRead = append(noRead, tl)
		}
	}
	r, err := engineWith(fake("read")).Reason(context.Background(), Input{Prompt: "lis /tmp/a.txt", Tools: noRead})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, toolNames(r), []string{"run_shell"})

	r, err = engineWith(fake("read")).Reason(context.Background(), Input{Prompt: "lis /tmp/a.txt", Tools: []ToolSpec{{Name: "math"}}})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, r.Unmet, []string{"file-content"})
	if !r.Empty() {
		t.Errorf("aucune étape attendue : %v", toolNames(r))
	}
}

func TestSkillsComeFirst(t *testing.T) {
	sk := []skills.Skill{{Name: "deploiement", Description: "déployer l'application", Path: "/w/skills/deploiement/SKILL.md"}}
	c := fake("run")
	c.skills = []string{"deploiement"}
	r := reasonOn(t, Input{Prompt: "lance le déploiement", Skills: sk}, c)
	eq(t, toolNames(r), []string{"skill:deploiement", "run_shell"})
	if !strings.Contains(r.Block(), "read_file /w/skills/deploiement/SKILL.md") {
		t.Errorf("bloc : %s", r.Block())
	}
	// Une skill que le classifieur n'a pas retenue n'est pas planifiée, même si
	// des mots de la demande recoupent son nom.
	r = reasonOn(t, Input{Prompt: "lance le déploiement", Skills: sk}, fake("run"))
	eq(t, toolNames(r), []string{"run_shell"})
}

func TestOrderIsTopological(t *testing.T) {
	// Chaîne la plus longue du catalogue : create_file ← (path-known, dir-listing).
	r := reasonOn(t, Input{Prompt: "crée le fichier foo.txt"}, fake("create"))
	pos := map[string]int{}
	for i, s := range r.Steps {
		pos[s.Tool] = i
	}
	for _, s := range r.Steps {
		for _, a := range s.After {
			if pos[a] >= pos[s.Tool] {
				t.Errorf("%s doit passer après %s : %v", s.Tool, a, toolNames(r))
			}
		}
	}
}

// allCatalogTools : tous les outils décrits par kb/capabilities.edn, comme
// s'ils étaient tous proposés.
func allCatalogTools() []ToolSpec {
	var out []ToolSpec
	for n := range catalogNames() {
		out = append(out, ToolSpec{Name: n})
	}
	return out
}

// La base de connaissances (kb/*.edn) est validée par des règles Datalog : chaque
// prédicat de validation doit être vide.
func TestKnowledgeBaseIsValid(t *testing.T) {
	caps := buildCapabilities(allCatalogTools(), nil)
	feats := extractFeatures(caps, Input{}, nil)
	k, err := newKB(caps, feats, ontology.Facts{})
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	for _, pred := range []string{"?a :where (cyclic ?a)", "?n ?c :where (dt-dangling ?n ?c)", "?n :where (dt-malformed ?n)",
		"?n :where (dt-orphan ?n)", "?g :where (dt-unlabelled ?g)", "?s :where (unlabelled-state ?s)", "?s :where (pk-unlabelled ?s)"} {
		rows, err := k.rows("[:find " + strings.Replace(pred, ":where", ":in $ % :where", 1) + "]")
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 0 {
			t.Errorf("%s : %v", pred, rows)
		}
	}
	// Chaque test de l'arbre doit être un trait que l'analyse du prompt produit.
	tested, err := k.strs(`[:find ?t :in $ % :where (dt-tested ?t)]`)
	if err != nil {
		t.Fatal(err)
	}
	if len(tested) == 0 {
		t.Fatal("aucun test dans l'arbre")
	}
	for _, name := range tested {
		if _, ok := feats.Set[name]; !ok && !pathTraits()[name] {
			t.Errorf("l'arbre teste le trait %q, que l'analyse du prompt ne produit pas", name)
		}
	}
}

// Les règles de validation détectent bien un arbre cassé.
func TestValidationRulesDetectProblems(t *testing.T) {
	caps := buildCapabilities(allCatalogTools(), nil)
	k, err := newKB(caps, extractFeatures(caps, Input{}, nil), ontology.Facts{})
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	tx := k.d.NewTransaction()
	bad := datalog.NewIdentity("dt:bad")
	tx.Add(bad, datalog.NewKeyword(":dt/id"), "bad")
	tx.Add(bad, datalog.NewKeyword(":dt/yes"), "nope")
	loop := datalog.NewIdentity("tool:loop")
	tx.Add(loop, datalog.NewKeyword(":tool/name"), "loop")
	tx.Add(loop, datalog.NewKeyword(":tool/needs"), "x")
	tx.Add(loop, datalog.NewKeyword(":tool/provides"), "x")
	other := datalog.NewIdentity("tool:other")
	tx.Add(other, datalog.NewKeyword(":tool/name"), "other")
	tx.Add(other, datalog.NewKeyword(":tool/needs"), "y")
	tx.Add(other, datalog.NewKeyword(":tool/provides"), "z")
	tx.Add(loop, datalog.NewKeyword(":tool/needs"), "z")
	tx.Add(other, datalog.NewKeyword(":tool/provides"), "x")
	tx.Add(loop, datalog.NewKeyword(":tool/provides"), "y")
	if _, err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for pred, want := range map[string]string{
		"[:find ?n :in $ % :where (dt-malformed ?n)]":   "bad",
		"[:find ?n :in $ % :where (dt-orphan ?n)]":      "bad",
		"[:find ?c :in $ % :where (dt-dangling ?n ?c)]": "nope",
		"[:find ?a :in $ % :where (cyclic ?a)]":         "loop",
	} {
		got, err := k.strs(pred)
		if err != nil || len(got) == 0 || got[0] != want {
			t.Errorf("%s : %v, %v (attendu %s)", pred, got, err, want)
		}
	}
}

func TestEntityParsing(t *testing.T) {
	ents, err := parseEntities(`[{:tool/name "a" :tool/cost 2 :tool/provides ["x" "y"]} {:dt/id "n" :dt/root true}]`)
	if err != nil || len(ents) != 2 || ents[0].id != "tool:a" || ents[1].id != "dt:n" || len(ents[0].attrs) != 4 {
		t.Fatalf("%+v %v", ents, err)
	}
	for _, bad := range []string{`{}`, `[{:foo/bar 1}]`, `[{:tool/name "a" :x/y 1.5}]`, `["a"]`} {
		if _, err := parseEntities(bad); err == nil {
			t.Errorf("%s devrait échouer", bad)
		}
	}
}

func TestOntologyFactsAndRules(t *testing.T) {
	onto := ontology.Facts{
		Concepts: []ontology.FactConcept{
			{Name: "Synapse", Type: "Projet", Seed: true},
			{Name: "Slack", Type: "Outil"},
			{Name: "Alice", Type: "Personne"},
		},
		Edges: []ontology.FactEdge{
			{Src: "Synapse", Rel: "UTILISE", Dst: "Slack"},
			{Src: "Alice", Rel: "TRAVAILLE_SUR", Dst: "Synapse"},
		},
	}
	caps := buildCapabilities(testTools, nil)
	feats := extractFeatures(caps, Input{Recalled: []string{"Synapse"}}, nil)
	k, err := newKB(caps, feats, onto)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	r, err := k.solve(caps, feats, onto)
	if err != nil {
		t.Fatal(err)
	}
	// Synapse UTILISE Slack : Slack (serveur MCP) est préféré et lié au contexte.
	eq(t, r.Prefer, []string{"mcp_slack_*"})
	if len(r.Context) == 0 || !strings.Contains(strings.Join(r.Context, ";"), "slack") {
		t.Errorf("contexte : %v", r.Context)
	}
	// Règles dérivées : un prédicat par type de relation et de concept.
	eq(t, r.Derived, []string{"rel_travaille_sur", "rel_utilise", "is_outil", "is_personne", "is_projet"})
	// Elles s'interrogent comme n'importe quelle règle.
	rows, err := k.rows(`[:find ?a ?b :in $ % :where (rel_utilise ?a ?b)]`)
	if err != nil || len(rows) != 1 || rows[0][0] != "synapse" || rows[0][1] != "slack" {
		t.Errorf("rel_utilise : %v %v", rows, err)
	}
	// Voisinage transitif : Alice est liée à Slack via Synapse.
	rows, err = k.rows(`[:find ?b :in $ % :where (related "alice" ?b)]`)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range rows {
		if row[0] == "slack" {
			found = true
		}
	}
	if !found {
		t.Errorf("related alice → slack : %v", rows)
	}
}

// Une relation « ÉVITE » vers un outil le fait perdre face à son concurrent.
func TestAvoidChangesProvider(t *testing.T) {
	onto := ontology.Facts{
		Concepts: []ontology.FactConcept{{Name: "Moi", Type: "Personne", Seed: true}, {Name: "browser_fetch", Type: "Outil"}},
		Edges:    []ontology.FactEdge{{Src: "Moi", Rel: "EVITE", Dst: "browser_fetch"}},
	}
	caps := buildCapabilities(testTools, nil)
	feats := extractFeatures(caps, Input{Recalled: []string{"Moi"}}, &Intents{Traits: map[string]bool{"wants-web": true}})
	k, err := newKB(caps, feats, onto)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	r, err := k.solve(caps, feats, onto)
	if err != nil {
		t.Fatal(err)
	}
	// browser_fetch (3+10) perd face à run_shell (4).
	eq(t, toolNames(r), []string{"run_shell"})
}

func TestBlockMarkersAreStripped(t *testing.T) {
	r := reasonOn(t, Input{Prompt: "lis /tmp/a.txt"}, fake("read"))
	msg := "lis /tmp/a.txt\n\n" + r.Block()
	if got := ontology.StripRecall(msg); got != "lis /tmp/a.txt" {
		t.Errorf("StripRecall = %q", got)
	}
}

func TestMCPAndGenericTools(t *testing.T) {
	tools := append([]ToolSpec{}, testTools...)
	tools = append(tools, ToolSpec{Name: "weather_now", Description: "Retourne la météo actuelle pour une ville donnée"})
	cl := fake()
	cl.targets = []string{"weather_now"}
	r, err := engineWith(cl).Reason(context.Background(), Input{Prompt: "quelle est la météo actuelle à Lyon ?", Tools: tools})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range r.Steps {
		if s.Tool == "weather_now" {
			found = true
		}
	}
	if !found {
		t.Errorf("outil générique non visé : %v\n%s", toolNames(r), r.Explain())
	}
}

type fakeClassifier struct {
	traits  map[string]bool
	skills  []string
	targets []string
	args    map[string][]string
	calls   []Call
	err     error
}

// Procedure : le faux classifieur « extrait » des appels prescrits par les skills.
func (f fakeClassifier) Procedure(context.Context, string, string, []ToolSpec) ([]Call, error) {
	return f.calls, nil
}

// withArgs : valeurs que le faux classifieur « extrait » de la demande.
func (f fakeClassifier) withArgs(kv ...string) fakeClassifier {
	f.args = map[string][]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		f.args[kv[i]] = append(f.args[kv[i]], kv[i+1])
	}
	return f
}

func (f fakeClassifier) Classify(context.Context, string, []skills.Skill, []Target, Background) (*Intents, error) {
	if f.err != nil {
		return nil, f.err
	}
	in := &Intents{Traits: f.traits, Skills: map[string]bool{}, Targets: map[string]bool{}, Args: f.args}
	for _, n := range f.skills {
		in.Skills[n] = true
	}
	for _, n := range f.targets {
		in.Targets[n] = true
	}
	return in, nil
}

// Sans classifieur, ou s'il échoue : pas de plan (erreur), jamais un plan
// deviné à partir de mots-clés.
func TestNoClassifierNoPlan(t *testing.T) {
	in := Input{Prompt: "lis /tmp/a.txt", Tools: testTools}
	if _, err := New(nil).Reason(context.Background(), in); err == nil {
		t.Error("sans classifieur, Reason doit échouer")
	}
	_, err := engineWith(fakeClassifier{err: context.DeadlineExceeded}).Reason(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "classification des intentions") {
		t.Errorf("classifieur en échec : %v", err)
	}
}

func TestParseIntents(t *testing.T) {
	sk := []skills.Skill{{Name: "deploiement"}, {Name: "notes"}}
	tg := []Target{{Name: "mcp_slack_*"}, {Name: "weather_now"}}
	got, err := parseIntents(`voici : {"wants-read": true, "has-url": true, "wants-run": false, "autre": true, "skills": ["deploiement", "inconnue"], "targets": ["mcp_slack_*", "fantome"]} ok`, sk, tg)
	if err != nil || !got.Traits["wants-read"] || !got.Traits["has-url"] || got.Traits["wants-run"] ||
		!got.Skills["deploiement"] || got.Skills["inconnue"] || !got.Targets["mcp_slack_*"] || got.Targets["fantome"] {
		t.Errorf("got %+v, %v", got, err)
	}
	for _, bad := range []string{"", "pas de json", `{"autre": true}`, `{`} {
		if _, err := parseIntents(bad, sk, tg); err == nil {
			t.Errorf("%q devrait échouer", bad)
		}
	}
	// Le schéma n'accepte que les noms de skills et de capacités déclarés, et
	// exige tous les traits (URL, chemin, JSON, expression compris).
	schema := string(classifySchema(sk, tg))
	for _, want := range []string{`"enum":["deploiement","notes"]`, `"enum":["mcp_slack_*","weather_now"]`, `"has-url"`, `"has-path"`, `"has-json"`, `"has-expression"`} {
		if !strings.Contains(schema, want) {
			t.Errorf("schéma sans %s : %s", want, schema)
		}
	}
	if schema := string(classifySchema(nil, nil)); strings.Contains(schema, "skills") || strings.Contains(schema, "targets") {
		t.Errorf("schéma sans skills ni cibles : %s", schema)
	}
}

// Les skills suivent la même logique que les outils : le classifieur
// reconnaît une demande qu'aucun mot du nom ou de la description ne trahit,
// et la skill est planifiée avant les autres étapes.
func TestSkillsChosenByClassifier(t *testing.T) {
	sk := []skills.Skill{{Name: "deploiement", Description: "mettre en production", Path: "/w/s/SKILL.md"}}
	prompt := "envoie la version 2 chez les clients" // aucun mot en commun avec la skill
	e := engineWith(fakeClassifier{traits: map[string]bool{"wants-run": true}, skills: []string{"deploiement"}})
	r, err := e.Reason(context.Background(), Input{Prompt: prompt, Skills: sk, Tools: testTools})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, toolNames(r), []string{"skill:deploiement", "run_shell"})

	// Déjà lue dans la conversation : plus d'étape de lecture.
	r, err = e.Reason(context.Background(), Input{Prompt: prompt, Skills: sk, SkillsRead: []string{"deploiement"}, Tools: testTools})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, toolNames(r), []string{"run_shell"})
}

// Le plan d'une synthèse dit explicitement de ne pas écrire de fichier.
func TestReportIsPresentedNotWritten(t *testing.T) {
	r := reasonOn(t, Input{Prompt: "fais-moi un rapport"}, fake("present"))
	b := r.Block()
	if !strings.Contains(b, "n'écris AUCUN fichier") || !strings.Contains(b, "contenu présenté dans la conversation") {
		t.Errorf("bloc : %s", b)
	}
	for _, s := range r.Steps {
		if s.Tool == "create_file" || s.Tool == "edit_file" {
			t.Errorf("un rapport à lire ne doit produire aucun fichier : %v", toolNames(r))
		}
	}
}

// /plan détaille exactement les concepts et relations considérés, et dit si
// l'ontologie a eu un effet sur le plan.
func TestExplainListsOntology(t *testing.T) {
	r := &Result{OntoConcepts: []ontology.FactConcept{
		{Name: "Synapse", Type: "Organisation", Description: "éditeur", Seed: true, Notes: []string{"préfère les rapports courts"}},
		{Name: "Slack", Type: "Outil"},
	}, OntoEdges: []ontology.FactEdge{{Src: "Synapse", Rel: "UTILISE", Dst: "Slack"}}, Concepts: 2, Relation: 1, Derived: []string{"rel_utilise"}}
	got := r.Explain()
	for _, want := range []string{"● Synapse [Organisation] — éditeur", "note : préfère les rapports courts", "○ Slack [Outil]", "Effet de l'ontologie sur ce plan : aucun"} {
		if !strings.Contains(got, want) {
			t.Errorf("Explain sans %q :\n%s", want, got)
		}
	}
	if !strings.Contains((&Result{}).Explain(), "aucun concept rappelé") {
		t.Error("ontologie vide")
	}
}

// request_directory_access est un prérequis des outils fichiers qui refusent un
// répertoire non autorisé — mais pas de list_dir, ni d'une commande shell.
func TestDirAccessIsAPrerequisite(t *testing.T) {
	for _, tool := range []string{"read_file", "search_files", "create_file", "edit_file", "edit_json"} {
		k, err := newKB(buildCapabilities(testTools, nil), Features{Set: map[string]bool{}}, ontology.Facts{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := k.strs(`[:find ?s :in $ % :where [?t :tool/name "` + tool + `"] [?t :tool/needs ?s] [(= ?s "dir-access")]]`)
		k.Close()
		if err != nil || len(got) != 1 {
			t.Errorf("%s doit exiger dir-access : %v %v", tool, got, err)
		}
	}
	// Sans request_directory_access disponible, le plan le signale.
	var noAccess []ToolSpec
	for _, tl := range testTools {
		if tl.Name != "request_directory_access" {
			noAccess = append(noAccess, tl)
		}
	}
	r, err := engineWith(fake("read", "has-path")).Reason(context.Background(), Input{Prompt: "lis /tmp/a.txt", Tools: noAccess})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, r.Unmet, []string{"dir-access"})
}

// Une synthèse bâtie sur des notes existantes : chercher (si le chemin est
// inconnu), lire, puis présenter — dans cet ordre.
func TestReportFromNotesSearchesReadsThenPresents(t *testing.T) {
	r := reasonOn(t, Input{Prompt: "rapport sur mes notes de management"}, fake("present", "read"))
	got := strings.Join(toolNames(r), ", ")
	want := "request_directory_access, search_files, read_file, reply"
	if got != want {
		t.Errorf("plan = %s, attendu %s", got, want)
	}
}

// Un chemin cité dans la demande, extrait et vérifié : la recherche est inutile.
func TestVerifiedPathSkipsSearch(t *testing.T) {
	c := fake("present", "read").withArgs("paths", "/tmp/notes")
	r := reasonOn(t, Input{Prompt: "rapport sur les notes de /tmp/notes"}, c)
	eq(t, toolNames(r), []string{"request_directory_access", "read_file", "reply"})
}

// Le modèle peut croire que « le chemin est connu » (ici la mémoire ne donnait
// aucun emplacement : cas des notes de JDR) : sans chemin extrait ET vérifié,
// le plan cherche le fichier au lieu de lire à l'aveugle.
func TestUnverifiedPathMeansSearch(t *testing.T) {
	// Chemin inventé : absent de la demande comme de la mémoire.
	c := fake("present", "read", "find").withArgs("paths", "/home/u/jdr")
	r := reasonOn(t, Input{Prompt: "trouve mes notes de JDR qui mentionnent des Items"}, c)
	eq(t, toolNames(r), []string{"request_directory_access", "search_files", "read_file", "reply"})
	if strings.Contains(r.Block(), "/home/u/jdr") {
		t.Errorf("chemin non vérifié dans le plan :\n%s", r.Block())
	}
}

// Le classifieur reçoit les faits mémorisés, notes d'abord (c'est là que
// figurent les emplacements).
func TestMemoryTextForClassifier(t *testing.T) {
	onto := ontology.Facts{Concepts: []ontology.FactConcept{
		{Name: "Management", Type: "Notion", Seed: true},
		{Name: "Notes de management", Type: "Notion", Notes: []string{"Le dossier est situé à /home/u/Notes/Management."}},
	}}
	got := memoryText(onto)
	if !strings.Contains(got, "/home/u/Notes/Management") {
		t.Errorf("la note manque : %q", got)
	}
	if strings.Index(got, "Notes de management") > strings.Index(got, "- Management") {
		t.Errorf("les concepts à notes viennent d'abord : %q", got)
	}
	if memoryText(ontology.Facts{}) != "" {
		t.Error("sans faits, pas de texte")
	}
}

// Le plan dit QUOI ouvrir et lancer, pas seulement quel outil.
func TestPlanCarriesArguments(t *testing.T) {
	c := fake("read", "run").withArgs("paths", "/tmp/a.txt", "commands", "go test ./...")
	r := reasonOn(t, Input{Prompt: "lis /tmp/a.txt puis lance `go test ./...`"}, c)
	b := r.Block()
	for _, want := range []string{"read_file path=/tmp/a.txt", `run_shell command="go test ./..."`} {
		if !strings.Contains(b, want) {
			t.Errorf("%q manque dans le plan :\n%s", want, b)
		}
	}
	// request_directory_access attend un RÉPERTOIRE : le dossier parent du fichier.
	if !strings.Contains(b, "request_directory_access directory=/tmp —") || strings.Contains(b, "directory=/tmp/a.txt") {
		t.Errorf("request_directory_access doit recevoir le dossier parent :\n%s", b)
	}
	if !strings.Contains(r.Explain(), "paths=[/tmp/a.txt]") {
		t.Errorf("Explain doit lister les arguments :\n%s", r.Explain())
	}
}

// Une valeur que le classifieur a inventée (absente de la demande comme de la
// mémoire) n'arrive jamais dans le plan.
func TestInventedArgumentsAreDropped(t *testing.T) {
	c := fake("read").withArgs("paths", "/etc/shadow", "paths", "/tmp/a.txt")
	r := reasonOn(t, Input{Prompt: "lis /tmp/a.txt"}, c)
	b := r.Block()
	if strings.Contains(b, "/etc/shadow") {
		t.Errorf("valeur inventée dans le plan :\n%s", b)
	}
	if !strings.Contains(b, "path=/tmp/a.txt") {
		t.Errorf("la valeur réelle doit rester :\n%s", b)
	}
}

func TestGroundArgs(t *testing.T) {
	src := "Lance `Go Test ./...` dans /home/u/Notes/Management (voir aussi /tmp/x)"
	got := groundArgs(map[string][]string{
		"commands": {"go  test ./...", "rm -rf /", "go test ./..."},
		"paths":    {"/home/u/notes/management", "/tmp/x", "/a", "/b", "/c"},
	}, src)
	eq(t, got["commands"], []string{"go  test ./..."}) // casse/espaces tolérés, doublon retiré
	eq(t, got["paths"], []string{"/home/u/notes/management", "/tmp/x"})
}

// Sans valeur extraite, l'étape reste sans argument (rien n'est fabriqué).
func TestNoArgumentWhenNoneCited(t *testing.T) {
	r := reasonOn(t, Input{Prompt: "lance les tests"}, fake("run"))
	if strings.Contains(r.Block(), "command=") {
		t.Errorf("aucune commande citée : %s", r.Block())
	}
}

// Un chemin donné par la mémoire (note d'un concept) est un argument valide.
func TestPathFromMemoryIsGrounded(t *testing.T) {
	mem := memoryText(ontology.Facts{Concepts: []ontology.FactConcept{
		{Name: "Notes de management", Type: "Notion", Notes: []string{"Le dossier est situé à /home/u/Notes/Management."}},
	}})
	got := groundArgs(map[string][]string{"paths": {"/home/u/Notes/Management"}}, "rapport sur mes notes", mem)
	eq(t, got["paths"], []string{"/home/u/Notes/Management"})
}

func TestParseIntentsArguments(t *testing.T) {
	in, err := parseIntents(`{"wants-read": true, "arguments": {"paths": [" /tmp/a ", ""], "commands": ["ls"], "urls": [], "queries": [], "expressions": []}}`, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, in.Args["paths"], []string{"/tmp/a"})
	eq(t, in.Args["commands"], []string{"ls"})
}

// Chaque liaison :tool/arg du catalogue est « paramètre:rubrique », avec une
// rubrique que le classifieur sait extraire.
func TestToolArgBindingsAreValid(t *testing.T) {
	slots := map[string]bool{}
	for _, a := range argSlots {
		slots[a.Name] = true
	}
	for _, s := range derivedSlots {
		slots[s] = true
	}
	ents, err := parseEntities(kbText("capabilities.edn"))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range ents {
		for _, av := range e.attrs {
			if av.attr != ":tool/arg" {
				continue
			}
			n++
			param, slot, ok := strings.Cut(fmt.Sprint(av.val), ":")
			if !ok || param == "" || !slots[slot] {
				t.Errorf("%s : liaison invalide %q", e.id, av.val)
			}
		}
	}
	if n == 0 {
		t.Error("aucune liaison :tool/arg dans le catalogue")
	}
}

var procSkill = "Lance exactement cette commande via run_shell avec as_real_user: true et white_list: true :\n" +
	"/w/skills/rapport/fetch.sh\n" +
	"Puis appelle mcp_slack_slack_search_public avec filters: from:<@U1> et keywords: []"

var procTools = []ToolSpec{
	{Name: "run_shell", Params: []string{"as_real_user", "command", "white_list"}},
	{Name: "mcp_slack_slack_search_public", Params: []string{"filters", "keywords"}},
	{Name: "read_file", Params: []string{"path"}},
}

func TestGroundCalls(t *testing.T) {
	calls := []Call{
		{Tool: "run_shell"}, // appel « à vide » : écarté, un autre porte les arguments
		{Tool: "run_shell", Args: []CallArg{
			{"command", "/w/skills/rapport/fetch.sh"},
			{"as_real_user", "true"},
			{"white_list", "true"},
			{"timeout", "99"},       // pas un paramètre de l'outil
			{"command", "rm -rf /"}, // valeur absente de la skill
		}},
		{Tool: "mcp_slack_slack_search_public", Args: []CallArg{{"filters", "from:<@U1>"}, {"keywords", "[]"}, {"filters", "from:<@U2>"}}},
		{Tool: "inconnu"}, // outil hors liste
	}
	got := groundCalls(calls, procTools, procSkill, "fais mon rapport")
	if len(got) != 2 {
		t.Fatalf("appels = %+v", got)
	}
	eq(t, argStrings(got[0]), []string{"command=/w/skills/rapport/fetch.sh", "as_real_user=true", "white_list=true"})
	eq(t, argStrings(got[1]), []string{"filters=from:<@U1>", "keywords=[]"})
}

func argStrings(c Call) []string {
	var out []string
	for _, a := range c.Args {
		out = append(out, a.Name+"="+a.Value)
	}
	return out
}

// La procédure de la skill remplace les étapes génériques : ses appels portent
// leurs arguments, l'étape read_file sans fichier cité disparaît, la réponse
// directe reste en dernier.
func TestProcedureShapesPlan(t *testing.T) {
	c := fake("run", "present", "read")
	c.calls = []Call{
		{Tool: "run_shell", Args: []CallArg{{"command", "/w/skills/rapport/fetch.sh"}, {"as_real_user", "true"}, {"white_list", "true"}}},
		{Tool: "mcp_slack_slack_search_public", Args: []CallArg{{"filters", "from:<@U1>"}, {"keywords", "[]"}}},
	}
	tools := append(append([]ToolSpec{}, testTools...), procTools...)
	r := reasonOn(t, Input{Prompt: "fais mon rapport d'hier", Tools: tools, SkillText: procSkill}, c)
	b := r.Block()
	for _, want := range []string{
		"run_shell command=/w/skills/rapport/fetch.sh as_real_user=true white_list=true — prescrit par la skill",
		"mcp_slack_slack_search_public filters=from:<@U1> keywords=[] — prescrit par la skill",
	} {
		if !strings.Contains(b, want) {
			t.Errorf("%q manque :\n%s", want, b)
		}
	}
	if strings.Contains(b, "read_file") || strings.Contains(b, "search_files") {
		t.Errorf("les étapes génériques sans argument doivent disparaître :\n%s", b)
	}
	if !strings.HasSuffix(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(b), "[FIN DU PLAN]")), "n'écris AUCUN fichier pour présenter ce contenu") {
		t.Errorf("la réponse directe doit rester la dernière étape :\n%s", b)
	}
	if !strings.Contains(r.Explain(), "Procédure extraite des skills lues : 2 appel(s)") {
		t.Errorf("Explain : %s", r.Explain())
	}
}

// Sans skill lue (pas de texte), aucune extraction n'est tentée.
func TestNoProcedureWithoutSkillText(t *testing.T) {
	c := fake("run")
	c.calls = []Call{{Tool: "run_shell", Args: []CallArg{{"command", "x"}}}}
	r := reasonOn(t, Input{Prompt: "lance"}, c)
	if len(r.Procedure) != 0 {
		t.Errorf("procédure inattendue : %+v", r.Procedure)
	}
}

func TestEmptyArgumentIsQuoted(t *testing.T) {
	if quoteArg("") != `""` {
		t.Error("une valeur vide doit s'afficher \"\"")
	}
}

// --- Nature des chemins : fichier, dossier, inexistant -----------------------

// fsOf : un faux système de fichiers pour les tests (chemin → nature).
func fsOf(kinds map[string]string) func(string) string {
	return func(p string) string {
		if k, ok := kinds[p]; ok {
			return k
		}
		return kindMissing
	}
}

func planWithFS(t *testing.T, prompt string, kinds map[string]string, c fakeClassifier) *Result {
	t.Helper()
	e := engineWith(c)
	e.Stat = fsOf(kinds)
	r, err := e.Reason(context.Background(), Input{Prompt: prompt, Tools: testTools})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestOsPathKind(t *testing.T) {
	dir := t.TempDir()
	f := dir + "/a.txt"
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{dir: kindDir, f: kindFile, dir + "/absent": kindMissing, "relatif/x.txt": kindUnknown, "~/x": kindUnknown} {
		if got := osPathKind(p); got != want {
			t.Errorf("osPathKind(%q) = %s, attendu %s", p, got, want)
		}
	}
}

func TestDeriveSlots(t *testing.T) {
	args := map[string][]string{"paths": {"/w/f.txt", "/w/dossier", "/w/nouveau.md"}}
	deriveSlots(args, map[string]string{"/w/f.txt": kindFile, "/w/dossier": kindDir, "/w/nouveau.md": kindMissing})
	eq(t, args["files"], []string{"/w/f.txt"})
	eq(t, args["dirs"], []string{"/w/dossier"})
	eq(t, args["targets"], []string{"/w/f.txt", "/w/nouveau.md"})
	eq(t, args["access-dirs"], []string{"/w", "/w/dossier"}) // le parent des fichiers, sans doublon
}

// Un fichier existant : on le lit directement, sans le chercher.
func TestBranchFile(t *testing.T) {
	r := planWithFS(t, "lis /w/a.txt", map[string]string{"/w/a.txt": kindFile}, fake("read").withArgs("paths", "/w/a.txt"))
	b := r.Block()
	for _, want := range []string{"/w/a.txt : fichier existant", "request_directory_access directory=/w", "read_file path=/w/a.txt"} {
		if !strings.Contains(b, want) {
			t.Errorf("%q manque :\n%s", want, b)
		}
	}
	eq(t, toolNames(r), []string{"request_directory_access", "read_file"})
}

// Un dossier n'est pas un fichier à lire : on y CHERCHE (search_files reçoit le
// dossier et le motif), puis on lit les fichiers trouvés (read_file, sans
// chemin : il n'est pas connu).
func TestBranchDirectory(t *testing.T) {
	c := fake("read", "present").withArgs("paths", "/w/jdr", "queries", "Items")
	r := planWithFS(t, "trouve dans /w/jdr les notes qui parlent d'Items", map[string]string{"/w/jdr": kindDir}, c)
	b := r.Block()
	eq(t, toolNames(r), []string{"request_directory_access", "search_files", "read_file", "reply"})
	for _, want := range []string{"/w/jdr : dossier", "request_directory_access directory=/w/jdr", "search_files path=/w/jdr pattern=Items"} {
		if !strings.Contains(b, want) {
			t.Errorf("%q manque :\n%s", want, b)
		}
	}
	if strings.Contains(b, "read_file path=/w/jdr") {
		t.Errorf("un dossier ne se lit pas avec read_file :\n%s", b)
	}
}

// Un chemin qui n'existe pas : rien à lire, on le cherche (pas de lecture à l'aveugle).
func TestBranchMissing(t *testing.T) {
	r := planWithFS(t, "lis /w/absent.txt", map[string]string{}, fake("read").withArgs("paths", "/w/absent.txt"))
	eq(t, toolNames(r), []string{"request_directory_access", "search_files", "read_file"})
	if !strings.Contains(r.Block(), "/w/absent.txt : n'existe pas") || strings.Contains(r.Block(), "read_file path=/w/absent.txt") {
		t.Errorf("plan :\n%s", r.Block())
	}
}

// Créer un fichier qui existe déjà échouerait (create_file refuse) : le plan
// bascule sur la modification.
func TestBranchCreateOnExistingFile(t *testing.T) {
	r := planWithFS(t, "crée le fichier /w/notes.txt", map[string]string{"/w/notes.txt": kindFile}, fake("create").withArgs("paths", "/w/notes.txt"))
	got := toolNames(r)
	eq(t, got, []string{"request_directory_access", "read_file", "edit_file"})
	if !strings.Contains(r.Block(), "existe déjà") || strings.Contains(r.Block(), "create_file path=") {
		t.Errorf("plan :\n%s", r.Block())
	}
}

// Créer un fichier inexistant : create_file, avec son chemin ; le plan reste celui de la création.
func TestBranchCreateOnMissingFile(t *testing.T) {
	r := planWithFS(t, "crée le fichier /w/neuf.txt", map[string]string{}, fake("create").withArgs("paths", "/w/neuf.txt"))
	eq(t, toolNames(r), []string{"list_dir", "request_directory_access", "create_file"})
	if !strings.Contains(r.Block(), "create_file path=/w/neuf.txt") {
		t.Errorf("plan :\n%s", r.Block())
	}
}

// Créer « dans » un dossier : on liste d'abord son contenu (list_dir reçoit le
// dossier), create_file n'a pas de chemin (le nom reste à choisir).
func TestBranchCreateInDirectory(t *testing.T) {
	r := planWithFS(t, "crée une fiche dans /w/jdr", map[string]string{"/w/jdr": kindDir}, fake("create").withArgs("paths", "/w/jdr"))
	b := r.Block()
	eq(t, toolNames(r), []string{"list_dir", "request_directory_access", "create_file"})
	if !strings.Contains(b, "list_dir path=/w/jdr") || strings.Contains(b, "create_file path=") {
		t.Errorf("plan :\n%s", b)
	}
}

// La nature des chemins est aussi visible dans la trace /plan.
func TestExplainShowsPathKinds(t *testing.T) {
	r := planWithFS(t, "lis /w/a.txt", map[string]string{"/w/a.txt": kindFile}, fake("read").withArgs("paths", "/w/a.txt"))
	if !strings.Contains(r.Explain(), "Nature des chemins cités : /w/a.txt : fichier existant") {
		t.Errorf("Explain :\n%s", r.Explain())
	}
}

func TestCompareFollowedPlan(t *testing.T) {
	plan := &Result{Steps: []Step{
		{Tool: "request_directory_access", Args: []StepArg{{"directory", "/w"}}},
		{Tool: "read_file", Args: []StepArg{{"path", "/w/a.txt"}}},
		{Kind: "reply", Tool: replyTool},
	}}
	c := Compare([]*Result{plan}, []ExecutedCall{
		{"request_directory_access", `{"directory":"/w"}`},
		{"read_file", `{"path":"/w/a.txt"}`},
	})
	if c.Planned != 2 || c.Done != 2 || len(c.Extra) != 0 || c.Reordered {
		t.Fatalf("%+v", c)
	}
	if !strings.Contains(c.Text(), "2/2") || !strings.Contains(c.Text(), "✓") {
		t.Error(c.Text())
	}
}

func TestCompareDeviations(t *testing.T) {
	plan := &Result{Steps: []Step{
		{Tool: "search_files", Args: []StepArg{{"pattern", "Items"}}},
		{Tool: "read_file"},
		{Tool: "edit_file"},
	}}
	c := Compare([]*Result{plan}, []ExecutedCall{
		{"read_file", `{"path":"/x"}`},
		{"search_files", `{"pattern":"Lieux"}`},
		{"run_shell", `{"command":"ls"}`},
	})
	if c.Done != 2 || !c.Reordered || len(c.Extra) != 1 || c.Extra[0].Tool != "run_shell" {
		t.Fatalf("%+v", c)
	}
	txt := c.Text()
	for _, want := range []string{"pattern=Lieux", "non exécutée : edit_file", "hors plan : run_shell", "ordre différent"} {
		if !strings.Contains(txt, want) {
			t.Errorf("%q manque :\n%s", want, txt)
		}
	}
}

// Un load_skill annoncé par le plan initial n'est pas « hors plan » même si
// le plan reconstruit ne le contient plus.
func TestCompareEarlierPlanAnnouncesCall(t *testing.T) {
	first := &Result{Steps: []Step{{Kind: "skill", Tool: "skill:rapport"}}}
	last := &Result{Steps: []Step{{Tool: "run_shell"}}}
	c := Compare([]*Result{first, last}, []ExecutedCall{
		{"load_skill", `{"name":"Rapport"}`},
		{"run_shell", `{"command":"x"}`},
	})
	if c.Done != 1 || len(c.Extra) != 0 {
		t.Fatalf("%+v", c)
	}
}
