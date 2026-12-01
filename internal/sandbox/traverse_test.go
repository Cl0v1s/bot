package sandbox

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func useTempState(t *testing.T) {
	t.Helper()
	old := traverseStatePath
	state := filepath.Join(t.TempDir(), "state.json")
	traverseStatePath = func() string { return state }
	traverseAdded = map[string]bool{}
	t.Cleanup(func() { traverseStatePath = old; traverseAdded = map[string]bool{} })
}

// L'ACL de traversée posée est retirée par ReleaseTraversal, et les bits d'origine
// du dossier sont rétablis ; une ACL préexistante n'est jamais retirée.
func TestReleaseTraversalRemovesOnlyOurACL(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("ACL POSIX")
	}
	if _, err := exec.LookPath("setfacl"); err != nil {
		t.Skip("setfacl absent")
	}
	if _, err := user.LookupGroup(Group); err != nil {
		t.Skipf("groupe %q absent", Group)
	}
	useTempState(t)

	mine := filepath.Join(t.TempDir(), "mine")
	pre := filepath.Join(t.TempDir(), "pre")
	for _, d := range []string{mine, pre} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("setfacl", "-m", "g:"+Group+":x", pre).CombinedOutput(); err != nil {
		t.Skipf("setfacl indisponible sur ce système de fichiers: %s", out)
	}
	if err := ensureGroupTraverse(mine); err != nil {
		t.Skipf("ensureGroupTraverse: %v", err) // ex: sudo -n indisponible
	}
	if !hasGroupACLEntry(mine) {
		t.Skip("ACL non posée (déjà traversable ?)")
	}
	_ = ensureGroupTraverse(pre) // préexistante : ne doit pas être enregistrée

	if err := ReleaseTraversal(); err != nil {
		t.Fatalf("ReleaseTraversal: %v", err)
	}
	if hasGroupACLEntry(mine) {
		t.Fatal("ACL de traversée non retirée")
	}
	if fi, _ := os.Stat(mine); fi.Mode().Perm() != 0o700 {
		t.Fatalf("mode restauré = %v, attendu 0700", fi.Mode().Perm())
	}
	if !hasGroupACLEntry(pre) {
		t.Fatal("ACL préexistante retirée à tort")
	}
	if _, err := os.Stat(traverseStatePath()); !os.IsNotExist(err) {
		t.Fatal("fichier d'état non vidé")
	}
}

// Un crash laisse l'état sur disque : le démarrage suivant retire l'ACL.
func TestReleaseTraversalCleansStaleStateFromDisk(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("ACL POSIX")
	}
	if _, err := exec.LookPath("setfacl"); err != nil {
		t.Skip("setfacl absent")
	}
	if _, err := user.LookupGroup(Group); err != nil {
		t.Skipf("groupe %q absent", Group)
	}
	useTempState(t)
	d := filepath.Join(t.TempDir(), "d")
	_ = os.Mkdir(d, 0o700)
	if out, err := exec.Command("setfacl", "-m", "g:"+Group+":x", d).CombinedOutput(); err != nil {
		t.Skipf("setfacl: %s", out)
	}
	if err := saveTraverseState([]string{d, filepath.Join(t.TempDir(), "disparu")}); err != nil {
		t.Fatal(err)
	}
	traverseAdded = map[string]bool{} // "nouveau processus"
	if err := ReleaseTraversal(); err != nil {
		t.Fatal(err)
	}
	if hasGroupACLEntry(d) {
		t.Fatal("ACL résiduelle non retirée")
	}
}

func TestExposedHomeSecrets(t *testing.T) {
	home := t.TempDir()
	w := func(rel string, mode os.FileMode) {
		p := filepath.Join(home, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte("x"), mode); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(p, mode)
	}
	w(".npmrc", 0o644)           // exposé
	w(".netrc", 0o600)           // protégé
	w("notes.txt", 0o644)        // banal
	w(".aws/credentials", 0o644) // .aws en 755 : exposé
	w(".ssh/id_ed25519", 0o600)
	_ = os.Chmod(filepath.Join(home, ".ssh"), 0o700) // fermé
	_ = os.Chmod(filepath.Join(home, ".aws"), 0o711) // traversable non listable, fichier lisible
	got := strings.Join(ExposedHomeSecrets(home, 10), " ")
	for _, want := range []string{".npmrc", ".aws/credentials"} {
		if !strings.Contains(got, want) {
			t.Errorf("%s non signalé : %s", want, got)
		}
	}
	for _, bad := range []string{".netrc", "notes.txt", ".ssh"} {
		if strings.Contains(got, bad) {
			t.Errorf("%s signalé à tort : %s", bad, got)
		}
	}
	if n := len(ExposedHomeSecrets(home, 1)); n != 1 {
		t.Errorf("max non respecté : %d", n)
	}
}

func TestRestrictCommand(t *testing.T) {
	d := t.TempDir()
	if got := restrictCommand(d); got != "chmod -R go-rwx '"+d+"'" {
		t.Fatalf("dossier : %s", got)
	}
	f := filepath.Join(d, "it's")
	_ = os.WriteFile(f, nil, 0o644)
	if got := restrictCommand(f); got != "chmod go-rwx '"+d+`/it'\''s'` {
		t.Fatalf("fichier : %s", got)
	}
}
