package reason

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ExecutedCall : un appel d'outil réellement exécuté (nom et arguments JSON bruts).
type ExecutedCall struct {
	Tool string
	Args string
}

// Comparison : écart entre le plan produit et les appels effectifs.
type Comparison struct {
	Lines     []StepOutcome  // une par étape du plan de référence (le dernier)
	Extra     []ExecutedCall // appels qu'aucun plan n'annonçait
	Reordered bool           // les étapes réalisées l'ont été dans un autre ordre
	Planned   int
	Done      int
}

// StepOutcome : le sort d'une étape du plan.
type StepOutcome struct {
	Step     string // l'étape telle que le plan la montre
	Done     bool
	Index    int      // rang (1..) de l'appel correspondant, 0 si non exécutée
	ArgDiffs []string // arguments prévus absents de l'appel réel
}

// Compare confronte les plans d'un tour (le dernier fait foi, les précédents
// servent à reconnaître les appels qu'ils annonçaient : un load_skill du plan
// initial n'est pas « hors plan ») aux appels effectifs, dans l'ordre. Une
// étape « reply » n'est pas un appel d'outil : ignorée.
func Compare(plans []*Result, calls []ExecutedCall) Comparison {
	var c Comparison
	var ref *Result
	if n := len(plans); n > 0 {
		ref = plans[n-1]
	}
	used := make([]bool, len(calls))
	match := func(s Step, taken []bool) int {
		best := -1
		for i, call := range calls {
			if taken[i] || !stepMatches(s, call) {
				continue
			}
			if best < 0 {
				best = i
			}
			if len(argDiffs(s, call)) == 0 {
				return i
			}
		}
		return best
	}
	if ref != nil {
		last := -1
		for _, s := range ref.Steps {
			if s.Kind == "reply" {
				continue
			}
			c.Planned++
			o := StepOutcome{Step: s.line(ref)}
			if i := match(s, used); i >= 0 {
				used[i] = true
				o.Done, o.Index = true, i+1
				o.ArgDiffs = argDiffs(s, calls[i])
				c.Done++
				if i < last {
					c.Reordered = true
				}
				last = i
			}
			c.Lines = append(c.Lines, o)
		}
	}
	// Appels restants : annoncés par un plan antérieur, ou hors plan.
	for i, call := range calls {
		if used[i] {
			continue
		}
		announced := false
		for _, p := range plans {
			for _, s := range p.Steps {
				if s.Kind != "reply" && stepMatches(s, call) {
					announced = true
				}
			}
		}
		if !announced && !IsFactTool(call.Tool) {
			c.Extra = append(c.Extra, call)
		}
	}
	return c
}

// stepMatches : l'appel réalise l'étape (même outil ; une skill se charge par
// load_skill name=… ou se lit par read_file sur son fichier).
func stepMatches(s Step, c ExecutedCall) bool {
	if s.Kind == "skill" {
		name := strings.TrimPrefix(s.Tool, "skill:")
		args := decodeArgs(c.Args)
		switch c.Tool {
		case "load_skill":
			return strings.EqualFold(strings.TrimSpace(args["name"]), name)
		case "read_file":
			return s.Path != "" && args["path"] == s.Path
		}
		return false
	}
	return c.Tool == s.Tool
}

// argDiffs : arguments prévus par l'étape que l'appel réel ne porte pas.
func argDiffs(s Step, c ExecutedCall) []string {
	if s.Kind == "skill" {
		return nil
	}
	got := decodeArgs(c.Args)
	var out []string
	for _, a := range s.Args {
		if v, ok := got[a.Param]; !ok {
			out = append(out, a.Param+" absent (prévu "+quoteArg(a.Value)+")")
		} else if !strings.Contains(v, a.Value) {
			out = append(out, a.Param+"="+quoteArg(v)+" (prévu "+quoteArg(a.Value)+")")
		}
	}
	return out
}

// decodeArgs : arguments JSON aplatis en texte par paramètre.
func decodeArgs(raw string) map[string]string {
	out := map[string]string{}
	var m map[string]any
	if json.Unmarshal([]byte(raw), &m) != nil {
		return out
	}
	for k, v := range m {
		switch x := v.(type) {
		case string:
			out[k] = x
		default:
			b, _ := json.Marshal(x)
			out[k] = string(b)
		}
	}
	return out
}

// Text : le rapport, lisible dans un journal.
func (c Comparison) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Plan vs appels effectifs : %d/%d étape(s) réalisée(s), %d appel(s) hors plan", c.Done, c.Planned, len(c.Extra))
	if c.Reordered {
		b.WriteString(", ordre différent du plan")
	}
	b.WriteString("\n")
	for i, o := range c.Lines {
		switch {
		case !o.Done:
			fmt.Fprintf(&b, "  %d. ✗ non exécutée : %s\n", i+1, o.Step)
		case len(o.ArgDiffs) > 0:
			fmt.Fprintf(&b, "  %d. ~ exécutée (appel n°%d) avec des arguments différents [%s] : %s\n", i+1, o.Index, strings.Join(o.ArgDiffs, " ; "), o.Step)
		default:
			fmt.Fprintf(&b, "  %d. ✓ exécutée (appel n°%d) : %s\n", i+1, o.Index, o.Step)
		}
	}
	for _, e := range c.Extra {
		fmt.Fprintf(&b, "  + hors plan : %s %s\n", e.Tool, e.Args)
	}
	return strings.TrimRight(b.String(), "\n")
}
