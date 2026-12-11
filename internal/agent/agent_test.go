package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bot/internal/convo"
	"bot/internal/llm"
	"bot/internal/tools"
)

// Bug critique observé en production : un modèle qui échappe systématiquement
// sa tentative d'appel d'outil en texte brut ("<tool_call>...") lors de
// l'appel de compaction (aucun outil pourtant proposé à cet appel) faisait
// échouer Compact à CHAQUE tour, et Run propageait cet échec comme une
// erreur fatale du tour entier — bloquant définitivement la conversation
// (chaque nouveau message retentait la même compaction, échouait de la même
// façon, sans qu'aucune réponse ne puisse plus jamais aboutir). La
// compaction est une optimisation, pas un prérequis : son échec doit être
// signalé (EventWarning) puis ignoré, jamais bloquant.
func TestRunSurvivesCompactionFailure(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := "réponse finale"
		if atomic.AddInt32(&calls, 1) <= 1+2 {
			// Premiers appels = la tentative de résumé de compaction et ses
			// relances (maxInvalidSummaryRetries).
			reply = "<tool_call>\n<function=run_shell>\n</function>\n</tool_call>"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": reply}}},
		})
	}))
	defer server.Close()
	client := llm.New(server.URL, "", "test-model")

	// MaxContextTokens=1, CompactAt=0 : seuil de compaction toujours atteint,
	// pour que Run tente systématiquement de compacter avant de répondre.
	conv := convo.New("sys", 1, 0, 0)
	conv.AddUser("bonjour")

	var warnings []string
	reply, _, err := Run(context.Background(), client, conv, tools.NewRegistry(), 4, 0, false, func(e Event) {
		if e.Kind == EventWarning {
			warnings = append(warnings, e.Result)
		}
	})
	if err != nil {
		t.Fatalf("Run: %v (la conversation ne doit jamais rester bloquée sur un échec de compaction)", err)
	}
	if reply != "réponse finale" {
		t.Fatalf("reply = %q, want %q", reply, "réponse finale")
	}
	if len(warnings) != 1 {
		t.Fatalf("attendu exactement un avertissement de compaction, got %d: %v", len(warnings), warnings)
	}
	if !strings.Contains(warnings[0], "échec de la compaction") {
		t.Fatalf("warning = %q, attendu qu'il mentionne l'échec de compaction", warnings[0])
	}
}

// Filet de sécurité : quand la compaction échoue ET que l'historique dépasse
// quand même MaxContextTokens, Run ne doit jamais envoyer une requête vouée
// à être rejetée par le serveur pour dépassement de contexte — il doit
// couper les plus vieux messages en dernier recours (EnsureFitsContext)
// avant l'appel de complétion final.
func TestRunTruncatesOversizedHistoryAfterCompactionFailure(t *testing.T) {
	var gotFinalRequestMessageCount int
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		reply := "réponse finale"
		if atomic.AddInt32(&calls, 1) == 1 {
			reply = "<tool_call><function=run_shell></function></tool_call>" // échec de compaction
		} else {
			gotFinalRequestMessageCount = len(req.Messages)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": reply}}},
		})
	}))
	defer server.Close()
	client := llm.New(server.URL, "", "test-model")

	// MaxContextTokens minuscule : après l'échec de compaction, l'historique
	// (plusieurs gros messages) doit dépasser cette limite, déclenchant
	// EnsureFitsContext.
	conv := convo.New("sys", 50, 0, 0)
	for i := 0; i < 10; i++ {
		conv.AddUser(strings.Repeat("x", 100))
	}

	var warnings []string
	_, _, err := Run(context.Background(), client, conv, tools.NewRegistry(), 4, 0, false, func(e Event) {
		if e.Kind == EventWarning {
			warnings = append(warnings, e.Result)
		}
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if conv.EstimateTokens() > conv.MaxContextTokens {
		t.Fatalf("EstimateTokens()=%d toujours au-dessus de MaxContextTokens=%d après Run", conv.EstimateTokens(), conv.MaxContextTokens)
	}
	if gotFinalRequestMessageCount >= 11 { // system + 10 messages originaux, non tronqués
		t.Fatalf("la requête finale envoyée au serveur contient %d messages, attendu qu'elle ait été tronquée", gotFinalRequestMessageCount)
	}

	foundTruncationWarning := false
	for _, w := range warnings {
		if strings.Contains(w, "supprimé") {
			foundTruncationWarning = true
		}
	}
	if !foundTruncationWarning {
		t.Fatalf("attendu un avertissement mentionnant la troncature, got %v", warnings)
	}
}

// La fonctionnalité demandée : après N échecs run_shell d'affilée (ici
// N=2), Run doit injecter un message poussant le modèle à changer
// d'approche — avant que le modèle ne produise sa réponse finale, pas
// après. Utilise le vrai ShellTool (non sandboxé, "exit 1" échoue
// réellement) plutôt qu'un faux tool : le point exact vérifié est la
// détection par agent.shellCallFailed d'un vrai résultat de ShellTool.Call.
func TestRunInjectsNudgeAfterConsecutiveShellFailures(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		var msg map[string]any
		if n <= 2 {
			msg = map[string]any{
				"role": "assistant",
				"tool_calls": []map[string]any{{
					"id":   "call" + string(rune('0'+n)),
					"type": "function",
					"function": map[string]any{
						"name":      "run_shell",
						"arguments": `{"command":"exit 1"}`,
					},
				}},
			}
		} else {
			msg = map[string]any{"role": "assistant", "content": "fini"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": msg}},
		})
	}))
	defer server.Close()
	client := llm.New(server.URL, "", "test-model")

	conv := convo.New("sys", 100000, 0.9, 10)
	conv.AddUser("fais un truc qui échoue")

	registry := tools.NewRegistry(&tools.ShellTool{Timeout: 2 * time.Second})

	var warnings []string
	reply, _, err := Run(context.Background(), client, conv, registry, 5, 2, false, func(e Event) {
		if e.Kind == EventWarning {
			warnings = append(warnings, e.Result)
		}
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if reply != "fini" {
		t.Fatalf("reply = %q, want %q", reply, "fini")
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("appels API = %d, attendu exactement 3 (2 échecs run_shell + 1 réponse finale, le nudge ne doit pas déclencher d'étape en plus)", got)
	}

	foundNudge := false
	for _, m := range conv.Messages {
		if m.Role == "user" && strings.Contains(m.Content, "2 appels run_shell") {
			foundNudge = true
		}
	}
	if !foundNudge {
		t.Fatalf("aucun message \"user\" de nudge trouvé dans conv.Messages: %+v", conv.Messages)
	}

	foundWarning := false
	for _, w := range warnings {
		if strings.Contains(w, "run_shell") {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("attendu un EventWarning mentionnant run_shell, got %v", warnings)
	}
}

// maxConsecutiveShellFailures <= 0 doit désactiver la fonctionnalité :
// aucun message injecté, quel que soit le nombre d'échecs.
func TestRunDoesNotInjectNudgeWhenDisabled(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		var msg map[string]any
		if n <= 5 {
			msg = map[string]any{
				"role": "assistant",
				"tool_calls": []map[string]any{{
					"id":       "call" + string(rune('0'+n)),
					"type":     "function",
					"function": map[string]any{"name": "run_shell", "arguments": `{"command":"exit 1"}`},
				}},
			}
		} else {
			msg = map[string]any{"role": "assistant", "content": "fini"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": msg}},
		})
	}))
	defer server.Close()
	client := llm.New(server.URL, "", "test-model")

	conv := convo.New("sys", 100000, 0.9, 10)
	conv.AddUser("fais un truc qui échoue")
	registry := tools.NewRegistry(&tools.ShellTool{Timeout: 2 * time.Second})

	_, _, err := Run(context.Background(), client, conv, registry, 8, 0, false, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, m := range conv.Messages {
		if m.Role == "user" && strings.Contains(m.Content, "run_shell") && strings.Contains(m.Content, "harnais") {
			t.Fatalf("nudge injecté malgré maxConsecutiveShellFailures=0 (désactivé): %+v", conv.Messages)
		}
	}
}

// Un run_shell RÉUSSI entre deux échecs doit remettre le compteur à zéro :
// pas de nudge si les échecs ne sont pas consécutifs.
func TestRunResetsCounterOnShellSuccess(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		var msg map[string]any
		switch {
		case n == 1, n == 3:
			msg = map[string]any{
				"role": "assistant",
				"tool_calls": []map[string]any{{
					"id":       "callf" + string(rune('0'+n)),
					"type":     "function",
					"function": map[string]any{"name": "run_shell", "arguments": `{"command":"exit 1"}`},
				}},
			}
		case n == 2:
			msg = map[string]any{
				"role": "assistant",
				"tool_calls": []map[string]any{{
					"id":       "calls2",
					"type":     "function",
					"function": map[string]any{"name": "run_shell", "arguments": `{"command":"true"}`},
				}},
			}
		default:
			msg = map[string]any{"role": "assistant", "content": "fini"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": msg}},
		})
	}))
	defer server.Close()
	client := llm.New(server.URL, "", "test-model")

	conv := convo.New("sys", 100000, 0.9, 10)
	conv.AddUser("fais un truc")
	registry := tools.NewRegistry(&tools.ShellTool{Timeout: 2 * time.Second})

	// Seuil 2 : échec, succès, échec -> jamais 2 échecs D'AFFILÉE.
	_, _, err := Run(context.Background(), client, conv, registry, 8, 2, false, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, m := range conv.Messages {
		if m.Role == "user" && strings.Contains(m.Content, "harnais") {
			t.Fatalf("nudge injecté alors que les échecs n'étaient pas consécutifs (succès entre les deux): %+v", conv.Messages)
		}
	}
}

// Quand le serveur refuse la requête principale pour dépassement de contexte
// malgré les estimations (cas réel : "Message too long: 65230 tokens exceeds
// the 65024-token context window"), Run supprime les plus vieux messages et
// retente au lieu de faire échouer tout le tour.
func TestRunRetriesAfterContextOverflowByDroppingOldest(t *testing.T) {
	var calls int32
	var lastCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		lastCount = len(req.Messages)
		if atomic.AddInt32(&calls, 1) <= 2 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"message": "Message too long: 65230 tokens exceeds the 65024-token context window."},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "réponse finale"}}},
		})
	}))
	defer server.Close()
	client := llm.New(server.URL, "", "test-model")

	conv := convo.New("sys", 0, 0.9, 0) // pas de compaction : seul le réessai joue
	for i := 0; i < 10; i++ {
		conv.AddUser("question")
		conv.AddAssistant("réponse")
	}
	conv.AddUser("dernière question")
	before := len(conv.Messages)

	var warnings []string
	reply, _, err := Run(context.Background(), client, conv, tools.NewRegistry(), 4, 0, false, func(e Event) {
		if e.Kind == EventWarning {
			warnings = append(warnings, e.Result)
		}
	})
	if err != nil || reply != "réponse finale" {
		t.Fatalf("Run = %q, %v ; attendu une réponse après réessais", reply, err)
	}
	if len(warnings) != 2 {
		t.Fatalf("attendu 2 avertissements (un par réessai), got %v", warnings)
	}
	if lastCount-1 >= before { // -1 : system prompt
		t.Fatalf("historique non réduit avant le dernier essai (%d messages envoyés, %d au départ)", lastCount-1, before)
	}
}

// Une réponse coupée par max_tokens ne doit jamais faire exécuter ses
// tool_calls (arguments probablement tronqués) : le modèle est relancé
// (maxTruncationRecoveries fois) puis, si cela échoue toujours, le tour
// s'arrête avec un avertissement et un message assistant non vide.
func TestRunDoesNotExecuteToolCallsOfTruncatedResponse(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []map[string]any{{
						"id": "c1", "type": "function",
						"function": map[string]any{"name": "run_shell", "arguments": `{"command":"rm -rf /tm`},
					}},
				},
				"finish_reason": "length",
			}},
		})
	}))
	defer server.Close()
	client := llm.New(server.URL, "", "test-model")
	client.MaxTokens = 50

	conv := convo.New("sys", 100000, 0.95, 0)
	conv.AddUser("nettoie")

	var warnings []string
	reply, _, err := Run(context.Background(), client, conv, tools.NewRegistry(), 4, 0, false, func(e Event) {
		switch e.Kind {
		case EventWarning:
			warnings = append(warnings, e.Result)
		case EventToolCall:
			t.Errorf("tool_call exécuté malgré une réponse tronquée: %+v", e)
		}
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if n := atomic.LoadInt32(&calls); n != 1+maxTruncationRecoveries {
		t.Errorf("appels LLM = %d, attendu %d (relances bornées après troncature)", n, 1+maxTruncationRecoveries)
	}
	if reply != truncatedPlaceholder {
		t.Errorf("reply = %q, attendu %q", reply, truncatedPlaceholder)
	}
	if len(warnings) != 1+maxTruncationRecoveries || !strings.Contains(warnings[0], "max_tokens=50") {
		t.Errorf("avertissements = %v", warnings)
	}
	last := conv.Messages[len(conv.Messages)-1]
	if last.Role != "assistant" || len(last.ToolCalls) != 0 || last.Content == "" {
		t.Errorf("dernier message = %+v", last)
	}
}

func TestLooksLikeUnverifiedAssumption(t *testing.T) {
	for _, s := range []string{"ls: unrecognized option '--foo'", "sh: 1: foo: command not found", "cat: x: No such file or directory", "error: unknown flag: --bar"} {
		if !looksLikeUnverifiedAssumption(s) {
			t.Errorf("%q devrait être détecté", s)
		}
	}
	if looksLikeUnverifiedAssumption("tests failed: 3 assertions") {
		t.Error("faux positif")
	}
}

func TestAppendToolUsagePromptIncludesVerification(t *testing.T) {
	conv := &convo.Conversation{}
	AppendToolUsagePrompt(conv)
	if !strings.Contains(conv.SystemPrompt, "--help") || !strings.Contains(conv.SystemPrompt, "edit_file") {
		t.Error("VerificationPrompt absent du system prompt")
	}
}

func TestDatePromptFrench(t *testing.T) {
	got := DatePrompt(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	want := "Date actuelle : lundi 30 novembre 2026 (2026-11-30)."
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestAppendToolUsagePromptIncludesCompletionCheck(t *testing.T) {
	conv := convo.New("base", 0, 0, 0)
	AppendToolUsagePrompt(conv)
	if !strings.Contains(conv.SystemPrompt, "vérification finale") {
		t.Error("CompletionCheckPrompt absent du system prompt")
	}
}

func TestParseVerdict(t *testing.T) {
	v, err := parseVerdict("```json\n{\"unfulfilled_action\":\"edit the file\",\"claims\":[{\"kind\":\"file_modified\",\"path\":\"/a\"}]}\n```")
	if err != nil || v.UnfulfilledAction != "edit the file" || len(v.worldClaims()) != 1 {
		t.Fatalf("verdict=%+v err=%v", v, err)
	}
	if _, err := parseVerdict("rien"); err == nil {
		t.Error("texte sans JSON : erreur attendue")
	}
}

func TestVerifyCanceller(t *testing.T) {
	// Annulée avant le démarrage : la vérification est sautée.
	v := &VerifyCanceller{}
	v.Cancel()
	if _, _, ok := v.arm(context.Background()); ok {
		t.Error("annulée d'avance : arm doit refuser")
	}
	// Annulée en cours : le contexte de la vérification est annulé.
	v = &VerifyCanceller{}
	vctx, end, ok := v.arm(context.Background())
	if !ok {
		t.Fatal("arm refusé à tort")
	}
	defer end()
	v.Cancel()
	if vctx.Err() == nil {
		t.Error("Cancel doit annuler le contexte de la vérification")
	}
}
