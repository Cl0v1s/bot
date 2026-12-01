// Package localnlp identifie les concepts clés d'un texte avec deux modèles
// ONNX exécutés sur CPU, en Go pur (hugot, backend Go : ni cgo, ni Python) :
//
//   - NER (reconnaissance d'entités nommées : personnes, organisations,
//     lieux, dates), multilingue ;
//   - POS (étiquetage morpho-syntaxique : noms communs, noms propres,
//     adjectifs...), français.
//
// Les modèles quantifiés (~110-140 Mo chacun) sont téléchargés depuis
// Hugging Face au premier usage dans Dir/models, chargés à la demande, puis
// déchargés de la mémoire après IdleTimeout d'inactivité (comme
// localembed). Utilisé par ontology.Store pour le rappel automatique.
package localnlp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/knights-analytics/hugot"
	"github.com/knights-analytics/hugot/pipelines"

	"bot/internal/localembed"
)

const (
	onnxFile        = "onnx/model_quantized.onnx"
	downloadTimeout = 15 * time.Minute
	// chunkRunes : taille max d'un morceau de texte soumis aux modèles (leur
	// fenêtre est de 512 tokens ; on découpe par phrases sous cette borne).
	chunkRunes = 700
	// minScore : confiance minimale d'une entité NER.
	minScore = 0.6
)

// Modèles par défaut (dépôts Hugging Face, variante ONNX quantifiée).
const (
	DefaultNERModel = "Xenova/distilbert-base-multilingual-cased-ner-hrl"
	DefaultPOSModel = "Xenova/french-camembert-postag-model"
)

// posKept : étiquettes POS (jeu du French Treebank) retenues comme termes
// clés : noms communs, noms propres, adjectifs, mots étrangers/inconnus.
var posKept = map[string]bool{"NC": true, "NPP": true, "ADJ": true, "ET": true}

// nerKept : types d'entités NER retenus (les dates sont du bruit pour un
// rappel de concepts).
var nerKept = map[string]bool{"PER": true, "ORG": true, "LOC": true}

// Tagger : NER + POS locaux. NERModel ou POSModel vide : ce modèle est
// désactivé.
type Tagger struct {
	Dir         string
	NERModel    string
	POSModel    string
	IdleTimeout time.Duration

	mu      sync.Mutex
	session *hugot.Session
	ner     *pipelines.TokenClassificationPipeline
	pos     *pipelines.TokenClassificationPipeline
	timer   *time.Timer
}

func (t *Tagger) modelDir(model string) string {
	return filepath.Join(t.Dir, "models", strings.ReplaceAll(model, "/", "_"))
}

func (t *Tagger) cached(model string) bool {
	_, err := os.Stat(filepath.Join(t.modelDir(model), filepath.Base(onnxFile)))
	return err == nil
}

// ErrNotReady : modèles pas encore téléchargés, ou chargement/inférence en
// cours dans un autre appel. KeyTerms ne bloque jamais sur un téléchargement
// ni sur un autre appel : l'appelant se rabat sur ses heuristiques (voir
// Warmup, qui s'occupe du téléchargement en tâche de fond).
var ErrNotReady = errors.New("modèles NER/POS pas prêts")

func (t *Tagger) fetch(ctx context.Context, model string) (string, error) {
	dir := t.modelDir(model)
	if t.cached(model) {
		return dir, nil
	}
	if err := os.MkdirAll(filepath.Join(t.Dir, "models"), 0o755); err != nil {
		return "", err
	}
	dctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	opts := hugot.NewDownloadOptions()
	opts.OnnxFilePath = onnxFile
	if _, err := hugot.DownloadModel(dctx, model, filepath.Join(t.Dir, "models"), opts); err != nil {
		return "", fmt.Errorf("téléchargement du modèle %s: %w", model, err)
	}
	return dir, nil
}

// load télécharge les modèles manquants et crée la session. À appeler avec
// t.mu tenu. Un modèle qui échoue à se charger n'empêche pas l'autre.
func (t *Tagger) load(ctx context.Context) error {
	if t.session != nil {
		return nil
	}
	s, err := hugot.NewGoSession(ctx)
	if err != nil {
		return fmt.Errorf("session NER/POS: %w", err)
	}
	var errs []string
	mk := func(model, name string, opt hugot.TokenClassificationOption) *pipelines.TokenClassificationPipeline {
		if model == "" {
			return nil
		}
		dir, err := t.fetch(ctx, model)
		if err == nil {
			var p *pipelines.TokenClassificationPipeline
			p, err = hugot.NewPipeline(s, hugot.TokenClassificationConfig{ModelPath: dir, Name: name, Options: []hugot.TokenClassificationOption{opt}})
			if err == nil {
				return p
			}
		}
		errs = append(errs, fmt.Sprintf("%s: %v", name, err))
		return nil
	}
	ner := mk(t.NERModel, "ner", pipelines.WithSimpleAggregation())
	pos := mk(t.POSModel, "pos", pipelines.WithoutAggregation())
	if ner == nil && pos == nil {
		_ = s.Destroy()
		if len(errs) == 0 {
			return fmt.Errorf("NER/POS désactivés")
		}
		return fmt.Errorf("chargement NER/POS: %s", strings.Join(errs, " ; "))
	}
	t.session, t.ner, t.pos = s, ner, pos
	return nil
}

// Warmup charge (et télécharge au besoin) les modèles sans attendre le
// premier texte : à lancer en tâche de fond au démarrage.
func (t *Tagger) Warmup(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.load(ctx); err != nil {
		return err
	}
	t.armLocked()
	return nil
}

// Close libère les modèles (rechargés au prochain texte).
func (t *Tagger) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.unloadLocked()
}

func (t *Tagger) unloadLocked() error {
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	if t.session == nil {
		return nil
	}
	err := t.session.Destroy()
	t.session, t.ner, t.pos = nil, nil, nil
	return err
}

func (t *Tagger) armLocked() {
	if t.IdleTimeout <= 0 || t.session == nil {
		return
	}
	if t.timer != nil {
		t.timer.Stop()
	}
	var tm *time.Timer
	tm = time.AfterFunc(t.IdleTimeout, func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.timer == tm {
			_ = t.unloadLocked()
		}
	})
	t.timer = tm
}

// KeyTerms retourne, dans l'ordre d'apparition et sans doublon, les entités
// nommées (NER) et les mots pleins (POS : noms, noms propres, adjectifs) de
// text.
func (t *Tagger) KeyTerms(ctx context.Context, text string) ([]string, error) {
	chunks := split(fold(text))
	if len(chunks) == 0 {
		return nil, nil
	}
	if !t.mu.TryLock() {
		return nil, ErrNotReady
	}
	defer t.mu.Unlock()
	if t.session == nil && !(t.NERModel == "" || t.cached(t.NERModel)) || t.session == nil && !(t.POSModel == "" || t.cached(t.POSModel)) {
		return nil, ErrNotReady
	}
	if err := t.load(ctx); err != nil {
		return nil, err
	}
	defer t.armLocked()

	var out []string
	seen := map[string]bool{}
	add := func(w string) {
		w = strings.TrimSpace(strings.TrimPrefix(w, "▁"))
		k := strings.ToLower(w)
		if utf8.RuneCountInString(w) < 2 || seen[k] {
			return
		}
		seen[k] = true
		out = append(out, w)
	}
	run := func(p *pipelines.TokenClassificationPipeline, in []string) ([][]pipelines.Entity, error) {
		if p == nil {
			return nil, nil
		}
		res, err := localembed.RunQuietly(func() (out *pipelines.TokenClassificationOutput, err error) {
			// hugot peut paniquer sur des décalages de tokens incohérents :
			// jamais fatal pour le tour en cours.
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("panic hugot: %v", r)
				}
			}()
			return p.RunPipeline(ctx, in)
		})
		if err != nil {
			return nil, err
		}
		return res.Entities, nil
	}
	nerOut, err := run(t.ner, chunks)
	if err != nil {
		return nil, fmt.Errorf("NER: %w", err)
	}
	// Le tokenizer sentencepiece de CamemBERT donne à hugot des décalages
	// supérieurs de 2 octets à la longueur du texte (panique « slice bounds
	// out of range » sur le dernier token) : un remplissage de fin les absorbe.
	// Les mots sont reconstitués à la main à partir des tokens (préfixe « ▁ »),
	// sans utiliser les décalages.
	padded := make([]string, len(chunks))
	for i, c := range chunks {
		padded[i] = c + " <pad><pad><pad>"
	}
	posOut, err := run(t.pos, padded)
	if err != nil {
		return nil, fmt.Errorf("POS: %w", err)
	}
	for i := range chunks {
		if i < len(nerOut) {
			for _, e := range nerOut[i] {
				if nerKept[strings.TrimPrefix(strings.TrimPrefix(e.Entity, "B-"), "I-")] && e.Score >= minScore {
					add(e.Word)
				}
			}
		}
		if i < len(posOut) {
			for _, w := range posWords(posOut[i]) {
				if posKept[w.tag] && !isPadding(w.text) {
					add(w.text)
				}
			}
		}
	}
	return out, nil
}

// split découpe text en morceaux d'au plus chunkRunes caractères, aux fins de
// phrase/de ligne quand c'est possible.
func split(text string) []string {
	var chunks []string
	var cur strings.Builder
	n := 0
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			chunks = append(chunks, s)
		}
		cur.Reset()
		n = 0
	}
	for _, r := range text {
		cur.WriteRune(r)
		n++
		if n >= chunkRunes || (n >= chunkRunes/2 && (r == '.' || r == '\n' || r == '!' || r == '?')) {
			flush()
		}
	}
	flush()
	return chunks
}

// fold retire les accents (NFD puis suppression des marques combinantes) :
// sur du texte accentué, hugot confond les décalages d'octets et de
// caractères du tokenizer et plante (slice bounds out of range). Les termes
// retournés sont de toute façon comparés sans accents (voir
// ontology.nameTokens).
func fold(s string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(s) {
		if !unicode.Is(unicode.Mn, r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

type taggedWord struct{ text, tag string }

// posWords regroupe les sous-tokens sentencepiece (« ▁chat », « on »...) en
// mots ; l'étiquette d'un mot est celle de son premier sous-token. Les
// tokens ignorés par le pipeline (étiquette « O ») sont absents de entities :
// ils coupent le mot en cours, sans l'étiqueter.
func posWords(entities []pipelines.Entity) []taggedWord {
	var out []taggedWord
	for _, e := range entities {
		if strings.HasPrefix(e.Word, "▁") || len(out) == 0 {
			out = append(out, taggedWord{text: strings.TrimPrefix(e.Word, "▁"), tag: e.Entity})
			continue
		}
		out[len(out)-1].text += e.Word
	}
	return out
}

// isPadding : reste du remplissage « <pad> » ajouté avant le POS (voir
// KeyTerms), selon la façon dont le tokenizer l'a découpé.
func isPadding(w string) bool {
	return w == "pad" || strings.ContainsAny(w, "<>") || strings.Contains(w, "pad>")
}
