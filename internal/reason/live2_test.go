//go:build live

package reason

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"bot/internal/llm"
	"bot/internal/ontology"
	"bot/internal/skills"
)

func TestLiveSkillCase(t *testing.T) {
	base := os.Getenv("LLM_BASE_URL")
	if base == "" {
		t.Skip()
	}
	data, _ := os.ReadFile(os.Getenv("SKILL_FILE"))
	text := string(data)
	if len(text) > 12000 {
		text = text[:12000]
	}
	c := &LLMClassifier{Client: llm.New(base, os.Getenv("LLM_API_KEY"), os.Getenv("LLM_MODEL")), Timeout: 90 * time.Second}
	sk := []skills.Skill{{Name: "gitlab-activity-reporter", Description: "Génère un rapport d'activité (GitLab + Slack)"}}
	in, err := c.Classify(context.Background(), "fais-moi mon rapport d'activité d'hier", sk, nil, Background{Skills: "### Skill gitlab-activity-reporter\n" + text})
	if err != nil {
		t.Fatal(err)
	}
	var on []string
	for k, v := range in.Traits {
		if v {
			on = append(on, k)
		}
	}
	fmt.Println("traits:", on)
	fmt.Println("args  :", in.Args)
	fmt.Println("grounded:", groundArgs(in.Args, "fais-moi mon rapport d'activité d'hier", "### Skill\n"+text))
}

func TestLiveProcedure(t *testing.T) {
	base := os.Getenv("LLM_BASE_URL")
	if base == "" {
		t.Skip()
	}
	data, _ := os.ReadFile(os.Getenv("SKILL_FILE"))
	text := string(data)
	if len(text) > 12000 {
		text = text[:12000]
	}
	c := &LLMClassifier{Client: llm.New(base, os.Getenv("LLM_API_KEY"), os.Getenv("LLM_MODEL")), Timeout: 90 * time.Second}
	tools := []ToolSpec{
		{Name: "read_file", Params: []string{"length", "offset", "path", "search"}},
		{Name: "search_files", Params: []string{"glob", "path", "pattern"}},
		{Name: "run_shell", Params: []string{"as_real_user", "as_real_user_window", "command", "timeout", "white_list"}},
		{Name: "create_file", Params: []string{"content", "path"}},
		{Name: "mcp_slack_slack_search_public", Params: []string{"filters", "keywords", "natural_language_query"}},
		{Name: "mcp_slack_slack_read_channel", Params: []string{"channel_id", "limit"}},
		{Name: "browser_fetch", Params: []string{"url"}},
	}
	prompt := os.Getenv("PROMPT")
	if prompt == "" {
		prompt = "fais-moi mon rapport d'activité d'hier"
	}
	start := time.Now()
	calls, err := c.Procedure(context.Background(), prompt, "### Skill gitlab-activity-reporter\n"+text, tools)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("brut (%.1fs):\n", time.Since(start).Seconds())
	for _, c := range calls {
		fmt.Println("  ", c.Tool, c.Args)
	}
	fmt.Println("vérifié:")
	for _, c := range groundCalls(calls, tools, text, prompt) {
		fmt.Println("  ", c.Tool, c.Args)
	}
}

func TestLiveEndToEnd(t *testing.T) {
	base := os.Getenv("LLM_BASE_URL")
	if base == "" {
		t.Skip()
	}
	data, _ := os.ReadFile(os.Getenv("SKILL_FILE"))
	tools := []ToolSpec{
		{Name: "read_file", Params: []string{"length", "offset", "path", "search"}},
		{Name: "search_files", Params: []string{"glob", "path", "pattern"}},
		{Name: "list_dir", Params: []string{"path"}},
		{Name: "request_directory_access", Params: []string{"directory", "reason"}},
		{Name: "load_skill", Params: []string{"name"}},
		{Name: "run_shell", Params: []string{"as_real_user", "as_real_user_window", "command", "timeout", "white_list"}},
		{Name: "create_file", Params: []string{"content", "path"}},
		{Name: "mcp_slack_slack_search_public", Description: "Search Slack public channels", Params: []string{"filters", "keywords", "natural_language_query"}},
		{Name: "browser_fetch", Params: []string{"url"}},
	}
	sk := []skills.Skill{{Name: "gitlab-activity-reporter", Description: "Génère un rapport d'activité (GitLab + Slack)", Path: "/x/SKILL.md"}}
	if os.Getenv("RAW") != "" {
		rawHook = func(kind, c string) { fmt.Printf("--- sortie brute du modèle (%s) ---\n%s\n", kind, c) }
		defer func() { rawHook = nil }()
	}
	e := New(nil)
	e.Classifier = &LLMClassifier{Client: llm.New(base, os.Getenv("LLM_API_KEY"), os.Getenv("LLM_MODEL")), Timeout: 90 * time.Second}
	text := string(data)
	if len(text) > 12000 {
		text = text[:12000]
	}
	start := time.Now()
	prompt := os.Getenv("PROMPT")
	r, err := e.Reason(context.Background(), Input{Prompt: prompt, Tools: tools, Skills: sk, SkillsRead: []string{"gitlab-activity-reporter"}, SkillText: "### Skill gitlab-activity-reporter\n" + text})
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("(%.1fs)\n%s\n", time.Since(start).Seconds(), r.Block())
}

func TestLiveJDR(t *testing.T) {
	base := os.Getenv("LLM_BASE_URL")
	if base == "" {
		t.Skip()
	}
	prompt := "liste moi les lieux mentionnés dans mes notes de JDR"
	onto := ontology.Facts{Concepts: []ontology.FactConcept{
		{Name: "Notes de JDR", Type: "Lieu", Description: "Le support de stockage des fiches de personnages du jeu de rôle.", Seed: true, Notes: []string{"L'emplacement des notes est Documents/Notes/JDR."}},
		{Name: "Cler'h (Claire)", Type: "Personne", Description: "Exploratrice et éclaireure possédant une carte mystérieuse."},
		{Name: "Tedn Dahai (Alexis)", Type: "Personne", Description: "Personnage de joueur recherché pour le meurtre de Vorn."},
		{Name: "JDR mont", Type: "Projet", Description: "Jeu de rôle dont sont extraites les fiches de personnages."},
	}}
	tools := []ToolSpec{
		{Name: "read_file", Params: []string{"length", "offset", "path", "search"}},
		{Name: "search_files", Params: []string{"glob", "path", "pattern"}},
		{Name: "list_dir", Params: []string{"path"}},
		{Name: "request_directory_access", Params: []string{"directory", "reason"}},
		{Name: "run_shell", Params: []string{"command"}},
	}
	c := &LLMClassifier{Client: llm.New(base, os.Getenv("LLM_API_KEY"), os.Getenv("LLM_MODEL")), Timeout: 90 * time.Second}
	memory := memoryText(onto)
	intents, err := c.Classify(context.Background(), prompt, nil, nil, Background{Memory: memory})
	if err != nil {
		t.Fatal(err)
	}
	intents.Args = groundArgs(intents.Args, prompt, memory)
	intents.Args["commands"] = withoutToolNames(intents.Args["commands"], tools)
	caps := buildCapabilities(tools, nil)
	feats := extractFeatures(caps, Input{Prompt: prompt, Recalled: []string{"Notes de JDR"}}, intents)
	k, err := newKB(caps, feats, onto)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	r, err := k.solve(caps, feats, onto)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("traits:", r.Features)
	fmt.Println("args  :", r.argsSummary())
	for i, s := range r.Steps {
		fmt.Printf("%d. %s\n", i+1, s.line(r))
	}
}
