package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Registre des ACL de traversée posées par ce harnais (voir
// ensureGroupTraverse). Pour qu'un répertoire accordé soit atteignable, User
// doit pouvoir traverser chaque ancêtre — dont le home de l'utilisateur, en
// 0700 : poser l'ACL « g:llm:x » dessus ouvre la porte du home à User tant
// qu'elle y reste. On ne la laisse donc pas traîner : elle est retirée à la
// sortie (ReleaseTraversal) et, si le processus est mort sans le faire,
// au démarrage suivant (ReleaseTraversal aussi, voir main). Seules les ACL
// que NOUS avons ajoutées sont retirées, jamais une ACL préexistante.
//
// Le fichier d'état est dans le cache de l'utilisateur réel (0600) : il est
// lisible/écrivable par lui seul, jamais par User.
var (
	traverseMu    sync.Mutex
	traverseAdded = map[string]bool{}
)

// traverseStatePath : fichier d'état des ACL ajoutées (surchargeable en test).
var traverseStatePath = func() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, "bot", "traverse-acls.json")
}

func loadTraverseState() []string {
	p := traverseStatePath()
	if p == "" {
		return nil
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var paths []string
	_ = json.Unmarshal(data, &paths)
	return paths
}

func saveTraverseState(paths []string) error {
	p := traverseStatePath()
	if p == "" {
		return nil
	}
	if len(paths) == 0 {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	sort.Strings(paths)
	data, err := json.Marshal(paths)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// recordTraversal mémorise que l'ACL de traversée de path a été ajoutée par
// nous (persisté tout de suite : un crash ne doit pas l'oublier).
func recordTraversal(path string) {
	traverseMu.Lock()
	defer traverseMu.Unlock()
	if traverseAdded[path] {
		return
	}
	traverseAdded[path] = true
	all := map[string]bool{path: true}
	for _, p := range loadTraverseState() {
		all[p] = true
	}
	paths := make([]string, 0, len(all))
	for p := range all {
		paths = append(paths, p)
	}
	if err := saveTraverseState(paths); err != nil {
		log.Printf("sandbox: état des ACL de traversée non enregistré (%v) : elles seront retirées à la sortie mais pas après un crash", err)
	}
}

// ReleaseTraversal retire toutes les ACL de traversée ajoutées par ce
// harnais (par ce processus, ou par un précédent resté sans nettoyage). À
// appeler à la sortie et au démarrage. Un répertoire accordé redevient
// inaccessible à User pour sa traversée jusqu'au prochain GrantDirectory —
// que run_shell et write_file rejouent d'eux-mêmes avant chaque usage. Pas
// d'effet (nil) s'il n'y a rien à retirer.
func ReleaseTraversal() error {
	traverseMu.Lock()
	defer traverseMu.Unlock()
	set := map[string]bool{}
	for p := range traverseAdded {
		set[p] = true
	}
	for _, p := range loadTraverseState() {
		set[p] = true
	}
	var errs []error
	var failed []string
	for p := range set {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			continue // dossier disparu : rien à retirer
		}
		if err := removeGroupTraverse(p); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p, err))
			failed = append(failed, p)
		}
	}
	traverseAdded = map[string]bool{}
	if err := saveTraverseState(failed); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Fichiers/dossiers de $HOME qui contiennent typiquement des secrets : si un
// « autre » peut les lire, User (qui traverse le home) le peut aussi.
var sensitiveHomeDirs = []string{".ssh", ".gnupg", ".aws", ".kube", ".docker", ".azure", ".password-store", ".config/gcloud", ".config/gh", ".config/glab-cli", ".mozilla", ".config/google-chrome", ".config/chromium", ".local/share/keyrings"}

func sensitiveFileName(name string) bool {
	n := strings.ToLower(name)
	switch n {
	case ".netrc", ".git-credentials", ".npmrc", ".pgpass", ".bash_history", ".zsh_history", ".python_history", ".psql_history", ".mysql_history", ".pypirc", ".gem/credentials", "credentials", "credentials.json":
		return true
	}
	if strings.HasPrefix(n, ".env") || strings.HasPrefix(n, "id_") && !strings.HasSuffix(n, ".pub") {
		return true
	}
	for _, s := range []string{"token", "secret", "password", "passwd", "apikey", "api_key"} {
		if strings.Contains(n, s) {
			return true
		}
	}
	return strings.HasSuffix(n, ".pem") || strings.HasSuffix(n, ".key") || strings.HasSuffix(n, ".p12")
}

// ExposedHomeSecrets liste (au plus max) les éléments sensibles de home
// accessibles à « autres » — donc à User dès que le home est traversable :
// fichiers sensibles du premier niveau lisibles par tous, et dossiers/
// fichiers des emplacements sensibles connus (.ssh, .aws, ...) que « autres »
// peut atteindre. Les fichiers en 0600 et les dossiers en 0700 ne sont jamais
// listés. Heuristique par noms : un avertissement, pas une garantie.
func ExposedHomeSecrets(home string, max int) []string {
	var out []string
	add := func(p string) bool {
		out = append(out, p)
		return len(out) >= max
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if sensitiveFileName(e.Name()) && info.Mode().Perm()&0o004 != 0 {
			if add(filepath.Join(home, e.Name())) {
				return out
			}
		}
	}
	for _, rel := range sensitiveHomeDirs {
		dir := filepath.Join(home, rel)
		// Atteignable par « autres » seulement si chaque dossier du chemin
		// (sous home) a le bit x pour eux.
		reachable := true
		cur := home
		for _, part := range strings.Split(rel, "/") {
			cur = filepath.Join(cur, part)
			fi, err := os.Stat(cur)
			if err != nil || !fi.IsDir() || fi.Mode().Perm()&0o001 == 0 {
				reachable = false
				break
			}
		}
		if !reachable {
			continue
		}
		fi, _ := os.Stat(dir)
		if fi.Mode().Perm()&0o004 != 0 { // listable : tout son contenu est découvrable
			if add(dir) {
				return out
			}
			continue
		}
		// Non listable mais traversable : seuls les fichiers lisibles par
		// tous dont on connaît le nom restent atteignables.
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			if info, err := f.Info(); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o004 != 0 {
				if add(filepath.Join(dir, f.Name())) {
					return out
				}
			}
		}
	}
	return out
}

var warnedHome sync.Once

// warnHomeExposure : à la première traversée du home de l'utilisateur
// accordée à User, signale (journal) les secrets lisibles par « autres »,
// désormais atteignables par User.
func warnHomeExposure(path string) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" || filepath.Clean(path) != filepath.Clean(home) {
		return
	}
	warnedHome.Do(func() {
		exposed := ExposedHomeSecrets(home, 10)
		if len(exposed) == 0 {
			return
		}
		var cmds []string
		for _, p := range exposed {
			cmds = append(cmds, restrictCommand(p))
		}
		log.Printf("sandbox: ATTENTION — le compte %q peut traverser %s ; ces éléments sensibles y sont lisibles par « autres » et donc par lui. Pour les fermer, exécuter :\n  %s", User, home, strings.Join(cmds, "\n  "))
	})
}

// restrictCommand retourne la commande shell qui retire l'accès « groupe » et
// « autres » à p (récursivement pour un dossier).
func restrictCommand(p string) string {
	q := "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
	if fi, err := os.Stat(p); err == nil && fi.IsDir() {
		return "chmod -R go-rwx " + q
	}
	return "chmod go-rwx " + q
}
