//go:build live

package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"bot/internal/convo"
	"bot/internal/llm"
	"bot/internal/reason"
	"bot/internal/tools"
)

// Essai de bout en bout : le modèle réel, le moteur, la base de faits ouverte
// (outils de la base de faits (schema, assert, query, execute)), un dossier de notes réel.
func TestLiveDatalogTools(t *testing.T) {
	base := os.Getenv("LLM_BASE_URL")
	if base == "" {
		t.Skip()
	}
	dir := t.TempDir()
	notes := filepath.Join(dir, "JDR")
	_ = os.MkdirAll(filepath.Join(notes, "Cartes"), 0o755)
	for _, n := range []string{"01 - Lieux de la campagne.md", "02 - PNJ.md", "03 - Items.md"} {
		_ = os.WriteFile(filepath.Join(notes, n), []byte("x"), 0o644)
	}
	client := llm.New(base, os.Getenv("LLM_API_KEY"), os.Getenv("LLM_MODEL"))
	eng := reason.New(nil)
	eng.Classifier = &reason.LLMClassifier{Client: client, Timeout: 90 * time.Second}
	reg := tools.NewRegistry(&tools.ListDirTool{}, &tools.DatalogSchemaTool{}, &tools.DatalogAssertTool{}, &tools.DatalogQueryTool{}, &tools.MathTool{})
	ctx := WithReasoner(context.Background(), eng)
	conv := convo.New("Tu es un assistant. Réponds en français, brièvement.", 30000, 0.8, 4)
	conv.AddUser("Liste le contenu de " + notes + ", dis-moi quels fichiers parlent de lieux, puis calcule 12*7.")
	reply, _, err := Run(ctx, client, conv, reg, 12, 3, false, func(e Event) { fmt.Print(e.Format()) })
	fmt.Println("\nRÉPONSE:", reply, err)
}
