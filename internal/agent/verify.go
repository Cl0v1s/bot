package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"bot/internal/llm"
	"bot/internal/world"
)

// Vérification de fin de tour, hors discussion : comme la compaction, c'est un
// appel LLM à part (contexte réduit, sans raisonnement), jamais ajouté à la
// conversation. Le LLM lit la demande, la réponse finale et le journal des
// appels du tour ; il dit seulement (1) si la réponse annonce une action pas
// encore faite, (2) quels fichiers elle dit avoir créés ou modifiés. Il juge
// dans n'importe quelle langue ; les faits, eux, viennent du journal Prolog :
// erreurs non résolues, affirmations prouvées ou non par l'état du disque.
const maxVerifyResumes = 1

const verifyResumeMessage = `[Harness verification of your last answer, from the real tool-call log — not from your own account]
%s
If work is missing, do it now with the right tool (real calls, not a description) and check the result. If it was not needed or is impossible, say so plainly to the user instead of claiming it is done.`

const verifySystemPrompt = `You audit one turn of an AI assistant. You receive the user's request, the assistant's final answer, and the harness's log of the tool calls made during the turn. Answer with the JSON object only.
- "unfulfilled_action": if the final answer announces, promises or implies an action that is still to be done (for example "I will now do X", or a next step it says it is taking) instead of having done it, or if the request clearly asked for an action that the log shows was never attempted, describe that action in one short sentence. Otherwise "". A plain answer, an explanation, a question to the user, or a clearly stated inability is NOT an unfulfilled action.
- "claims": every file the final answer says it created or modified in this turn, as {"kind": "file_created" or "file_modified", "path": absolute path}. Take paths from the log. [] if none.
Do not judge quality or style. The answer may be in any language.`

var verifySchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"unfulfilled_action": {"type": "string"},
		"claims": {"type": "array", "items": {"type": "object", "properties": {
			"kind": {"type": "string", "enum": ["file_created", "file_modified"]},
			"path": {"type": "string"}
		}, "required": ["kind", "path"]}}
	},
	"required": ["unfulfilled_action", "claims"]
}`)

type verdict struct {
	UnfulfilledAction string `json:"unfulfilled_action"`
	Claims            []struct {
		Kind string `json:"kind"`
		Path string `json:"path"`
	} `json:"claims"`
}

func parseVerdict(s string) (verdict, error) {
	var v verdict
	start, end := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if start < 0 || end < start {
		return v, fmt.Errorf("pas d'objet JSON : %q", truncateForDisplay(strings.TrimSpace(s), 200))
	}
	if err := json.Unmarshal([]byte(s[start:end+1]), &v); err != nil {
		return v, err
	}
	return v, nil
}

func (v verdict) worldClaims() []world.Claim {
	out := make([]world.Claim, 0, len(v.Claims))
	for _, c := range v.Claims {
		out = append(out, world.Claim{Kind: c.Kind, Path: c.Path})
	}
	return out
}

// verifyTurn retourne les problèmes constatés (une ligne chacun), "" si rien
// à signaler. Une erreur de l'appel de vérification n'en est pas un : elle ne
// doit jamais faire échouer ni retarder le tour (retourne "").
func verifyTurn(ctx context.Context, client *llm.Client, request, answer string, w *world.World, since int) string {
	var problems []string
	if facts := w.Unresolved(since); facts != "" {
		problems = append(problems, "These calls failed and were never successfully redone:\n"+facts)
	}
	log := w.TurnLog(since)
	if log == "" {
		log = "(no tool call in this turn)"
	}
	c := client.WithoutThinking()
	c.MaxTokens = 500
	msg, _, err := c.ChatJSONStream(ctx, []llm.Message{
		{Role: "system", Content: verifySystemPrompt},
		{Role: "user", Content: fmt.Sprintf("USER REQUEST:\n%s\n\nFINAL ANSWER:\n%s\n\nTOOL-CALL LOG (this turn):\n%s\n\nProduce the JSON object.",
			truncateForDisplay(request, 2000), truncateForDisplay(answer, 3000), log)},
	}, "turn_verification", verifySchema)
	if err == nil {
		if v, perr := parseVerdict(msg.Content); perr == nil {
			if a := strings.TrimSpace(v.UnfulfilledAction); a != "" {
				problems = append(problems, "Your answer announces or implies an action that is not done: "+a)
			}
			if len(v.Claims) > 0 {
				if unproven := w.Unproven(since, v.worldClaims()); unproven != "" {
					problems = append(problems, "Your answer claims file changes that the log and the disk do not support:\n"+unproven)
				}
			}
		}
	}
	return strings.Join(problems, "\n")
}

// VerifyCanceller permet d'abandonner la vérification de fin de tour quand
// l'utilisateur envoie un nouveau message (comme la compaction automatique) :
// il n'a pas à attendre un contrôle qui retarderait sa requête. Cancel peut
// être appelé avant que la vérification ne démarre : elle est alors sautée.
type VerifyCanceller struct {
	mu        sync.Mutex
	cancelled bool
	cancel    context.CancelFunc
}

// Cancel abandonne la vérification en cours, ou à venir.
func (v *VerifyCanceller) Cancel() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.cancelled = true
	if v.cancel != nil {
		v.cancel()
	}
}

// arm retourne le contexte de la vérification, ou false si déjà annulée.
func (v *VerifyCanceller) arm(ctx context.Context) (context.Context, context.CancelFunc, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.cancelled {
		return nil, nil, false
	}
	vctx, cancel := context.WithCancel(ctx)
	v.cancel = cancel
	return vctx, cancel, true
}

type verifyCancellerKey struct{}

// WithVerifyCanceller transmet à Run le VerifyCanceller du tour.
func WithVerifyCanceller(ctx context.Context, v *VerifyCanceller) context.Context {
	return context.WithValue(ctx, verifyCancellerKey{}, v)
}
