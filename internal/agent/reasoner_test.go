package agent

import (
	"context"
	"os"
	"strings"
	"testing"

	"bot/internal/convo"
	"bot/internal/llm"
	"bot/internal/ontology"
	"bot/internal/reason"
	"bot/internal/skills"
	"bot/internal/tools"
)

// fakeClassifier répond à la place du LLM, selon des mots de la demande.
type fakeClassifier map[string]*reason.Intents

func (f fakeClassifier) Classify(_ context.Context, prompt string, _ []skills.Skill, _ []reason.Target, _ reason.Background) (*reason.Intents, error) {
	for word, in := range f {
		if strings.Contains(prompt, word) {
			return in, nil
		}
	}
	return &reason.Intents{}, nil
}

func engineOf(c reason.Classifier) *reason.Engine {
	e := reason.New(nil)
	e.Classifier = c
	return e
}

var (
	readIntent = &reason.Intents{Traits: map[string]bool{"wants-read": true, "has-path": true}}
	calcIntent = &reason.Intents{Traits: map[string]bool{"wants-calc": true}, Skills: map[string]bool{"calculs-fiscaux": true}}
)

func TestAddPlanAppendsPlanToLastUserMessage(t *testing.T) {
	reg := tools.NewRegistry(&tools.ReadFileTool{}, &tools.SearchFilesTool{}, &tools.RequestDirectoryAccessTool{})
	ctx := WithReasoner(context.Background(), engineOf(fakeClassifier{"lis": readIntent}))
	conv := &convo.Conversation{}
	conv.AddUser("lis /tmp/a.txt")

	plan, ok := addPlan(ctx, conv, reg, "lis /tmp/a.txt", nil)
	if plan == "" || !ok {
		t.Fatal("plan attendu")
	}
	got := conv.Messages[0].Content
	if !strings.Contains(got, ontology.PlanStart) || !strings.Contains(got, "1. request_directory_access") || !strings.Contains(got, "2. search_files") || !strings.Contains(got, "3. read_file") {
		t.Errorf("message : %q", got)
	}
	// Le bloc n'est jamais pris pour un propos de l'utilisateur.
	if ontology.StripRecall(got) != "lis /tmp/a.txt" {
		t.Errorf("StripRecall : %q", ontology.StripRecall(got))
	}

	// Sans moteur, ou sans rien à planifier : message inchangé.
	conv2 := &convo.Conversation{}
	conv2.AddUser("bonjour")
	if p, ok := addPlan(ctx, conv2, reg, "bonjour", nil); p != "" || !ok || conv2.Messages[0].Content != "bonjour" {
		t.Errorf("bavardage : %q", conv2.Messages[0].Content)
	}
	if p, ok := addPlan(context.Background(), conv2, reg, "lis /tmp/a.txt", nil); p != "" || ok {
		t.Error("sans moteur : pas de plan, et ok=false ")
	}
}

// Les skills passent par le plan : lue d'abord, et plus rappelée une fois lue.
func TestAddPlanIncludesSkills(t *testing.T) {
	reg := tools.NewRegistry(&tools.ReadFileTool{}, &tools.SearchFilesTool{}, &tools.MathTool{})
	sk := []skills.Skill{{Name: "calculs-fiscaux", Description: "règles de calcul fiscal", Path: "/w/skills/fisc/SKILL.md"}}
	ctx := WithReasoner(WithSkills(context.Background(), sk), engineOf(fakeClassifier{"fiscaux": calcIntent}))
	conv := &convo.Conversation{}
	conv.AddUser("calcule 12 * 7 pour les calculs fiscaux")
	plan, _ := addPlan(ctx, conv, reg, "calcule 12 * 7 pour les calculs fiscaux", nil)
	i, j := strings.Index(plan, "read_file /w/skills/fisc/SKILL.md"), strings.Index(plan, "math")
	if i < 0 || j < 0 || i > j {
		t.Errorf("la skill doit précéder math :\n%s", plan)
	}

	// Déjà lue dans l'historique : plus d'étape de lecture.
	conv.AppendRaw(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "1", Type: "function", Function: llm.ToolCallFunction{Name: "read_file", Arguments: `{"path":"/w/skills/fisc/SKILL.md"}`}}}})
	conv.AddUser("calcule 3 * 3 pour les calculs fiscaux")
	plan, _ = addPlan(ctx, conv, reg, "calcule 3 * 3 pour les calculs fiscaux", nil)
	if strings.Contains(plan, "SKILL.md") {
		t.Errorf("skill déjà lue, ne doit plus figurer :\n%s", plan)
	}
}

// skillAware : la classification change une fois les instructions de la
// skill connues du classifieur.
type skillAware struct{}

func (skillAware) Classify(_ context.Context, _ string, _ []skills.Skill, _ []reason.Target, bg reason.Background) (*reason.Intents, error) {
	in := &reason.Intents{Traits: map[string]bool{"wants-present": true}, Skills: map[string]bool{"facturation": true}}
	if strings.Contains(bg.Skills, "lance le script") {
		in.Traits["wants-run"] = true
	}
	return in, nil
}

func TestLoadSkillRebuildsPlan(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/SKILL.md"
	if err := os.WriteFile(path, []byte("# Facturation\nlance le script de facturation"), 0o600); err != nil {
		t.Fatal(err)
	}
	sk := []skills.Skill{{Name: "facturation", Description: "facturer", Path: path}}
	ctx := WithReasoner(WithSkills(context.Background(), sk), engineOf(skillAware{}))
	reg := tools.NewRegistry(&tools.LoadSkillTool{}, &tools.ShellTool{})

	conv := &convo.Conversation{}
	conv.AddUser("fais la facture")
	first, _ := addPlan(ctx, conv, reg, "fais la facture", nil)
	if !strings.Contains(first, "load_skill name=facturation") {
		t.Fatalf("la skill doit se charger par load_skill :\n%s", first)
	}
	if strings.Contains(first, "run_shell") {
		t.Fatalf("avant lecture, rien n'impose run_shell :\n%s", first)
	}

	// Le modèle charge la skill.
	conv.AppendRaw(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "1", Type: "function", Function: llm.ToolCallFunction{Name: "load_skill", Arguments: `{"name":"facturation"}`}}}})
	newPlan := replanAfterSkill(ctx, conv, reg, nil)
	if !strings.Contains(newPlan, "run_shell") {
		t.Errorf("la skill prescrit un script : le plan doit le contenir :\n%s", newPlan)
	}
	if strings.Contains(newPlan, "load_skill name=facturation") {
		t.Errorf("la skill est lue : elle ne doit plus figurer au plan :\n%s", newPlan)
	}
	old := conv.Messages[0].Content
	if !strings.Contains(old, "outdated") || strings.Contains(old, "load_skill name=facturation") {
		t.Errorf("l'ancien plan doit être marqué périmé : %q", old)
	}
	if ontology.StripRecall(old) != "fais la facture" {
		t.Errorf("StripRecall : %q", ontology.StripRecall(old))
	}
}

// Les skills lues sont transmises en entier, sans aucune coupure : la commande
// exacte se trouve souvent loin dans le texte.
func TestLoadedSkillTextIsNeverCut(t *testing.T) {
	dir := t.TempDir()
	p := dir + "/SKILL.md"
	// Très gros : 400 Ko, la commande est tout au bout.
	big := strings.Repeat("ligne de remplissage\n", 20000) + "COMMANDE-FINALE /w/fetch.sh\n"
	if err := os.WriteFile(p, []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	sk := []skills.Skill{{Name: "s", Path: p}}
	got := loadedSkillText(sk, []string{"s"})
	if !strings.Contains(got, "COMMANDE-FINALE /w/fetch.sh") || strings.Contains(got, "tronquée") {
		t.Errorf("la skill doit passer en entier (%d caractères reçus)", len(got))
	}
	if loadedSkillText(sk, nil) != "" {
		t.Error("une skill non lue n'est pas transmise")
	}
}

func TestPlanLogRecordsFullReasoning(t *testing.T) {
	reg := tools.NewRegistry(&tools.ReadFileTool{}, &tools.SearchFilesTool{}, &tools.RequestDirectoryAccessTool{})
	log := &PlanLog{}
	ctx := WithPlanLog(WithReasoner(context.Background(), engineOf(fakeClassifier{"lis": readIntent})), log)
	conv := &convo.Conversation{}
	conv.AddUser("lis /tmp/a.txt")
	if _, ok := addPlan(ctx, conv, reg, "lis /tmp/a.txt", nil); !ok {
		t.Fatal("plan attendu")
	}
	es := log.Entries()
	if len(es) != 1 || !strings.Contains(es[0], "plan initial") || !strings.Contains(es[0], "Traits du prompt") || !strings.Contains(es[0], "Bloc ajouté") {
		t.Fatalf("journal : %q", es)
	}
	log.Reset()
	if len(log.Entries()) != 0 {
		t.Error("Reset n'a pas vidé le journal")
	}
}
