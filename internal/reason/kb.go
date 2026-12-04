package reason

import (
	"embed"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/wbrown/janus-datalog/datalog"
	"github.com/wbrown/janus-datalog/datalog/db"
	"github.com/wbrown/janus-datalog/datalog/edn"
	"github.com/wbrown/janus-datalog/datalog/parser"
	"github.com/wbrown/janus-datalog/datalog/query"
	"github.com/wbrown/janus-datalog/datalog/schema"

	"bot/internal/ontology"
)

// Types de relation d'ontologie (voir ontology.cleanRelation : majuscules,
// « _ » comme séparateur) qui expriment une préférence ou une aversion pour
// un outil, un service ou une skill.
var (
	relPrefer = []string{"UTILISE", "PREFERE", "RECOMMANDE", "PRIVILEGIE", "USES", "PREFERS", "RECOMMENDS", "PREFERE_UTILISER"}
	relAvoid  = []string{"EVITE", "DECONSEILLE", "INTERDIT", "REFUSE", "AVOIDS", "FORBIDS", "NEVER_USES"}
)

// La connaissance du moteur est écrite en Datalog/EDN, dans kb/ : capacités
// des outils (capabilities.edn), états (states.edn), arbre de décision
// (tree.edn) et règles (rules.edn). Le code ne fait que les charger, et y
// ajouter ce qui n'est connu qu'à l'exécution (outils disponibles, traits du
// prompt, ontologie).
//
//go:embed kb/*.edn
var kbFS embed.FS

func kbText(name string) string {
	b, err := kbFS.ReadFile("kb/" + name)
	if err != nil {
		panic(err) // fichier embarqué : ne peut manquer
	}
	return string(b)
}

// entity : une entité EDN du catalogue ou de l'arbre, sous forme de faits.
type entity struct {
	id    string
	attrs []attrValue
}

type attrValue struct {
	attr string
	val  any
}

// Clés qui donnent son identité à une entité EDN.
var identityKeys = []struct{ attr, prefix string }{
	{":tool/name", "tool:"}, {":dt/id", "dt:"}, {":state/name", "state:"}, {":pk/kind", "pk:"},
}

// parseEntities lit un vecteur EDN d'entités (maps attribut → valeur ; une
// valeur vectorielle donne un fait par élément) : le format de kb/*.edn.
func parseEntities(text string) ([]entity, error) {
	root, err := edn.Parse(text)
	if err != nil {
		return nil, err
	}
	if root.Type != edn.NodeVector {
		return nil, fmt.Errorf("un vecteur d'entités est attendu")
	}
	var out []entity
	for _, m := range root.Nodes {
		if m.Type != edn.NodeMap || len(m.Nodes)%2 != 0 {
			return nil, fmt.Errorf("ligne %d : une map d'attributs est attendue", m.Line)
		}
		var e entity
		for i := 0; i < len(m.Nodes); i += 2 {
			key, err := m.Nodes[i].AsKeyword()
			if err != nil {
				return nil, fmt.Errorf("ligne %d : clé non keyword", m.Nodes[i].Line)
			}
			if !strings.HasPrefix(key, ":") {
				key = ":" + key
			}
			vals := []edn.Node{m.Nodes[i+1]}
			if vals[0].Type == edn.NodeVector {
				vals = vals[0].Nodes
			}
			for _, v := range vals {
				gv, err := goValue(v)
				if err != nil {
					return nil, fmt.Errorf("ligne %d, %s : %w", v.Line, key, err)
				}
				e.attrs = append(e.attrs, attrValue{key, gv})
				if e.id == "" {
					for _, ik := range identityKeys {
						if key == ik.attr {
							e.id = ik.prefix + fmt.Sprint(gv)
						}
					}
				}
			}
		}
		if e.id == "" {
			return nil, fmt.Errorf("ligne %d : entité sans :tool/name, :dt/id ni :state/name", m.Line)
		}
		out = append(out, e)
	}
	return out, nil
}

func goValue(n edn.Node) (any, error) {
	switch n.Type {
	case edn.NodeString:
		return n.Value, nil
	case edn.NodeInt:
		return strconv.ParseInt(n.Value, 10, 64)
	case edn.NodeBool:
		return n.Value == "true", nil
	}
	return nil, fmt.Errorf("valeur non supportée : %s", n.String())
}

var (
	catalogOnce  sync.Once
	catalogNameS map[string]bool
)

// catalogNames : noms des outils décrits par kb/capabilities.edn.
func catalogNames() map[string]bool {
	catalogOnce.Do(func() {
		catalogNameS = map[string]bool{}
		ents, err := parseEntities(kbText("capabilities.edn"))
		if err != nil {
			panic("kb/capabilities.edn : " + err.Error())
		}
		for _, e := range ents {
			for _, a := range e.attrs {
				if a.attr == ":tool/name" {
					catalogNameS[a.val.(string)] = true
				}
			}
		}
	})
	return catalogNameS
}

// kb : la base de faits d'un raisonnement, et ses règles.
type kb struct {
	d     *db.DB
	rules *query.RuleSet
	// Statistiques, pour l'affichage.
	facts, rulesText int
	derivedRules     []string
}

// newKB construit la base : capacités, arbre de décision, traits du prompt,
// puis voisinage ontologique ; les règles statiques sont complétées de règles
// DÉRIVÉES de l'ontologie (un prédicat par type de relation et de concept).
func newKB(caps []capability, feats Features, onto ontology.Facts) (*kb, error) {
	sch, err := schema.NewBuilder().
		Attribute(":tool/provides").Type(schema.TypeString).Many().Add().
		Attribute(":tool/needs").Type(schema.TypeString).Many().Add().
		Attribute(":tool/alias").Type(schema.TypeString).Many().Add().
		Attribute(":tool/arg").Type(schema.TypeString).Many().Add().
		Attribute(":known/state").Type(schema.TypeString).Many().Add().
		Attribute(":pk/state").Type(schema.TypeString).Many().Add().
		Attribute(":lex/rel-prefer").Type(schema.TypeString).Many().Add().
		Attribute(":lex/rel-avoid").Type(schema.TypeString).Many().Add().
		Build()
	if err != nil {
		return nil, err
	}
	d, err := db.OpenMemory(db.WithSchema(sch))
	if err != nil {
		return nil, err
	}
	k := &kb{d: d}
	tx := d.NewTransaction()
	add := func(e datalog.Identity, attr string, v any) {
		tx.Add(e, datalog.NewKeyword(attr), v)
		k.facts++
	}

	// Connaissance déclarative (kb/*.edn) : capacités, états, arbre de décision.
	for _, file := range []string{"capabilities.edn", "states.edn", "tree.edn", "paths.edn"} {
		ents, err := parseEntities(kbText(file))
		if err != nil {
			d.Close()
			return nil, fmt.Errorf("kb/%s : %w", file, err)
		}
		for _, e := range ents {
			id := datalog.NewIdentity(e.id)
			for _, a := range e.attrs {
				add(id, a.attr, a.val)
			}
		}
	}

	// Outils proposés au modèle ; ceux que le catalogue ne décrit pas (serveurs
	// MCP, skills, outils inconnus) sont décrits ici, sous la même forme.
	for _, c := range caps {
		a := datalog.NewIdentity("avail:" + c.Name)
		add(a, ":avail/name", c.Name)
		add(a, ":avail/desc", c.Desc)
		if c.Path != "" {
			add(a, ":avail/path", c.Path)
		}
		if !c.Dynamic {
			continue
		}
		e := datalog.NewIdentity("tool:" + c.Name)
		add(e, ":tool/name", c.Name)
		add(e, ":tool/kind", c.Kind)
		add(e, ":tool/cost", c.Cost)
		add(e, ":tool/risk", c.Risk)
		for _, s := range c.Provides {
			add(e, ":tool/provides", s)
			if lbl := dynamicLabel(s); lbl != s {
				// Sans liste de skills dans le prompt, c'est le schéma qui les décrit.
				if c.Kind == "skill" && strings.TrimSpace(c.Desc) != "" {
					lbl += " — " + firstLine(c.Desc)
				}
				st := datalog.NewIdentity("state:" + s)
				add(st, ":state/name", s)
				add(st, ":state/label", lbl)
			}
		}
		for _, s := range c.Needs {
			add(e, ":tool/needs", s)
		}
		for _, al := range c.Aliases {
			add(e, ":tool/alias", al)
		}
	}

	// Traits du prompt, états acquis, objectifs directs.
	for _, name := range feats.Names() {
		add(datalog.NewIdentity("feat:"+name), ":feat/name", name)
	}
	// Chemins cités et leur nature : les règles (paths.edn, rules.edn) en tirent
	// les états acquis et les traits que l'arbre teste.
	for p, kind := range feats.PathKinds {
		e := datalog.NewIdentity("path:" + p)
		add(e, ":path/value", p)
		add(e, ":path/kind", kind)
	}
	known := datalog.NewIdentity("known")
	for _, s := range feats.Known {
		add(known, ":known/state", s)
	}
	for _, g := range feats.Goals {
		e := datalog.NewIdentity("goal:" + g.State)
		add(e, ":goal/state", g.State)
		add(e, ":goal/why", g.Why)
	}

	// Lexique des relations.
	lex := datalog.NewIdentity("lex")
	for _, r := range relPrefer {
		add(lex, ":lex/rel-prefer", r)
	}
	for _, r := range relAvoid {
		add(lex, ":lex/rel-avoid", r)
	}

	// Ontologie → faits.
	for _, c := range onto.Concepts {
		key := fold(strings.TrimSpace(c.Name))
		e := datalog.NewIdentity("concept:" + key)
		add(e, ":concept/key", key)
		add(e, ":concept/name", c.Name)
		add(e, ":concept/type", c.Type)
		if c.Seed {
			add(e, ":concept/seed", true)
		}
	}
	relTypes := map[string]bool{}
	for _, r := range onto.Edges {
		src, dst := fold(strings.TrimSpace(r.Src)), fold(strings.TrimSpace(r.Dst))
		e := datalog.NewIdentity("rel:" + src + "|" + r.Rel + "|" + dst)
		add(e, ":rel/src", src)
		add(e, ":rel/dst", dst)
		add(e, ":rel/type", r.Rel)
		relTypes[r.Rel] = true
	}
	if _, err := tx.Commit(); err != nil {
		d.Close()
		return nil, fmt.Errorf("écriture des faits: %w", err)
	}

	// Règles : statiques + dérivées de l'ontologie.
	text := "[" + kbText("rules.edn")
	derived, derivedText := ontologyRules(onto, relTypes)
	text += derivedText + "]"
	rules, err := parser.ParseRules(text)
	if err != nil {
		d.Close()
		return nil, fmt.Errorf("règles: %w", err)
	}
	k.rules, k.derivedRules, k.rulesText = rules, derived, strings.Count(text, "\n[(")
	return k, nil
}

func (k *kb) Close() { k.d.Close() }

// ontologyRules génère, pour chaque type de relation présent dans le
// voisinage exporté, un prédicat rel_<type>(?a ?b), et pour chaque type de
// concept un prédicat is_<type>(?k) : l'ontologie ne fournit pas seulement
// des faits mais aussi le vocabulaire de règles pour les interroger. Retourne
// les noms de prédicats (triés) et le texte EDN.
func ontologyRules(onto ontology.Facts, relTypes map[string]bool) ([]string, string) {
	var names []string
	var b strings.Builder
	seen := map[string]bool{}
	emit := func(name, text string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		names = append(names, name)
		b.WriteString("\n" + text)
	}
	var rts []string
	for t := range relTypes {
		rts = append(rts, t)
	}
	sort.Strings(rts)
	for _, t := range rts {
		if n := predSlug(t); n != "" {
			emit("rel_"+n, fmt.Sprintf(`[(rel_%s ?a ?b) [?e :rel/type %q] [?e :rel/src ?a] [?e :rel/dst ?b]]`, n, t))
		}
	}
	cts := map[string]bool{}
	for _, c := range onto.Concepts {
		cts[c.Type] = true
	}
	var cs []string
	for t := range cts {
		cs = append(cs, t)
	}
	sort.Strings(cs)
	for _, t := range cs {
		if n := predSlug(t); n != "" {
			emit("is_"+n, fmt.Sprintf(`[(is_%s ?k) [?c :concept/type %q] [?c :concept/key ?k]]`, n, t))
		}
	}
	return names, b.String()
}

// predSlug : nom de prédicat sûr (minuscules ASCII, chiffres, « _ »).
func predSlug(s string) string {
	var b strings.Builder
	sep := false
	for _, r := range fold(s) {
		if r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			if sep && b.Len() > 0 {
				b.WriteByte('_')
			}
			sep = false
			b.WriteRune(r)
		} else {
			sep = true
		}
	}
	return b.String()
}

// rows exécute une requête (qui peut invoquer les règles via « :in $ % ») et
// retourne ses tuples.
func (k *kb) rows(q string) ([][]any, error) {
	rel, err := k.d.Query(q, k.rules)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", q, err)
	}
	var out [][]any
	it := rel.Iterator()
	defer it.Close()
	for it.Next() {
		t := it.Tuple()
		row := make([]any, len(t))
		for i, v := range t {
			row[i] = v
		}
		out = append(out, row)
	}
	return out, nil
}

// strs : première colonne de rows, en chaînes triées.
func (k *kb) strs(q string) ([]string, error) {
	rs, err := k.rows(q)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, fmt.Sprint(r[0]))
	}
	sort.Strings(out)
	return out, nil
}
