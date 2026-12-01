package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

const (
	// fingerprintMaxFiles borne le nombre total de fichiers empreintés, et
	// fingerprintMaxDepth la profondeur de suivi des scripts appelés par un
	// script. fingerprintMaxScanBytes : taille max d'un fichier parcouru pour
	// y chercher d'autres chemins (au-delà, il est seulement haché).
	fingerprintMaxFiles     = 64
	fingerprintMaxDepth     = 3
	fingerprintMaxScanBytes = 256 << 10
	// fingerprintMaxHashBytes : taille max lue pour hacher un fichier ; plus
	// gros = erreur (refus plutôt que d'ignorer silencieusement un fichier).
	fingerprintMaxHashBytes = 256 << 20
)

var bareWordRe = regexp.MustCompile(`^[A-Za-z0-9._+-]+$`)

// commandFingerprint retourne l'empreinte SHA-256 des fichiers locaux que
// command exécute ou lit : chaque mot qui désigne un fichier régulier
// existant (chemin absolu, relatif à workDir, "~/" ou "$HOME/"), la commande
// résolue via le PATH, puis, pour les fichiers texte, ceux que leur contenu
// référence à leur tour (profondeur limitée), et pour git la config et les
// hooks du dépôt. Retourne "" si la commande ne référence aucun fichier.
//
// Limites assumées (heuristique) : un chemin construit dynamiquement par un
// script (variable, sous-commande) n'est pas vu. Un fichier remplacé entre
// la vérification et l'exécution (fenêtre de quelques millisecondes) non
// plus. Les fichiers système (root, non inscriptibles par le groupe/autres)
// sont ignorés : le compte sandbox ne peut pas les modifier.
func commandFingerprint(command, workDir string) (string, error) {
	home, _ := os.UserHomeDir()
	files := map[string]bool{}
	sawGit := false

	var visit func(path string, depth int)
	visitForced := false // vrai : empreinter même un fichier non exécutable (config git)
	visit = func(path string, depth int) {
		if len(files) >= fingerprintMaxFiles {
			return
		}
		real, err := filepath.EvalSymlinks(path)
		if err != nil {
			return
		}
		info, err := os.Stat(real)
		if err != nil || !info.Mode().IsRegular() || files[real] || systemOwned(info) {
			return
		}
		// Seuls les fichiers de CODE comptent : un fichier de données (requête
		// JSON, message, etc.) que le script lit ou écrit change légitimement à
		// chaque appel et ferait perdre l'autorisation à chaque fois.
		if !visitForced && !looksLikeCode(real, info) {
			return
		}
		files[real] = true
		if depth >= fingerprintMaxDepth || info.Size() > fingerprintMaxScanBytes {
			return
		}
		data, err := os.ReadFile(real)
		if err != nil || isLikelyBinaryContent(data) {
			return
		}
		dir := filepath.Dir(real)
		for _, tok := range shellWords(string(data)) {
			if filepath.Base(tok) == "git" {
				sawGit = true
			}
			for _, p := range candidatePaths(tok, home, dir, workDir) {
				visit(p, depth+1)
			}
		}
	}

	for _, tok := range shellWords(command) {
		if filepath.Base(tok) == "git" {
			sawGit = true
		}
		for _, p := range candidatePaths(tok, home, workDir) {
			visit(p, 0)
		}
		if bareWordRe.MatchString(tok) {
			if p, err := exec.LookPath(tok); err == nil {
				visit(p, 0)
			}
		}
	}
	if sawGit {
		visitForced = true
		for _, p := range gitStateFiles(workDir) {
			visit(p, fingerprintMaxDepth) // haché, sans y chercher d'autres chemins
		}
		visitForced = false
	}
	if len(files) == 0 {
		return "", nil
	}

	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, p := range paths {
		sum, err := hashFile(p)
		if err != nil {
			return "", err
		}
		h.Write([]byte(p))
		h.Write([]byte{0})
		h.Write(sum)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

var codeExts = map[string]bool{
	".sh": true, ".bash": true, ".zsh": true, ".py": true, ".js": true, ".mjs": true,
	".rb": true, ".pl": true, ".php": true, ".lua": true, ".ts": true,
}

// looksLikeCode : fichier exécutable, avec un shebang, ou d'extension de script.
func looksLikeCode(path string, info os.FileInfo) bool {
	if info.Mode().Perm()&0o111 != 0 || codeExts[strings.ToLower(filepath.Ext(path))] {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return true // dans le doute, on empreinte
	}
	defer f.Close()
	var b [2]byte
	n, _ := io.ReadFull(f, b[:])
	return n == 2 && b[0] == '#' && b[1] == '!'
}

func hashFile(path string) ([]byte, error) {
	f, err := openRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, fingerprintMaxHashBytes+1))
	if err != nil {
		return nil, err
	}
	if n > fingerprintMaxHashBytes {
		return nil, &os.PathError{Op: "hash", Path: path, Err: syscall.EFBIG}
	}
	return h.Sum(nil), nil
}

// systemOwned : fichier appartenant à root et non inscriptible par le groupe
// ni les autres — hors de portée du compte sandbox, inutile à empreinter.
func systemOwned(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == 0 && info.Mode().Perm()&0o022 == 0
}

// candidatePaths résout un mot en chemins candidats (le premier fichier
// existant parmi les bases données est retenu par visit).
func candidatePaths(tok, home string, bases ...string) []string {
	if tok == "" || strings.ContainsAny(tok, "$`*?[{") && !strings.HasPrefix(tok, "$HOME/") && !strings.HasPrefix(tok, "${HOME}/") {
		return nil
	}
	switch {
	case tok == "~" || strings.HasPrefix(tok, "~/"):
		tok = filepath.Join(home, strings.TrimPrefix(tok, "~"))
	case strings.HasPrefix(tok, "$HOME/"):
		tok = filepath.Join(home, strings.TrimPrefix(tok, "$HOME"))
	case strings.HasPrefix(tok, "${HOME}/"):
		tok = filepath.Join(home, strings.TrimPrefix(tok, "${HOME}"))
	}
	if strings.ContainsAny(tok, "$`") {
		return nil
	}
	if filepath.IsAbs(tok) {
		return []string{tok}
	}
	var out []string
	for _, b := range bases {
		if b != "" {
			out = append(out, filepath.Join(b, tok))
		}
	}
	return out
}

// gitStateFiles : config du dépôt contenant workDir et hooks actifs — un
// hook ou un core.sshCommand/fsmonitor y exécute du code à chaque commande git.
func gitStateFiles(workDir string) []string {
	dir := workDir
	for i := 0; i < 64 && dir != "" && dir != "/" && dir != "."; i++ {
		gitDir := filepath.Join(dir, ".git")
		if fi, err := os.Stat(gitDir); err == nil && fi.IsDir() {
			out := []string{filepath.Join(gitDir, "config")}
			entries, _ := os.ReadDir(filepath.Join(gitDir, "hooks"))
			for _, e := range entries {
				if !strings.HasSuffix(e.Name(), ".sample") {
					out = append(out, filepath.Join(gitDir, "hooks", e.Name()))
				}
			}
			return out
		}
		dir = filepath.Dir(dir)
	}
	return nil
}

// shellWords découpe grossièrement un texte shell en mots : séparateurs =
// espaces et opérateurs (; | & < > ( ) = ,), guillemets retirés. Volontairement
// approximatif : sert à repérer des chemins, pas à interpréter le shell.
func shellWords(s string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range s {
		switch r {
		case ' ', '\t', '\n', '\r', ';', '|', '&', '<', '>', '(', ')', '=', ',', '"', '\'', '`':
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return out
}
