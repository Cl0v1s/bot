//go:build live

package reason

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"bot/internal/llm"
)

// Test contre un vrai serveur LLM (go test -tags live -run TestLiveClassifier
// ./internal/reason), avec LLM_BASE_URL, LLM_API_KEY et LLM_MODEL : vérifie
// que le serveur accepte le schéma de classification et que le modèle
// recopie bien les arguments.
func TestLiveClassifier(t *testing.T) {
	base := os.Getenv("LLM_BASE_URL")
	if base == "" {
		t.Skip("LLM_BASE_URL non défini")
	}
	c := &LLMClassifier{Client: llm.New(base, os.Getenv("LLM_API_KEY"), os.Getenv("LLM_MODEL")), Timeout: 90 * time.Second}
	cases := []struct {
		prompt, memory string
		wantPath       string
		wantCmd        string
	}{
		{"lis /tmp/a.txt puis lance `go test ./...`", "", "/tmp/a.txt", "go test ./..."},
		{"fais-moi un rapport sur mes notes de management", "- Notes de management [Notion] | note : Le dossier est situé à /home/clovis/Documents/Notes/Synapse/Management.\n", "/home/clovis/Documents/Notes/Synapse/Management", ""},
		{"bonjour, ça va ?", "", "", ""},
	}
	for _, tc := range cases {
		start := time.Now()
		in, err := c.Classify(context.Background(), tc.prompt, nil, nil, Background{Memory: tc.memory})
		if err != nil {
			t.Fatalf("%q : %v", tc.prompt, err)
		}
		in.Args = groundArgs(in.Args, tc.prompt, tc.memory)
		var on []string
		for k, v := range in.Traits {
			if v {
				on = append(on, k)
			}
		}
		fmt.Printf("%-60.60s %5.1fs traits=%v args=%v\n", tc.prompt, time.Since(start).Seconds(), on, in.Args)
		if tc.wantPath != "" && !contains(in.Args["paths"], tc.wantPath) {
			t.Errorf("%q : chemin %q attendu, obtenu %v", tc.prompt, tc.wantPath, in.Args["paths"])
		}
		if tc.wantCmd != "" && !contains(in.Args["commands"], tc.wantCmd) {
			t.Errorf("%q : commande %q attendue, obtenue %v", tc.prompt, tc.wantCmd, in.Args["commands"])
		}
		if tc.wantPath == "" && tc.wantCmd == "" && len(in.Args) > 0 {
			t.Errorf("%q : aucun argument attendu, obtenu %v", tc.prompt, in.Args)
		}
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}
