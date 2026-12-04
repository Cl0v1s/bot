package ontology

import (
	"context"
	"sort"
	"strings"
)

// Faits : vue à plat d'un voisinage du graphe, destinée au moteur de
// raisonnement (voir internal/reason) qui la transforme en faits Datalog.

const (
	// maxFactConcepts : plafond de concepts exportés, pour qu'un hub très
	// connecté ne noie pas le raisonnement.
	maxFactConcepts = 60
	maxFactDepth    = 3
)

// FactConcept est un concept exporté. Seed : il fait partie des concepts
// demandés (rappel de la requête), pas seulement de leur voisinage.
type FactConcept struct {
	Name        string
	Type        string
	Description string
	Notes       []string // notes actives
	Seed        bool
}

// FactEdge est une relation orientée Src --Rel--> Dst, désignée par les
// noms des concepts.
type FactEdge struct {
	Src, Rel, Dst string
}

// Facts est le sous-graphe exporté.
type Facts struct {
	Concepts []FactConcept
	Edges    []FactEdge
}

// Facts exporte les concepts dont le nom (insensible à la casse) est l'un de
// names, et leur voisinage jusqu'à depth sauts (au plus maxFactDepth). Un
// Store nil, ou aucun nom, donne un résultat vide.
func (s *Store) Facts(ctx context.Context, names []string, depth int) (Facts, error) {
	if s == nil || len(names) == 0 {
		return Facts{}, nil
	}
	if depth < 0 {
		depth = 0
	}
	if depth > maxFactDepth {
		depth = maxFactDepth
	}
	snap, err := s.load(ctx)
	if err != nil {
		return Facts{}, err
	}
	adj := map[int64][]int64{}
	for _, e := range snap.edges {
		adj[e.src] = append(adj[e.src], e.dst)
		adj[e.dst] = append(adj[e.dst], e.src)
	}

	want := map[string]bool{}
	for _, n := range names {
		want[entityKey(n)] = true
	}
	picked := map[int64]bool{}
	seeds := map[int64]bool{}
	var order, frontier []int64
	add := func(id int64) bool {
		if picked[id] {
			return false
		}
		if len(order) >= maxFactConcepts {
			return false
		}
		picked[id] = true
		order = append(order, id)
		return true
	}
	for _, n := range snap.nodes {
		if want[entityKey(n.Name)] {
			seeds[n.ID] = true
			if add(n.ID) {
				frontier = append(frontier, n.ID)
			}
		}
	}
	for level := 1; level <= depth && len(frontier) > 0; level++ {
		var next []int64
		for _, id := range frontier {
			for _, o := range adj[id] {
				if add(o) {
					next = append(next, o)
				}
			}
		}
		frontier = next
	}

	var out Facts
	for _, id := range order {
		n := snap.byID[id]
		fc := FactConcept{Name: n.Name, Type: n.Type, Description: n.Description, Seed: seeds[id]}
		for _, note := range activeNotes(notesOf(n.props)) {
			fc.Notes = append(fc.Notes, note.Text)
		}
		out.Concepts = append(out.Concepts, fc)
	}
	for _, e := range snap.edges {
		if picked[e.src] && picked[e.dst] {
			out.Edges = append(out.Edges, FactEdge{Src: snap.byID[e.src].Name, Rel: e.typ, Dst: snap.byID[e.dst].Name})
		}
	}
	sort.SliceStable(out.Edges, func(i, j int) bool {
		a, b := out.Edges[i], out.Edges[j]
		return strings.Join([]string{a.Src, a.Rel, a.Dst}, "\x00") < strings.Join([]string{b.Src, b.Rel, b.Dst}, "\x00")
	})
	return out, nil
}
