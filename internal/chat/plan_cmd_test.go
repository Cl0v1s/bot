package chat

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"bot/internal/agent"
	"bot/internal/reason"
	"bot/internal/skills"
	"bot/internal/tools"
)

type readClassifier struct{}

func (readClassifier) Classify(context.Context, string, []skills.Skill, []reason.Target, reason.Background) (*reason.Intents, error) {
	return &reason.Intents{Traits: map[string]bool{"wants-read": true}}, nil
}

func TestPlanCommand(t *testing.T) {
	reg := tools.NewRegistry(&tools.ReadFileTool{}, &tools.ListDirTool{}, &tools.SearchFilesTool{}, &tools.MathTool{}, &tools.RequestDirectoryAccessTool{})
	eng := reason.New(nil)
	eng.Classifier = readClassifier{}
	ctx := agent.WithReasoner(context.Background(), eng)

	var out bytes.Buffer
	if err := runPlanCommand(ctx, &out, reg, nil, nil, []string{"lis", "/tmp/a.txt"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"read_file", "contenu du fichier", "files.read.leaf", "Bloc ajouté"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("sortie sans %q :\n%s", want, out.String())
		}
	}

	out.Reset()
	if err := runPlanCommand(ctx, &out, reg, nil, nil, []string{"kb"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "6 capacités connues") || !strings.Contains(out.String(), "read_file [builtin") {
		t.Errorf("kb :\n%s", out.String())
	}

	if !isPlanCommand("/plan kb") || isPlanCommand("/planning") {
		t.Error("isPlanCommand")
	}
}

func TestPlanCommandShowsEveryPlanOfTheTurn(t *testing.T) {
	var out bytes.Buffer
	log := &agent.PlanLog{}
	reg := tools.NewRegistry(&tools.ReadFileTool{})
	if err := runPlanCommand(context.Background(), &out, reg, nil, log, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "aucun plan") {
		t.Errorf("journal vide : %q", out.String())
	}
}
