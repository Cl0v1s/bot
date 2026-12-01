package tools

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"bot/internal/ontology"
)

func TestQueryOntologyTool(t *testing.T) {
	s, err := ontology.Open(filepath.Join(t.TempDir(), "o.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.Apply(context.Background(), ontology.Extraction{
		Relations: []ontology.Relation{{Source: "Synapse", Relation: "appartient à", Target: "Medicine"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	tool := &QueryOntologyTool{Store: s}
	out, err := tool.Call(context.Background(), `{"query":"synapse","depth":1}`)
	if err != nil || !strings.Contains(out, "--APPARTIENT_À--> Medicine") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if _, err := tool.Call(context.Background(), `{"inconnu":1}`); err == nil {
		t.Error("argument inconnu devrait être refusé")
	}
	if !NewRegistry(tool).Has(QueryOntologyToolName) {
		t.Error("Has")
	}
}

func TestAddNoteTool(t *testing.T) {
	s, err := ontology.Open(filepath.Join(t.TempDir(), "o.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	tool := &AddNoteTool{Store: s}
	if out, err := tool.Call(ctx, `{"concept":"Synapse","note":"déploiement le lundi"}`); err != nil || !strings.Contains(out, "n1") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	out, err := tool.Call(ctx, `{"concept":"Synapse","note":"déploiement le jeudi","supersedes":["n1"]}`)
	if err != nil || !strings.Contains(out, "Remplacée : n1") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	desc, _ := (&QueryOntologyTool{Store: s}).Call(ctx, `{"query":"synapse"}`)
	if !strings.Contains(desc, "note n2 : déploiement le jeudi") || strings.Contains(desc, "lundi") {
		t.Errorf("describe = %q", desc)
	}
	if _, err := tool.Call(ctx, `{"concept":"Synapse","note":"x","supersedes":["n42"]}`); err == nil {
		t.Error("id inconnu accepté")
	}
	if _, err := tool.Call(ctx, `{"concept":"Synapse"}`); err == nil {
		t.Error("note manquante acceptée")
	}
}
