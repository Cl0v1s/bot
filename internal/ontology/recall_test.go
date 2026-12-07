package ontology

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestKeyTerms(t *testing.T) {
	got := KeyTerms(`Peux-tu relire le déploiement de Synapse Medicine avec le LLM « knowledge graph » et node.js ?`)
	has := func(w string) bool {
		for _, g := range got {
			if strings.EqualFold(g, w) {
				return true
			}
		}
		return false
	}
	for _, want := range []string{"Synapse Medicine", "LLM", "knowledge graph", "node.js", "déploiement"} {
		if !has(want) {
			t.Errorf("terme %q absent de %q", want, got)
		}
	}
	for _, bad := range []string{"Peux", "avec", "le", "de"} {
		if has(bad) {
			t.Errorf("mot-outil %q retenu : %q", bad, got)
		}
	}
}

func TestRecallAnnotatesKnownConcepts(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if _, err := s.Apply(ctx, sample()); err != nil {
		t.Fatal(err)
	}

	msg := "Où en est le projet Synapse ?"
	out := s.Annotate(ctx, msg)
	if !strings.HasPrefix(out, msg) {
		t.Fatalf("le message de l'utilisateur doit rester intact en tête : %q", out)
	}
	for _, want := range []string{RecallStart, RecallEnd, "Synapse", "Projet médical", "APPARTIENT_À", "Medicine", "PAS"} {
		if !strings.Contains(out, want) {
			t.Errorf("bloc mémoire sans %q :\n%s", want, out)
		}
	}
	if strings.Contains(out, "React") {
		t.Errorf("concept non cité retenu :\n%s", out)
	}
	if got := StripRecall(out); got != msg {
		t.Errorf("StripRecall = %q, attendu %q", got, msg)
	}

	// Rien de connu : message inchangé. Store nil : idem.
	if got := s.Annotate(ctx, "Quelle heure est-il ?"); got != "Quelle heure est-il ?" {
		t.Errorf("message sans concept connu modifié : %q", got)
	}
	var nilStore *Store
	if got := nilStore.Annotate(ctx, msg); got != msg {
		t.Errorf("store nil : %q", got)
	}
}

func TestRecallPrefersLongestName(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if _, err := s.Apply(ctx, Extraction{Entities: []Entity{
		{Name: "Synapse", Type: "Projet"}, {Name: "Synapse Medicine", Type: "Organisation"},
	}}); err != nil {
		t.Fatal(err)
	}
	block, err := s.Recall(ctx, "Parle-moi de Synapse Medicine")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(block, "Synapse Medicine [Organisation]") || strings.Contains(block, "- Synapse [Projet]") {
		t.Errorf("le concept inclus dans un plus long doit être écarté :\n%s", block)
	}
}

type fakeTagger struct {
	terms []string
	err   error
}

func (f fakeTagger) KeyTerms(ctx context.Context, text string) ([]string, error) {
	return f.terms, f.err
}

func TestRecallUsesTaggerAndFallsBackOnError(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if _, err := s.Apply(ctx, sample()); err != nil {
		t.Fatal(err)
	}
	// Le modèle désigne « synapse » : le concept est retrouvé.
	s.Tagger = fakeTagger{terms: []string{"synapse"}}
	if out := s.Annotate(ctx, "où en est synapse ?"); !strings.Contains(out, RecallStart) {
		t.Errorf("concept désigné par le tagger non rappelé : %q", out)
	}
	// Le modèle ne désigne rien d'utile, mais le mot reste un mot plein pour
	// les heuristiques d'identifiants : pas de rappel sans terme clé.
	s.Tagger = fakeTagger{terms: []string{"autre"}}
	if out := s.Annotate(ctx, "où en est synapse ?"); strings.Contains(out, RecallStart) {
		t.Errorf("rappel sans terme clé : %q", out)
	}
	// Modèles indisponibles : heuristiques.
	s.Tagger = fakeTagger{err: context.DeadlineExceeded}
	if out := s.Annotate(ctx, "Où en est Synapse ?"); !strings.Contains(out, RecallStart) {
		t.Errorf("repli sur les heuristiques absent : %q", out)
	}
}

func TestNotesSupersedeAndRecall(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if _, err := s.Apply(ctx, sample()); err != nil {
		t.Fatal(err)
	}

	n1, _, err := s.AddNote(ctx, "synapse", "déploiement le lundi", nil)
	if err != nil || n1.ID != "n1" {
		t.Fatalf("n1=%+v err=%v", n1, err)
	}
	n2, replaced, err := s.AddNote(ctx, "Synapse", "déploiement le jeudi", []string{"n1"})
	if err != nil || n2.ID != "n2" || len(replaced) != 1 || replaced[0].ID != "n1" {
		t.Fatalf("n2=%+v replaced=%+v err=%v", n2, replaced, err)
	}

	// Seule la note active est présentée ; l'historique garde les deux.
	out := s.Annotate(ctx, "Où en est le projet Synapse ?")
	if !strings.Contains(out, "note n2 : déploiement le jeudi") || strings.Contains(out, "lundi") {
		t.Errorf("rappel :\n%s", out)
	}
	desc, err := s.Describe(ctx, "synapse", 1, "")
	if err != nil || !strings.Contains(desc, "note n2") || strings.Contains(desc, "lundi") {
		t.Errorf("describe = %q err=%v", desc, err)
	}
	hist, _ := s.NoteHistory(ctx, "Synapse")
	if len(hist) != 2 || hist[0].SupersededBy != "n2" || hist[0].Active() || !hist[1].Active() {
		t.Errorf("historique = %+v", hist)
	}

	// Erreurs : note inconnue, déjà remplacée, concept inconnu, texte vide.
	if _, _, err := s.AddNote(ctx, "Synapse", "x", []string{"n9"}); err == nil {
		t.Error("note inconnue acceptée")
	}
	if _, _, err := s.AddNote(ctx, "Synapse", "x", []string{"n1"}); err == nil {
		t.Error("note déjà remplacée acceptée")
	}
	if _, _, err := s.AddNote(ctx, "Inconnu", "x", []string{"n1"}); err == nil {
		t.Error("remplacement sur un concept inexistant accepté")
	}
	if _, _, err := s.AddNote(ctx, "Synapse", "  ", nil); err == nil {
		t.Error("note vide acceptée")
	}
	// Un échec ne modifie rien.
	if hist, _ := s.NoteHistory(ctx, "Synapse"); len(hist) != 2 {
		t.Errorf("historique modifié par un échec : %+v", hist)
	}

	// "*" remplace toutes les notes actives ; concept inexistant créé.
	n3, replaced, err := s.AddNote(ctx, "Synapse", "tout changé", []string{SupersedeAll})
	if err != nil || len(replaced) != 1 || n3.ID != "n3" {
		t.Fatalf("n3=%+v replaced=%+v err=%v", n3, replaced, err)
	}
	if _, _, err := s.AddNote(ctx, "Nouveau concept", "une préférence", nil); err != nil {
		t.Fatal(err)
	}
}

func TestMergeNotesRenumbers(t *testing.T) {
	keep := []Note{{ID: "n1", Text: "a", SupersededBy: "n2"}, {ID: "n2", Text: "b"}}
	drop := []Note{{ID: "n1", Text: "c", SupersededBy: "n2"}, {ID: "n2", Text: "d"}}
	got := mergeNotes(keep, drop)
	if len(got) != 4 || got[2].ID != "n3" || got[2].SupersededBy != "n4" || got[3].ID != "n4" {
		t.Fatalf("fusion = %+v", got)
	}
}

// Un concept isolé et peu cité est purgé... sauf s'il porte des notes.
func TestCleanKeepsOrphanWithNotes(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if _, err := s.Apply(ctx, Extraction{Entities: []Entity{{Name: "Seul"}, {Name: "Annoté"}}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddNote(ctx, "Annoté", "à garder", nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	rep, err := s.Clean(ctx, CleanOptions{OrphanMaxAge: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Orphans) != 1 || rep.Orphans[0] != "Seul" {
		t.Errorf("orphelins = %v, attendu seulement [Seul]", rep.Orphans)
	}
}

func TestRecallIncludesNeighborNotesAndRelations(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if _, err := s.Apply(ctx, Extraction{
		Entities: []Entity{
			{Name: "Goodmed", Type: "projet"},
			{Name: "GitLab", Type: "outil"},
			{Name: "Runner", Type: "outil"},
			{Name: "Sans Note", Type: "outil"},
		},
		Relations: []Relation{
			{Source: "Goodmed", Relation: "héberge sur", Target: "GitLab"},
			{Source: "Goodmed", Relation: "utilise", Target: "Sans Note"},
			{Source: "GitLab", Relation: "utilise", Target: "Runner"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddNote(ctx, "GitLab", "toujours lancer glab avec as_real_user", nil); err != nil {
		t.Fatal(err)
	}

	out := s.Annotate(ctx, "Que sais-tu sur Goodmed ?")
	for _, want := range []string{"Concepts liés", "toujours lancer glab avec as_real_user", "Runner"} {
		if !strings.Contains(out, want) {
			t.Errorf("rappel sans %q :\n%s", want, out)
		}
	}
	if strings.Contains(out, "  - Sans Note") {
		t.Errorf("voisin sans note ni relation détaillé :\n%s", out)
	}
	// Un voisin n'est pas retenu comme concept cité.
	if _, names := s.AnnotateNames(ctx, "Que sais-tu sur Goodmed ?"); len(names) != 1 {
		t.Errorf("concepts cités = %v", names)
	}
}

func TestRecallIncludesDistanceTwoNotes(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if _, err := s.Apply(ctx, Extraction{
		Entities: []Entity{{Name: "Goodmed", Type: "projet"}, {Name: "GitLab", Type: "outil"}, {Name: "Glab", Type: "outil"}},
		Relations: []Relation{
			{Source: "Goodmed", Relation: "héberge sur", Target: "GitLab"},
			{Source: "Glab", Relation: "est un client de", Target: "GitLab"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddNote(ctx, "Glab", "lancer avec as_real_user", nil); err != nil {
		t.Fatal(err)
	}
	out := s.Annotate(ctx, "Que sais-tu sur Goodmed ?")
	if !strings.Contains(out, "à distance 2") || !strings.Contains(out, "lancer avec as_real_user") {
		t.Errorf("note à distance 2 absente :\n%s", out)
	}
}

func TestRecallFlagsUnknownTerms(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if _, err := s.Apply(ctx, sample()); err != nil {
		t.Fatal(err)
	}

	// Concept connu + terme inconnu : le premier est rappelé, le second signalé.
	msg := "Compare Synapse et Kubernetes pour la CVE-2026-1234 stp"
	out := s.Annotate(ctx, msg)
	if !strings.Contains(out, "Termes détectés absents de la mémoire :") || !strings.Contains(out, "Kubernetes") || !strings.Contains(out, "moteur de recherche") {
		t.Errorf("termes inconnus non signalés :\n%s", out)
	}
	line := out[strings.Index(out, "Termes détectés"):]
	line = line[:strings.Index(line, "\n")]
	if strings.Contains(line, "Synapse") {
		t.Errorf("concept connu signalé comme inconnu : %q", line)
	}
	if got := StripRecall(out); got != msg {
		t.Errorf("StripRecall = %q", got)
	}

	// Aucun concept connu mais un nom propre : bloc réduit à l'information.
	out = s.Annotate(ctx, "Parle-moi de Kubernetes")
	if !strings.Contains(out, "Kubernetes") || !strings.Contains(out, RecallStart) || strings.Contains(out, "Concepts liés") {
		t.Errorf("bloc sans concept :\n%s", out)
	}
	if _, names := s.AnnotateNames(ctx, "Parle-moi de Kubernetes"); len(names) != 0 {
		t.Errorf("concepts = %v", names)
	}

	// Mots communs, début de phrase, mots vides : jamais signalés.
	if got := s.Annotate(ctx, "Quelle heure est-il maintenant ?"); got != "Quelle heure est-il maintenant ?" {
		t.Errorf("mots communs signalés :\n%s", got)
	}

	// Plafond.
	out = s.Annotate(ctx, "Compare Alpha1 Bravo2 Charlie3 Delta4 Echo5")
	if n := strings.Count(out[strings.Index(out, "Termes détectés"):strings.Index(out, "Termes détectés")+120], ","); n > maxUnknownTerms-1 {
		t.Errorf("plus de %d termes :\n%s", maxUnknownTerms, out)
	}
}
