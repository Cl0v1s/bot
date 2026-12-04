package tools

import (
	"context"
	"strings"
	"testing"
)

type fakeDL struct{ facts, rules, query string }

func (f *fakeDL) Assert(facts, rules string) (string, error) {
	f.facts, f.rules = facts, rules
	return "ok", nil
}
func (f *fakeDL) Drop(states []string) (string, error) {
	f.query = "drop:" + strings.Join(states, ",")
	return "retiré", nil
}
func (f *fakeDL) Explain(scope, about string) (string, error) {
	f.query = "explain:" + scope + ":" + about
	return "because", nil
}
func (f *fakeDL) Query(q string) (string, error) { f.query = q; return "1 résultat", nil }
func (f *fakeDL) Schema() string                 { return "schéma" }

func TestDatalogToolsRelayToTheSession(t *testing.T) {
	d := &fakeDL{}
	ref := &DatalogRef{}
	ref.Set(d)
	ctx := WithDatalog(context.Background(), ref)
	if out, err := (&DatalogSchemaTool{}).Call(ctx, `{}`); err != nil || out != "schéma" {
		t.Fatalf("%q %v", out, err)
	}
	if _, err := (&DatalogAssertTool{}).Call(ctx, `{"facts":"[:a :goal/state \"x\"]","rules":"[(llm-r ?x) [?e :a ?x]]"}`); err != nil || d.facts == "" || d.rules == "" {
		t.Fatalf("%+v %v", d, err)
	}
	if out, err := (&DatalogQueryTool{}).Call(ctx, `{"query":"[:find ?x]"}`); err != nil || out != "1 résultat" || d.query != "[:find ?x]" {
		t.Fatalf("%q %v", out, err)
	}
}

func TestDatalogToolsWithoutSessionExplain(t *testing.T) {
	_, err := (&DatalogQueryTool{}).Call(context.Background(), `{"query":"[:find ?x]"}`)
	if err == nil || !strings.Contains(err.Error(), "no fact base") {
		t.Errorf("%v", err)
	}
	if _, err := (&DatalogAssertTool{}).Call(context.Background(), `{}`); err == nil {
		t.Error("arguments vides acceptés")
	}
}

func TestAssertGoalsAreTranscribedToFacts(t *testing.T) {
	d := &fakeDL{}
	ref := &DatalogRef{}
	ref.Set(d)
	ctx := WithDatalog(context.Background(), ref)
	if _, err := (&DatalogAssertTool{}).Call(ctx, `{"goals":[{"state":"dir-listing","why":"lister"},{"state":"number"}]}`); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`[:goal-dir-listing :goal/state "dir-listing"]`, `[:goal-dir-listing :goal/why "lister"]`, `[:goal-number :goal/state "number"]`, `[:goal-number :goal/why "goal added by the model"]`} {
		if !strings.Contains(d.facts, want) {
			t.Errorf("%q manque :\n%s", want, d.facts)
		}
	}
	if _, err := (&DatalogAssertTool{}).Call(ctx, `{"goals":[{"why":"x"}]}`); err == nil {
		t.Error("state requis")
	}
}

func TestAssertDropRelaysToTheSession(t *testing.T) {
	d := &fakeDL{}
	ref := &DatalogRef{}
	ref.Set(d)
	ctx := WithDatalog(context.Background(), ref)
	out, err := (&DatalogAssertTool{}).Call(ctx, `{"drop":["concept-edited"]}`)
	if err != nil || d.query != "drop:concept-edited" || !strings.Contains(out, "retiré") {
		t.Fatalf("%q %q %v", out, d.query, err)
	}
}

func TestExplainRelaysToTheSession(t *testing.T) {
	d := &fakeDL{}
	ref := &DatalogRef{}
	ref.Set(d)
	ctx := WithDatalog(context.Background(), ref)
	out, err := (&DatalogExplainTool{}).Call(ctx, `{"scope":"previous","about":"read_file"}`)
	if err != nil || out != "because" || d.query != "explain:previous:read_file" {
		t.Fatalf("%q %q %v", out, d.query, err)
	}
}
