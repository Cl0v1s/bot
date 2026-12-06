package logic

import (
	"strings"
	"testing"
)

func seed(t *testing.T, e *Engine) {
	t.Helper()
	for _, r := range [][5]string{
		{"requires", "ouvrir_porte", "porte", "deverrouillee", ""},
		{"causes", "ouvrir_porte", "porte", "ouverte", ""},
		{"requires", "deverrouiller_porte", "cle", "disponible", ""},
		{"causes", "deverrouiller_porte", "porte", "deverrouillee", ""},
		{"requires", "ouvrir_porte", "alarme", "active", "not"},
	} {
		if _, err := e.AddRule(r[0], r[1], r[2], r[3], r[4] == "not"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPlanAndThreeValues(t *testing.T) {
	e, err := New()
	if err != nil {
		t.Fatal(err)
	}
	seed(t, e)

	// Tout inconnu : l'action n'est pas possible, plan = vérifier les inconnus.
	r := e.Check("Ouvrir Porte")
	if !r.Known || r.Possible {
		t.Fatalf("attendu connue+bloquée: %+v", r)
	}
	for _, c := range r.Requires {
		if c.Value != Unknown {
			t.Errorf("%v devrait être unknown", c)
		}
	}

	// porte non déverrouillée (faux connu), clé inconnue, alarme inactive.
	e.SetStatus("porte", "deverrouillee", False)
	e.SetStatus("alarme", "active", False)
	r = e.Check("ouvrir_porte")
	var got []string
	for _, s := range r.Plan {
		if s.Kind == "do" {
			got = append(got, "do:"+s.Action)
		} else {
			got = append(got, s.Kind+":"+s.Cond.ID+"/"+s.Cond.State)
		}
	}
	want := "verify:cle/disponible do:deverrouiller_porte"
	if strings.Join(got, " ") != want {
		t.Fatalf("plan = %q, want %q", got, want)
	}
	if p := r.Plan[0].Cond.Providers; len(p) != 0 {
		t.Errorf("pas de provider déclaré: %v", p)
	}

	// Clé disponible -> plus qu'une action préalable.
	e.SetStatus("cle", "disponible", True)
	r = e.Check("ouvrir_porte")
	if len(r.Plan) != 1 || r.Plan[0].Action != "deverrouiller_porte" {
		t.Fatalf("plan = %+v", r.Plan)
	}

	// Déverrouillée -> possible ; alarme active -> bloquée (not).
	e.SetStatus("porte", "deverrouillee", True)
	if r = e.Check("ouvrir_porte"); !r.Possible {
		t.Fatalf("devrait être possible: %+v", r)
	}
	e.SetStatus("alarme", "active", True)
	r = e.Check("ouvrir_porte")
	if r.Possible || len(r.Plan) != 1 || r.Plan[0].Kind != "blocked" {
		t.Fatalf("alarme active devrait bloquer: %+v", r)
	}

	// Goal : porte ouverte.
	e.SetStatus("alarme", "active", False)
	goal, plan, _ := e.PlanGoal("porte", "ouverte", false)
	if goal.Value != Unknown || len(plan) != 1 && plan[0].Kind != "verify" {
		t.Fatalf("goal=%+v plan=%+v", goal, plan)
	}
	e.SetStatus("porte", "ouverte", False)
	_, plan, _ = e.PlanGoal("porte", "ouverte", false)
	if len(plan) != 1 || plan[0].Action != "ouvrir_porte" {
		t.Fatalf("plan = %+v", plan)
	}

	// Filtre de sécurité.
	possible, blocked := e.Actions()
	if len(possible) != 2 || len(blocked) != 0 {
		t.Fatalf("possible=%v blocked=%v", possible, blocked)
	}
}

func TestCycleAndInjection(t *testing.T) {
	e, _ := New()
	e.AddRule("requires", "a", "x", "ok", false)
	e.AddRule("causes", "a", "y", "ok", false)
	e.AddRule("requires", "b", "y", "ok", false)
	e.AddRule("causes", "b", "x", "ok", false)
	e.SetStatus("x", "ok", False)
	e.SetStatus("y", "ok", False)
	_, plan, _ := e.PlanGoal("x", "ok", false) // cycle a<->b : doit terminer
	// b exige y, que seule a produit, et a exige x (déjà en cours) : y est
	// bloqué. Le point important : ça termine, et le blocage est signalé.
	if len(plan) != 2 || plan[0].Kind != "blocked" || plan[0].Cond.ID != "y" || plan[1].Action != "b" {
		t.Fatalf("cycle: %+v", plan)
	}
	// Valeurs hostiles : traitées comme de simples atomes.
	if _, err := e.AddRule("requires", "z", "a'), halt. %", "b", false); err != nil {
		t.Fatal(err)
	}
	if !e.Check("z").Known {
		t.Error("règle hostile non stockée comme atome")
	}
}
