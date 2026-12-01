package ontology

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bot/internal/llm"
)

func TestDistillerRun(t *testing.T) {
	var sawPrompt string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sawPrompt = string(body)
		content, _ := json.Marshal(`{"entities":[{"name":"Synapse","type":"Projet","description":"d"}],"relations":[{"source":"Synapse","relation":"appartient à","target":"Medicine"}]}`)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":` + string(content) + `},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	s := openTest(t)
	d := &Distiller{Store: s, Client: llm.New(srv.URL, "k", "m")}
	ctx := context.Background()

	// Rien d'analysable : aucun appel LLM.
	if st, err := d.Run(ctx, []llm.Message{{Role: "tool", Content: "x"}}); err != nil || !st.Empty() || sawPrompt != "" {
		t.Fatalf("st=%+v err=%v prompt=%q", st, err, sawPrompt)
	}

	st, err := d.Run(ctx, []llm.Message{{Role: "user", Content: "Le projet Synapse appartient au groupe Medicine"}})
	if err != nil {
		t.Fatal(err)
	}
	if st.NewEntities != 2 || st.NewRelations != 1 {
		t.Fatalf("stats = %+v", st)
	}
	if !strings.Contains(sawPrompt, "projet Synapse") {
		t.Errorf("la conversation devrait être dans le prompt: %s", sawPrompt)
	}

	// Le second passage fournit les noms connus au modèle.
	if _, err := d.Run(ctx, []llm.Message{{Role: "user", Content: "encore"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sawPrompt, "Concepts déjà connus") {
		t.Errorf("noms connus absents du prompt: %s", sawPrompt)
	}
}

// L'extraction en arrière-plan propose aussi des notes ; elles voient les
// notes déjà actives (pour les remplacer) et les propositions invalides ou en
// doublon sont ignorées sans perdre le reste.
func TestDistillerProposesNotes(t *testing.T) {
	var sawPrompt string
	var reply string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sawPrompt = string(body)
		content, _ := json.Marshal(reply)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":` + string(content) + `},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	s := openTest(t)
	d := &Distiller{Store: s, Client: llm.New(srv.URL, "k", "m")}
	ctx := context.Background()
	msgs := []llm.Message{{Role: "user", Content: "Synapse se déploie le lundi"}}

	reply = `{"entities":[{"name":"Synapse","type":"Projet","description":"d"}],"relations":[],"notes":[{"concept":"Synapse","text":"déploiement le lundi","supersedes":[]}]}`
	st, err := d.Run(ctx, msgs)
	if err != nil || st.NewNotes != 1 || st.Empty() || !strings.Contains(st.String(), "+1 note(s)") {
		t.Fatalf("st=%+v err=%v", st, err)
	}

	// 2e passage : la note existante est montrée au modèle, qui la remplace ;
	// un id inventé et une note vide sont ignorés, un doublon aussi.
	reply = `{"entities":[],"relations":[],"notes":[
		{"concept":"Synapse","text":"déploiement le jeudi","supersedes":["n1","n42"]},
		{"concept":"Synapse","text":"déploiement le jeudi","supersedes":[]},
		{"concept":"Synapse","text":"  ","supersedes":[]}]}`
	st, err = d.Run(ctx, msgs)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sawPrompt, "Notes actives déjà enregistrées") || !strings.Contains(sawPrompt, "n1 : déploiement le lundi") {
		t.Errorf("notes actives absentes du prompt : %s", sawPrompt)
	}
	if st.NewNotes != 1 || st.SupersededNotes != 1 {
		t.Fatalf("stats = %+v", st)
	}
	hist, _ := s.NoteHistory(ctx, "Synapse")
	if len(hist) != 2 || hist[0].Active() || hist[1].Text != "déploiement le jeudi" {
		t.Errorf("historique = %+v", hist)
	}

	// Une réponse sans champ "notes" (ancien format) reste acceptée.
	reply = `{"entities":[],"relations":[]}`
	if _, err := d.Run(ctx, msgs); err != nil {
		t.Errorf("ancien format refusé : %v", err)
	}
}
