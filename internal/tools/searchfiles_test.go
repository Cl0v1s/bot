package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func newSearchFixture(t *testing.T) (*SearchFilesTool, string) {
	t.Helper()
	withSandboxReady(t, false)
	dir := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.go", "package a\n// TODO fix\n")
	write("sub/b.txt", "rien\nTODO: autre\n")
	write(".git/c.txt", "TODO caché\n")
	write("bin.dat", "TODO\x00binaire")
	perms := NewDirPermissions(nil)
	perms.AlwaysAllow(dir)
	return &SearchFilesTool{Perms: perms}, dir
}

func TestSearchFilesContent(t *testing.T) {
	tool, dir := newSearchFixture(t)
	out, err := tool.Call(context.Background(), fmt.Sprintf(`{"path":%q,"pattern":"TODO"}`, dir))
	if err != nil {
		t.Fatal(err)
	}
	want := "a.go:2: // TODO fix\nsub/b.txt:2: TODO: autre"
	if out != want {
		t.Fatalf("got %q want %q", out, want)
	}
	out, _ = tool.Call(context.Background(), fmt.Sprintf(`{"path":%q,"pattern":"TODO","glob":"*.go"}`, dir))
	if strings.Contains(out, "b.txt") {
		t.Fatalf("glob ignoré: %q", out)
	}
}

func TestSearchFilesNameAndContent(t *testing.T) {
	tool, dir := newSearchFixture(t)
	out, err := tool.Call(context.Background(), fmt.Sprintf(`{"path":%q,"pattern":"sub|autre"}`, dir))
	if err != nil {
		t.Fatal(err)
	}
	want := "[name] sub/\n[name] sub/b.txt\nsub/b.txt:2: TODO: autre"
	if out != want {
		t.Fatalf("got %q want %q", out, want)
	}
}

func TestSearchFilesErrors(t *testing.T) {
	tool, dir := newSearchFixture(t)
	ctx := context.Background()
	for _, a := range []string{
		`{"path":"rel","pattern":"x"}`,
		fmt.Sprintf(`{"path":%q,"pattern":"("}`, dir),
		fmt.Sprintf(`{"path":%q,"pattern":"x"}`, t.TempDir()), // non autorisé
	} {
		if _, err := tool.Call(ctx, a); err == nil {
			t.Errorf("erreur attendue pour %s", a)
		}
	}
	out, _ := tool.Call(ctx, fmt.Sprintf(`{"path":%q,"pattern":"zzzz"}`, dir))
	if out != "[no results]" {
		t.Fatalf("got %q", out)
	}
	out, _ = tool.Call(ctx, fmt.Sprintf(`{"path":%q,"pattern":"TODO","max_results":1}`, dir))
	if !strings.Contains(out, "truncated") {
		t.Fatalf("troncature attendue: %q", out)
	}
}

// Le pré-filtre « fichier entier » ne doit jamais écarter à tort : avec des
// fins de ligne CRLF, « $ » doit encore correspondre ligne par ligne.
func TestSearchFilesCRLFAnchor(t *testing.T) {
	tool, dir := newSearchFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "crlf.txt"), []byte("alpha\r\nfin$\r\nomega\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := tool.Call(context.Background(), fmt.Sprintf(`{"path":%q,"pattern":"^alpha$"}`, dir))
	if err != nil {
		t.Fatal(err)
	}
	if out != "crlf.txt:1: alpha" {
		t.Fatalf("got %q", out)
	}
}

// En mode sandbox, le contrôle d'accès au fichier (sudo, un processus par
// appel) ne doit porter que sur les fichiers dont des lignes sont exposées,
// pas sur tous les fichiers parcourus.
func TestSearchFilesSandboxCheckOnlyOnMatches(t *testing.T) {
	tool, dir := newSearchFixture(t)
	withSandboxReady(t, true)
	prev := sandboxCanAccess
	var mu sync.Mutex
	var checked []string
	sandboxCanAccess = func(path string, write bool) bool {
		mu.Lock()
		defer mu.Unlock()
		checked = append(checked, filepath.Base(path))
		return filepath.Base(path) != "b.txt" // b.txt : inaccessible au compte sandbox
	}
	t.Cleanup(func() { sandboxCanAccess = prev })

	out, err := tool.Call(context.Background(), fmt.Sprintf(`{"path":%q,"pattern":"TODO"}`, dir))
	if err != nil {
		t.Fatal(err)
	}
	if out != "a.go:2: // TODO fix" {
		t.Fatalf("contenu d'un fichier inaccessible exposé ou résultat manquant : %q", out)
	}
	for _, c := range checked {
		if c != "a.go" && c != "b.txt" && c != filepath.Base(dir) { // dir : contrôle unique de la racine
			t.Fatalf("contrôle sandbox sur un fichier sans correspondance : %v", checked)
		}
	}
}

func TestSearchFilesTruncatesInOrder(t *testing.T) {
	tool, dir := newSearchFixture(t)
	for i := 0; i < 30; i++ {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%02d.txt", i)), []byte("hit\n"), 0o644)
	}
	out, err := tool.Call(context.Background(), fmt.Sprintf(`{"path":%q,"pattern":"hit","max_results":3}`, dir))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "f00.txt:1: hit\nf01.txt:1: hit\nf02.txt:1: hit\n[... truncated") {
		t.Fatalf("got %q", out)
	}
}
