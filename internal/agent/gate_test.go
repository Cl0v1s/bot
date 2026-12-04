package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"bot/internal/convo"
	"bot/internal/llm"
	"bot/internal/reason"
	"bot/internal/tools"
)

func toolCallMsg(id, name, args string) map[string]any {
	return map[string]any{"role": "assistant", "tool_calls": []map[string]any{{
		"id": id, "type": "function", "function": map[string]any{"name": name, "arguments": args},
	}}}
}

// Moteur actif : la liste d'outils reste stable (tous), mais seuls les outils que
// le plan débloque sont appelables ; les paramètres connus sont complétés.
func TestBlockedToolsAreRefusedAndUnlockedOnesRunWithKnownArgs(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "lieux.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var calls int32
	var offered []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			var body struct {
				Tools []struct {
					Function struct{ Name string } `json:"function"`
				} `json:"tools"`
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &body)
			for _, tl := range body.Tools {
				offered = append(offered, tl.Function.Name)
			}
		}
		var msg map[string]any
		switch n {
		case 1:
			msg = toolCallMsg("c1", "math", `{"expression":"1+1"}`) // hors plan : refusé
		case 2:
			msg = toolCallMsg("c2", "list_dir", `{}`) // débloqué ; le chemin vient de la base
		default:
			msg = map[string]any{"role": "assistant", "content": "fini"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": msg}}})
	}))
	defer server.Close()

	registry := tools.NewRegistry(&tools.ListDirTool{}, &tools.MathTool{}, &tools.DatalogSchemaTool{}, &tools.DatalogAssertTool{}, &tools.DatalogQueryTool{})
	intents := &reason.Intents{Traits: map[string]bool{"wants-list": true, "has-path": true}, Args: map[string][]string{"paths": {dir}}}
	planLog := &PlanLog{}
	ctx := WithPlanLog(WithReasoner(context.Background(), engineOf(fakeClassifier{"liste": intents})), planLog)
	conv := convo.New("sys", 100000, 0.9, 10)
	conv.AddUser("liste le contenu de " + dir)

	var executed, progress []string
	reply, _, err := Run(ctx, llm.New(server.URL, "", "m"), conv, registry, 8, 3, false, func(e Event) {
		if e.Kind == EventToolCall {
			executed = append(executed, e.Tool)
		}
		if e.Kind == EventProgress {
			progress = append(progress, e.Result)
		}
	})
	if err != nil || reply != "fini" {
		t.Fatalf("%q %v", reply, err)
	}
	// Liste stable : tous les outils sont proposés, y compris ceux bloqués.
	if len(offered) != 5 {
		t.Errorf("la liste complète doit être proposée : %v", offered)
	}
	var results []string
	for _, m := range conv.Messages {
		if m.Role == "tool" {
			results = append(results, m.Content)
		}
	}
	joined := strings.Join(results, "\n---\n")
	for _, want := range []string{"math is blocked", "Callable now: list_dir", "lieux.md", "tools callable now"} {
		if !strings.Contains(joined, want) {
			t.Errorf("%q manque dans les résultats d'outils :\n%s", want, joined)
		}
	}
	if !strings.Contains(strings.Join(progress, "\n"), "✓ list_dir") {
		t.Errorf("avancement : %v", progress)
	}
	_ = executed
	// Fin de tour : l'explication est gardée (mail, /why) et le journal passe au tour suivant.
	exp := planLog.Explanation()
	for _, want := range []string{"GOALS now", "list_dir", "[call]", "math refused"} {
		if !strings.Contains(exp, want) {
			t.Errorf("%q manque dans l'explication du tour :\n%s", want, exp)
		}
	}
	if len(planLog.PastTraces()) != 1 {
		t.Errorf("journal du tour conservé : %v", planLog.PastTraces())
	}
}

func TestGateCallRefusesWithoutSession(t *testing.T) {
	_, msg := gateCall(tools.NewRegistry(), nil, "read_file", `{}`)
	if !strings.Contains(msg, "no fact base") {
		t.Errorf("%q", msg)
	}
}

func TestWithKnownArgsFillsOnlyMissingOnes(t *testing.T) {
	registry := tools.NewRegistry(&tools.ListDirTool{})
	known := []reason.StepArg{{Param: "path", Value: "/w"}}
	if got := withKnownArgs(registry, "list_dir", `{}`, known); !strings.Contains(got, `"path":"/w"`) {
		t.Errorf("%s", got)
	}
	if got := withKnownArgs(registry, "list_dir", `{"path":"/autre"}`, known); !strings.Contains(got, `"/autre"`) || strings.Contains(got, `"/w"`) {
		t.Errorf("ce que le modèle donne prime : %s", got)
	}
}

func TestTypedValue(t *testing.T) {
	if string(typedValue("boolean", "true")) != "true" || string(typedValue("integer", "3")) != "3" || string(typedValue("string", "3")) != `"3"` || string(typedValue("boolean", "peut-être")) != `"peut-être"` {
		t.Error("conversion de type")
	}
}

func TestNoRestrictionWithoutEngine(t *testing.T) {
	// Sans moteur, aucune base : restricted est faux et tout reste appelable (voir Run).
	if reasonerFromContext(context.Background()) != nil {
		t.Error("pas de moteur dans un contexte nu")
	}
}

func TestSkillToolsFindsNamedTools(t *testing.T) {
	registry := tools.NewRegistry(&tools.ListDirTool{}, &tools.MathTool{}, &tools.DatalogAssertTool{}, &tools.DeleteConceptTool{})
	got := skillTools("1. use `list_dir` then assert; delete_concept is dangerous; mathematics", registry)
	if len(got) != 1 || got[0] != "list_dir" {
		t.Fatalf("only list_dir (whole word, no fact tool, no delete_*): %v", got)
	}
}

func TestGateWaivesSearchForAnExistingFilePath(t *testing.T) {
	eng := &reason.Engine{Classifier: reason.NullClassifier{}, Seed: []string{"file-content"}}
	specs := []reason.ToolSpec{{Name: "request_directory_access"}, {Name: "search_files"}, {Name: "read_file"}}
	res, err := eng.Reason(context.Background(), reason.Input{Prompt: "x", Tools: specs, KeepBase: true})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Session.Close()
	res.Session.Observe("request_directory_access", `{}`, "ok", nil)
	registry := tools.NewRegistry(&tools.ReadFileTool{})
	file := filepath.Join(t.TempDir(), "k.txt")
	if err := os.WriteFile(file, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, msg := gateCall(registry, res.Session, "read_file", `{"path":"`+file+`"}`); msg != "" {
		t.Fatalf("existing file: allowed without searching, got %q", msg)
	}
	if _, msg := gateCall(registry, res.Session, "read_file", `{"path":"/no/such/file"}`); !strings.Contains(msg, "search_files") {
		t.Fatalf("missing file: still refused: %q", msg)
	}
}
