package plan

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bot/internal/logic"
	"bot/internal/skills"
	"bot/internal/tools"
)

type fakeTool struct{ name string }

func (f fakeTool) Name() string                      { return f.name }
func (f fakeTool) Description() string               { return "fake" }
func (f fakeTool) ParametersSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (f fakeTool) Call(ctx context.Context, a string) (string, error) {
	return "ok", nil
}

const twoSteps = `{"title":"deploy","steps":[
 {"action":"build","description":"build it","tools":["run_shell"],"requires":[],"causes":[{"id":"app","state":"built","negated":false}]},
 {"action":"ship","description":"ship it","tools":["write_file"],"requires":[{"id":"app","state":"built","negated":false}],"causes":[{"id":"app","state":"shipped","negated":false}]}
],"goal":[{"id":"app","state":"shipped","negated":false}]}`

func newMgr(t *testing.T, reply string) *Manager {
	t.Helper()
	m := NewManager(Config{})
	e, err := logic.New(logic.WithAsker(m.Ask))
	if err != nil {
		t.Fatal(err)
	}
	m.SetEngine(e)
	m.SetBase(tools.NewRegistry(fakeTool{"run_shell"}, fakeTool{"write_file"}, fakeTool{"read_file"}))
	m.convert = func(ctx context.Context, system, user string) (string, error) { return reply, nil }
	m.verify = func(ctx context.Context, system, user string) (string, error) {
		return "checked\nVALUE: unknown", nil
	}
	return m
}

func TestParseSpecTolerant(t *testing.T) {
	s, err := parseSpec("```json\n" + twoSteps + "\n```")
	if err != nil || len(s.Steps) != 2 {
		t.Fatalf("%v %+v", err, s)
	}
	if _, err := parseSpec("pas du json"); err == nil {
		t.Fatal("erreur attendue")
	}
}

func TestParseValue(t *testing.T) {
	if v, _ := parseValue("x\nVALUE: true"); v != logic.True {
		t.Fatal(v)
	}
	if v, _ := parseValue("rien"); v != logic.Unknown {
		t.Fatal(v)
	}
}

func TestGateEnforcesPlan(t *testing.T) {
	m := newMgr(t, twoSteps)
	ctx := context.Background()
	if _, err := m.Build(ctx, "Request", "deploy", "déployer"); err != nil {
		t.Fatal(err)
	}
	// Outil d'observation : jamais filtré.
	if r := m.Before(ctx, "read_file", "{}"); r != "" {
		t.Fatalf("read_file refusé: %s", r)
	}
	// ship avant build : refusé.
	r := m.Before(ctx, "write_file", "{}")
	if r == "" || !strings.Contains(r, "REFUSED") {
		t.Fatalf("write_file devrait être refusé: %q", r)
	}
	// Outil hors plan : refusé.
	if r := m.Before(ctx, "send_mail", "{}"); !strings.Contains(r, "REFUSED") {
		t.Fatalf("outil hors plan accepté: %q", r)
	}
	// build : autorisé, puis ses effets débloquent ship.
	if r := m.Before(ctx, "run_shell", "{}"); r != "" {
		t.Fatalf("run_shell refusé: %s", r)
	}
	m.After(ctx, "run_shell", "{}", "ok", nil)
	if r := m.Before(ctx, "write_file", "{}"); r != "" {
		t.Fatalf("write_file toujours refusé: %s", r)
	}
	m.After(ctx, "write_file", "{}", "ok", nil)
	if m.Describe() != "" {
		t.Fatalf("plan terminé devrait être effacé: %s", m.Describe())
	}
	if r := m.Before(ctx, "send_mail", "{}"); r != "" {
		t.Fatalf("sans plan, rien n'est filtré: %s", r)
	}
}

func TestFailedCallDoesNotAdvance(t *testing.T) {
	m := newMgr(t, twoSteps)
	ctx := context.Background()
	m.Build(ctx, "Request", "deploy", "x")
	m.Before(ctx, "run_shell", "{}")
	m.After(ctx, "run_shell", "{}", "boom", os.ErrInvalid)
	if r := m.Before(ctx, "write_file", "{}"); r == "" {
		t.Fatal("ship ne doit pas être permis après un build en échec")
	}
}

func TestAskUsesVerifier(t *testing.T) {
	m := newMgr(t, twoSteps)
	m.verify = func(ctx context.Context, system, user string) (string, error) {
		return "vu\nVALUE: true", nil
	}
	if v, _ := m.Ask("docker", "running"); v != logic.True {
		t.Fatal(v)
	}
}

func TestToolsLoadSkillAndComplexTask(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "SKILL.md")
	os.WriteFile(p, []byte("# deploy\n1. build\n2. ship"), 0o644)
	m := newMgr(t, twoSteps)
	m.cfg.Skills = []skills.Skill{{Name: "deploy", Path: p}}
	var ls, ct tools.Tool
	for _, tl := range m.Tools() {
		switch tl.Name() {
		case LoadSkillToolName:
			ls = tl
		case ComplexTaskToolName:
			ct = tl
		}
	}
	if ls == nil || ct == nil {
		t.Fatal("outils manquants")
	}
	out, err := ls.Call(context.Background(), `{"name":"Deploy"}`)
	if err != nil || !strings.Contains(out, "1. build") || !strings.Contains(out, "build") {
		t.Fatalf("%v %s", err, out)
	}
	if m.Describe() == "" {
		t.Fatal("plan attendu actif")
	}
	if _, err := ls.Call(context.Background(), `{"name":"inconnue"}`); err == nil {
		t.Fatal("erreur attendue")
	}
	m.Clear()
	if out, err := ct.Call(context.Background(), `{"request":"déployer"}`); err != nil || out == "" {
		t.Fatalf("%v %s", err, out)
	}
}

func TestAskSkipsFactsProducedByPlan(t *testing.T) {
	m := newMgr(t, twoSteps)
	calls := 0
	m.verify = func(ctx context.Context, system, user string) (string, error) {
		calls++
		return "VALUE: true", nil
	}
	if _, err := m.Build(context.Background(), "Request", "deploy", "x"); err != nil {
		t.Fatal(err)
	}
	calls = 0
	if v, _ := m.Ask("app", "built"); v != logic.Unknown || calls != 0 {
		t.Fatalf("fait produit par le plan : %v, %d appels", v, calls)
	}
	if v, _ := m.Ask("other", "ok"); v != logic.True || calls != 1 {
		t.Fatalf("autre fait : %v, %d appels", v, calls)
	}
}

func TestRunClaudeNeverOffered(t *testing.T) {
	m := newMgr(t, twoSteps)
	m.SetBase(tools.NewRegistry(fakeTool{"run_claude"}, fakeTool{"read_file"}))
	k := m.toolNames()
	if k["run_claude"] || !k["read_file"] {
		t.Fatalf("%v", k)
	}
}

const convoPlan = `{"title":"t","steps":[
 {"action":"ask","description":"ask the user","tools":[],"requires":[],"causes":[{"id":"req","state":"known","negated":false}]},
 {"action":"run","description":"run","tools":["run_shell"],"requires":[{"id":"req","state":"known","negated":false}],"causes":[{"id":"job","state":"done","negated":false}]},
 {"action":"report","description":"report","tools":[],"requires":[{"id":"job","state":"done","negated":false}],"causes":[{"id":"user","state":"informed","negated":false}]}
],"goal":[{"id":"user","state":"informed","negated":false}]}`

func TestConversationalSteps(t *testing.T) {
	m := newMgr(t, convoPlan)
	ctx := context.Background()
	if _, err := m.Build(ctx, "Request", "t", "x"); err != nil {
		t.Fatal(err)
	}
	// Un outil sans rapport n'est pas consommé par l'étape « ask ».
	if r := m.Before(ctx, "write_file", "{}"); !strings.Contains(r, "REFUSED") {
		t.Fatalf("write_file accepté: %q", r)
	}
	// run_shell : « ask » est réglée (le plan passe devant), run autorisée.
	if r := m.Before(ctx, "run_shell", "{}"); r != "" {
		t.Fatalf("run_shell refusé: %s", r)
	}
	m.After(ctx, "run_shell", "{}", "ok", nil)
	// L'étape finale sans outil est réglée : plan terminé.
	if m.Describe() != "" {
		t.Fatalf("plan terminé attendu: %s", m.Describe())
	}
}

const blockedPlan = `{"title":"t","steps":[
 {"action":"write","description":"write","tools":["write_file"],"requires":[{"id":"file:/nonexistent/dir/out.json","state":"exists","negated":false}],"causes":[{"id":"out","state":"written","negated":false}]}
],"goal":[{"id":"out","state":"written","negated":false}]}`

const fixedPlan = `{"title":"t","steps":[
 {"action":"write","description":"write","tools":["write_file"],"requires":[],"causes":[{"id":"out","state":"written","negated":false}]}
],"goal":[{"id":"out","state":"written","negated":false}]}`

func TestBlockedPlanIsRepaired(t *testing.T) {
	m := newMgr(t, "")
	calls := 0
	m.convert = func(ctx context.Context, system, user string) (string, error) {
		calls++
		if calls == 1 {
			return blockedPlan, nil
		}
		if !strings.Contains(user, "BLOCKED") {
			t.Errorf("le LLM doit voir pourquoi le plan est impossible")
		}
		return fixedPlan, nil
	}
	rep, err := m.Build(context.Background(), "Request", "t", "x")
	if err != nil || calls != 2 || !strings.Contains(rep, "[READY] write") {
		t.Fatalf("err=%v calls=%d\n%s", err, calls, rep)
	}
	if m.Describe() == "" {
		t.Fatal("plan réparé attendu actif")
	}
}

func TestStillBlockedPlanNotEnforced(t *testing.T) {
	m := newMgr(t, blockedPlan)
	rep, err := m.Build(context.Background(), "Request", "t", "x")
	if err != nil || !strings.Contains(rep, "NOT enforced") {
		t.Fatalf("%v\n%s", err, rep)
	}
	if m.Describe() != "" {
		t.Fatal("un plan toujours bloqué ne doit pas être imposé")
	}
	if r := m.Before(context.Background(), "write_file", "{}"); r != "" {
		t.Fatalf("outil filtré sans plan: %s", r)
	}
}

const obsPlan = `{"title":"t","steps":[
 {"action":"confirm","description":"c","tools":["[]"],"requires":[],"causes":[{"id":"proj","state":"known","negated":false}]},
 {"action":"look","description":"query ontology","tools":["read_file"],"requires":[{"id":"proj","state":"known","negated":false}],"causes":[{"id":"kw","state":"found","negated":false}]},
 {"action":"write","description":"write","tools":["write_file"],"requires":[{"id":"kw","state":"found","negated":false}],"causes":[{"id":"out","state":"done","negated":false}]}
],"goal":[{"id":"out","state":"done","negated":false}]}`

func TestObservationStepCompletes(t *testing.T) {
	m := newMgr(t, obsPlan)
	ctx := context.Background()
	if _, err := m.Build(ctx, "Request", "t", "x"); err != nil {
		t.Fatal(err)
	}
	if r := m.Before(ctx, "write_file", "{}"); !strings.Contains(r, "REFUSED") {
		t.Fatalf("write avant look : %q", r)
	}
	// L'outil d'observation (jamais filtré) réalise l'étape « look ».
	if r := m.Before(ctx, "read_file", "{}"); r != "" {
		t.Fatal(r)
	}
	m.After(ctx, "read_file", "{}", "contenu", nil)
	if r := m.Before(ctx, "write_file", "{}"); r != "" {
		t.Fatalf("write toujours refusé : %s", r)
	}
}

func TestSkillPlanCache(t *testing.T) {
	file := filepath.Join(t.TempDir(), "cache.json")
	mk := func() (*Manager, *int) {
		m := newMgr(t, twoSteps)
		m.cfg.CacheFile = file
		n := 0
		m.convert = func(ctx context.Context, system, user string) (string, error) { n++; return twoSteps, nil }
		return m, &n
	}
	ctx := context.Background()
	m1, n1 := mk()
	if _, err := m1.Build(ctx, "Skill", "deploy", "texte v1"); err != nil || *n1 != 1 {
		t.Fatalf("err=%v conversions=%d", err, *n1)
	}
	// Nouveau Manager (autre session) : plan relu du fichier, sans conversion.
	m2, n2 := mk()
	rep, err := m2.Build(ctx, "Skill", "deploy", "texte v1")
	if err != nil || *n2 != 0 || !strings.Contains(rep, "[READY] build") {
		t.Fatalf("err=%v conversions=%d\n%s", err, *n2, rep)
	}
	if m2.Before(ctx, "write_file", "{}") == "" {
		t.Fatal("le plan en cache doit être imposé comme un autre")
	}
	// Skill modifiée : nouvelle conversion.
	m3, n3 := mk()
	if _, err := m3.Build(ctx, "Skill", "deploy", "texte v2"); err != nil || *n3 != 1 {
		t.Fatalf("err=%v conversions=%d", err, *n3)
	}
	// Une demande (complex_task) n'est jamais mise en cache.
	m4, n4 := mk()
	m4.Build(ctx, "Request", "r", "texte v1")
	m4.Build(ctx, "Request", "r", "texte v1")
	if *n4 != 2 {
		t.Fatalf("complex_task ne doit pas être mis en cache : %d", *n4)
	}
}

func TestTraceIsCompact(t *testing.T) {
	m := newMgr(t, twoSteps)
	var lines []string
	m.SetTrace(func(kind, msg string) { lines = append(lines, kind+": "+msg) })
	ctx := context.Background()
	if _, err := m.Build(ctx, "Request", "deploy", "x"); err != nil {
		t.Fatal(err)
	}
	m.Before(ctx, "write_file", "{}")
	m.Before(ctx, "run_shell", "{}")
	m.After(ctx, "run_shell", "{}", "ok", nil)
	m.Before(ctx, "write_file", "{}")
	m.After(ctx, "write_file", "{}", "ok", nil)
	all := strings.Join(lines, "\n")
	for _, want := range []string{"🟢 build --> ⏳ ship", "🔒 write_file refusé", "🔓 run_shell ➜ build", "✅ build --> 🟢 ship", "🏁"} {
		if !strings.Contains(all, want) {
			t.Errorf("manque %q dans:\n%s", want, all)
		}
	}
	if len(lines) > 12 {
		t.Errorf("trop verbeux (%d lignes):\n%s", len(lines), all)
	}
}

func TestClearCache(t *testing.T) {
	file := filepath.Join(t.TempDir(), "cache.json")
	m := newMgr(t, twoSteps)
	m.cfg.CacheFile = file
	if _, err := m.Build(context.Background(), "Skill", "d", "texte"); err != nil {
		t.Fatal(err)
	}
	if m.CacheSize() != 1 {
		t.Fatalf("taille %d", m.CacheSize())
	}
	if n := m.ClearCache(); n != 1 || m.CacheSize() != 0 {
		t.Fatalf("n=%d taille=%d", n, m.CacheSize())
	}
	if _, err := os.Stat(file); err == nil {
		t.Fatal("fichier de cache toujours présent")
	}
}
