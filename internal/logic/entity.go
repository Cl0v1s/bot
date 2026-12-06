package logic

import (
	"fmt"
	"strings"
)

// Entités. Dans status(Entité, État), l'entité est soit un atome simple (un
// nom : porte, cle, user_confirmation), soit un NOEUD TYPÉ type(Nom). Le seul
// noeud de base pour l'instant est file(Chemin) : un chemin du système de
// fichiers (absolu, « ~ » accepté). Le type dit à quelle extension l'entité
// s'adresse : le provider fichiers ne répond qu'à file(...), jamais à un
// atome qui ressemble à un chemin.
//
// En Go (arguments des outils, Cond.ID...), une entité s'écrit sous forme
// canonique : « nom » ou « type:nom », par exemple « file:/home/me/Documents ».
var entityTypes = map[string]bool{"file": true}

type entity struct {
	typ  string // "" pour un atome simple
	name string // nom, ou chemin absolu pour file
}

// parseEntity analyse et normalise une entité.
func parseEntity(s string) (entity, error) {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, ":"); i > 0 {
		if t := strings.ToLower(strings.TrimSpace(s[:i])); entityTypes[t] {
			rest := s[i+1:]
			switch t {
			case "file":
				p, ok := normPath(rest)
				if !ok {
					return entity{}, fmt.Errorf("file path must be absolute (or start with ~/): %q", strings.TrimSpace(rest))
				}
				return entity{t, p}, nil
			}
		}
	}
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "~/") || s == "~" {
		return entity{}, fmt.Errorf("%q looks like a filesystem path: write it as \"file:%s\" (a bare name is a plain atom, never measured on the disk)", s, s)
	}
	n := Norm(s)
	if err := validName(n); err != nil {
		return entity{}, err
	}
	return entity{"", n}, nil
}

// canon : forme canonique « nom » ou « type:nom ».
func (en entity) canon() string {
	if en.typ == "" {
		return en.name
	}
	return en.typ + ":" + en.name
}

// tmpl : fragment de terme Prolog avec un « ? » pour le nom.
func (en entity) tmpl() string {
	if en.typ == "" {
		return "?"
	}
	return en.typ + "(?)"
}

// display : « file(/chemin) » ou « nom » (pour l'affichage).
func (en entity) display() string {
	if en.typ == "" {
		return en.name
	}
	return en.typ + "(" + en.name + ")"
}

// entityFrom reconstruit une entité depuis (type, nom) lus dans Prolog.
func entityFrom(typ, name string) entity { return entity{typ, name} }

// NormEntity retourne la forme canonique d'une entité, ou une erreur
// explicite (chemin non absolu, nom vide...).
func NormEntity(s string) (string, error) {
	en, err := parseEntity(s)
	if err != nil {
		return "", err
	}
	return en.canon(), nil
}

// quoteEntity : terme Prolog (texte, pour l'affichage) de l'entité.
func quoteEntity(en entity) string {
	if en.typ == "" {
		return quote(en.name)
	}
	return en.typ + "(" + quote(en.name) + ")"
}
