package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bot/internal/intent"
	"bot/internal/llm"
	"bot/internal/world"
)

// Vérification de fin de tour, hors discussion, jamais ajoutée à la
// conversation : les faits viennent du journal Prolog (erreurs non résolues)
// et un classificateur local (CPU, aucun appel LLM) repère les annonces
// d'action dans la réponse finale.
const maxVerifyResumes = 3

const verifyResumeMessage = `[Harness verification of your last answer, from the real tool-call log — not from your own account]
%s
If work is missing, do it now with the right tool (real calls, not a description) and check the result. If it was not needed or is impossible, say so plainly to the user instead of claiming it is done.
If the flagged sentence is a false alarm (it summarizes past events or third parties, e.g. Slack messages, and does not claim an action of yours), do not apologize or discuss this check: re-send your previous answer unchanged.`

// ActionDetector repère, dans un texte, les phrases qui annoncent une action
// non faite (voir intent.Detector : classificateur local sur CPU).
type ActionDetector interface {
	Announces(ctx context.Context, text string, tools map[string]string) ([]intent.Announcement, error)
	// Onboard génère (via le LLM local) les exemples manquants pour tools.
	Onboard(ctx context.Context, gen intent.Generator, tools map[string]string) (int, error)
	// Pending : outils dont les exemples manquent ou sont périmés.
	Pending(tools map[string]string) []string
}

const announceTimeout = 15 * time.Second

// llmGenerator adapte le client LLM à intent.Generator (sans raisonnement).
func llmGenerator(client *llm.Client) intent.Generator {
	return func(ctx context.Context, system, user string, schema json.RawMessage) (string, error) {
		c := client.WithoutThinking()
		c.MaxTokens = 2000
		msg, _, err := c.ChatJSONStream(ctx, []llm.Message{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		}, "intent_examples", schema)
		return msg.Content, err
	}
}

var actionDetector atomic.Pointer[ActionDetector]

// SetActionDetector installe le classificateur d'annonces d'action utilisé
// par la vérification de fin de tour (nil : désactivé).
func SetActionDetector(d ActionDetector) {
	if d == nil {
		actionDetector.Store(nil)
		return
	}
	actionDetector.Store(&d)
}

// verifyTurn retourne les problèmes constatés (une ligne chacun), "" si rien
// à signaler : (1) appels en échec jamais refaits, d'après le journal ;
// (2) phrases de la réponse finale qui annoncent l'utilisation d'un outil
// (classificateur, une classe par outil) alors que le journal n'en montre
// aucun appel dans ce tour — le tour se termine ici sans appel d'outil.
// specs : les outils réellement disponibles (hypothèses du classificateur). Une erreur du
// classificateur n'en est pas un : elle ne doit jamais faire échouer ni
// retarder le tour.
func verifyTurn(ctx context.Context, answer string, w *world.World, since int, specs []llm.Tool) string {
	var problems []string
	if facts := w.Unresolved(since); facts != "" {
		problems = append(problems, "These calls failed and were never successfully redone:\n"+facts)
	}
	if d := actionDetector.Load(); d != nil {
		tools := toolDescriptions(specs)
		// Borné : un modèle d'embeddings à recharger ne doit pas faire attendre le tour.
		actx, cancel := context.WithTimeout(ctx, announceTimeout)
		anns, err := (*d).Announces(actx, answer, tools)
		cancel()
		if err == nil {
			called := w.CalledTools(since)
			var lines []string
			for _, a := range anns {
				if called[a.Tool] {
					continue
				}
				lines = append(lines, fmt.Sprintf("- \"%s\" → no %s call was made in this turn", a.Sentence, a.Tool))
			}
			if len(lines) > 0 {
				problems = append(problems, "Your answer announces tool actions that were never performed:\n"+strings.Join(lines, "\n"))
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
