package convo

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"bot/internal/llm"
)

// fakeCompactionServer répond summaryReply à toute requête (le résumé de
// compaction).
func fakeCompactionServer(t *testing.T, summaryReply string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": summaryReply}}},
		})
	}))
}

// Un message assistant porteur d'un tool_call a un Content vide : sans
// compter aussi Function.Arguments, ce message serait estimé à quasiment 0
// token quel que soit le volume réel de ses arguments (ex: un write_file
// avec un gros contenu), sous-estimant fortement le contexte pendant les
// tours à base d'outils.
func TestMessageEstimateTokensIncludesToolCallArguments(t *testing.T) {
	bigArgs := `{"path":"foo.txt","content":"` + strings.Repeat("x", 4000) + `"}`
	m := llm.Message{
		Role: "assistant",
		ToolCalls: []llm.ToolCall{
			{Function: llm.ToolCallFunction{Name: "write_file", Arguments: bigArgs}},
		},
	}

	got := messageEstimateTokens(m)
	if got < 900 {
		t.Fatalf("messageEstimateTokens(%d octets d'arguments) = %d, attendu >= ~900 (arguments ignorés ?)", len(bigArgs), got)
	}
}

// EstimateTokens doit tenir compte des tool_calls des messages ajoutés
// depuis le dernier usage réel connu, pas seulement de leur Content.
func TestEstimateTokensAccountsForToolCallsSinceLastKnownUsage(t *testing.T) {
	c := New("", 8192, 0.9, 6)
	c.LastKnownTokens = 100
	c.LastKnownMessageCount = 0

	bigArgs := `{"command":"` + strings.Repeat("y", 4000) + `"}`
	c.AppendRaw(llm.Message{
		Role: "assistant",
		ToolCalls: []llm.ToolCall{
			{Function: llm.ToolCallFunction{Name: "run_shell", Arguments: bigArgs}},
		},
	})

	got := c.EstimateTokens()
	if got < 1000 {
		t.Fatalf("EstimateTokens() = %d, attendu >= ~1000 (arguments du tool_call non comptés depuis le dernier usage connu ?)", got)
	}
}

// Compact ne doit jamais couper au milieu d'un groupe [assistant à
// tool_calls + ses résultats d'outils] : l'historique CONSERVÉ (pas résumé)
// commencerait alors par un message "tool" orphelin, rejeté par l'API au
// tour suivant ("Cannot continue an assistant message that contains tool
// calls", faute du message assistant qui précède normalement un rôle
// "tool"). Le message envoyé pour le résumé lui-même n'a plus cette
// contrainte (voir serializeForSummary : converti en texte, jamais rejoué
// avec de vrais rôles) — seul l'historique conservé y reste soumis.
func TestCompactNeverSplitsAToolCallGroup(t *testing.T) {
	var gotSummarizeReq []llm.Message
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("décodage de la requête de résumé: %v", err)
		}
		gotSummarizeReq = req.Messages
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": "résumé"}},
			},
		})
	}))
	defer server.Close()
	client := llm.New(server.URL, "", "test-model")

	c := New("", 8192, 0.9, 1) // KeepLast=1 : la coupure naïve tombe en plein milieu du 2e groupe d'outils
	c.AddUser("bonjour")
	c.AppendRaw(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "t1", Function: llm.ToolCallFunction{Name: "run_shell", Arguments: `{"command":"a"}`}}}})
	c.AppendRaw(llm.Message{Role: "tool", ToolCallID: "t1", Content: "résultat 1"})
	c.AddAssistant("voilà le résultat de la première commande")
	c.AddUser("fais une autre commande")
	c.AppendRaw(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "t2", Function: llm.ToolCallFunction{Name: "run_shell", Arguments: `{"command":"b"}`}}}})
	c.AppendRaw(llm.Message{Role: "tool", ToolCallID: "t2", Content: "résultat 2"})

	compacted, err := c.Compact(context.Background(), client)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !compacted {
		t.Fatalf("Compact aurait dû compacter")
	}

	if len(gotSummarizeReq) != 2 || gotSummarizeReq[1].Role != "user" {
		t.Fatalf("requête de résumé = %+v, attendu exactement [system, user] (voir serializeForSummary)", gotSummarizeReq)
	}
	if !strings.Contains(gotSummarizeReq[1].Content, "résultat 1") {
		t.Fatalf("le journal envoyé pour résumé ne contient pas le premier groupe d'outils coupé : %q", gotSummarizeReq[1].Content)
	}

	if len(c.Messages) == 0 {
		t.Fatalf("historique conservé vide")
	}
	if c.Messages[0].Role == "tool" {
		t.Fatalf("l'historique conservé commence par un message \"tool\" orphelin : %+v", c.Messages[0])
	}
}

// Un serveur qui renvoie un contenu vide (cas observé : un modèle qui
// répond par un tool_call plutôt que du texte, alors qu'aucun outil n'est
// proposé à cet appel) ne doit jamais produire un résumé vide silencieux :
// Compact doit échouer explicitement plutôt que de remplacer l'historique
// par un message creux.
func TestCompactFailsOnEmptySummaryInsteadOfCorruptingHistory(t *testing.T) {
	server := fakeCompactionServer(t, "")
	defer server.Close()
	client := llm.New(server.URL, "", "test-model")

	c := New("", 8192, 0.9, 0)
	c.AddUser("bonjour")
	c.AddAssistant("salut")
	before := append([]llm.Message(nil), c.Messages...)

	if _, err := c.Compact(context.Background(), client); err == nil {
		t.Fatal("attendu une erreur pour un résumé vide")
	}

	if len(c.Messages) != len(before) {
		t.Fatalf("historique modifié malgré l'échec: %+v", c.Messages)
	}
}

// overflowServer refuse (erreur de dépassement de contexte) toute requête de
// résumé dont le journal dépasse maxChars caractères, et répond "résumé"
// sinon. Compte les requêtes reçues.
func overflowServer(t *testing.T, maxChars int, calls *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("décodage de la requête: %v", err)
		}
		*calls++
		size := 0
		for _, m := range req.Messages {
			size += len(m.Content)
		}
		if size > maxChars {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"message": "The model ran out of context space while generating."},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "résumé"}}},
		})
	}))
}

// Un échec de compaction pour dépassement de contexte n'est pas définitif :
// Compact supprime les plus vieux messages et retente, jusqu'à réussir.
func TestCompactRetriesDroppingOldestOnContextOverflow(t *testing.T) {
	calls := 0
	server := overflowServer(t, 6000, &calls)
	defer server.Close()

	c := New("", 0, 0.9, 2) // MaxContextTokens=0 : pas de pré-découpe, seule la boucle de réessai joue
	for i := 0; i < 20; i++ {
		c.AddUser(strings.Repeat("u", 400))
		c.AddAssistant(strings.Repeat("a", 400))
	}
	last := c.Messages[len(c.Messages)-1]

	compacted, err := c.Compact(context.Background(), llm.New(server.URL, "", "test-model"))
	if err != nil || !compacted {
		t.Fatalf("Compact = %v, %v ; attendu un succès après réessais", compacted, err)
	}
	if calls < 2 {
		t.Fatalf("%d requête(s) : attendu au moins un réessai", calls)
	}
	if c.LastCompactionDropped == 0 {
		t.Fatal("LastCompactionDropped = 0, attendu des messages supprimés sans résumé")
	}
	if len(c.Messages) != 3 || c.Messages[0].Role != "system" || c.Messages[2].Content != last.Content {
		t.Fatalf("historique inattendu après compaction : %d messages", len(c.Messages))
	}
}

// Même si toutes les tentatives échouent, les messages supprimés le restent :
// la conversation rétrécit au lieu de rester bloquée.
func TestCompactShrinksConversationEvenWhenAllAttemptsFail(t *testing.T) {
	calls := 0
	server := overflowServer(t, 0, &calls) // refuse tout
	defer server.Close()

	c := New("", 0, 0.9, 2)
	for i := 0; i < 20; i++ {
		c.AddUser("question")
		c.AddAssistant("réponse")
	}
	before := len(c.Messages)

	_, err := c.Compact(context.Background(), llm.New(server.URL, "", "test-model"))
	if err == nil && len(c.Messages) != 2 {
		t.Fatalf("sans erreur, attendu que tout l'ancien historique ait été supprimé (reste %d)", len(c.Messages))
	}
	if len(c.Messages) >= before {
		t.Fatalf("historique non réduit (%d -> %d)", before, len(c.Messages))
	}
	if calls > maxCompactionAttempts {
		t.Fatalf("%d requêtes, attendu au plus %d", calls, maxCompactionAttempts)
	}
}

// La requête de résumé est bornée d'emblée (summaryInputShare) : elle ne doit
// pas contenir tout le contexte.
func TestCompactBoundsSummaryRequestUpFront(t *testing.T) {
	calls := 0
	// 1000 tokens de contexte => budget ~600 tokens ~ 2400 caractères.
	server := overflowServer(t, 3200, &calls)
	defer server.Close()

	c := New("", 1000, 0.9, 1)
	for i := 0; i < 20; i++ {
		c.AddUser(strings.Repeat("u", 200))
		c.AddAssistant(strings.Repeat("a", 200))
	}
	if _, err := c.Compact(context.Background(), llm.New(server.URL, "", "test-model")); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if calls != 1 {
		t.Fatalf("%d requêtes, attendu une seule (requête déjà bornée avant envoi)", calls)
	}
}

// Une erreur qui n'est PAS un dépassement de contexte ne déclenche aucune
// suppression.
func TestCompactDoesNotDropOnOtherErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "model not loaded"}})
	}))
	defer server.Close()

	c := New("", 0, 0.9, 2)
	for i := 0; i < 5; i++ {
		c.AddUser("q")
		c.AddAssistant("r")
	}
	before := len(c.Messages)
	if _, err := c.Compact(context.Background(), llm.New(server.URL, "", "test-model")); err == nil {
		t.Fatal("attendu une erreur")
	}
	if len(c.Messages) != before || c.LastCompactionDropped != 0 {
		t.Fatalf("historique modifié (%d -> %d) sur une erreur sans rapport avec le contexte", before, len(c.Messages))
	}
}

func TestIsContextOverflow(t *testing.T) {
	for _, msg := range []string{
		"erreur LLM: Message too long: 65230 tokens exceeds the 65024-token context window.",
		"erreur LLM: The model ran out of context space while generating.",
		"This model's maximum context length is 8192 tokens",
	} {
		if !IsContextOverflow(errString(msg)) {
			t.Errorf("IsContextOverflow(%q) = false", msg)
		}
	}
	for _, msg := range []string{"model not loaded", "connection refused"} {
		if IsContextOverflow(errString(msg)) {
			t.Errorf("IsContextOverflow(%q) = true", msg)
		}
	}
}

type errString string

func (e errString) Error() string { return string(e) }

// DropOldest ne coupe jamais un groupe tool_calls et garde le dernier message.
func TestDropOldestKeepsToolGroupsAndLastMessage(t *testing.T) {
	c := New("", 0, 0.9, 0)
	c.AddUser("q1")
	c.AppendRaw(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "1", Function: llm.ToolCallFunction{Name: "run_shell"}}}})
	c.AppendRaw(llm.Message{Role: "tool", Content: "out", ToolCallID: "1"})
	c.AddAssistant("r1")
	c.AddUser("q2")

	if n := c.DropOldest(0.4); n != 3 { // 0.4*5=2 -> étendu au-delà du "tool"
		t.Fatalf("DropOldest = %d, attendu 3", n)
	}
	if c.Messages[0].Role == "tool" {
		t.Fatal("un message tool se retrouve en tête")
	}
	c.DropOldest(1)
	if len(c.Messages) != 1 || c.Messages[0].Content != "q2" {
		t.Fatalf("attendu de garder le dernier message, reste %+v", c.Messages)
	}
}

// Cas observé en pratique : un modèle qui échappe sa tentative d'appel
// d'outil en texte brut ("<tool_call><function=run_shell>...") plutôt que
// via tool_calls structuré, alors qu'aucun outil n'est proposé à cet appel
// de résumé. Content n'est alors PAS vide (contrairement au cas couvert par
// TestCompactFailsOnEmptySummaryInsteadOfCorruptingHistory) : Compact doit
// quand même refuser ce contenu plutôt que de le prendre pour un résumé.
func TestCompactFailsOnToolCallArtifactInsteadOfCorruptingHistory(t *testing.T) {
	escaped := "<tool_call>\n<function=run_shell>\n<parameter=command>\ncat > /tmp/x.md\nEOF\n</parameter>\n</function>\n</tool_call>"
	server := fakeCompactionServer(t, escaped)
	defer server.Close()
	client := llm.New(server.URL, "", "test-model")

	c := New("", 8192, 0.9, 0)
	c.AddUser("bonjour")
	c.AddAssistant("salut")
	before := append([]llm.Message(nil), c.Messages...)

	if _, err := c.Compact(context.Background(), client); err == nil {
		t.Fatal("attendu une erreur pour un résumé qui est en réalité un appel d'outil échappé en texte")
	}

	if len(c.Messages) != len(before) {
		t.Fatalf("historique modifié malgré l'échec: %+v", c.Messages)
	}
}

// serializeForSummary ne doit jamais mentionner "Utilisateur"/"Assistant"
// (voir son commentaire : vérifié empiriquement comme la cause probable
// d'un modèle qui continue la conversation au lieu de la résumer), et doit
// représenter chaque rôle avec ses étiquettes neutres.
func TestSerializeForSummaryOmitsChatRoleWords(t *testing.T) {
	got := serializeForSummary([]llm.Message{
		{Role: "user", Content: "bonjour"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{Function: llm.ToolCallFunction{Name: "run_shell", Arguments: `{"command":"ls"}`}}}},
		{Role: "tool", Content: "a.txt"},
		{Role: "assistant", Content: "voilà le fichier"},
	})

	for _, forbidden := range []string{"Utilisateur", "Assistant"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("serializeForSummary contient %q, attendu qu'il soit banni : %q", forbidden, got)
		}
	}
	for _, want := range []string{"Demande : bonjour", "Action effectuée : run_shell(", "Résultat obtenu : a.txt", "Réponse donnée : voilà le fichier"} {
		if !strings.Contains(got, want) {
			t.Fatalf("serializeForSummary = %q, attendu qu'il contienne %q", got, want)
		}
	}
}

// Filet de sécurité de dernier recours (voir agent.Run/chat/mailbot, qui
// l'appellent après une compaction ratée ou insuffisante) : si l'historique
// dépasse encore MaxContextTokens, EnsureFitsContext doit supprimer les plus
// anciens messages jusqu'à repasser sous la limite, SANS jamais vider
// complètement l'historique.
func TestEnsureFitsContextDropsOldestMessages(t *testing.T) {
	c := New("", 200, 0.9, 0) // ~200 tokens de budget dur
	for i := 0; i < 20; i++ {
		c.AddUser(strings.Repeat("x", 40)) // chaque message pèse bien plus qu'un tour de boucle
	}
	last := c.Messages[len(c.Messages)-1]

	dropped := c.EnsureFitsContext()
	if dropped == 0 {
		t.Fatal("attendu que des messages soient supprimés (historique largement au-dessus du budget)")
	}
	if c.EstimateTokens() > c.MaxContextTokens {
		t.Fatalf("EstimateTokens()=%d toujours au-dessus de MaxContextTokens=%d après EnsureFitsContext", c.EstimateTokens(), c.MaxContextTokens)
	}
	if len(c.Messages) == 0 {
		t.Fatal("l'historique ne doit jamais être entièrement vidé")
	}
	if got := c.Messages[len(c.Messages)-1]; got.Content != last.Content {
		t.Fatalf("le tout dernier message a été supprimé, attendu qu'il soit toujours conservé : %+v", got)
	}
}

// Ne coupe jamais au milieu d'un groupe [assistant à tool_calls + ses
// résultats] — même précaution que Compact.
func TestEnsureFitsContextNeverOrphansToolResult(t *testing.T) {
	c := New("", 50, 0.9, 0) // budget minuscule : force une coupe systématique
	c.AddUser(strings.Repeat("x", 200))
	c.AppendRaw(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "t1", Function: llm.ToolCallFunction{Name: "run_shell", Arguments: `{"command":"a"}`}}}})
	c.AppendRaw(llm.Message{Role: "tool", ToolCallID: "t1", Content: strings.Repeat("y", 200)})
	c.AddUser("dernier message")

	c.EnsureFitsContext()

	if len(c.Messages) > 0 && c.Messages[0].Role == "tool" {
		t.Fatalf("l'historique commence par un message \"tool\" orphelin après EnsureFitsContext : %+v", c.Messages[0])
	}
}

func toolGroup(id, name, result string) []llm.Message {
	return []llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id, Type: "function", Function: llm.ToolCallFunction{Name: name, Arguments: "{}"}}}},
		{Role: "tool", ToolCallID: id, Content: result},
	}
}

func TestMaskOldToolResultsKeepsRecentAndStructure(t *testing.T) {
	c := New("", 100000, 0.9, 6)
	big := strings.Repeat("x", 2000)
	c.AddUser("go")
	for _, id := range []string{"a", "b", "c"} {
		for _, m := range toolGroup(id, "read_file", big) {
			c.AppendRaw(m)
		}
	}
	c.AppendRaw(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "s", Type: "function", Function: llm.ToolCallFunction{Name: "run_shell", Arguments: "{}"}}}})
	c.AppendRaw(llm.Message{Role: "tool", ToolCallID: "s", Content: "ok"}) // court : jamais masqué
	c.LastKnownTokens, c.LastKnownMessageCount = 5000, len(c.Messages)

	n := len(c.Messages)
	// s (dernier lot) n'a pas encore été lu par le modèle : jamais masqué, ni
	// compté dans les "keep plus récents". Parmi a, b, c (déjà lus) on garde c.
	if got := c.MaskOldToolResults(1); got != 2 {
		t.Fatalf("masqués = %d, attendu 2 (a et b ; c est le plus récent des lus, s n'est pas encore lu)", got)
	}
	if len(c.Messages) != n {
		t.Fatal("le nombre de messages ne doit pas changer")
	}
	if !strings.HasPrefix(c.Messages[2].Content, maskedPrefix) || !strings.Contains(c.Messages[2].Content, "read_file") {
		t.Fatalf("a non masqué correctement: %q", c.Messages[2].Content)
	}
	if c.Messages[2].ToolCallID != "a" {
		t.Fatal("tool_call_id doit être conservé")
	}
	if c.Messages[6].Content != big {
		t.Fatal("c (récent) ne doit pas être masqué")
	}
	if c.LastKnownTokens >= 5000 {
		t.Fatalf("LastKnownTokens non réduit: %d", c.LastKnownTokens)
	}
	if got := c.MaskOldToolResults(1); got != 0 {
		t.Fatalf("second passage: %d masqués, attendu 0 (idempotent)", got)
	}
}

func TestMaskOldToolResultsIfNeededRespectsThreshold(t *testing.T) {
	c := New("", 100000, 0.9, 6)
	for _, id := range []string{"a", "b"} {
		for _, m := range toolGroup(id, "read_file", strings.Repeat("x", 2000)) {
			c.AppendRaw(m)
		}
	}
	c.AddAssistant("fait") // le modèle a lu les deux résultats
	c.KeepToolResults = 0
	if c.MaskOldToolResultsIfNeeded() != 0 {
		t.Fatal("sous le seuil : rien à masquer")
	}
	c.MaxContextTokens = 500
	if c.MaskOldToolResultsIfNeeded() != 2 {
		t.Fatal("au-dessus du seuil : les 2 résultats auraient dû être masqués")
	}
	c.MaskAt = 0
	c.Messages[1].Content = strings.Repeat("y", 2000)
	if c.MaskOldToolResultsIfNeeded() != 0 {
		t.Fatal("MaskAt=0 désactive le masquage")
	}
}

// Les résultats du dernier lot d'appels (postérieurs au dernier message
// assistant) n'ont pas encore été lus : ils ne doivent jamais être masqués.
func TestMaskNeverHidesUnreadToolResults(t *testing.T) {
	c := New("", 100000, 0.9, 6)
	big := strings.Repeat("x", 2000)
	c.AddUser("go")
	for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
		c.AppendRaw(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id, Type: "function", Function: llm.ToolCallFunction{Name: "read_file", Arguments: "{}"}}}})
		c.AppendRaw(llm.Message{Role: "tool", ToolCallID: id, Content: big})
	}
	// Un seul message assistant demande 3 appels d'un coup ; résultats non lus.
	c.AppendRaw(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
		{ID: "x", Type: "function", Function: llm.ToolCallFunction{Name: "read_file", Arguments: "{}"}},
		{ID: "y", Type: "function", Function: llm.ToolCallFunction{Name: "read_file", Arguments: "{}"}},
		{ID: "z", Type: "function", Function: llm.ToolCallFunction{Name: "read_file", Arguments: "{}"}},
	}})
	for _, id := range []string{"x", "y", "z"} {
		c.AppendRaw(llm.Message{Role: "tool", ToolCallID: id, Content: big})
	}
	c.MaskOldToolResults(1)
	for _, m := range c.Messages[len(c.Messages)-3:] {
		if m.Content != big {
			t.Fatalf("résultat non lu %q masqué", m.ToolCallID)
		}
	}
}

func TestSerializeForSummaryKeepsPreviousSummary(t *testing.T) {
	out := serializeForSummary([]llm.Message{{Role: "system", Content: "RESUME-A"}, {Role: "user", Content: "suite"}})
	if !strings.Contains(out, "RESUME-A") {
		t.Fatalf("le résumé précédent est perdu: %q", out)
	}
}

func TestIsContextOverflowNotTooGeneric(t *testing.T) {
	for _, m := range []string{"tool name too long", "max_tokens exceeds the model limit"} {
		if IsContextOverflow(errors.New(m)) {
			t.Errorf("%q ne doit pas être pris pour un dépassement de contexte", m)
		}
	}
	for _, m := range []string{"the request exceeds the available context size", "prompt is too long: 300000 tokens", "context_length_exceeded"} {
		if !IsContextOverflow(errors.New(m)) {
			t.Errorf("%q doit être reconnu", m)
		}
	}
}

func TestDateStaleAndRefresh(t *testing.T) {
	c := New("base\n\nDate actuelle : A.\n\nfin", 1000, 0.9, 2)
	c.DateLine = "Date actuelle : A."
	now := time.Now()
	c.LastActivity = now.Add(-30 * time.Minute)
	if c.DateStale(now, "Date actuelle : B.") {
		t.Fatal("pause < 1h : pas de rafraîchissement")
	}
	c.LastActivity = now.Add(-2 * time.Hour)
	if c.DateStale(now, "Date actuelle : A.") {
		t.Fatal("même date : rien à faire")
	}
	if !c.DateStale(now, "Date actuelle : B.") {
		t.Fatal("date changée après 1h : attendu true")
	}
	c.RefreshDate("Date actuelle : B.")
	if c.SystemPrompt != "base\n\nDate actuelle : B.\n\nfin" || c.DateLine != "Date actuelle : B." {
		t.Fatalf("prompt non mis à jour : %q", c.SystemPrompt)
	}
}
