package world

import (
	"os"
	"path/filepath"
	"strings"
)

// Canon normalise un chemin : retire guillemets et espaces de bord, nettoie,
// puis résout les liens symboliques du plus proche ancêtre existant (le
// chemin lui-même peut ne pas exister encore) : /home et /var/home, ici,
// désignent le même endroit.
func Canon(p string) string {
	p = strings.TrimSpace(p)
	if len(p) >= 2 {
		if q := p[0]; (q == '"' || q == '\'') && p[len(p)-1] == q {
			p = strings.TrimSpace(p[1 : len(p)-1])
		}
	}
	if p == "" || !filepath.IsAbs(p) {
		return p
	}
	p = filepath.Clean(p)
	existing, rest := p, ""
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return p
		}
		rest = filepath.Join(filepath.Base(existing), rest)
		existing = parent
	}
	real, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return p
	}
	return filepath.Join(real, rest)
}

func isPath(s string) bool {
	return strings.HasPrefix(s, "/") && len(s) < maxPathLen && !strings.ContainsAny(s, "\n\r")
}

// Linked indique si deux valeurs d'arguments sont liées : égales, ou deux
// chemins dont l'un contient l'autre.
func Linked(a, b string) bool {
	if a == b {
		return true
	}
	if !isPath(a) || !isPath(b) {
		return false
	}
	return under(a, b) || under(b, a)
}

// under : p est d ou en dépend.
func under(p, d string) bool {
	return strings.HasPrefix(p, strings.TrimRight(d, "/")+"/")
}
