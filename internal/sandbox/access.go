package sandbox

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
)

// CanAccess teste directement, sous l'identité réelle de User (llm), si path
// lui est accessible au niveau OS — en lecture (write=false) ou en écriture
// (write=true) — plutôt que de se fier à un état mémorisé ailleurs (fichier
// JSON, etc.) qui pourrait avoir divergé de la réalité (répertoire recréé,
// permissions changées manuellement...). path doit exister : l'appelant est
// responsable de tester un ancêtre existant si ce n'est pas le cas (voir
// tools.DirPermissions).
//
// Un seul bit est testé (r ou w, jamais les deux, jamais x séparément) : ça
// suffit comme test de présence du octroi, puisque GrantDirectory pose
// toujours lecture+écriture+traversée ensemble sur un répertoire accordé —
// ce n'est pas une simulation complète de l'algorithme d'accès POSIX.
func CanAccess(path string, write bool) bool {
	flag := "-r"
	if write {
		flag = "-w"
	}
	return exec.Command("sudo", "-n", "-u", User, "--", "test", flag, path).Run() == nil
}

// BrokenTraversal diagnostique un octroi "cassé" : path appartient bien au
// groupe sandbox (donc a déjà été accordé par GrantDirectory) mais un de ses
// ancêtres n'est plus traversable par User (ex: un chmod sur le home a remis
// à zéro le mask d'une ACL, ou retiré le bit x du groupe). Retourne alors le
// premier ancêtre (depuis la racine) non traversable ; "" si path n'a pas été
// accordé (le refus est alors normal : request_directory_access suffit) ou si
// toute la chaîne est traversable (la cause est ailleurs).
func BrokenTraversal(path string) string {
	grp, err := user.LookupGroup(Group)
	if err != nil {
		return ""
	}
	gid, err := strconv.Atoi(grp.Gid)
	if err != nil {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Gid) != gid {
		return ""
	}
	var ancestors []string
	for d := filepath.Dir(path); ; d = filepath.Dir(d) {
		ancestors = append(ancestors, d)
		if d == filepath.Dir(d) {
			break
		}
	}
	for i := len(ancestors) - 1; i >= 0; i-- {
		if exec.Command("sudo", "-n", "-u", User, "--", "test", "-x", ancestors[i]).Run() != nil {
			return ancestors[i]
		}
	}
	return ""
}
