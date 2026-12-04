package reason

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func openSession(t *testing.T, kinds map[string]string) *Session {
	t.Helper()
	e := engineWith(fake("read"))
	e.Stat = fsOf(kinds)
	r, err := e.Reason(context.Background(), Input{Prompt: "lis le dossier", Tools: testTools, KeepBase: true})
	if err != nil {
		t.Fatal(err)
	}
	if r.Session == nil {
		t.Fatal("session attendue (KeepBase)")
	}
	t.Cleanup(r.Session.Close)
	return r.Session
}

func TestNoSessionWithoutKeepBase(t *testing.T) {
	r := reasonOn(t, Input{Prompt: "lis /tmp/a.txt"}, fake("read"))
	if r.Session != nil {
		t.Error("pas de session sans KeepBase")
	}
}

func TestSessionQueriesTheCore(t *testing.T) {
	s := openSession(t, nil)
	out, err := s.Query(`[:find ?n ?s :in $ % :where (step ?n ?s)]`)
	if err != nil || !strings.Contains(out, "read_file") {
		t.Fatalf("%q %v", out, err)
	}
}

func TestAssertRejectsHarnessAttributes(t *testing.T) {
	s := openSession(t, nil)
	_, err := s.Assert(`[:p1 :path/kind "dir"]`, "")
	if err == nil || !strings.Contains(err.Error(), "reserved for the harness") {
		t.Fatalf("le modèle ne peut pas affirmer la nature d'un chemin : %v", err)
	}
	if _, err := s.Assert(`[:p1 :obs/ok true]`, ""); err == nil {
		t.Error(":obs/* est réservé au harnais")
	}
	if _, err := s.Assert(`[:p1 :zzz/inconnu "x"]`, ""); err == nil || !strings.Contains(err.Error(), "allowed attributes") {
		t.Errorf("attribut inconnu : %v", err)
	}
	if _, err := s.Assert(`pas un fait`, ""); err == nil {
		t.Error("fait illisible")
	}
}

func TestAssertRulesMustBeInLLMNamespace(t *testing.T) {
	s := openSession(t, nil)
	for _, bad := range []string{
		`[(step ?n ?s) [?x :goal/state ?s] [?t :tool/name ?n]]`,
		`[(known ?s) [?x :goal/state ?s]]`,
		`(llm-x ?a)`,
	} {
		if _, err := s.Assert("", bad); err == nil {
			t.Errorf("règle acceptée : %s", bad)
		}
	}
	// Une règle hors espace ne laisse rien derrière elle (tout ou rien).
	if _, err := s.Assert(`[:g1 :goal/state "web-content"]`, `[(step ?n ?s) [?x :goal/state ?s]]`); err == nil {
		t.Fatal("refus attendu")
	}
	out, _ := s.Query(`[:find ?s :in $ % :where [?g :goal/state ?s]]`)
	if strings.Contains(out, "web-content") {
		t.Errorf("faits posés malgré l'erreur : %s", out)
	}
}

func TestAssertFactsAndRuleOnTheCoreOutput(t *testing.T) {
	s := openSession(t, nil)
	if _, err := s.Assert(`[:g9 :goal/state "web-content"]`+"\n"+`[:g9 :goal/why "cours demandé"]`, ""); err != nil {
		t.Fatal(err)
	}
	out, err := s.Query(`[:find ?n :in $ % :where (step ?n ?s)]`)
	if err != nil || !strings.Contains(out, "browser_fetch") {
		t.Fatalf("un objectif posé par le modèle doit produire une étape : %q %v", out, err)
	}
	if _, err := s.Assert(`[:f1 :file/name "Lieux.md"]`+"\n"+`[:f2 :file/name "PNJ.md"]`,
		`[(llm-lieux ?n) [?f :file/name ?n] [(= ?n "Lieux.md")]]`); err != nil {
		t.Fatal(err)
	}
	out, err = s.Query(`[:find ?n :in $ % :where (llm-lieux ?n)]`)
	if err != nil || !strings.Contains(out, "Lieux.md") || strings.Contains(out, "PNJ.md") {
		t.Fatalf("règle du modèle : %q %v", out, err)
	}
	// Les entités sont lisibles.
	out, _ = s.Query(`[:find ?g :in $ % :where [?g :goal/state "web-content"]]`)
	if !strings.Contains(out, "g9") {
		t.Errorf("entité illisible : %q", out)
	}
}

func TestPathKindIsObservedNotClaimed(t *testing.T) {
	s := openSession(t, map[string]string{"/w/jdr": kindDir})
	if _, err := s.Assert(`[:p1 :path/value "/w/jdr"]`+"\n"+`[:p2 :path/value "/w/absent"]`, ""); err != nil {
		t.Fatal(err)
	}
	out, err := s.Query(`[:find ?v ?k :in $ % :where [?p :path/value ?v] [?p :path/kind ?k]]`)
	if err != nil || !strings.Contains(out, "/w/jdr | dir") || !strings.Contains(out, "/w/absent | missing") {
		t.Fatalf("nature constatée par le harnais : %q %v", out, err)
	}
}

func TestObserveListDirAddsFacts(t *testing.T) {
	s := openSession(t, map[string]string{"/w/jdr": kindDir})
	s.Observe("list_dir", `{"path":"/w/jdr"}`, "01 - Lieux.md\n05 - Cartes/\nREADME.md", nil)
	out, err := s.Query(`[:find ?n :in $ % :where [?f :file/name ?n] [?f :file/dir "/w/jdr"]]`)
	if err != nil || !strings.Contains(out, "01 - Lieux.md") || !strings.Contains(out, "05 - Cartes") {
		t.Fatalf("%q %v", out, err)
	}
	out, _ = s.Query(`[:find ?n :in $ % :where [?f :file/name ?n] [?f :file/isdir true]]`)
	if !strings.Contains(out, "05 - Cartes") || strings.Contains(out, "README") {
		t.Errorf("sous-dossiers : %q", out)
	}
	out, _ = s.Query(`[:find ?t ?ok :in $ % :where [?c :obs/tool ?t] [?c :obs/ok ?ok]]`)
	if !strings.Contains(out, "list_dir | true") {
		t.Errorf("appel consigné : %q", out)
	}
	s.Observe("read_file", `{"path":"/w/x"}`, "", errors.New("refusé"))
	out, _ = s.Query(`[:find ?ok :in $ % :where [?c :obs/tool "read_file"] [?c :obs/ok ?ok]]`)
	if !strings.Contains(out, "false") {
		t.Errorf("échec consigné : %q", out)
	}
}

func TestInheritReplaysModelFactsRulesAndObservations(t *testing.T) {
	a := openSession(t, map[string]string{"/w": kindDir})
	if _, err := a.Assert(`[:g1 :goal/state "web-content"]`, `[(llm-w ?s) [?g :goal/state ?s]]`); err != nil {
		t.Fatal(err)
	}
	a.Observe("list_dir", `{"path":"/w"}`, "a.md", nil)
	b := openSession(t, map[string]string{"/w": kindDir})
	b.Inherit(a)
	out, err := b.Query(`[:find ?s :in $ % :where (llm-w ?s)]`)
	if err != nil || !strings.Contains(out, "web-content") {
		t.Fatalf("règles et faits rejoués : %q %v", out, err)
	}
	out, _ = b.Query(`[:find ?n :in $ % :where [?f :file/name ?n]]`)
	if !strings.Contains(out, "a.md") {
		t.Errorf("observations rejouées : %q", out)
	}
}

func TestQueryGuards(t *testing.T) {
	s := openSession(t, nil)
	if _, err := s.Query(`pas une requête`); err == nil {
		t.Error("requête invalide acceptée")
	}
	if _, err := s.Query(`[:find ?x :in $ % :where (regle-inconnue ?x)]`); err == nil {
		t.Error("règle inconnue acceptée")
	}
	for i := 0; i < 130; i++ {
		_, _ = s.Assert(`[:e`+strings.Repeat("x", 1)+string(rune('a'+i%26))+string(rune('a'+i/26))+` :file/name "n`+strings.Repeat("y", i%7)+string(rune('a'+i%26))+string(rune('a'+i/26))+`"]`, "")
	}
	out, _ := s.Query(`[:find ?n :in $ % :where [?f :file/name ?n]]`)
	if !strings.Contains(out, "more line(s)") {
		t.Errorf("résultat non plafonné : %.200s", out)
	}
}

func TestSchemaListsVocabulary(t *testing.T) {
	s := openSession(t, nil)
	sc := s.Schema()
	for _, want := range []string{":goal/state", "Reserved for the harness", ":path/kind", "llm-", "(step ?tool ?state)", "file-content"} {
		if !strings.Contains(sc, want) {
			t.Errorf("%q manque :\n%s", want, sc)
		}
	}
}

func TestAssertHintsMissingEntity(t *testing.T) {
	s := openSession(t, nil)
	_, err := s.Assert(`[:goal/state "dir-listing"]`, "")
	if err == nil || !strings.Contains(err.Error(), "the entity is missing") || !strings.Contains(err.Error(), `[:g1 :goal/state "dir-listing"]`) {
		t.Fatalf("%v", err)
	}
}

func TestProgressViewAndUpdates(t *testing.T) {
	e := engineWith(fake("read"))
	r, err := e.Reason(context.Background(), Input{Prompt: "lis /w/a.txt", Tools: testTools, KeepBase: true})
	if err != nil {
		t.Fatal(err)
	}
	s := r.Session
	defer s.Close()
	if s.Update() != "" {
		t.Error("le premier Update pose la référence et ne dit rien")
	}
	if s.Update() != "" {
		t.Error("rien n'a changé")
	}
	v := s.View()
	if !strings.Contains(v, "→ request_directory_access") || !strings.Contains(v, "· search_files") || strings.Contains(v, "✓") {
		t.Fatalf("vue initiale :\n%s", v)
	}
	// Une étape faite : ✓ et la suivante devient →.
	s.Observe("request_directory_access", `{}`, "ok", nil)
	u := s.Update()
	if !strings.Contains(u, "✓ request_directory_access") || !strings.Contains(u, "→ search_files") {
		t.Fatalf("après une étape :\n%s", u)
	}
	if strings.Contains(u, "the plan changes") {
		t.Errorf("rien n'a été ajouté :\n%s", u)
	}
	// Le modèle ajoute un objectif : le changement est signalé.
	if _, err := s.Assert(`[:g1 :goal/state "web-content"]`, ""); err != nil {
		t.Fatal(err)
	}
	u = s.Update()
	for _, want := range []string{"the plan changes: goal added — information from the web", "new steps: browser_fetch", "· browser_fetch"} {
		if !strings.Contains(u, want) {
			t.Errorf("%q manque :\n%s", want, u)
		}
	}
	if s.Update() != "" {
		t.Error("pas de répétition d'un changement déjà signalé")
	}
}

func TestProgressMarksReplyAsCurrentWhenToolsDone(t *testing.T) {
	e := engineWith(fake("calc", "present"))
	r, err := e.Reason(context.Background(), Input{Prompt: "calcule 2+2", Tools: testTools, KeepBase: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Session.Close()
	r.Session.Update()
	r.Session.Observe("math", `{"expression":"2+2"}`, "4", nil)
	u := r.Session.Update()
	if !strings.Contains(u, "✓ math") || !strings.Contains(u, "→ answer to the user") {
		t.Errorf("%s", u)
	}
}

func TestAssertSuggestsCloseAttribute(t *testing.T) {
	s := openSession(t, nil)
	_, err := s.Assert(`[:goal :state "dir-listing"]`, "")
	if err == nil || !strings.Contains(err.Error(), ":goal/state") || !strings.Contains(err.Error(), "did you mean") {
		t.Fatalf("%v", err)
	}
}

func TestAssertGoalMustBeAWorldState(t *testing.T) {
	s := openSession(t, nil)
	_, err := s.Assert(`[:g1 :goal/state "search-files"]`, "")
	if err == nil || !strings.Contains(err.Error(), "unknown goal") || !strings.Contains(err.Error(), "dir-listing") {
		t.Fatalf("%v", err)
	}
	_, err = s.Assert(`[:g1 :goal/state "search_files"]`, "")
	if err == nil || !strings.Contains(err.Error(), "is a tool, not a state") || !strings.Contains(err.Error(), "file-path") {
		t.Fatalf("un nom d'outil doit être expliqué : %v", err)
	}
	if _, err := s.Assert(`[:g1 :goal/state "dir-listing"]`+"\\n"+`[:g1 :goal/why "x"]`, ""); err != nil {
		t.Fatal(err)
	}
	msg, err := s.Assert(`[:g2 :goal/state "dir-listing"]`+"\\n"+`[:g2 :goal/why "encore"]`, "")
	if err != nil || !strings.Contains(msg, "already present") {
		t.Fatalf("doublon : %q %v", msg, err)
	}
}

// current : l'outil de l'étape en cours (→ dans la vue d'avancement).
func current(s *Session) (string, *Action) {
	v := s.View()
	for _, l := range strings.Split(v, "\n") {
		if strings.HasPrefix(l, "→ ") {
			tool := strings.Fields(strings.TrimPrefix(l, "→ "))[0]
			g, _ := s.Gate()
			return tool, g.Actions[tool]
		}
	}
	return "", nil
}

func TestGateUnlocksStepsProgressively(t *testing.T) {
	s := openSession(t, nil)
	g, err := s.Gate()
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Unlocked) != 1 || g.Unlocked[0] != "request_directory_access" {
		t.Fatalf("seul le premier outil est débloqué : %v", g.Unlocked)
	}
	if g.Blocked["search_files"] != "request_directory_access" || g.Blocked["read_file"] == "" {
		t.Errorf("les suivants sont bloqués avec leur prérequis : %v", g.Blocked)
	}
	s.Observe("request_directory_access", `{}`, "ok", nil)
	g, _ = s.Gate()
	if g.Actions["search_files"] == nil || g.Actions["read_file"] != nil {
		t.Fatalf("search_files débloqué, read_file encore bloqué : %v", g.Unlocked)
	}
	// Une étape déjà faite reste appelable (pour la refaire).
	if g.Actions["request_directory_access"] == nil {
		t.Error("une étape faite reste débloquée")
	}
	s.Observe("search_files", `{"path":"/w","pattern":"a"}`, "a.md", nil)
	g, _ = s.Gate()
	if g.Actions["read_file"] == nil {
		t.Errorf("read_file débloqué après la recherche : %v", g.Unlocked)
	}
}

func TestGateEmptyResultKeepsStepToDoAndUnlocked(t *testing.T) {
	s := openSession(t, nil)
	s.Observe("request_directory_access", `{}`, "ok", nil)
	s.Observe("search_files", `{"path":"/w","pattern":"a"}`, "[no results]", nil)
	g, _ := s.Gate()
	if g.Actions["read_file"] != nil {
		t.Error("une recherche vide ne débloque pas read_file")
	}
	if tool, _ := current(s); tool != "search_files" {
		t.Errorf("l'étape en cours reste search_files : %q", tool)
	}
	if !strings.Contains(g.View, "→ search_files") {
		t.Errorf("vue :\n%s", g.View)
	}
}

func TestGateFollowsModelGoals(t *testing.T) {
	s := openSession(t, nil)
	if _, err := s.Assert(`[:g9 :goal/state "web-content"]`, ""); err != nil {
		t.Fatal(err)
	}
	g, _ := s.Gate()
	if g.Actions["browser_fetch"] == nil {
		t.Errorf("l'objectif posé par le modèle débloque browser_fetch : %v", g.Unlocked)
	}
}

func TestNullClassifierSeedUnlocksOnlyQueryOntology(t *testing.T) {
	eng := &Engine{Classifier: NullClassifier{}, Seed: []string{"concept-info"}, Always: []string{"query_ontology", "add_note", "delete_concept"}}
	specs := []ToolSpec{{Name: "query_ontology"}, {Name: "add_note"}, {Name: "delete_concept"}, {Name: "update_concept"}, {Name: "list_dir"}, {Name: "read_file"}, {Name: "run_shell"}, {Name: "math"}}
	res, err := eng.Reason(context.Background(), Input{Prompt: "Liste mes joueurs depuis mes Notes de JDR", Tools: specs, KeepBase: true})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Session.Close()
	g, err := res.Session.Gate()
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Unlocked) != 3 || g.Actions["query_ontology"] == nil || g.Actions["add_note"] == nil || g.Actions["delete_concept"] == nil || g.Actions["list_dir"] != nil {
		t.Fatalf("seuls les outils de l'ontologie « always » sont appelables : %v", g.Unlocked)
	}
}

func TestDeleteToolsNeedTheirOwnGoal(t *testing.T) {
	eng := &Engine{Classifier: NullClassifier{}, Seed: []string{"concept-info"}}
	specs := []ToolSpec{{Name: "query_ontology"}, {Name: "update_concept"}, {Name: "delete_concept"}, {Name: "delete_relation"}}
	res, err := eng.Reason(context.Background(), Input{Prompt: "fusionne", Tools: specs, KeepBase: true})
	if err != nil {
		t.Fatal(err)
	}
	s := res.Session
	defer s.Close()
	if g, _ := s.Gate(); g.Actions["delete_concept"] != nil {
		t.Fatal("delete_concept ne doit pas être appelable sans objectif")
	}
	if _, err := s.Assert(`[:g1 :goal/state "concept-edited"]`, ""); err != nil {
		t.Fatal(err)
	}
	if g, _ := s.Gate(); g.Actions["delete_concept"] != nil {
		t.Fatal("concept-edited ne débloque pas delete_concept")
	}
	if _, err := s.Assert(`[:g2 :goal/state "concept-deleted"]`, ""); err != nil {
		t.Fatal(err)
	}
	g, _ := s.Gate()
	if g.Actions["delete_concept"] == nil || g.Actions["delete_relation"] != nil {
		t.Fatalf("concept-deleted débloque delete_concept seulement : %v", g.Unlocked)
	}
}

func TestDropRemovesOnlyModelGoals(t *testing.T) {
	eng := &Engine{Classifier: NullClassifier{}, Seed: []string{"concept-info"}}
	specs := []ToolSpec{{Name: "query_ontology"}, {Name: "delete_concept"}}
	res, err := eng.Reason(context.Background(), Input{Prompt: "x", Tools: specs, KeepBase: true})
	if err != nil {
		t.Fatal(err)
	}
	s := res.Session
	defer s.Close()
	if _, err := s.Assert(`[:g1 :goal/state "concept-deleted"]`, ""); err != nil {
		t.Fatal(err)
	}
	if g, _ := s.Gate(); g.Actions["delete_concept"] == nil {
		t.Fatal("débloqué par l'objectif")
	}
	if _, err := s.Drop([]string{"concept-info"}); err == nil || !strings.Contains(err.Error(), "you did not set it") {
		t.Fatalf("l'objectif d'amorce ne se retire pas : %v", err)
	}
	if _, err := s.Drop([]string{"concept-deleted"}); err != nil {
		t.Fatal(err)
	}
	if g, _ := s.Gate(); g.Actions["delete_concept"] != nil {
		t.Fatal("objectif retiré : l'outil se rebloque")
	}
	// Reposer l'objectif le rétablit.
	if _, err := s.Assert(`[:g1 :goal/state "concept-deleted"]`, ""); err != nil {
		t.Fatal(err)
	}
	if g, _ := s.Gate(); g.Actions["delete_concept"] == nil {
		t.Fatal("objectif reposé : l'outil se redébloque")
	}
}

func TestAlwaysUnlocksLoadSkillWithoutGoal(t *testing.T) {
	eng := &Engine{Classifier: NullClassifier{}, Always: []string{"load_skill"}}
	res, err := eng.Reason(context.Background(), Input{Prompt: "x", Tools: []ToolSpec{{Name: "load_skill"}, {Name: "list_dir"}}, KeepBase: true})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Session.Close()
	g, _ := res.Session.Gate()
	if g.Actions["load_skill"] == nil || g.Actions["list_dir"] != nil {
		t.Fatalf("load_skill seul : %v", g.Unlocked)
	}
}

func TestInheritKeepsDoneSeedStep(t *testing.T) {
	eng := &Engine{Classifier: NullClassifier{}, Seed: []string{"concept-info"}}
	in := Input{Prompt: "x", Tools: []ToolSpec{{Name: "query_ontology"}, {Name: "list_dir"}}, KeepBase: true}
	r1, err := eng.Reason(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	r1.Session.Observe("query_ontology", `{"query":"a"}`, "## Concept — desc", nil)
	in.Previous = r1.Session
	r2, err := eng.Reason(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	items, _, _ := r2.Session.current()
	for _, it := range items {
		if it.step.Tool == "query_ontology" && !it.done {
			t.Fatalf("query_ontology devrait rester faite après reconstruction : %+v", items)
		}
	}
}

func TestExplainTellsWhereGoalsComeFromAndWhatHappened(t *testing.T) {
	eng := &Engine{Classifier: NullClassifier{}, Seed: []string{"concept-info"}}
	specs := []ToolSpec{{Name: "query_ontology"}, {Name: "list_dir"}, {Name: "delete_concept"}}
	res, err := eng.Reason(context.Background(), Input{Prompt: "x", Tools: specs, KeepBase: true})
	if err != nil {
		t.Fatal(err)
	}
	s := res.Session
	defer s.Close()
	s.Update()
	s.Observe("query_ontology", `{"query":"a"}`, "## Concept — d", nil)
	if _, err := s.Assert(`[:g1 :goal/state "dir-listing"]
[:g1 :goal/why "list the notes"]`, ""); err != nil {
		t.Fatal(err)
	}
	s.Update()
	s.Trace("refused", "delete_concept refused: not in the plan")
	out, err := s.Explain("", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"concept-info", "seed / request",
		"dir-listing", "added by the model", "list the notes",
		"query_ontology", "[done]",
		"the model added goal dir-listing",
		"delete_concept refused",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("explain lacks %q:\n%s", want, out)
		}
	}
	if only, _ := s.Explain("now", "refused"); strings.Contains(only, "added goal") || !strings.Contains(only, "delete_concept refused") {
		t.Errorf("about filter: %s", only)
	}
	if _, err := s.Explain("bogus", ""); err == nil {
		t.Error("unknown scope must fail")
	}
	// Reconstruction du plan : le journal suit, et les tours passés sont lisibles.
	s.SetPast([]string{"1. [call] list_dir {} → ok"})
	if prev, _ := s.Explain("previous", ""); !strings.Contains(prev, "list_dir") {
		t.Errorf("previous turns: %s", prev)
	}
}
