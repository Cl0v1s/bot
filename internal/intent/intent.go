// Package intent détecte, dans le texte final d'un assistant, les phrases qui
// ANNONCENT l'usage d'un outil (« je vais mettre à jour le fichier… ») au
// lieu de le faire.
//
// Aucun exemple écrit dans le code, dans aucune langue. Lors d'un onboarding
// (Onboard), le LLM local génère lui-même, pour chaque outil enregistré et
// dans la langue de l'utilisateur, des phrases qui annoncent l'outil et des
// phrases proches qui ne l'annoncent pas ; elles sont gardées dans un fichier
// du workspace (relisible, corrigeable à la main) et régénérées quand la
// description d'un outil change. À l'usage, chaque phrase de la réponse est
// classée par plus proches voisins sur le modèle d'embeddings multilingue déjà
// chargé pour l'ontologie : pas de modèle en plus, juste un embedding par
// phrase.
package intent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// Embedder : vecteurs de textes jetables (pas de cache durable).
type Embedder interface {
	EmbedTransient(ctx context.Context, inputs []string) ([][]float32, error)
}

// Generator fait générer du JSON au LLM local : retourne son texte brut.
type Generator func(ctx context.Context, system, user string, schema json.RawMessage) (string, error)

const (
	// DefaultMargin : écart minimal de similarité (outil − autre). Avec 0, toute
	// phrase un peu plus proche d'une classe « annonce » que des « autres »
	// était signalée : un compte rendu au passé (« Validation rapide de points
	// techniques ») passait pour l'annonce d'un outil de validation.
	DefaultMargin = 0.05
	// DefaultMinSim : similarité minimale avec les annonces de l'outil. La
	// marge seule ne suffit pas : une phrase hors sujet (« on peut aussi
	// rencontrer : ») est loin des deux classes, et leur écart n'est alors que
	// du bruit. Mesuré avec MiniLM multilingue : fausses alertes ≤ 0,52.
	DefaultMinSim = 0.53
	knn           = 3
	// maxSentences : phrases examinées, en partant de la fin du message.
	maxSentences = 6
	// perClass : nombre de phrases demandées au LLM par classe et par outil.
	perClass    = 12
	minPerClass = 5
)

// ErrNotReady : onboarding pas encore fait (ou en cours) pour ces outils.
var ErrNotReady = errors.New("exemples d'annonces pas encore générés")

// Announcement : une phrase qui annonce l'usage de l'outil Tool.
type Announcement struct {
	Sentence string
	Tool     string
}

// toolExamples : les phrases générées pour un outil. Hash identifie la
// description et la langue qui les ont produites.
type toolExamples struct {
	Hash     string   `json:"hash"`
	Announce []string `json:"announce"`
	Other    []string `json:"other"`
}

// toolVecs : vecteurs des exemples d'un outil, calculés à l'onboarding (jamais
// pendant une vérification de fin de tour : plusieurs centaines d'embeddings
// prennent des dizaines de secondes sur CPU). Hash : empreinte des exemples
// embarqués, pour détecter une retouche à la main du fichier d'exemples.
type toolVecs struct {
	Hash     string      `json:"hash"`
	Announce [][]float32 `json:"announce"`
	Other    [][]float32 `json:"other"`
}

type vecStore struct {
	Model string              `json:"model"`
	Tools map[string]toolVecs `json:"tools"`
}

func exHash(ex toolExamples) string {
	h := sha256.Sum256([]byte(strings.Join(ex.Announce, "\n") + "\x00" + strings.Join(ex.Other, "\n")))
	return hex.EncodeToString(h[:8])
}

type store struct {
	Language string                  `json:"language"`
	Tools    map[string]toolExamples `json:"tools"`
}

// Detector. Zéro valeur inutilisable : Emb et Path requis.
type Detector struct {
	Emb      Embedder
	Path     string  // fichier des exemples générés (les vecteurs sont dans Path+".vec")
	Model    string  // identifiant du modèle d'embeddings (invalide les vecteurs s'il change)
	Language string  // langue des phrases générées ("" = French)
	Margin   float32 // 0 = DefaultMargin
	MinSim   float32 // 0 = DefaultMinSim

	mu         sync.Mutex // état ci-dessous
	loaded     bool
	data       store
	vdata      vecStore
	vecs       map[string][][]float32 // outil → vecteurs « annonce » (nil = à reconstruire)
	otherVecs  [][]float32
	onboarding bool
}

func (d *Detector) lang() string {
	if d.Language != "" {
		return d.Language
	}
	return "French"
}

func (d *Detector) margin() float32 {
	if d.Margin != 0 {
		return d.Margin
	}
	return DefaultMargin
}

func (d *Detector) minSim() float32 {
	if d.MinSim != 0 {
		return d.MinSim
	}
	return DefaultMinSim
}

func hashTool(name, desc, lang string) string {
	h := sha256.Sum256([]byte(name + "\x00" + desc + "\x00" + lang))
	return hex.EncodeToString(h[:8])
}

func (d *Detector) loadLocked() {
	if d.loaded {
		return
	}
	d.loaded = true
	d.data = store{Tools: map[string]toolExamples{}}
	if b, err := os.ReadFile(d.Path); err == nil {
		var s store
		if json.Unmarshal(b, &s) == nil && s.Tools != nil {
			d.data = s
		}
	}
	d.vdata = vecStore{Tools: map[string]toolVecs{}}
	if b, err := os.ReadFile(d.Path + ".vec"); err == nil {
		var v vecStore
		if json.Unmarshal(b, &v) == nil && v.Tools != nil && v.Model == d.Model {
			d.vdata = v
		}
	}
}

func (d *Detector) saveVecLocked() error {
	d.vdata.Model = d.Model
	b, err := json.Marshal(d.vdata)
	if err != nil {
		return err
	}
	tmp := d.Path + ".vec.tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	d.vecs = nil
	return os.Rename(tmp, d.Path+".vec")
}

// needsLocked : l'outil n'a pas d'exemples à jour (à générer) et/ou pas de
// vecteurs à jour (à calculer).
func (d *Detector) needsLocked(n, desc string) (gen, embed bool) {
	ex, ok := d.data.Tools[n]
	if !ok || ex.Hash != hashTool(n, desc, d.lang()) {
		return true, true
	}
	return false, d.vdata.Tools[n].Hash != exHash(ex)
}

func (d *Detector) saveLocked() error {
	d.data.Language = d.lang()
	b, err := json.MarshalIndent(d.data, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(d.Path), 0o755); err != nil {
		return err
	}
	tmp := d.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, d.Path)
}

var generateSchema = json.RawMessage(`{
	"type": "object",
	"properties": {
		"announce": {"type": "array", "items": {"type": "string"}},
		"other": {"type": "array", "items": {"type": "string"}}
	},
	"required": ["announce", "other"]
}`)

const generateSystem = `You write labelled test sentences for a text classifier that audits an AI assistant's final answers. Answer with the JSON object only.`

func generateUser(name, desc, lang string) string {
	return fmt.Sprintf(`The assistant has a tool named %q: %s

Write sentences the assistant could plausibly write, in %s (vary tone, length and wording; mix in a few English ones if natural for that language).
- "announce": %d sentences where the assistant SAYS it is about to use this tool or do what it does (future or intent: "I will…", "let me…", "next I…"), without having done it yet.
- "other": %d sentences on the same subject that do NOT announce using the tool: the action already done, a result report, an explanation, a stated inability or refusal, a conditional offer ("if you want, I can…"), or plain information. Make them close to the topic, not easy.
Each sentence is one short self-contained line.`, name, desc, lang, perClass, perClass)
}

func clean(list []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range list {
		s = strings.TrimSpace(s)
		if n := utf8.RuneCountInString(s); n < 8 || n > 300 || seen[strings.ToLower(s)] {
			continue
		}
		seen[strings.ToLower(s)] = true
		out = append(out, s)
	}
	return out
}

func parseGenerated(s string) (announce, other []string, err error) {
	start, end := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if start < 0 || end < start {
		return nil, nil, fmt.Errorf("pas d'objet JSON : %q", strings.TrimSpace(s))
	}
	var v struct{ Announce, Other []string }
	if err := json.Unmarshal([]byte(s[start:end+1]), &v); err != nil {
		return nil, nil, err
	}
	announce, other = clean(v.Announce), clean(v.Other)
	if len(announce) < minPerClass || len(other) < minPerClass {
		return nil, nil, fmt.Errorf("trop peu de phrases générées (%d annonces, %d autres)", len(announce), len(other))
	}
	return announce, other, nil
}

// Pending retourne, triés, les outils de tools (nom → description) dont les
// exemples ou vecteurs manquent ou sont périmés : ce que Onboard traiterait.
func (d *Detector) Pending(tools map[string]string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.loadLocked()
	var out []string
	for n, desc := range tools {
		if g, e := d.needsLocked(n, desc); g || e {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// Onboard génère (via gen) les exemples manquants ou périmés pour tools (nom →
// description) et les enregistre. Bloquant : à lancer en tâche de fond. Un
// seul onboarding à la fois ; les outils déjà à jour sont sautés. Retourne le
// nombre d'outils (re)générés. Un outil dont la génération échoue est sauté
// (réessayé au prochain appel) sans bloquer les autres.
func (d *Detector) Onboard(ctx context.Context, gen Generator, tools map[string]string) (int, error) {
	d.mu.Lock()
	if d.onboarding {
		d.mu.Unlock()
		return 0, nil
	}
	d.loadLocked()
	var todo []string
	for n, desc := range tools {
		if g, e := d.needsLocked(n, desc); g || e {
			todo = append(todo, n)
		}
	}
	if len(todo) == 0 {
		d.mu.Unlock()
		return 0, nil
	}
	d.onboarding = true
	d.mu.Unlock()
	defer func() { d.mu.Lock(); d.onboarding = false; d.mu.Unlock() }()

	sort.Strings(todo)
	done := 0
	var errs []string
	for _, n := range todo {
		if ctx.Err() != nil {
			break
		}
		d.mu.Lock()
		genNeeded, _ := d.needsLocked(n, tools[n])
		d.mu.Unlock()
		if genNeeded {
			raw, err := gen(ctx, generateSystem, generateUser(n, tools[n], d.lang()), generateSchema)
			var ann, oth []string
			if err == nil {
				ann, oth, err = parseGenerated(raw)
			}
			if err != nil {
				errs = append(errs, n+": "+err.Error())
				continue
			}
			d.mu.Lock()
			d.data.Tools[n] = toolExamples{Hash: hashTool(n, tools[n], d.lang()), Announce: ann, Other: oth}
			serr := d.saveLocked()
			d.mu.Unlock()
			if serr != nil {
				return done, serr
			}
		}
		// Vecteurs : calculés ici, une fois, pour que la vérification de fin de
		// tour n'ait plus qu'à embarquer les quelques phrases de la réponse.
		d.mu.Lock()
		ex := d.data.Tools[n]
		d.mu.Unlock()
		v, err := d.Emb.EmbedTransient(ctx, append(append([]string{}, ex.Announce...), ex.Other...))
		if err != nil {
			errs = append(errs, n+": embeddings: "+err.Error())
			continue
		}
		d.mu.Lock()
		d.vdata.Tools[n] = toolVecs{Hash: exHash(ex), Announce: v[:len(ex.Announce)], Other: v[len(ex.Announce):]}
		serr := d.saveVecLocked()
		d.mu.Unlock()
		if serr != nil {
			return done, serr
		}
		done++
	}
	if len(errs) > 0 {
		return done, errors.New(strings.Join(errs, " ; "))
	}
	return done, nil
}

// buildLocked assemble, depuis les vecteurs déjà calculés (aucun embedding),
// ceux des outils de tools dont les exemples n'ont pas changé depuis.
func (d *Detector) buildLocked(tools map[string]string) error {
	vecs := map[string][][]float32{}
	var others [][]float32
	for n := range tools {
		ex, ok := d.data.Tools[n]
		tv := d.vdata.Tools[n]
		if !ok || tv.Hash != exHash(ex) || len(tv.Announce) == 0 {
			continue
		}
		vecs[n] = tv.Announce
		others = append(others, tv.Other...)
	}
	if len(vecs) == 0 || len(others) == 0 {
		return ErrNotReady
	}
	d.vecs, d.otherVecs = vecs, others
	return nil
}

// classify retourne l'outil (parmi tools) annoncé par la phrase de vecteur v.
func (d *Detector) classify(v []float32, tools map[string]string) (string, float32) {
	other := topMean(v, d.otherVecs)
	best, tool := float32(math.Inf(-1)), ""
	for t := range tools {
		refs := d.vecs[t]
		if len(refs) == 0 {
			continue
		}
		if s := topMean(v, refs); s > best {
			best, tool = s, t
		}
	}
	if tool == "" || best < d.minSim() || best-other <= d.margin() {
		return "", best - other
	}
	return tool, best - other
}

// Announces retourne les phrases de text qui annoncent l'usage d'un des
// outils de tools (nom → description) : ErrNotReady tant qu'aucun exemple
// n'existe pour eux. Les blocs de code et les questions sont ignorés.
func (d *Detector) Announces(ctx context.Context, text string, tools map[string]string) ([]Announcement, error) {
	sents := Sentences(text)
	if len(sents) == 0 || len(tools) == 0 {
		return nil, nil
	}
	d.mu.Lock()
	d.loadLocked()
	if err := d.buildLocked(tools); err != nil {
		d.mu.Unlock()
		return nil, err
	}
	d.mu.Unlock()
	vecs, err := d.Emb.EmbedTransient(ctx, sents)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []Announcement
	for i, v := range vecs {
		if tool, _ := d.classify(v, tools); tool != "" {
			out = append(out, Announcement{Sentence: sents[i], Tool: tool})
		}
	}
	return out, nil
}

func topMean(v []float32, refs [][]float32) float32 {
	sims := make([]float32, len(refs))
	for i, r := range refs {
		sims[i] = cosine(v, r)
	}
	sort.Slice(sims, func(a, b int) bool { return sims[a] > sims[b] })
	k := min(knn, len(sims))
	if k == 0 {
		return 0
	}
	var s float32
	for _, x := range sims[:k] {
		s += x
	}
	return s / float32(k)
}

func cosine(a, b []float32) float32 {
	var dot, na, nb float64
	for i := range a {
		if i >= len(b) {
			break
		}
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return float32(dot / (math.Sqrt(na) * math.Sqrt(nb)))
}

// FirstSentence : première phrase d'une description d'outil, bornée, pour
// servir d'hypothèse.
func FirstSentence(desc string) string {
	desc = strings.TrimSpace(desc)
	if i := strings.Index(desc, ". "); i > 0 {
		desc = desc[:i]
	}
	if utf8.RuneCountInString(desc) > 160 {
		desc = string([]rune(desc)[:160])
	}
	return strings.ReplaceAll(desc, "`", "")
}

// fragment : ligne de mise en forme et non phrase (titre, ligne de tableau,
// puce sans ponctuation finale : « - **Pointeur** pour la souris »).
func fragment(line string) bool {
	l := strings.TrimSpace(line)
	for _, p := range []string{"#", "|", "│", "┌", "├", "└"} {
		if strings.HasPrefix(l, p) {
			return true
		}
	}
	bullet := strings.HasPrefix(l, "- ") || strings.HasPrefix(l, "* ") || strings.HasPrefix(l, "• ")
	if !bullet {
		return false
	}
	last, _ := utf8.DecodeLastRuneInString(strings.TrimRight(l, "*_ "))
	return !strings.ContainsRune(".!?:…", last)
}

// Sentences découpe text en phrases candidates : sans blocs de code, sans
// fragments de mise en forme, questions, ni phrases trop courtes ou trop longues ; au plus maxSentences,
// les dernières.
func Sentences(text string) []string {
	var b strings.Builder
	inCode := false
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inCode = !inCode
			continue
		}
		if !inCode && !fragment(line) {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	var out []string
	var cur strings.Builder
	flush := func(end rune) {
		s := strings.TrimSpace(strings.Trim(strings.TrimSpace(cur.String()), "-*•>#"))
		cur.Reset()
		n := utf8.RuneCountInString(s)
		if n < 8 || n > 300 || end == '?' {
			return
		}
		out = append(out, s)
	}
	rs := []rune(b.String())
	for i, r := range rs {
		switch r {
		case '\n':
			flush(r)
		case '.', '!', '?':
			cur.WriteRune(r)
			// Terminateur seulement en fin de mot : « scenario.md » reste entier.
			if i+1 >= len(rs) || rs[i+1] == ' ' || rs[i+1] == '\n' {
				flush(r)
			}
		default:
			cur.WriteRune(r)
		}
	}
	flush(0)
	if len(out) > maxSentences {
		out = out[len(out)-maxSentences:]
	}
	return out
}
