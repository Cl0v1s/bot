//go:build live

package reason

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"bot/internal/llm"
	"bot/internal/ontology"

	"github.com/wbrown/janus-datalog/datalog"
	"github.com/wbrown/janus-datalog/datalog/edn"
	"github.com/wbrown/janus-datalog/datalog/parser"
)

// Expérience : le LLM écrit lui-même du Datalog (faits, règles, requête)
// contre le noyau de confiance. On mesure : syntaxe valide, noms d'états
// réels, requête qui répond, plan obtenu.

const dlSystem = `Tu dialogues avec une base Datalog (syntaxe EDN de Janus Datalog) qui sait choisir les outils à employer. Tu ne choisis PAS les outils : tu décris la situation en faits, puis tu interroges la base.

Réponds avec exactement ces trois sections, sans autre texte :

FAITS
une ligne par fait, [entité :attribut valeur], entité = mot-clé (ex. :g1), valeur = chaîne entre guillemets, nombre ou true.
Attributs utilisables :
  :goal/state "<état>"      un objectif de la demande (états ci-dessous)
  :goal/why "<texte>"       sa raison (même entité que :goal/state)
  :path/value "<chemin>"    un chemin cité par la demande ou la mémoire (même entité que :path/kind)
  :path/kind "file|dir|missing|unknown"   sa nature SEULEMENT si elle est connue ; sinon "unknown"
  :feat/name "<trait>"      un trait de la demande
RÈGLES
zéro ou plusieurs règles, une par ligne, [(llm-nom ?x) [?e :attr ?x] ...] ; le nom de la tête DOIT commencer par llm-. Écris « (aucune) » s'il n'y en a pas.
REQUÊTE
une seule requête [:find ?n ?s :in $ % :where (step ?n ?s)] : (step ?outil ?état) donne les outils à employer, (unmet ?état) les états sans fournisseur, (dep ?a ?b) : ?a avant ?b.

États du monde : %STATES%

Exemple. Demande : « ouvre /tmp/a.txt ».
FAITS
[:g1 :goal/state "file-content"]
[:g1 :goal/why "lecture demandée"]
[:p1 :path/value "/tmp/a.txt"]
[:p1 :path/kind "unknown"]
RÈGLES
(aucune)
REQUÊTE
[:find ?n ?s :in $ % :where (step ?n ?s)]
`

var llmRules = map[*kb]string{}

var dlSection = regexp.MustCompile(`(?s)FAITS\s*(.*?)\s*RÈGLES\s*(.*?)\s*REQUÊTE\s*(.*)$`)

func llmDatalogRound(t *testing.T, c *llm.Client, k *kb, caps []capability, onto ontology.Facts, msgs *[]llm.Message) (string, error) {
	msg, _, err := c.ChatCompletion(context.Background(), *msgs, nil)
	if err != nil {
		return "", err
	}
	*msgs = append(*msgs, llm.Message{Role: "assistant", Content: msg.Content})
	text := strings.ReplaceAll(strings.TrimSpace(msg.Content), "```", "")
	m := dlSection.FindStringSubmatch(text)
	if m == nil {
		return text, fmt.Errorf("format : sections FAITS / RÈGLES / REQUÊTE introuvables")
	}
	// Faits.
	tx := k.d.NewTransaction()
	n := 0
	for _, line := range strings.Split(m[1], "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		root, err := edn.Parse(line)
		if err != nil || root.Type != edn.NodeVector || len(root.Nodes) != 3 {
			return text, fmt.Errorf("fait invalide %q : un vecteur [entité :attribut valeur] est attendu", line)
		}
		ent, err := root.Nodes[0].AsKeyword()
		if err != nil {
			return text, fmt.Errorf("fait %q : l'entité doit être un mot-clé", line)
		}
		attr, err := root.Nodes[1].AsKeyword()
		if err != nil {
			return text, fmt.Errorf("fait %q : l'attribut doit être un mot-clé", line)
		}
		val, err := goValue(root.Nodes[2])
		if err != nil {
			return text, fmt.Errorf("fait %q : %v", line, err)
		}
		switch attr {
		case ":goal/state", ":goal/why", ":path/value", ":path/kind", ":feat/name", ":file/dir", ":file/name", ":file/note":
		default:
			return text, fmt.Errorf("fait %q : attribut %s non autorisé", line, attr)
		}
		tx.Add(datalog.NewIdentity("llm"+ent), datalog.NewKeyword(attr), val)
		n++
	}
	if _, err := tx.Commit(); err != nil {
		return text, fmt.Errorf("faits : %v", err)
	}
	// Règles : têtes llm-*, analysées avec celles du noyau.
	rtext := strings.TrimSpace(m[2])
	if rtext != "" && !strings.HasPrefix(rtext, "(aucune)") {
		for _, line := range strings.Split(rtext, "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "[(llm-") {
				return text, fmt.Errorf("règle %q : la tête doit commencer par llm-", line)
			}
		}
		_, dtext := ontologyRules(onto, map[string]bool{})
		llmRules[k] += "\n" + rtext
		rs, err := parser.ParseRules("[" + kbText("rules.edn") + dtext + llmRules[k] + "]")
		if err != nil {
			return text, fmt.Errorf("règles : %v", err)
		}
		k.rules = rs
	}
	// Requête.
	q := strings.TrimSpace(m[3])
	rows, err := k.rows(q)
	if err != nil {
		return text, fmt.Errorf("requête : %v", err)
	}
	var out []string
	for _, r := range rows {
		out = append(out, fmt.Sprint(r...))
	}
	return fmt.Sprintf("%d fait(s) ; %d ligne(s) de résultat :\n  %s", n, len(rows), strings.Join(out, "\n  ")), nil
}

func TestLiveDatalogDialogue(t *testing.T) {
	base := os.Getenv("LLM_BASE_URL")
	if base == "" {
		t.Skip()
	}
	tools := []ToolSpec{
		{Name: "read_file", Params: []string{"path"}}, {Name: "search_files", Params: []string{"path", "pattern"}},
		{Name: "list_dir", Params: []string{"path"}}, {Name: "create_file", Params: []string{"path", "content"}},
		{Name: "edit_file", Params: []string{"path"}}, {Name: "run_shell", Params: []string{"command"}},
		{Name: "browser_fetch", Params: []string{"url"}}, {Name: "math", Params: []string{"expression"}},
		{Name: "request_directory_access", Params: []string{"directory"}},
	}
	cases := []struct{ prompt, memory string }{
		{"liste moi les lieux mentionnés dans mes notes de JDR", "Notes de JDR [Lieu] : note : L'emplacement des notes est Documents/Notes/JDR."},
		{"crée le fichier /tmp/x.txt avec le mot bonjour", ""},
		{"calcule 12*7 puis dis-moi le cours du bitcoin", ""},
		{"lis /home/clovis/Documents/Notes/JDR", ""},
	}
	client := llm.New(base, os.Getenv("LLM_API_KEY"), os.Getenv("LLM_MODEL")).WithoutThinking()
	for _, cs := range cases {
		caps := buildCapabilities(tools, nil)
		onto := ontology.Facts{}
		k, err := newKB(caps, Features{Set: map[string]bool{}}, onto)
		if err != nil {
			t.Fatal(err)
		}
		states, _ := k.rows(`[:find ?s ?l :in $ % :where (state-label ?s ?l)]`)
		var sb []string
		for _, r := range states {
			sb = append(sb, fmt.Sprintf("%s (%s)", r[0], r[1]))
		}
		sys := strings.ReplaceAll(dlSystem, "%STATES%", strings.Join(sb, " ; "))
		user := "Demande : « " + cs.prompt + " »"
		if cs.memory != "" {
			user += "\nMémoire : " + cs.memory
		}
		msgs := []llm.Message{{Role: "system", Content: sys}, {Role: "user", Content: user}}
		fmt.Println("\n=== " + cs.prompt)
		for attempt := 1; attempt <= 3; attempt++ {
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			_ = ctx
			res, err := llmDatalogRound(t, client, k, caps, onto, &msgs)
			cancel()
			fmt.Printf("--- tentative %d\n%s\n", attempt, msgs[len(msgs)-1].Content)
			if err == nil {
				fmt.Println("=> OK :", res)
				break
			}
			fmt.Println("=> ERREUR :", err)
			msgs = append(msgs, llm.Message{Role: "user", Content: "Erreur : " + err.Error() + ". Corrige et renvoie les trois sections complètes."})
		}
		k.Close()
	}
}

// Deuxième expérience : un résultat d'outil enrichit la base, et le modèle doit
// écrire une RÈGLE (llm-a-lire) pour désigner ce qu'il faut lire ensuite.
func TestLiveDatalogEnrichment(t *testing.T) {
	base := os.Getenv("LLM_BASE_URL")
	if base == "" {
		t.Skip()
	}
	tools := []ToolSpec{
		{Name: "read_file", Params: []string{"path"}}, {Name: "search_files", Params: []string{"path", "pattern"}},
		{Name: "list_dir", Params: []string{"path"}}, {Name: "run_shell", Params: []string{"command"}},
		{Name: "request_directory_access", Params: []string{"directory"}},
	}
	caps := buildCapabilities(tools, nil)
	onto := ontology.Facts{}
	k, err := newKB(caps, Features{Set: map[string]bool{}}, onto)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	states, _ := k.rows(`[:find ?s ?l :in $ % :where (state-label ?s ?l)]`)
	var sb []string
	for _, r := range states {
		sb = append(sb, fmt.Sprintf("%s (%s)", r[0], r[1]))
	}
	sys := strings.ReplaceAll(dlSystem, "%STATES%", strings.Join(sb, " ; "))
	sys += `
Plus tard, quand un outil a été exécuté, on te donne son résultat : ajoute-le en faits (attributs :file/dir "<dossier>", :file/name "<nom>", :file/note "<ce que tu en déduis>") et, si utile, écris des règles llm-… pour raisonner dessus, puis interroge-les avec ta REQUÊTE (n'importe quelle requête sur les règles, ex. [:find ?f :in $ % :where (llm-a-lire ?f)]).`
	client := llm.New(base, os.Getenv("LLM_API_KEY"), os.Getenv("LLM_MODEL")).WithoutThinking()
	msgs := []llm.Message{{Role: "system", Content: sys}, {Role: "user", Content: "Demande : « liste moi les lieux mentionnés dans mes notes de JDR »\nMémoire : Notes de JDR [Lieu] : note : L'emplacement des notes est /home/clovis/Documents/Notes/JDR."}}
	turn := func(label string) {
		for attempt := 1; attempt <= 3; attempt++ {
			res, err := llmDatalogRound(t, client, k, caps, onto, &msgs)
			fmt.Printf("--- %s, tentative %d\n%s\n", label, attempt, msgs[len(msgs)-1].Content)
			if err == nil {
				fmt.Println("=> OK :", res)
				return
			}
			fmt.Println("=> ERREUR :", err)
			msgs = append(msgs, llm.Message{Role: "user", Content: "Erreur : " + err.Error() + ". Corrige et renvoie les trois sections complètes."})
		}
	}
	turn("tour 1")
	msgs = append(msgs, llm.Message{Role: "user", Content: `Outil exécuté : list_dir /home/clovis/Documents/Notes/JDR
Résultat : 01 - Lieux de la campagne.md, 02 - PNJ.md, 03 - Items.md, 04 - Session du 12.md, 05 - Cartes (dossier), README.md
Mets la base à jour avec ce résultat, écris une règle llm-a-lire pour désigner les fichiers à lire afin de répondre à la demande, et interroge cette règle.`})
	turn("tour 2")
}
