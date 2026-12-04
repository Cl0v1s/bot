package ontology

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"zombiezen.com/go/sqlite"
)

// Rappel automatique : avant chaque requête au LLM, les concepts clés du
// message de l'utilisateur sont identifiés (heuristiques NER/POS, voir
// KeyTerms), recherchés dans le graphe, et ce que la base en sait est ajouté
// à la fin du message — dans un bloc explicitement présenté comme la mémoire
// du modèle, pas comme une parole de l'utilisateur (voir Annotate).

const (
	// RecallStart / RecallEnd délimitent le bloc ajouté au message. Utilisés
	// aussi par StripRecall, pour que ce bloc ne soit jamais pris pour un
	// propos de l'utilisateur (extraction ontologique, détection de skills).
	RecallStart = "[MÉMOIRE — ceci n'est PAS un message de l'utilisateur]"
	RecallEnd   = "[FIN DE LA MÉMOIRE]"

	recallIntro = "Notes issues de TA mémoire (base de connaissances construite à partir de tes conversations passées), ajoutées automatiquement parce que le message ci-dessus mentionne : %s. L'utilisateur ne les a pas écrites et ne les voit pas : ne les lui attribue jamais (« tu m'as dit... ») et n'y réponds pas comme à une demande. Elles peuvent être incomplètes ou périmées : en cas de contradiction, c'est l'utilisateur qui a raison."

	maxRecallConcepts  = 5
	maxRecallRelations = 6
	maxRecallNotes     = 3
	maxRecallChars     = 2000
	maxRecallInput     = 4000 // runes du message analysées
)

// Annotate retourne text suivi, si l'ontologie connaît des concepts cités
// dans text, du bloc « mémoire » correspondant. Sans concept reconnu (ou en
// cas d'erreur de lecture, jamais bloquante), retourne text inchangé. Un
// Store nil est accepté.
func (s *Store) Annotate(ctx context.Context, text string) string {
	out, _ := s.AnnotateNames(ctx, text)
	return out
}

// AnnotateNames est Annotate, et retourne en plus les noms des concepts
// récupérés dans l'ontologie (nil si rien n'a été ajouté).
func (s *Store) AnnotateNames(ctx context.Context, text string) (string, []string) {
	clean := strings.NewReplacer(PasteStart, "", PasteEnd, "").Replace(text)
	if s == nil {
		return clean, nil
	}
	block, names, err := s.recall(ctx, text)
	if err != nil || block == "" {
		return clean, nil
	}
	return clean + "\n\n" + block, names
}

// PasteStart / PasteEnd délimitent (caractères d'usage privé, invisibles
// pour l'utilisateur) un contenu collé de plus de 2 lignes : Recall l'ignore
// pour le NER/POS. Annotate les retire du message final.
const (
	PasteStart = "\uE000"
	PasteEnd   = "\uE001"
)

// stripPasted retire de text les contenus collés balisés.
func stripPasted(text string) string {
	for {
		i := strings.Index(text, PasteStart)
		if i < 0 {
			return strings.ReplaceAll(text, PasteEnd, "")
		}
		j := strings.Index(text[i:], PasteEnd)
		if j < 0 {
			return text[:i]
		}
		text = text[:i] + " " + text[i+j+len(PasteEnd):]
	}
}

// PlanStart / PlanEnd délimitent le bloc « plan d'action » que le moteur de
// raisonnement (internal/reason) ajoute au message de l'utilisateur : comme
// le bloc mémoire, ce n'est pas un propos de l'utilisateur.
const (
	PlanStart = "[PLAN D'ACTION — ceci n'est PAS un message de l'utilisateur]"
	PlanEnd   = "[FIN DU PLAN]"
)

// stripBlock retire de text chaque bloc start…end (un bloc non fermé court
// jusqu'à la fin).
func stripBlock(text, start, end string) string {
	for {
		i := strings.Index(text, start)
		if i < 0 {
			return text
		}
		out := text[:i]
		if j := strings.Index(text[i:], end); j >= 0 {
			out += text[i+j+len(end):]
		}
		text = out
	}
}

// StripRecall retire de text les blocs ajoutés automatiquement (mémoire,
// plan d'action), pour retrouver ce que l'utilisateur a réellement écrit.
func StripRecall(text string) string {
	if !strings.Contains(text, RecallStart) && !strings.Contains(text, PlanStart) {
		return text
	}
	text = stripBlock(text, RecallStart, RecallEnd)
	text = stripBlock(text, PlanStart, PlanEnd)
	return strings.TrimSpace(text)
}

// Tagger identifie les termes clés d'un texte avec de vrais modèles NER/POS
// (voir localnlp.Tagger). Optionnel : sans lui, ou tant que ses modèles ne
// sont pas prêts, Recall se rabat sur les heuristiques de KeyTerms.
type Tagger interface {
	KeyTerms(ctx context.Context, text string) ([]string, error)
}

// keyTerms : termes issus des modèles NER/POS (complétés des identifiants
// techniques, sigles et passages entre guillemets, que ces modèles
// reconnaissent mal), ou, à défaut, des seules heuristiques.
func (s *Store) keyTerms(ctx context.Context, text string) []string {
	if s.Tagger != nil {
		if terms, err := s.Tagger.KeyTerms(ctx, text); err == nil {
			return append(terms, heuristicTerms(text, false)...)
		}
	}
	return heuristicTerms(text, true)
}

type conceptRow struct {
	id     int64
	name   string
	toks   []string
	degree int
}

// Recall construit le bloc « mémoire » pour text ("" si rien de reconnu).
func (s *Store) Recall(ctx context.Context, text string) (string, error) {
	block, _, err := s.recall(ctx, text)
	return block, err
}

// recall est Recall, avec le nombre de concepts retenus.
func (s *Store) recall(ctx context.Context, text string) (string, []string, error) {
	text = stripPasted(StripRecall(text))
	if r := []rune(text); len(r) > maxRecallInput {
		text = string(r[:maxRecallInput])
	}
	terms := s.keyTerms(ctx, text)
	if len(terms) == 0 {
		return "", nil, nil
	}
	keyToks := map[string]bool{}
	for _, t := range terms {
		for _, tok := range nameTokens(t) {
			keyToks[tok] = true
		}
	}
	promptToks := nameTokens(text)

	var rows []conceptRow
	err := s.query(ctx, `SELECT n.id, n.name,
		(SELECT COUNT(*) FROM edges e WHERE e.source_id = n.id OR e.target_id = n.id)
		FROM nodes n`, nil, func(st *sqlite.Stmt) error {
		toks := nameTokens(st.ColumnText(1))
		if len(toks) == 0 || !hasKeyToken(toks, keyToks) || !containsSeq(promptToks, toks) {
			return nil
		}
		rows = append(rows, conceptRow{id: st.ColumnInt64(0), name: st.ColumnText(1), toks: toks, degree: int(st.ColumnInt64(2))})
		return nil
	})
	if err != nil || len(rows) == 0 {
		return "", nil, err
	}

	// Les noms les plus longs (donc les plus précis), puis les plus
	// connectés, d'abord ; un concept dont le nom est inclus dans celui d'un
	// concept déjà retenu est écarté (« Synapse » vs « Synapse Medicine »).
	sort.SliceStable(rows, func(i, j int) bool {
		if len(rows[i].toks) != len(rows[j].toks) {
			return len(rows[i].toks) > len(rows[j].toks)
		}
		return rows[i].degree > rows[j].degree
	})
	var picked []conceptRow
	for _, r := range rows {
		redundant := false
		for _, p := range picked {
			if containsSeq(p.toks, r.toks) {
				redundant = true
				break
			}
		}
		if !redundant {
			picked = append(picked, r)
		}
		if len(picked) == maxRecallConcepts {
			break
		}
	}

	cache := map[int64]nodeInfo{}
	var names, body []string
	for _, r := range picked {
		info, err := s.node(ctx, cache, r.id)
		if err != nil {
			return "", nil, err
		}
		names = append(names, info.name)
		line := "- " + info.title()
		if info.desc != "" {
			line += " — " + info.desc
		}
		for _, l := range formatActiveNotes(info.notes, "    ", maxRecallNotes) {
			line += "\n" + l
		}
		edges, err := s.edgesOf(ctx, r.id, "")
		if err != nil {
			return "", nil, err
		}
		// Une relation infirmée n'est pas un fait : on ne la rappelle pas.
		live := edges[:0]
		for _, e := range edges {
			if e.confidence > 0 {
				live = append(live, e)
			}
		}
		edges = live
		for i, e := range edges {
			if i == maxRecallRelations {
				line += fmt.Sprintf("\n    (+%d autres liens)", len(edges)-i)
				break
			}
			other, arrow := e.target, fmt.Sprintf("--%s-->", e.typ)
			if e.target == r.id {
				other, arrow = e.source, fmt.Sprintf("<--%s--", e.typ)
			}
			oi, err := s.node(ctx, cache, other)
			if err != nil {
				return "", nil, err
			}
			line += fmt.Sprintf("\n    %s %s%s", arrow, oi.title(), confidenceSuffix(e.confidence))
		}
		body = append(body, line)
	}

	content := strings.Join(body, "\n")
	if r := []rune(content); len(r) > maxRecallChars {
		content = string(r[:maxRecallChars]) + "\n[... tronqué ...]"
	}
	return fmt.Sprintf("%s\n%s\n%s\n%s", RecallStart, fmt.Sprintf(recallIntro, strings.Join(names, ", ")), content, RecallEnd), names, nil
}

func hasKeyToken(toks []string, key map[string]bool) bool {
	for _, t := range toks {
		if key[t] && !stopwords[t] {
			return true
		}
	}
	return false
}

// containsSeq : sub apparaît-il, tel quel et de façon contiguë, dans seq ?
func containsSeq(seq, sub []string) bool {
	if len(sub) == 0 || len(sub) > len(seq) {
		return false
	}
outer:
	for i := 0; i+len(sub) <= len(seq); i++ {
		for j, t := range sub {
			if seq[i+j] != t {
				continue outer
			}
		}
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// Identification des concepts clés (NER/POS heuristiques, sans modèle).
// ---------------------------------------------------------------------------

type word struct {
	text  string
	start bool // premier mot d'une phrase (la majuscule n'y est pas un indice)
}

// KeyTerms identifie dans text les termes susceptibles de désigner un
// concept, dans l'ordre d'apparition :
//
//   - « NER » : groupes de mots capitalisés (« Synapse Medicine »,
//     « Université de Lyon »), sigles (« LLM »), identifiants techniques
//     (camelCase, snake_case, mots à chiffres ou à point : « node.js »), et
//     passages entre guillemets ou accents graves ;
//   - « POS » : mots pleins (noms, adjectifs), c'est-à-dire tout mot d'au
//     moins 3 lettres qui n'est ni un mot-outil (déterminants, prépositions,
//     pronoms, conjonctions, auxiliaires, verbes et adverbes courants) ni un
//     nombre.
//
// Volontairement large : un faux positif est sans conséquence, car chaque
// terme n'est ensuite retenu que s'il correspond à un concept déjà présent
// dans le graphe (voir Recall).
func KeyTerms(text string) []string { return heuristicTerms(text, true) }

// heuristicTerms : voir KeyTerms ; withWords=false omet les mots pleins
// (« POS »), quand un vrai modèle s'en charge.
func heuristicTerms(text string, withWords bool) []string {
	words := tokenize(text)
	var out []string
	seen := map[string]bool{}
	add := func(t string) {
		t = strings.TrimSpace(t)
		k := strings.ToLower(t)
		if t == "" || seen[k] {
			return
		}
		seen[k] = true
		out = append(out, t)
	}

	// NER : passages entre guillemets / accents graves.
	for _, q := range quotedSpans(text) {
		add(q)
	}

	// NER : groupes de mots « propres ».
	for i := 0; i < len(words); {
		w := words[i]
		if !isProper(w) {
			i++
			continue
		}
		j := i + 1
		for j < len(words) {
			switch {
			case isProper(words[j]) && !words[j].start:
				j++
				continue
			case nameConnectors[strings.ToLower(words[j].text)] && j+1 < len(words) && isProper(words[j+1]) && !words[j+1].start:
				j += 2
				continue
			}
			break
		}
		var parts []string
		for _, x := range words[i:j] {
			parts = append(parts, x.text)
		}
		add(strings.Join(parts, " "))
		i = j
	}

	// POS : mots pleins.
	for _, w := range words {
		if !withWords {
			break
		}
		l := strings.ToLower(w.text)
		if len([]rune(l)) < 3 || stopwords[normTok(l)] || isNumber(l) {
			continue
		}
		add(w.text)
	}
	return out
}

var nameConnectors = map[string]bool{"de": true, "du": true, "des": true, "of": true, "la": true, "le": true, "d": true, "&": true}

// isProper : mot ressemblant à un nom propre ou à un identifiant technique.
func isProper(w word) bool {
	t := w.text
	r := []rune(t)
	if len(r) < 2 || isNumber(strings.ToLower(t)) {
		return false
	}
	if stopwords[normTok(t)] && !isAcronym(t) {
		return false
	}
	if isAcronym(t) || isIdentifier(t) {
		return true
	}
	// Simple majuscule initiale : un indice seulement hors début de phrase.
	return unicode.IsUpper(r[0]) && !w.start
}

func isAcronym(t string) bool {
	n := 0
	for _, r := range t {
		switch {
		case unicode.IsUpper(r):
			n++
		case unicode.IsDigit(r):
		default:
			return false
		}
	}
	return n >= 2
}

// isIdentifier : camelCase/PascalCase interne, snake_case, mot contenant des
// chiffres parmi des lettres, ou nom pointé (node.js, config.go).
func isIdentifier(t string) bool {
	r := []rune(t)
	hasLetter, hasDigit := false, false
	for i, c := range r {
		switch {
		case unicode.IsLetter(c):
			hasLetter = true
			if i > 0 && unicode.IsUpper(c) && unicode.IsLower(r[i-1]) {
				return true // camelCase
			}
		case unicode.IsDigit(c):
			hasDigit = true
		case c == '_' || c == '.':
			if i > 0 && i < len(r)-1 {
				return true
			}
		}
	}
	return hasLetter && hasDigit
}

func isNumber(t string) bool {
	if t == "" {
		return false
	}
	for _, r := range t {
		if !unicode.IsDigit(r) && r != '.' && r != ',' {
			return false
		}
	}
	return true
}

// tokenize découpe text en mots (lettres, chiffres, "_" ; "-", "." et "'"
// internes conservés pour « e-mail », « node.js » ; l'apostrophe sépare
// « l'équipe » en « l » + « équipe »), en repérant les débuts de phrase.
func tokenize(text string) []word {
	var words []word
	rs := []rune(text)
	start := true
	for i := 0; i < len(rs); {
		r := rs[i]
		switch {
		case r == '.' || r == '!' || r == '?' || r == '\n' || r == ':' || r == ';':
			start = true
			i++
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_':
			j := i + 1
			for j < len(rs) {
				c := rs[j]
				if unicode.IsLetter(c) || unicode.IsDigit(c) || c == '_' {
					j++
					continue
				}
				if (c == '-' || c == '.') && j+1 < len(rs) && (unicode.IsLetter(rs[j+1]) || unicode.IsDigit(rs[j+1])) {
					j++
					continue
				}
				break
			}
			words = append(words, word{text: string(rs[i:j]), start: start})
			start = false
			i = j
		default:
			i++
		}
	}
	return words
}

// quotedSpans : passages entre « », "", “” ou “ (60 caractères max).
func quotedSpans(text string) []string {
	var out []string
	pairs := map[rune]rune{'«': '»', '"': '"', '“': '”', '`': '`'}
	rs := []rune(text)
	for i := 0; i < len(rs); i++ {
		closer, ok := pairs[rs[i]]
		if !ok {
			continue
		}
		for j := i + 1; j < len(rs) && j-i <= 61; j++ {
			if rs[j] == closer {
				if s := strings.TrimSpace(string(rs[i+1 : j])); s != "" {
					out = append(out, s)
				}
				i = j
				break
			}
		}
	}
	return out
}

// stopwords : mots-outils et mots vides courants (français + anglais),
// normalisés comme nameTokens (minuscules, sans accents, singulier
// approximatif).
var stopwords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`
		le la les l un une des du de d au aux ce cet cette ces mon ma mes ton ta tes son sa ses notre nos votre vos leur leurs
		je tu il elle on nous vous ils elles me te se lui y en moi toi soi eux qui que quoi dont ou ou
		et ou mais donc or ni car si comme quand lorsque puisque parce que
		dans sur sous avec sans pour par vers chez entre contre selon depuis pendant avant apres alors
		ne pas plus jamais rien tout tous toute toutes tres trop peu assez aussi encore deja toujours bien mal meme autre autres
		etre avoir faire fait faits etai etait ete suis es est sommes etes sont sera serai seront
		ai as ont avons avez avait eu aura
		peux peut peuvent pouvez pouvoir veux veut voulez vouloir dois doit devez devoir faut
		dis dit dire donne donner montre montrer cherche chercher trouve trouver
		aller va vas vont vais fais fait faire mets met mettre prends prend prendre voir vois voit
		oui non merci svp stp bonjour salut bonsoir
		ici la voila voici cela ca celui celle ceux celles quel quelle quels quelles quelque quelques chaque
		comment pourquoi combien quand ou
		a the an of to in on at by for with from as is are was were be been being do does did done have has had having
		it its this that these those i you he she we they me him her us them my your his our their
		and or but not no so if then than too very can could will would shall should may might must
		what which who whom whose when where why how all any each some more most other such only own same
		just also there here about into over under again further once please thanks hello
		chose choses truc fois peu cas`) {
		m[normTok(w)] = true
	}
	return m
}()

// normTok normalise un mot isolé comme nameTokens (casse, accents, pluriel).
func normTok(w string) string { return strings.Join(nameTokens(w), " ") }

// SupersededPlan remplace un bloc de plan devenu périmé (voir
// SupersedePlan) : conserve les marqueurs, donc StripRecall continue de le
// retirer.
const SupersededPlan = PlanStart + "\nCe plan initial est périmé : suis le plan le plus récent, donné dans le résultat de load_skill.\n" + PlanEnd

// SupersedePlan remplace par SupersededPlan le premier bloc de plan de text
// (aucun changement s'il n'y en a pas) ; retourne le texte et si un bloc a
// été remplacé.
func SupersedePlan(text string) (string, bool) {
	i := strings.Index(text, PlanStart)
	if i < 0 {
		return text, false
	}
	j := strings.Index(text[i:], PlanEnd)
	if j < 0 {
		return text[:i] + SupersededPlan, true
	}
	return text[:i] + SupersededPlan + text[i+j+len(PlanEnd):], true
}
