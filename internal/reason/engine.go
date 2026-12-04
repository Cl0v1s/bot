// Package reason est le moteur de raisonnement du bot, bâti sur Janus
// Datalog (github.com/wbrown/janus-datalog) :
//
//  1. une base de connaissances de ses propres capacités (outils, serveurs
//     MCP, skills) : ce que chacun fournit, ce qu'il exige, ce qu'il coûte
//     (catalog.go) ;
//  2. un arbre de décision, en données, parcouru par des règles, qui dit quels
//     objectifs une demande appelle (tree.go, rules.go) ;
//  3. la transformation, à chaque demande, des traits du prompt et du
//     voisinage ontologique des concepts rappelés en faits et en règles
//     (features.go, kb.go) ;
//  4. un planificateur qui, des objectifs et des capacités, déduit les
//     outils à employer et leur ordre (rules.go, plan.go).
//
// Le résultat est un plan INDICATIF ajouté à la demande de l'utilisateur
// (voir Result.Block) : c'est le modèle qui exécute, le moteur ne fait que
// lui éviter de redécouvrir à chaque fois quel outil convient.
//
// Datalog plutôt que Prolog : pas de termes composés, mais un moteur 100 % Go
// (aucun interpréteur externe), des règles récursives (arbre, voisinage,
// dépendances) et la négation stratifiée — tout ce dont ce raisonnement a
// besoin ; l'ordre des étapes se déduit d'une fermeture transitive plutôt que
// de listes.
package reason

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"bot/internal/ontology"
	"bot/internal/skills"
)

// Input : tout ce qu'il faut pour raisonner sur une demande.
type Input struct {
	Prompt     string         // ce que l'utilisateur a écrit (sans les blocs ajoutés)
	Tools      []ToolSpec     // outils proposés au modèle
	Skills     []skills.Skill // skills déclarées
	SkillsRead []string       // noms des skills déjà lues dans la conversation
	Recalled   []string       // concepts de l'ontologie rappelés pour cette demande
	SkillText  string         // instructions des skills déjà chargées (voir Background.Skills)
	// KeepBase : garde la base de faits ouverte (Result.Session) pour que le modèle
	// l'interroge pendant le tour ; l'appelant doit alors la fermer (Session.Close).
	KeepBase bool
	// Previous : session du plan précédent, dont les faits du modèle et les
	// observations sont rejoués dans la nouvelle.
	Previous *Session
}

// Engine raisonne sur des demandes. Store (optionnel) fournit le voisinage
// ontologique des concepts rappelés.
type Engine struct {
	Store *ontology.Store
	// OntologyDepth : sauts explorés autour des concepts rappelés (défaut 2).
	OntologyDepth int
	// Classifier tranche les intentions de la demande et les skills visées :
	// obligatoire, le plan en dépend (sans lui, Reason retourne une erreur et
	// l'appelant n'ajoute pas de plan).
	Classifier Classifier
	// Stat donne la nature d'un chemin cité (kindFile, kindDir, kindMissing,
	// kindUnknown). Nil : observation réelle du système de fichiers (existence
	// et type seulement, jamais le contenu). Remplaçable pour les tests.
	Stat func(path string) string
	// Seed : états posés comme objectifs dès le départ, avant toute classification
	// (ex. « concept-info » : seul query_ontology est alors appelable).
	Seed []string
	// Always : outils appelables en permanence, qu'ils soient dans le plan ou non
	// (ex. les outils de l'ontologie).
	Always []string
}

// New retourne un moteur adossé à store (nil accepté).
func New(store *ontology.Store) *Engine { return &Engine{Store: store} }

// Reason construit la base de faits de la demande, évalue les règles, et
// retourne le plan. Une panne du moteur est une erreur, jamais un panic :
// l'appelant continue sans plan.
func (e *Engine) Reason(ctx context.Context, in Input) (res *Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			res, err = nil, fmt.Errorf("panic du moteur de raisonnement: %v", r)
		}
	}()
	caps := buildCapabilities(in.Tools, in.Skills)
	if e == nil || e.Classifier == nil {
		return nil, fmt.Errorf("aucun classifieur d'intentions configuré")
	}
	depth := e.OntologyDepth
	if depth == 0 {
		depth = 2
	}
	var onto ontology.Facts
	if e.Store != nil {
		var ferr error
		onto, ferr = e.Store.Facts(ctx, in.Recalled, depth)
		if ferr != nil {
			onto = ontology.Facts{} // la mémoire est un plus, jamais un prérequis
		}
	}

	memory := memoryText(onto)
	intents, err := e.Classifier.Classify(ctx, in.Prompt, in.Skills, targetsOf(caps), Background{Memory: memory, Skills: in.SkillText})
	if err != nil {
		return nil, fmt.Errorf("classification des intentions: %w", err)
	}
	intents.Args = groundArgs(intents.Args, in.Prompt, memory, in.SkillText)
	intents.Args["commands"] = withoutToolNames(intents.Args["commands"], in.Tools)
	// Nature des chemins cités : dossier, fichier, inexistant. Elle décide des
	// états acquis (un dossier n'est pas un fichier à lire) et des paramètres
	// des outils (un dossier va à list_dir, un fichier à read_file).
	kinds := e.pathKinds(intents.Args["paths"])
	deriveSlots(intents.Args, kinds)
	feats := extractFeatures(caps, in, intents)
	feats.PathKinds = kinds
	for _, st := range e.Seed {
		feats.Goals = append(feats.Goals, baseGoal{State: st, Why: "seed: consult the memory first"})
	}
	var procErr error
	if ex, ok := e.Classifier.(ProcedureExtractor); ok && strings.TrimSpace(in.SkillText) != "" {
		specs := procedureTools(in.Tools)
		calls, perr := ex.Procedure(ctx, in.Prompt, in.SkillText, specs)
		procErr = perr
		feats.Procedure = groundCalls(calls, specs, in.SkillText, in.Prompt, memory)
	}

	k, err := newKB(caps, feats, onto)
	if err != nil {
		return nil, err
	}
	res, err = k.solve(caps, feats, onto)
	if res != nil && procErr != nil {
		res.ProcedureErr = procErr.Error()
	}
	if err == nil && in.KeepBase {
		sess := newSession(k, caps, feats, onto, e.Stat)
		sess.always = e.Always
		sess.Inherit(in.Previous)
		res.Session = sess
		return res, nil
	}
	k.Close()
	return res, err
}

// procedureTools : les outils qu'une skill peut prescrire (hors pseudo-outils).
func procedureTools(tools []ToolSpec) []ToolSpec {
	var out []ToolSpec
	for _, t := range tools {
		if t.Name != replyTool && t.Name != "load_skill" && !IsFactTool(t.Name) {
			out = append(out, t)
		}
	}
	return out
}

const memoryMaxChars = 2500

// memoryText résume les concepts de l'ontologie pour le classifieur : d'abord
// ceux qui portent des notes (c'est là que se trouvent les emplacements),
// puis les concepts rappelés, puis le reste, dans la limite de memoryMaxChars.
func memoryText(o ontology.Facts) string {
	if len(o.Concepts) == 0 {
		return ""
	}
	rank := func(c ontology.FactConcept) int {
		switch {
		case len(c.Notes) > 0:
			return 0
		case c.Seed:
			return 1
		}
		return 2
	}
	cs := append([]ontology.FactConcept(nil), o.Concepts...)
	sort.SliceStable(cs, func(i, j int) bool { return rank(cs[i]) < rank(cs[j]) })
	var sb strings.Builder
	for _, c := range cs {
		line := "- " + c.Name + " [" + c.Type + "]"
		if c.Description != "" {
			line += " : " + c.Description
		}
		for _, n := range c.Notes {
			line += " | note : " + n
		}
		line += "\n"
		if sb.Len()+len(line) > memoryMaxChars {
			break
		}
		sb.WriteString(line)
	}
	return sb.String()
}

// Capabilities décrit la base de capacités (ce que le bot sait de lui-même),
// telle que le moteur la voit, pour affichage (/plan kb).
func (e *Engine) Capabilities(tools []ToolSpec, sk []skills.Skill) (string, error) {
	k, err := newKB(buildCapabilities(tools, sk), Features{Set: map[string]bool{}}, ontology.Facts{})
	if err != nil {
		return "", err
	}
	defer k.Close()
	return k.describeCapabilities()
}

// withoutToolNames retire des commandes extraites les noms d'outils du bot
// (« run_shell » n'est pas une commande shell) : un petit modèle les confond.
func withoutToolNames(cmds []string, tools []ToolSpec) []string {
	names := map[string]bool{}
	for _, t := range tools {
		names[t.Name] = true
	}
	var out []string
	for _, c := range cmds {
		if !names[strings.TrimSpace(c)] {
			out = append(out, c)
		}
	}
	return out
}
