package tools

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"bot/internal/ontology"
)

func TestOntologyEditTools(t *testing.T) {
	ctx := context.Background()
	s, err := ontology.Open(filepath.Join(t.TempDir(), "o.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.Apply(ctx, ontology.Extraction{
		Entities: []ontology.Entity{{Name: "Synapse", Type: "Projet", Description: "vieux"}},
		Relations: []ontology.Relation{
			{Source: "Synapse", Relation: "appartient à", Target: "Medicine"},
			{Source: "Synapse", Relation: "utilise", Target: "Go"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(tool Tool, args string) (string, error) { return tool.Call(ctx, args) }

	if _, err := call(&UpdateConceptTool{s}, `{"name":"synapse","new_name":"Medicine"}`); err == nil {
		t.Error("renommage vers un concept existant devrait échouer")
	}
	if _, err := call(&UpdateConceptTool{s}, `{"name":"synapse"}`); err == nil {
		t.Error("mise à jour vide devrait échouer")
	}
	if _, err := call(&UpdateConceptTool{s}, `{"name":"synapse","new_name":"Synapse App","type":"Outil","description":"neuf"}`); err != nil {
		t.Fatal(err)
	}
	out, _ := s.Describe(ctx, "synapse app", 1, "")
	if !strings.Contains(out, "neuf") || !strings.Contains(out, "Outil") || strings.Contains(out, "Projet") {
		t.Errorf("describe=%q", out)
	}
	if out, err := call(&UpdateRelationTool{s}, `{"source":"Synapse App","relation":"utilise","target":"Go","new_relation":"est écrit en"}`); err != nil || !strings.Contains(out, "EST_ÉCRIT_EN") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if _, err := call(&DeleteRelationTool{s}, `{"source":"Synapse App","relation":"appartient à","target":"Medicine"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := call(&DeleteRelationTool{s}, `{"source":"Synapse App","relation":"appartient à","target":"Medicine"}`); err == nil {
		t.Error("relation déjà supprimée")
	}
	if out, err := call(&DeleteConceptTool{s}, `{"name":"synapse app"}`); err != nil || !strings.Contains(out, "1 relation") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if n, e, _ := s.Counts(ctx); n != 2 || e != 0 {
		t.Errorf("nodes=%d edges=%d", n, e)
	}
}

func TestConfirmInfirmRelation(t *testing.T) {
	ctx := context.Background()
	s, err := ontology.Open(filepath.Join(t.TempDir(), "o.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Apply(ctx, ontology.Extraction{Relations: []ontology.Relation{{Source: "A", Relation: "utilise", Target: "B"}}}); err != nil {
		t.Fatal(err)
	}
	rel := `{"source":"A","relation":"utilise","target":"B"}`
	if _, err := (NewInfirmRelationTool(s)).Call(ctx, rel); err != nil {
		t.Fatal(err)
	}
	out, _ := s.Describe(ctx, "A", 1, "")
	if !strings.Contains(out, "[refuted]") {
		t.Errorf("describe=%q", out)
	}
	if _, err := (NewConfirmRelationTool(s)).Call(ctx, rel); err != nil {
		t.Fatal(err)
	}
	out, _ = s.Describe(ctx, "A", 1, "")
	if strings.Contains(out, "[refuted]") || !strings.Contains(out, "[confidence 100%]") {
		t.Errorf("après confirmation: %q", out)
	}
}

func TestAddConceptTool(t *testing.T) {
	ctx := context.Background()
	s, err := ontology.Open(filepath.Join(t.TempDir(), "o.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tool := &AddConceptTool{s}
	if out, err := tool.Call(ctx, `{"name":"Rust","type":"Outil","description":"langage"}`); err != nil || !strings.Contains(out, "added") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if out, err := tool.Call(ctx, `{"name":"rust"}`); err != nil || !strings.Contains(out, "already existed") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if _, err := tool.Call(ctx, `{"name":" "}`); err == nil {
		t.Error("nom vide devrait échouer")
	}
	if n, _, _ := s.Counts(ctx); n != 1 {
		t.Errorf("nodes=%d", n)
	}
}
