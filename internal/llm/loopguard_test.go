package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRepeatTail(t *testing.T) {
	unit := "Wait, \"prepore\" ...\nWhat if \"prepore\" is \"pré-procure\"?\nNo.\n"
	text := "Début normal de réflexion. " + strings.Repeat(unit, 10)
	cut, ok := repeatTail(text)
	if !ok {
		t.Fatal("boucle non détectée")
	}
	got := text[:len(text)-cut]
	if !strings.HasPrefix(got, "Début normal de réflexion. Wait") || strings.Count(got, "No.") > 2 {
		t.Fatalf("troncature inattendue: %q", got)
	}
	for _, s := range []string{
		strings.Repeat("a", 100),
		"| a | b |\n|---|---|\n| 1 | 2 |\n| 3 | 4 |\n",
		strings.Repeat("ligne différente numéro 1\n", 1) + "autre texte assez long pour dépasser le seuil " + strings.Repeat("x", 50),
	} {
		if _, ok := repeatTail(s); ok {
			t.Errorf("faux positif: %q", s)
		}
	}
}

func TestStreamLoopCut(t *testing.T) {
	unit := "Wait, maybe it is something else entirely? No.\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fl := w.(http.Flusher)
		for i := 0; i < 2000; i++ {
			if r.Context().Err() != nil {
				return
			}
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":%q}}]}\n\n", unit)
			fl.Flush()
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	c := New(srv.URL, "", "m")
	msg, _, err := c.ChatCompletionStream(context.Background(), nil, nil, StreamCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if msg.FinishReason != FinishReasonLoop {
		t.Fatalf("finish_reason = %q", msg.FinishReason)
	}
	if n := strings.Count(msg.ReasoningContent, "No."); n > 2 {
		t.Fatalf("répétition non retirée: %d occurrences", n)
	}
}

func TestStreamLoopRecovery(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		fl := w.(http.Flusher)
		if calls == 1 {
			for i := 0; i < 2000 && r.Context().Err() == nil; i++ {
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":%q}}]}\n\n", "Wait, maybe it is something else entirely? No.\n")
				fl.Flush()
			}
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	c := New(srv.URL, "", "m")
	notified := 0
	ctx := WithRetryNotifier(context.Background(), func(int, int, error) { notified++ })
	msg, _, err := c.ChatCompletionStream(ctx, []Message{{Role: "user", Content: "hi"}}, nil, StreamCallbacks{})
	if err != nil || msg.Content != "ok" || msg.FinishReason == FinishReasonLoop || notified != 1 {
		t.Fatalf("msg=%+v err=%v notified=%d", msg, err, notified)
	}
}

func TestLineLoopTail(t *testing.T) {
	var b strings.Builder
	b.WriteString("Début légitime de la réflexion.\n")
	topics := []string{"hallucinate", "emojis", "links", "categories"}
	for i := 0; i < 12; i++ {
		b.WriteString("Actually, I'll just produce the response.\n\nOne last thing: I'll make sure " + topics[i%4] + ".\nYes.\n\nReady.\n\nI'll go.\n\n")
	}
	text := b.String()
	cut, ok := repeatTail(text)
	if !ok {
		t.Fatal("boucle floue non détectée")
	}
	kept := text[:len(text)-cut]
	if !strings.HasPrefix(kept, "Début légitime") || strings.Count(kept, "Actually,") > 1 {
		t.Fatalf("mauvaise coupe: %q", kept)
	}
	if _, ok := repeatTail("a\nb\nc\n"); ok {
		t.Fatal("faux positif")
	}
}

// Une sortie JSON contrainte (schéma), indentée, répète naturellement des
// lignes : elle ne doit pas être prise pour une boucle.
func TestConstrainedJSONNotCutAsLoop(t *testing.T) {
	var b strings.Builder
	b.WriteString("{\n  \"steps\": [\n")
	for i := 0; i < 10; i++ {
		fmt.Fprintf(&b, "    {\n      \"action\": \"step_%d\",\n      \"requires\": [\n        {\n          \"id\": \"repo\",\n          \"state\": \"clean\",\n          \"negated\": false\n        },\n        {\n          \"id\": \"user_input\",\n          \"state\": \"provided\",\n          \"negated\": false\n        }\n      ]\n    },\n", i)
	}
	b.WriteString("  ]\n}")
	full := b.String()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < len(full); i += 40 {
			j := min(i+40, len(full))
			chunk, _ := json.Marshal(full[i:j])
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\n", chunk)
			w.(http.Flusher).Flush()
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	c := New(srv.URL, "k", "m")
	msg, _, err := c.ChatJSONStream(context.Background(), []Message{{Role: "user", Content: "x"}}, "plan", json.RawMessage(`{"type":"object"}`))
	if err != nil || msg.FinishReason == FinishReasonLoop || msg.Content != full {
		t.Fatalf("err=%v finish=%q len=%d/%d", err, msg.FinishReason, len(msg.Content), len(full))
	}
}
