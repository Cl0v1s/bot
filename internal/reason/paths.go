package reason

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Nature d'un chemin cité par la demande. Le plan en dépend : lire un fichier,
// lister ou fouiller un dossier, chercher ce qui n'existe pas, modifier plutôt
// que recréer ce qui existe déjà. Le raisonnement lui-même est dans les
// données (kb/paths.edn, règles de rules.edn, arbre de tree.edn) ; ce fichier
// ne fait que l'observation, que Datalog ne peut pas faire.
const (
	kindFile    = "file"    // fichier existant
	kindDir     = "dir"     // dossier existant
	kindMissing = "missing" // n'existe pas
	kindUnknown = "unknown" // non vérifiable : chemin relatif, accès refusé...
)

var kindLabels = map[string]string{
	kindFile:    "existing file",
	kindDir:     "directory",
	kindMissing: "does not exist",
	kindUnknown: "nature not verified",
}

// osPathKind observe le chemin : existence et type seulement (os.Stat), jamais
// le contenu. Un chemin relatif ou ~ n'est pas vérifié (relatif à quoi ?).
func osPathKind(p string) string {
	if !filepath.IsAbs(p) {
		return kindUnknown
	}
	fi, err := os.Stat(p)
	switch {
	case err == nil && fi.IsDir():
		return kindDir
	case err == nil:
		return kindFile
	case errors.Is(err, fs.ErrNotExist):
		return kindMissing
	}
	return kindUnknown
}

// pathKinds donne la nature de chaque chemin (stat remplaçable pour les tests).
func (e *Engine) pathKinds(paths []string) map[string]string {
	if len(paths) == 0 {
		return nil
	}
	stat := e.Stat
	if stat == nil {
		stat = osPathKind
	}
	out := map[string]string{}
	for _, p := range paths {
		out[p] = stat(p)
	}
	return out
}

// derivedSlots : rubriques d'arguments déduites de la nature des chemins (voir
// :tool/arg dans kb/capabilities.edn).
var derivedSlots = []string{"files", "dirs", "targets", "access-dirs"}

// deriveSlots ajoute à args les rubriques tirées des chemins : files (fichiers
// existants ou non vérifiés), dirs (dossiers), targets (fichiers existants ou à
// créer) et access-dirs (dossiers à autoriser : les dossiers cités, et le
// dossier parent de chaque fichier). L'ordre de citation est conservé.
func deriveSlots(args map[string][]string, kinds map[string]string) {
	add := func(slot, v string) {
		for _, x := range args[slot] {
			if x == v {
				return
			}
		}
		if len(args[slot]) < maxArgValues {
			args[slot] = append(args[slot], v)
		}
	}
	for _, p := range args["paths"] {
		switch kinds[p] {
		case kindDir:
			add("dirs", p)
			add("access-dirs", p)
		case kindMissing:
			add("targets", p)
			add("access-dirs", filepath.Dir(p))
		default: // file, unknown
			add("files", p)
			add("targets", p)
			add("access-dirs", filepath.Dir(p))
		}
	}
}

// sortedPaths : les chemins d'une table de natures, triés.
func sortedPaths(kinds map[string]string) []string {
	out := make([]string, 0, len(kinds))
	for p := range kinds {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// kindsSummary : « /a : dossier ; /b : n'existe pas », pour /plan.
func kindsSummary(kinds map[string]string) string {
	var parts []string
	for _, p := range sortedPaths(kinds) {
		parts = append(parts, quoteArg(p)+" : "+kindLabels[kinds[p]])
	}
	return orNone(strings.Join(parts, " ; "))
}

// pathTraits : les traits que paths.edn dérive (pour valider l'arbre).
func pathTraits() map[string]bool {
	out := map[string]bool{}
	ents, err := parseEntities(kbText("paths.edn"))
	if err != nil {
		panic("kb/paths.edn : " + err.Error())
	}
	for _, e := range ents {
		for _, a := range e.attrs {
			if a.attr == ":pk/trait" {
				out[a.val.(string)] = true
			}
		}
	}
	return out
}
