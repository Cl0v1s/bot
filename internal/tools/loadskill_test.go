package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bot/internal/skills"
)

func TestLoadSkill(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "SKILL.md")
	if err := os.WriteFile(p, []byte("# Facturer\nlance le script"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := skills.WithContext(context.Background(), []skills.Skill{{Name: "facturation", Path: p}})
	tl := &LoadSkillTool{}

	out, err := tl.Call(ctx, `{"name":"Facturation"}`)
	if err != nil || !strings.Contains(out, "lance le script") || !strings.Contains(out, "facturation") {
		t.Errorf("out=%q err=%v", out, err)
	}
	if _, err := tl.Call(ctx, `{"name":"inconnue"}`); err == nil || !strings.Contains(err.Error(), "facturation") {
		t.Errorf("une skill inconnue doit lister les skills disponibles : %v", err)
	}
	if _, err := tl.Call(ctx, `{}`); err == nil {
		t.Error("nom requis")
	}
	if _, err := tl.Call(context.Background(), `{"name":"x"}`); err == nil {
		t.Error("sans skills déclarées : erreur")
	}

	// Aucune coupure, même pour une très grosse skill (commande tout au bout).
	big := strings.Repeat("remplissage\n", 50000) + "FIN-COMMANDE"
	if err := os.WriteFile(p, []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := tl.Call(ctx, `{"name":"facturation"}`); err != nil || !strings.HasSuffix(out, "FIN-COMMANDE") {
		t.Errorf("la skill doit être renvoyée en entier (err=%v, %d octets)", err, len(out))
	}
}
