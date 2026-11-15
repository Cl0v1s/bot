package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// TooBroadDirs : répertoires système jamais accordables tels quels — leurs
// sous-répertoires restent accordables.
var TooBroadDirs = []string{
	"/", "/bin", "/boot", "/dev", "/etc", "/home", "/lib", "/lib64", "/opt",
	"/proc", "/root", "/run", "/sbin", "/srv", "/sys", "/tmp", "/usr", "/var",
	"/var/home", "/Users", "/Applications", "/Library", "/System", "/private",
}

// checkGrantable refuse d'accorder (chgrp + g+rw récursif) la racine, un
// répertoire système, le répertoire personnel de l'utilisateur ou l'un de
// ses ancêtres, quel que soit l'appelant : c'est le dernier garde-fou, appliqué
// ici plutôt que seulement dans la couche de permissions, pour qu'AUCUN chemin
// de code (liste d'accès pré-existante, workspace lancé depuis $HOME...) ne
// puisse rendre ~/.ssh, ~/.config ou ~/.gnupg accessibles au compte sandbox.
// root doit déjà être canonique (liens symboliques résolus).
func checkGrantable(root string) error {
	for _, d := range TooBroadDirs {
		if c, err := filepath.EvalSymlinks(d); err == nil && c == root {
			return fmt.Errorf("octroi refusé : %q est un répertoire système ou la racine", root)
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if h, err := filepath.EvalSymlinks(home); err == nil && (h == root || strings.HasPrefix(h, root+string(filepath.Separator))) {
			return fmt.Errorf("octroi refusé : %q est le répertoire personnel de l'utilisateur ou l'un de ses parents — accorder un sous-répertoire précis", root)
		}
	}
	return nil
}

// openNoFollow ouvre path sans suivre un lien symbolique final, sans bloquer
// sur un FIFO (O_NONBLOCK) : l'appelant doit ensuite vérifier le type via
// fstat. L'accès O_RDONLY suffit pour fchown / fchmod.
func openNoFollow(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

// verifyWithinRoot vérifie que le descripteur f désigne bien une entrée
// située sous root (ou root lui-même), d'après son chemin RÉEL côté noyau :
// détecte un répertoire parent remplacé par un lien symbolique pendant le
// parcours. Sans support de la plateforme (fdPath vide), la vérification se
// limite au fait que le chemin ouvert est bien celui attendu.
func verifyWithinRoot(f *os.File, path, root string) error {
	real, ok := fdPath(f)
	if !ok {
		return nil
	}
	if real != root && !strings.HasPrefix(real, root+string(filepath.Separator)) {
		return fmt.Errorf("%q résout hors du répertoire accordé (%q) : lien symbolique substitué ?", path, real)
	}
	return nil
}

// grantEntry applique le chgrp + les droits de groupe à UNE entrée (fichier ou
// répertoire, jamais un lien) via son descripteur. Ne touche pas à autre chose
// qu'un fichier régulier ou un répertoire appartenant à l'utilisateur courant.
func grantEntry(path, root string, gid int) error {
	f, err := openNoFollow(path)
	if err != nil {
		return err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() && !info.IsDir() {
		return fmt.Errorf("type spécial ignoré (%s)", info.Mode().Type())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("propriétaire inattendu")
	}
	if err := verifyWithinRoot(f, path, root); err != nil {
		return err
	}
	if err := f.Chown(-1, gid); err != nil {
		return fmt.Errorf("changement de groupe: %w", err)
	}

	mode := info.Mode().Perm()
	if info.IsDir() {
		mode |= 0o070 // rwx pour le groupe
	} else {
		mode |= 0o060        // rw pour le groupe
		if mode&0o100 != 0 { // exécutable pour le propriétaire -> aussi pour le groupe
			mode |= 0o010
		}
	}
	if err := f.Chmod(mode); err != nil {
		return fmt.Errorf("changement des droits: %w", err)
	}
	return nil
}
