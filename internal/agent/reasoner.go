package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"

	"bot/internal/convo"
	"bot/internal/llm"
	"bot/internal/ontology"
	"bot/internal/reason"
	"bot/internal/skills"
	"bot/internal/tools"
)

type (
	reasonerCtxKey struct{}
	recalledCtxKey struct{}
)

// WithReasoner transmet à Run le moteur de raisonnement (voir
// internal/reason) : avant d'agir, Run déduit de la demande un plan d'outils
// et l'ajoute au message de l'utilisateur. Sans moteur, Run se comporte
// comme avant. Passé par le contexte, comme WithSkills.
func WithReasoner(ctx context.Context, e *reason.Engine) context.Context {
	if e == nil {
		return ctx
	}
	return context.WithValue(ctx, reasonerCtxKey{}, e)
}

// PlanLog garde le raisonnement COMPLET (traits, arbre, objectifs, étapes) de
// chaque plan construit pendant un tour : le plan initial, puis chaque plan
// reconstruit après un load_skill. /plan l'affiche en entier.
type PlanLog struct {
	mu      sync.Mutex
	entries []string
	results []*reason.Result

	// Explicabilité (reason.Session.Explain) : conservés d'un tour à l'autre.
	traces      []string // journal d'événements des derniers tours (le plus récent en dernier)
	lastExplain string   // explication complète du dernier tour (objectifs, étapes, événements)
}

// Reset vide le journal (début d'un tour).
func (l *PlanLog) Reset() {
	if l != nil {
		l.mu.Lock()
		l.entries, l.results = nil, nil
		l.mu.Unlock()
	}
}

// Entries : les plans du dernier tour, du premier au dernier.
func (l *PlanLog) Entries() []string {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.entries...)
}

// Results : les plans du dernier tour (le dernier fait foi), pour les comparer
// aux appels effectifs (reason.Compare).
func (l *PlanLog) Results() []*reason.Result {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]*reason.Result(nil), l.results...)
}

func (l *PlanLog) add(label string, res *reason.Result) {
	if l == nil || res == nil {
		return
	}
	text := "══ " + label + " ══\n" + res.Explain()
	if b := res.Block(); b != "" {
		text += "\nBloc ajouté à la demande :\n" + b
	}
	l.mu.Lock()
	l.entries = append(l.entries, text)
	l.results = append(l.results, res)
	l.mu.Unlock()
}

// saveTurn enregistre l'explication et le journal du tour qui se termine.
func (l *PlanLog) saveTurn(explain, trace string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lastExplain = explain
	if strings.TrimSpace(trace) != "" {
		l.traces = append(l.traces, trace)
		if len(l.traces) > 5 {
			l.traces = l.traces[len(l.traces)-5:]
		}
	}
}

// Explanation : l'explication complète du dernier tour ("" s'il n'y en a pas).
func (l *PlanLog) Explanation() string {
	if l == nil {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastExplain
}

// PastTraces : les journaux d'événements des tours précédents.
func (l *PlanLog) PastTraces() []string {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.traces...)
}

type planLogCtxKey struct{}

// WithPlanLog fait enregistrer dans l, pendant Run, le raisonnement complet de
// chaque plan.
func WithPlanLog(ctx context.Context, l *PlanLog) context.Context {
	if l == nil {
		return ctx
	}
	return context.WithValue(ctx, planLogCtxKey{}, l)
}

func planLogFrom(ctx context.Context) *PlanLog {
	l, _ := ctx.Value(planLogCtxKey{}).(*PlanLog)
	return l
}

// WithRecalled transmet à Run les concepts que l'ontologie a rappelés pour
// la demande (voir ontology.Store.AnnotateNames), dont le voisinage nourrit
// le raisonnement.
func WithRecalled(ctx context.Context, names []string) context.Context {
	if len(names) == 0 {
		return ctx
	}
	return context.WithValue(ctx, recalledCtxKey{}, names)
}

func reasonerFromContext(ctx context.Context) *reason.Engine {
	e, _ := ctx.Value(reasonerCtxKey{}).(*reason.Engine)
	return e
}

func recalledFromContext(ctx context.Context) []string {
	n, _ := ctx.Value(recalledCtxKey{}).([]string)
	return n
}

// ToolSpecs convertit les outils du registre pour le moteur de raisonnement.
func ToolSpecs(registry *tools.Registry) []reason.ToolSpec {
	var out []reason.ToolSpec
	for _, s := range registry.Specs() {
		out = append(out, reason.ToolSpec{Name: s.Function.Name, Description: s.Function.Description, Params: paramNames(s.Function.Parameters)})
	}
	return out
}

// planFor raisonne sur prompt (sans blocs ajoutés) avec les outils du
// registre, les skills et les concepts rappelés du contexte. Les skills sont
// des capacités comme les autres : le moteur décide lesquelles la demande
// vise ; history sert seulement à écarter celles déjà lues.
func planFor(ctx context.Context, eng *reason.Engine, registry *tools.Registry, prompt string, history []llm.Message) (*reason.Result, error) {
	all := skillsFromContext(ctx)
	var read []string
	for _, sk := range all {
		if skillAlreadyRead(sk, history) {
			read = append(read, sk.Name)
		}
	}
	// Dans un tour (Run), la base de faits reste ouverte au modèle : on la garde
	// et on y rejoue ce qu'il y avait posé avant la reconstruction du plan.
	ref := tools.DatalogRefFrom(ctx)
	prev, _ := ref.Get().(*reason.Session)
	res, err := eng.Reason(ctx, reason.Input{
		Prompt:     ontology.StripRecall(prompt),
		Tools:      ToolSpecs(registry),
		Skills:     all,
		SkillsRead: read,
		SkillText:  loadedSkillText(all, read),
		Recalled:   recalledFromContext(ctx),
		KeepBase:   ref != nil,
		Previous:   prev,
	})
	if err == nil && res != nil && res.Session != nil {
		res.Session.SetPast(planLogFrom(ctx).PastTraces())
		ref.Set(res.Session)
		prev.Close()
		res.Session.Update() // pose la référence de l'avancement

	}
	return res, err
}

// PlanFor est planFor pour une demande isolée (commande /plan) : aucune
// skill n'est déjà lue.
func PlanFor(ctx context.Context, registry *tools.Registry, prompt string) (*reason.Result, error) {
	eng := reasonerFromContext(ctx)
	if eng == nil {
		return nil, errNoReasoner
	}
	return planFor(ctx, eng, registry, prompt, nil)
}

// Capabilities décrit la base de capacités du moteur (commande /plan kb).
func Capabilities(ctx context.Context, registry *tools.Registry) (string, error) {
	eng := reasonerFromContext(ctx)
	if eng == nil {
		return "", errNoReasoner
	}
	return eng.Capabilities(ToolSpecs(registry), skillsFromContext(ctx))
}

type reasonerError string

func (e reasonerError) Error() string { return string(e) }

const errNoReasoner = reasonerError("moteur de raisonnement indisponible")

// addPlan ajoute à la dernière demande de l'utilisateur le plan déduit par
// le moteur (s'il y a quelque chose à planifier) et le retourne pour
// affichage. Une panne du moteur n'empêche jamais de répondre : elle est
// seulement signalée (warn). ok indique si le moteur a pu raisonner : sinon
// l'appelant continue sans plan.
func addPlan(ctx context.Context, conv *convo.Conversation, registry *tools.Registry, prompt string, warn func(string)) (plan string, ok bool) {
	eng := reasonerFromContext(ctx)
	if eng == nil || registry.Empty() {
		return "", false
	}
	res, err := planFor(ctx, eng, registry, prompt, conv.Full())
	if err != nil {
		if warn != nil {
			warn("moteur de raisonnement : " + err.Error())
		}
		return "", false
	}
	planLogFrom(ctx).add("plan initial", res)
	block := res.Block()
	if block == "" {
		return "", true
	}
	conv.AppendToLastUser("\n\n" + block)
	return strings.TrimSpace(block), true
}

// maxReplans : reconstructions de plan par Run (garde-fou contre une boucle
// de load_skill, pas une limite sur les skills).
const maxReplans = 3

// loadedSkillText : instructions des skills lues, EN ENTIER, pour que le
// classifieur voie ce qu'elles prescrivent. Aucune coupure : la commande
// exacte et ses arguments sont souvent loin dans le texte (octet 3600 et 5253
// dans une skill de 11 Ko), et un texte tronqué ferait inventer la suite au
// modèle.
func loadedSkillText(all []skills.Skill, read []string) string {
	isRead := map[string]bool{}
	for _, n := range read {
		isRead[n] = true
	}
	var b strings.Builder
	for _, sk := range all {
		if !isRead[sk.Name] {
			continue
		}
		data, err := os.ReadFile(sk.Path)
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "### Skill %s\n%s\n\n", sk.Name, strings.TrimSpace(string(data)))
	}
	return strings.TrimSpace(b.String())
}

// replanAfterSkill reconstruit le plan une fois une skill chargée : ses
// instructions changent souvent largement ce qu'il faut faire. L'ancien plan
// du message de l'utilisateur est marqué périmé ; le nouveau est retourné
// (pour être joint au résultat de load_skill, là où le modèle le lit
// ensuite) et vide s'il n'y a rien à ajouter.
func replanAfterSkill(ctx context.Context, conv *convo.Conversation, registry *tools.Registry, warn func(string)) string {
	eng := reasonerFromContext(ctx)
	if eng == nil {
		return ""
	}
	prompt := lastUserPrompt(conv)
	res, err := planFor(ctx, eng, registry, prompt, conv.Full())
	if err != nil {
		if warn != nil {
			warn("moteur de raisonnement (plan mis à jour) : " + err.Error())
		}
		return ""
	}
	planLogFrom(ctx).add("plan reconstruit après lecture d'une skill", res)
	block := res.Block()
	for i := len(conv.Messages) - 1; i >= 0; i-- {
		if conv.Messages[i].Role != "user" {
			continue
		}
		if text, ok := ontology.SupersedePlan(conv.Messages[i].Content); ok {
			conv.Messages[i].Content = text
			break
		}
	}
	return strings.TrimSpace(block)
}

// lastUserPrompt : la dernière demande de l'utilisateur (sans blocs ajoutés)
// ; les messages "user" de relance du harnais sont ignorés grâce au marqueur
// de plan : on remonte jusqu'au premier message user de ce tour qui en porte.
func lastUserPrompt(conv *convo.Conversation) string {
	for i := len(conv.Messages) - 1; i >= 0; i-- {
		m := conv.Messages[i]
		if m.Role == "user" && strings.Contains(m.Content, ontology.PlanStart) {
			return ontology.StripRecall(m.Content)
		}
	}
	return lastUserMessage(conv.Full())
}

// paramNames : noms (triés) des paramètres d'un schéma JSON d'outil.
func paramNames(schema json.RawMessage) []string {
	var sc struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if json.Unmarshal(schema, &sc) != nil {
		return nil
	}
	names := make([]string, 0, len(sc.Properties))
	for n := range sc.Properties {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
