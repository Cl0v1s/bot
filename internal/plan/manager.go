package plan

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"bot/internal/agent"
	"bot/internal/convo"
	"bot/internal/llm"
	"bot/internal/logic"
	"bot/internal/skills"
	"bot/internal/tools"
)

// Config : dépendances du Manager.
type Config struct {
	Client *llm.Client
	Skills []skills.Skill
	// NewConv crée la conversation d'un sous-appel (vérificateur de fait) avec
	// le system prompt donné.
	NewConv func(system string) *convo.Conversation
	// MaxAsks : nombre maximal de faits demandés au vérificateur par plan
	// (au-delà, ils restent inconnus). 0 = 25.
	MaxAsks int
	// VerifySteps : étapes d'outils max d'une vérification. 0 = 10.
	VerifySteps int
	// CacheFile : fichier JSON du cache des plans de skills (voir cache.go).
	// "" = cache en mémoire seulement.
	CacheFile string
}

// Manager construit, valide et fait respecter les plans. Implémente
// agent.ToolGate. Sûr pour un usage séquentiel (un tour à la fois).
type Manager struct {
	cfg Config
	eng *logic.Engine

	mu       sync.Mutex
	base     *tools.Registry // outils du sous-agent vérificateur (sans les outils du plan)
	progSink func(title string, lines []string)
	traceFn  func(kind, msg string)
	cache    map[string]Spec
	sink     func(agent.Event)
	ctx      context.Context
	active   *activePlan
	pending  *planStep
	asks     int

	// Coutures de test : conversion texte→JSON et vérification d'un fait.
	convert func(ctx context.Context, system, user string) (string, error)
	verify  func(ctx context.Context, system, user string) (string, error)
}

type planStep struct {
	Step
	done   bool
	detail string
	status string // verdict de validation : READY, AFTER, NEEDS CHECK, BLOCKED, ORDER
}

type activePlan struct {
	title string
	kind  string
	steps []*planStep
	goal  []Fact
}

// NewManager crée un Manager. Le moteur est fourni ensuite (SetEngine), car
// il a besoin de Manager.Ask comme demandeur de faits.
func NewManager(cfg Config) *Manager {
	if cfg.MaxAsks <= 0 {
		cfg.MaxAsks = 25
	}
	if cfg.VerifySteps <= 0 {
		cfg.VerifySteps = 5
	}
	m := &Manager{cfg: cfg}
	m.convert = m.convertWithClient
	m.verify = m.verifyWithAgent
	return m
}

// SetEngine fournit le moteur Prolog (créé avec logic.WithAsker(m.Ask)).
func (m *Manager) SetEngine(e *logic.Engine) { m.eng = e }

// SetBase fournit le registre d'outils du sous-agent vérificateur : tous les
// outils actifs, SAUF ceux du plan (pas de récursion).
func (m *Manager) SetBase(r *tools.Registry) {
	m.mu.Lock()
	m.base = r
	m.mu.Unlock()
}

// SetEventSink : reçoit les appels d'outils du vérificateur, pour l'affichage.
func (m *Manager) SetEventSink(fn func(agent.Event)) {
	m.mu.Lock()
	m.sink = fn
	m.mu.Unlock()
}

// SetProgramSink : reçoit, à chaque plan construit, tout le Prolog produit
// (voir logic.Engine.Program), pour l'affichage.
func (m *Manager) SetProgramSink(fn func(title string, lines []string)) {
	m.mu.Lock()
	m.progSink = fn
	m.mu.Unlock()
}

// Types de messages de SetTrace.
const (
	TracePlan   = "plan"   // état du plan (chaîne d'étapes)
	TraceLLM    = "llm"    // le LLM (convertisseur) → Prolog
	TraceProlog = "prolog" // Prolog → le LLM / l'utilisateur (verdicts)
	TraceAsk    = "ask"    // Prolog → vérificateur (LLM avec outils) et sa réponse
	TraceGate   = "gate"   // décisions du filtre d'appels d'outils
)

// SetTrace : reçoit en temps réel chaque échange entre le LLM et Prolog.
func (m *Manager) SetTrace(fn func(kind, msg string)) {
	m.mu.Lock()
	m.traceFn = fn
	m.mu.Unlock()
}

func (m *Manager) trace(kind, format string, a ...any) {
	m.mu.Lock()
	fn := m.traceFn
	m.mu.Unlock()
	if fn != nil {
		fn(kind, fmt.Sprintf(format, a...))
	}
}

func (m *Manager) setCtx(ctx context.Context) {
	m.mu.Lock()
	m.ctx = ctx
	m.mu.Unlock()
}

func (m *Manager) curCtx() context.Context {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx == nil {
		return context.Background()
	}
	return m.ctx
}

// Clear abandonne le plan actif (le contrôle des appels d'outils cesse).
func (m *Manager) Clear() {
	m.mu.Lock()
	m.active, m.pending = nil, nil
	m.mu.Unlock()
}

// Describe résume le plan actif (commande /plan) ; "" s'il n'y en a pas.
func (m *Manager) Describe() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Plan « %s » (%s)\n", m.active.title, m.active.kind)
	for i, s := range m.active.steps {
		mark := " "
		if s.done {
			mark = "x"
		}
		fmt.Fprintf(&b, "  [%s] %d. %s — %s\n", mark, i+1, s.Action, s.Description)
	}
	return strings.TrimRight(b.String(), "\n")
}

func (m *Manager) toolNames() map[string]bool {
	m.mu.Lock()
	base := m.base
	m.mu.Unlock()
	if base.Empty() {
		return nil
	}
	out := map[string]bool{}
	for _, sp := range base.Specs() {
		// run_claude (agent lourd) n'est jamais attribué à une étape.
		if sp.Function.Name != "run_claude" {
			out[sp.Function.Name] = true
		}
	}
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---- Vérificateur de faits (provider « LLM » de Prolog)

const verifierSystem = `You verify ONE fact about the real world for a logic engine that is about to decide whether actions are possible. You may call tools to observe (reading files, listing directories, git status, ps, docker ps, --version...). Observe only: never write, install, delete or run anything that changes state. Entities are plain names, or "file:<absolute path>" for a file or directory. You have very few tool calls (about 5): conclude as soon as you can. If the fact is not something that can be observed in the real world right now (for example the result of a step of the plan that has not been executed yet, or an abstract flag), answer VALUE: unknown IMMEDIATELY, without calling any tool; never search the whole workspace for it. Your final message must end with a last line that is exactly one of:
VALUE: true
VALUE: false
VALUE: unknown
(unknown only if you truly cannot tell after trying). Put one short line of evidence before it.`

var valueRe = regexp.MustCompile(`(?im)^\s*VALUE:\s*(true|false|unknown)\s*$`)

func parseValue(reply string) (logic.Value, string) {
	ms := valueRe.FindAllStringSubmatch(reply, -1)
	if len(ms) == 0 {
		return logic.Unknown, "no VALUE line in the verifier's answer"
	}
	ev := strings.TrimSpace(valueRe.ReplaceAllString(reply, ""))
	return logic.Value(strings.ToLower(ms[len(ms)-1][1])), ev
}

// Ask répond à Prolog : l'entité est-elle dans l'état state ? (agit comme
// provider « LLM » : voir logic.WithAsker). Appelée avec le verrou du moteur
// pris : ne rappelle JAMAIS le moteur.
func (m *Manager) Ask(entity, state string) (logic.Value, string) {
	m.mu.Lock()
	if m.asks >= m.cfg.MaxAsks {
		m.mu.Unlock()
		return logic.Unknown, "verification budget exhausted for this plan"
	}
	if m.active != nil {
		// Un fait que produit une étape du plan n'existe pas encore : inutile
		// (et coûteux) de le demander au vérificateur.
		for _, st := range m.active.steps {
			for _, f := range st.Causes {
				if f.ID == entity && f.State == state {
					m.mu.Unlock()
					return logic.Unknown, "produced by plan step " + st.Action + ", not yet executed"
				}
			}
		}
	}
	m.asks++
	ctx := m.ctx
	var plan string
	if m.active != nil {
		plan = describeForVerifier(m.active)
	}
	m.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	m.trace(TraceAsk, "❓ vérification : %s est-il « %s » ?", shortEntity(entity), state)
	user := fmt.Sprintf("Fact to verify: is %s in the state %q?\n", describeEntity(entity), state)
	if plan != "" {
		user += "\nContext (the plan this fact belongs to; use it to understand what the state word means):\n" + plan
	}
	reply, err := m.verify(ctx, verifierSystem, user)
	if err != nil {
		m.trace(TraceAsk, "⚠️ vérificateur en erreur (%v) → inconnu", err)
		return logic.Unknown, err.Error()
	}
	v, ev := parseValue(reply)
	m.trace(TraceAsk, "💡 %s/%s = %s — %s", shortEntity(entity), state, v, firstLine(ev))
	return v, ev
}

func describeEntity(e string) string {
	if strings.HasPrefix(e, "file:") {
		return "the file or directory " + strings.TrimPrefix(e, "file:")
	}
	return "the entity " + e
}

func describeForVerifier(p *activePlan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Plan: %s\n", p.title)
	for i, s := range p.steps {
		fmt.Fprintf(&b, "%d. %s: %s\n", i+1, s.Action, s.Description)
	}
	return b.String()
}

func (m *Manager) verifyWithAgent(ctx context.Context, system, user string) (string, error) {
	if m.cfg.Client == nil || m.cfg.NewConv == nil {
		return "", fmt.Errorf("no verifier configured")
	}
	m.mu.Lock()
	base, sink := m.base, m.sink
	m.mu.Unlock()
	if base == nil {
		base = tools.NewRegistry()
	}
	conv := m.cfg.NewConv(system)
	conv.AddUser(user)
	reply, _, err := agent.Run(agent.WithoutToolGate(ctx), m.cfg.Client, conv, base, m.cfg.VerifySteps, 0, false, func(e agent.Event) {
		if sink == nil {
			return
		}
		switch e.Kind {
		case agent.EventToolCall, agent.EventToolResult, agent.EventWarning:
			if e.Tool != "" {
				e.Tool = "vérification › " + e.Tool
			}
			sink(e)
		}
	})
	return reply, err
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}

func shortEntity(e string) string {
	if strings.HasPrefix(e, "file:") {
		return "📄 " + filepath.Base(strings.TrimPrefix(e, "file:"))
	}
	return e
}

func stepIcon(status string) string {
	switch status {
	case "READY":
		return "🟢"
	case "AFTER":
		return "⏳"
	case "NEEDS CHECK":
		return "🔍"
	case "BLOCKED":
		return "🚫"
	case "ORDER":
		return "↕️"
	}
	return "⚪"
}

// chain : « ✅ a --> 🟢 b --> ⏳ c » — l'état du plan en une ligne. ✅ fait,
// 🟢 réalisable maintenant (Prolog : prérequis réunis), ⏳ attend une étape
// précédente, 🔍 fait à vérifier, 🚫 impossible. Ne pas appeler pendant
// qu'un fait est demandé au vérificateur (verrou du moteur).
func (m *Manager) chain(p *activePlan) string {
	var parts []string
	for _, s := range p.steps {
		m.mu.Lock()
		done, st := s.done, s.status
		m.mu.Unlock()
		icon := "✅"
		if !done {
			icon = stepIcon(st)
			if st != "BLOCKED" && st != "ORDER" && m.eng != nil && m.eng.CanDo(s.Action) {
				icon = "🟢"
			} else if st == "READY" {
				icon = "⏳"
			}
		}
		parts = append(parts, icon+" "+s.Action)
	}
	return strings.Join(parts, " --> ")
}
