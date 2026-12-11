package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bot/internal/world"
)

func jsonArgs(m map[string]string) string { b, _ := json.Marshal(m); return string(b) }

// Scénario complet avec de vrais outils : un appel identique n'est pas
// ré-exécuté (résultat conservé), une modification dans le dossier périme le
// résultat, une erreur répétée est expliquée sans ré-exécution.
func TestMondeJournalAppelsIdentiques(t *testing.T) {
	withSandboxReady(t, false)
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	perms := NewDirPermissions(nil)
	perms.AlwaysAllow(dir)
	reg := NewRegistry(&ListDirTool{}, &CreateFileTool{Perms: perms}, &ReadFileTool{Perms: perms})
	w := world.New()
	ctx := world.WithWorld(context.Background(), w)

	list := jsonArgs(map[string]string{"path": dir})
	first, err := reg.Call(ctx, "list_dir", list)
	if err != nil || !strings.Contains(first, "vide") {
		t.Fatalf("premier list_dir : %q, %v", first, err)
	}
	again, err := reg.Call(ctx, "list_dir", list)
	if err != nil || !strings.Contains(again, "appel identique déjà réalisé (appel #1)") || !strings.Contains(again, "vide") {
		t.Fatalf("répétition : %q, %v", again, err)
	}

	// create_file dans le dossier périme le list_dir (chemin parent/enfant).
	file := filepath.Join(dir, "a.txt")
	if _, err := reg.Call(ctx, "create_file", jsonArgs(map[string]string{"path": file, "content": "salut"})); err != nil {
		t.Fatal(err)
	}
	third, err := reg.Call(ctx, "list_dir", list)
	if err != nil || strings.Contains(third, "appel identique") || !strings.Contains(third, "a.txt") {
		t.Fatalf("après create_file, list_dir doit être ré-exécuté : %q, %v", third, err)
	}

	// Erreur : lire un fichier absent, deux fois.
	missing := jsonArgs(map[string]string{"path": filepath.Join(dir, "absent.txt")})
	if _, err := reg.Call(ctx, "read_file", missing); err == nil {
		t.Fatal("fichier absent : erreur attendue")
	}
	_, err = reg.Call(ctx, "read_file", missing)
	if err == nil || !strings.Contains(err.Error(), "appel identique déjà tenté") {
		t.Fatalf("erreur répétée : %v", err)
	}
	// Création du fichier manquant : l'erreur de lecture est périmée.
	if _, err := reg.Call(ctx, "create_file", jsonArgs(map[string]string{"path": filepath.Join(dir, "absent.txt"), "content": "x"})); err != nil {
		t.Fatal(err)
	}
	out, err := reg.Call(ctx, "read_file", missing)
	if err != nil || !strings.Contains(out, "x") {
		t.Fatalf("après création, la lecture doit être ré-exécutée : %q, %v", out, err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal(err)
	}
}

// Sans monde dans le contexte, ou pour un outil non dédoublonné, chaque appel
// est exécuté.
func TestMondeSansEffetSiAbsentOuVolatil(t *testing.T) {
	reg := NewRegistry(&ListDirTool{})
	dir := t.TempDir()
	a := jsonArgs(map[string]string{"path": dir})
	for i := 0; i < 2; i++ {
		out, err := reg.Call(context.Background(), "list_dir", a)
		if err != nil || strings.Contains(out, "appel identique") {
			t.Fatalf("sans monde : %q, %v", out, err)
		}
	}
	if p := PolicyOf("run_shell"); p.Dedupe || p.Mutates != world.ScopeNone || len(p.Also) != 1 || p.Also[0] != "search_files" {
		t.Errorf("run_shell : %+v", p)
	}
	for _, n := range []string{"browser_fetch", "mcp_x_y", "inconnu"} {
		if p := PolicyOf(n); p.Dedupe || p.Mutates != world.ScopeNone {
			t.Errorf("%s : %+v", n, p)
		}
	}
	if p := PolicyOf("add_note"); !p.Dedupe || len(p.Also) != 1 || p.Also[0] != QueryOntologyToolName {
		t.Errorf("add_note : %+v", p)
	}
}

// Un fichier modifié hors du harnais (autre programme, éditeur, run_shell)
// n'est pas rejoué depuis le journal : son etag a changé.
func TestMondeEtagModificationExterne(t *testing.T) {
	withSandboxReady(t, false)
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	perms := NewDirPermissions(nil)
	perms.AlwaysAllow(dir)
	file := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(file, []byte("version 1"), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(&ReadFileTool{Perms: perms}, &ListDirTool{})
	ctx := world.WithWorld(context.Background(), world.New())
	read := jsonArgs(map[string]string{"path": file})

	if out, err := reg.Call(ctx, "read_file", read); err != nil || !strings.Contains(out, "version 1") {
		t.Fatalf("lecture : %q, %v", out, err)
	}
	if out, _ := reg.Call(ctx, "read_file", read); !strings.Contains(out, "appel identique") {
		t.Fatalf("inchangé : répétition attendue : %q", out)
	}
	if err := os.WriteFile(file, []byte("version 2 modifiée ailleurs"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := reg.Call(ctx, "read_file", read)
	if err != nil || strings.Contains(out, "appel identique") || !strings.Contains(out, "version 2") {
		t.Fatalf("modifié hors du harnais : ré-exécution attendue : %q, %v", out, err)
	}
}

// Le modèle peut diagnostiquer sa session avec query_world, et périmer un
// résultat conservé qu'il soupçonne périmé avec invalidate_calls ; ces appels
// ne sont pas consignés (ils fausseraient le diagnostic).
func TestMondeQueryWorldEtInvalidate(t *testing.T) {
	withSandboxReady(t, false)
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	perms := NewDirPermissions(nil)
	perms.AlwaysAllow(dir)
	reg := NewRegistry(&ListDirTool{}, &ReadFileTool{Perms: perms}, &QueryWorldTool{}, &InvalidateCallsTool{})
	w := world.New()
	ctx := world.WithWorld(context.Background(), w)

	missing := jsonArgs(map[string]string{"path": filepath.Join(dir, "absent.txt")})
	for i := 0; i < 2; i++ {
		reg.Call(ctx, "read_file", missing) // erreur puis répétition
	}
	list := jsonArgs(map[string]string{"path": dir})
	reg.Call(ctx, "list_dir", list)

	un, err := reg.Call(ctx, "query_world", `{"query":"unresolved(Id), error(Id, T, R)."}`)
	if err != nil || !strings.Contains(un, "Id = 1") || !strings.Contains(un, "T = read_file") {
		t.Fatalf("unresolved : %q, %v", un, err)
	}
	if n, _ := reg.Call(ctx, "query_world", `{"query":"call_tool(_, query_world)."}`); !strings.Contains(n, "non") {
		t.Fatalf("les appels à query_world ne doivent pas être consignés : %q", n)
	}
	if d, _ := reg.Call(ctx, "query_world", `{}`); !strings.Contains(d, "call_arg(Id, Nom, Valeur)") {
		t.Fatalf("sans argument : schéma attendu : %q", d)
	}
	q, err := reg.Call(ctx, "query_world", `{"query":"error(Id, T, R)."}`)
	if err != nil || !strings.Contains(q, "Id = 1") || !strings.Contains(q, "T = read_file") {
		t.Fatalf("query : %q, %v", q, err)
	}
	if _, err := reg.Call(ctx, "query_world", `{"query":"assertz(x)."}`); err == nil {
		t.Fatal("requête modifiante : refus attendu")
	}
	if c, err := reg.Call(ctx, "query_world", `{"view":"call","call_id":3}`); err != nil || !strings.Contains(c, "list_dir") {
		t.Fatalf("call : %q, %v", c, err)
	}
	if _, err := reg.Call(ctx, "query_world", `{"view":"call"}`); err == nil {
		t.Fatal("call_id requis")
	}
	if s, err := reg.Call(ctx, "query_world", `{"view":"schema"}`); err != nil || !strings.Contains(s, "call_arg(Id, Nom, Valeur)") {
		t.Fatalf("schema : %q, %v", s, err)
	}

	// invalidate : list_dir est rejoué depuis le journal, puis ré-exécuté.
	if out, _ := reg.Call(ctx, "list_dir", list); !strings.Contains(out, "appel identique") {
		t.Fatalf("répétition attendue : %q", out)
	}
	msg, err := reg.Call(ctx, "invalidate_calls", `{"tool":"list_dir","path":"`+dir+`","reason":"dossier modifié hors harnais"}`)
	if err != nil || !strings.Contains(msg, "#3") {
		t.Fatalf("invalidate : %q, %v", msg, err)
	}
	if out, _ := reg.Call(ctx, "list_dir", list); strings.Contains(out, "appel identique") {
		t.Fatalf("après invalidation : ré-exécution attendue : %q", out)
	}
	if _, err := reg.Call(ctx, "invalidate_calls", `{}`); err == nil {
		t.Fatal("critère requis")
	}
	// sans monde
	if _, err := reg.Call(context.Background(), "query_world", `{}`); err == nil || !strings.Contains(err.Error(), "désactivé") {
		t.Fatalf("sans monde : %v", err)
	}
}

func TestMondeAstuceAutodiagnostic(t *testing.T) {
	reg := NewRegistry(failTool{})
	ctx := world.WithWorld(context.Background(), world.New())
	var msgs []string
	for i := 0; i < 8; i++ {
		_, err := reg.Call(ctx, "fail_tool", fmt.Sprintf(`{"n":%d}`, i))
		msgs = append(msgs, err.Error())
	}
	if strings.Contains(msgs[0], "Astuce") {
		t.Fatalf("pas d'astuce au 1er échec : %q", msgs[0])
	}
	if !strings.Contains(msgs[1], "query_world") {
		t.Fatalf("astuce attendue au 2e échec d'affilée : %q", msgs[1])
	}
	if strings.Contains(msgs[2], "Astuce") || strings.Contains(msgs[5], "Astuce") {
		t.Fatal("astuce limitée à une fois tous les 6 appels")
	}
	if !strings.Contains(msgs[7], "Astuce") {
		t.Fatalf("astuce attendue de nouveau : %q", msgs[7])
	}
}

type failTool struct{}

func (failTool) Name() string                                 { return "fail_tool" }
func (failTool) Description() string                          { return "échoue" }
func (failTool) ParametersSchema() json.RawMessage            { return json.RawMessage(`{"type":"object"}`) }
func (failTool) Call(context.Context, string) (string, error) { return "", errors.New("boom") }
