package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// EditJSONTool modifie un fichier JSON existant par chemin (JSON Pointer,
// RFC 6901) : set / append / merge / delete. Permet de construire un gros
// fichier JSON en plusieurs petits appels (squelette via write_json, puis
// ajouts successifs) au lieu d'un seul tool_call géant qui dépasse la limite
// de tokens de sortie du modèle. Le fichier reste toujours du JSON valide.
type EditJSONTool struct {
	Perms     *DirPermissions
	MaxBytes  int
	Sandboxed bool
	// MaxValueBytes plafonne la taille de "value" par appel (défaut 4 Ko) :
	// force le modèle à découper un gros JSON en plusieurs petits appels.
	MaxValueBytes int
}

func (t *EditJSONTool) Name() string { return "edit_json" }

func (t *EditJSONTool) Description() string {
	return "Crée ou modifie un fichier JSON par chemin, sans le réécrire en entier — à utiliser pour construire un gros JSON en plusieurs petits appels (crée-le avec op \"set\", pointer \"\" et value {} ou [] ; puis ajoute le contenu morceau par morceau) plutôt que d'envoyer tout le fichier d'un coup. Si le fichier n'existe pas, seul \"set\" à la racine (pointer \"\") est accepté et le crée (répertoires parents compris). \"pointer\" est un JSON Pointer (\"\" = racine, \"/users\", \"/users/0/name\", \"/items/-\" = fin du tableau ; échappe \"~\" en \"~0\" et \"/\" en \"~1\"). Opérations : \"set\" (remplace/crée la valeur ; crée les objets intermédiaires manquants), \"append\" (ajoute \"value\" à la fin du tableau ciblé ; si \"value\" est un tableau avec \"extend\": true, ajoute chacun de ses éléments), \"merge\" (fusionne les clés de l'objet \"value\" dans l'objet ciblé), \"delete\" (supprime la clé ou l'élément)."
}

func (t *EditJSONTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string", "description": "Chemin ABSOLU du fichier .json (créé par un set à la racine s'il n'existe pas)."},
			"op": {"type": "string", "enum": ["set", "append", "merge", "delete"], "description": "Opération à appliquer."},
			"pointer": {"type": "string", "description": "JSON Pointer de la cible (\"\" = racine, \"/a/b\", \"/liste/0\", \"/liste/-\" = fin de tableau)."},
			"value": {"description": "Valeur JSON (passée telle quelle, pas en chaîne) pour set/append/merge. Inutile pour delete."},
			"extend": {"type": "boolean", "description": "Avec append : si value est un tableau, ajoute ses éléments un par un au lieu de l'ajouter comme un seul élément."}
		},
		"required": ["path", "op", "pointer"],
		"additionalProperties": false
	}`)
}

type editJSONArgs struct {
	Path    string          `json:"path"`
	Op      string          `json:"op"`
	Pointer string          `json:"pointer"`
	Value   json.RawMessage `json:"value"`
	Extend  bool            `json:"extend"`
}

func (t *EditJSONTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var args editJSONArgs
	if err := decodeArgs(argsJSON, &args); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return "", fmt.Errorf("arguments tronqués (%d octets reçus) : ta réponse a probablement atteint la limite de sortie en plein milieu de l'appel. Rien n'a été écrit. Réessaie avec un morceau BEAUCOUP plus petit dans \"value\" (quelques dizaines d'éléments au plus) et enchaîne plusieurs appels op \"append\"/\"merge\"", len(argsJSON))
		}
		return "", err
	}
	if args.Path == "" {
		return "", fmt.Errorf(`paramètre "path" requis`)
	}
	args.Path = cleanModelPath(args.Path)
	if err := requireAbsolutePath("path", args.Path); err != nil {
		return "", err
	}
	switch args.Op {
	case "set", "append", "merge", "delete":
	default:
		return "", fmt.Errorf(`"op" doit valoir "set", "append", "merge" ou "delete"`)
	}
	toks, err := parseJSONPointer(args.Pointer)
	if err != nil {
		return "", err
	}
	var value any
	if args.Op != "delete" {
		if len(bytes.TrimSpace(args.Value)) == 0 {
			return "", fmt.Errorf(`paramètre "value" requis pour "%s"`, args.Op)
		}
		maxVal := t.MaxValueBytes
		if maxVal <= 0 {
			maxVal = 4 << 10
		}
		if len(args.Value) > maxVal {
			return "", fmt.Errorf("\"value\" trop volumineux (%d octets, max %d par appel) : découpe-le en plusieurs appels (op \"append\" avec \"extend\" pour un tableau, op \"merge\" pour un objet, ou op \"set\" sur des sous-chemins différents). Rien n'a été écrit", len(args.Value), maxVal)
		}
		if value, err = decodeJSONValue(args.Value); err != nil {
			return "", fmt.Errorf(`paramètre "value" : JSON invalide : %w`, err)
		}
		if s, ok := value.(string); ok && args.Op != "set" {
			return "", fmt.Errorf(`"value" est une chaîne (%q) : passe directement l'objet/tableau JSON, pas du JSON encodé dans une chaîne`, truncateForError(s))
		}
	}

	resolved, err := t.Perms.CheckFileWrite(args.Path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	creating := false
	if err != nil {
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("lecture de %q: %w", args.Path, err)
		}
		if args.Op != "set" || len(toks) != 0 {
			return "", fmt.Errorf("%q n'existe pas : crée-le d'abord avec op \"set\", pointer \"\" et value {} (ou [])", args.Path)
		}
		creating = true
	} else if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%q n'est pas un fichier ordinaire", args.Path)
	}
	maxBytes := t.MaxBytes
	if maxBytes <= 0 {
		maxBytes = 8 << 20
	}
	if !creating && info.Size() > int64(maxBytes) {
		return "", fmt.Errorf("%q est trop volumineux pour edit_json (%d octets, max %d)", args.Path, info.Size(), maxBytes)
	}
	if err := syncBeforeWrite(t.Sandboxed, resolved, "edit_json"); err != nil {
		return "", err
	}
	var doc any
	if !creating {
		if err := checkExistingFile(resolved, false); err != nil {
			return "", err
		}
		raw, err := readRegularFile(resolved, int64(maxBytes))
		if err != nil {
			return "", fmt.Errorf("lecture de %q: %w", args.Path, err)
		}
		doc, err = decodeJSONValue(raw)
		if err != nil {
			return "", fmt.Errorf("%q n'est pas du JSON valide (%v) : corrige-le avec edit_file", args.Path, err)
		}
	}

	doc, msg, err := applyJSONOp(doc, toks, args.Op, value, args.Extend)
	if err != nil {
		return "", err
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return "", fmt.Errorf("sérialisation: %w", err)
	}
	if err := writeAndSync(t.Sandboxed, resolved, buf.Bytes(), "edit_json"); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s dans %q (fichier : %d octets)", msg, args.Path, buf.Len()), nil
}

func decodeJSONValue(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber() // préserve les nombres tels quels (pas de float64)
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("données après la valeur JSON")
	}
	return v, nil
}

func truncateForError(s string) string {
	if len(s) > 40 {
		return s[:40] + "…"
	}
	return s
}

func parseJSONPointer(p string) ([]string, error) {
	if p == "" {
		return nil, nil
	}
	if !strings.HasPrefix(p, "/") {
		return nil, fmt.Errorf(`"pointer" doit être "" (racine) ou commencer par "/" (ex. "/users/0/name")`)
	}
	toks := strings.Split(p[1:], "/")
	for i, tk := range toks {
		tk = strings.ReplaceAll(tk, "~1", "/")
		toks[i] = strings.ReplaceAll(tk, "~0", "~")
	}
	return toks, nil
}

func arrayIndex(tok string, n int, allowEnd bool) (int, error) {
	if tok == "-" && allowEnd {
		return n, nil
	}
	i, err := strconv.Atoi(tok)
	if err != nil || i < 0 {
		return 0, fmt.Errorf("indice de tableau invalide %q", tok)
	}
	if i > n || (i == n && !allowEnd) {
		return 0, fmt.Errorf("indice %d hors du tableau (longueur %d)", i, n)
	}
	return i, nil
}

// applyJSONOp applique op sur doc au chemin toks et retourne le nouveau doc.
func applyJSONOp(doc any, toks []string, op string, value any, extend bool) (any, string, error) {
	if len(toks) == 0 {
		switch op {
		case "set":
			return value, "racine remplacée", nil
		case "delete":
			return nil, "", fmt.Errorf("impossible de supprimer la racine")
		default:
			return applyLeaf(doc, op, value, extend, "racine")
		}
	}
	var msg string
	var rec func(node any, i int) (any, error)
	rec = func(node any, i int) (any, error) {
		tok := toks[i]
		last := i == len(toks)-1
		where := "/" + strings.Join(toks[:i+1], "/")
		switch n := node.(type) {
		case map[string]any:
			child, exists := n[tok]
			if last {
				switch op {
				case "set":
					n[tok] = value
					msg = fmt.Sprintf("%q défini", where)
				case "delete":
					if !exists {
						return nil, fmt.Errorf("%s : clé introuvable", where)
					}
					delete(n, tok)
					msg = fmt.Sprintf("%q supprimé", where)
				default:
					if !exists {
						return nil, fmt.Errorf("%s : cible introuvable (crée-la d'abord avec op \"set\")", where)
					}
					nc, m, err := applyLeaf(child, op, value, extend, where)
					if err != nil {
						return nil, err
					}
					n[tok], msg = nc, m
				}
				return n, nil
			}
			if !exists {
				if op != "set" {
					return nil, fmt.Errorf("%s : chemin introuvable", where)
				}
				child = map[string]any{}
			}
			nc, err := rec(child, i+1)
			if err != nil {
				return nil, err
			}
			n[tok] = nc
			return n, nil
		case []any:
			idx, err := arrayIndex(tok, len(n), last && (op == "set"))
			if err != nil {
				return nil, fmt.Errorf("%s : %w", where, err)
			}
			if last {
				switch op {
				case "set":
					if idx == len(n) {
						n = append(n, value)
					} else {
						n[idx] = value
					}
					msg = fmt.Sprintf("%q défini", where)
				case "delete":
					n = append(n[:idx], n[idx+1:]...)
					msg = fmt.Sprintf("%q supprimé", where)
				default:
					nc, m, err := applyLeaf(n[idx], op, value, extend, where)
					if err != nil {
						return nil, err
					}
					n[idx], msg = nc, m
				}
				return n, nil
			}
			nc, err := rec(n[idx], i+1)
			if err != nil {
				return nil, err
			}
			n[idx] = nc
			return n, nil
		default:
			return nil, fmt.Errorf("%s : le parent n'est ni un objet ni un tableau", where)
		}
	}
	out, err := rec(doc, 0)
	if err != nil {
		return nil, "", err
	}
	return out, msg, nil
}

func applyLeaf(target any, op string, value any, extend bool, where string) (any, string, error) {
	switch op {
	case "append":
		arr, ok := target.([]any)
		if !ok {
			return nil, "", fmt.Errorf("%s n'est pas un tableau : append impossible", where)
		}
		if extend {
			add, ok := value.([]any)
			if !ok {
				return nil, "", fmt.Errorf(`"extend" demande une "value" de type tableau`)
			}
			return append(arr, add...), fmt.Sprintf("%d élément(s) ajouté(s) à %s", len(add), where), nil
		}
		return append(arr, value), fmt.Sprintf("1 élément ajouté à %s", where), nil
	case "merge":
		obj, ok := target.(map[string]any)
		if !ok {
			return nil, "", fmt.Errorf("%s n'est pas un objet : merge impossible", where)
		}
		add, ok := value.(map[string]any)
		if !ok {
			return nil, "", fmt.Errorf(`merge demande une "value" de type objet`)
		}
		for k, v := range add {
			obj[k] = v
		}
		return obj, fmt.Sprintf("%d clé(s) fusionnée(s) dans %s", len(add), where), nil
	}
	return nil, "", fmt.Errorf("opération %q invalide ici", op)
}
