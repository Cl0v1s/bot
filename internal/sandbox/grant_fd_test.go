package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

// GrantDirectory ne doit jamais accorder le répertoire personnel, l'un de ses
// ancêtres, ni la racine : le refus précède toute modification.
func TestGrantDirectoryRefusesHomeAndAncestors(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("pas de HOME")
	}
	for _, dir := range []string{home, filepath.Dir(home), "/"} {
		if err := GrantDirectory(dir); err == nil {
			t.Errorf("GrantDirectory(%q) aurait dû être refusé", dir)
		}
	}
}

// Un lien symbolique (même vers ~) n'est jamais suivi : substitué à un fichier
// ou à un sous-répertoire pendant le parcours, il ne redirige pas le chgrp.
func TestGrantEntryNeverFollowsSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(outside, "secret")
	os.WriteFile(target, []byte("x"), 0o600)

	link := filepath.Join(root, "l")
	os.Symlink(target, link)
	if err := grantEntry(link, root, os.Getegid()); err == nil {
		t.Fatal("un lien symbolique doit être refusé")
	}
	if info, _ := os.Stat(target); info.Mode().Perm() != 0o600 {
		t.Fatalf("la cible du lien a été modifiée: %v", info.Mode().Perm())
	}

	dirLink := filepath.Join(root, "d")
	os.Symlink(outside, dirLink)
	if err := grantEntry(dirLink, root, os.Getegid()); err == nil {
		t.Fatal("un lien vers un répertoire doit être refusé")
	}

	reg := filepath.Join(root, "ok")
	os.WriteFile(reg, []byte("x"), 0o600)
	if err := grantEntry(reg, root, os.Getegid()); err != nil {
		t.Fatalf("fichier régulier: %v", err)
	}
	if info, _ := os.Stat(reg); info.Mode().Perm()&0o060 != 0o060 {
		t.Fatalf("droits de groupe non posés: %v", info.Mode().Perm())
	}
}

// Un chemin dont le parent a été remplacé par un lien (résolution hors de la
// racine accordée) est refusé via le chemin réel du descripteur.
func TestGrantEntryRejectsPathOutsideRoot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	f := filepath.Join(outside, "f")
	os.WriteFile(f, []byte("x"), 0o600)
	if _, ok := func() (string, bool) {
		h, err := os.Open(f)
		if err != nil {
			return "", false
		}
		defer h.Close()
		return fdPath(h)
	}(); !ok {
		t.Skip("fdPath indisponible")
	}
	if err := grantEntry(f, root, os.Getegid()); err == nil {
		t.Fatal("une entrée hors de la racine doit être refusée")
	}
	if info, _ := os.Stat(f); info.Mode().Perm() != 0o600 {
		t.Fatalf("fichier hors racine modifié: %v", info.Mode().Perm())
	}
}
