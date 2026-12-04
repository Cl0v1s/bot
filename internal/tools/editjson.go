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
	return "Creates or modifies a JSON file by path, without rewriting it entirely — use it to build a large JSON in several small calls (create it with op \"set\", pointer \"\" and value {} or []; then add the content piece by piece) rather than sending the whole file at once. If the file does not exist, only \"set\" at the root (pointer \"\") is accepted and creates it (parent directories included). \"pointer\" is a JSON Pointer (\"\" = root, \"/users\", \"/users/0/name\", \"/items/-\" = end of array; escape \"~\" as \"~0\" and \"/\" as \"~1\"). Operations: \"set\" (replaces/creates the value; creates missing intermediate objects), \"append\" (adds \"value\" to the end of the targeted array; if \"value\" is an array with \"extend\": true, adds each of its elements), \"merge\" (merges the keys of the object \"value\" into the targeted object), \"delete\" (removes the key or element)."
}

func (t *EditJSONTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string", "description": "ABSOLUTE path of the .json file (created by a set at the root if it does not exist)."},
			"op": {"type": "string", "enum": ["set", "append", "merge", "delete"], "description": "Operation to apply."},
			"pointer": {"type": "string", "description": "JSON Pointer of the target (\"\" = root, \"/a/b\", \"/list/0\", \"/list/-\" = end of array)."},
			"value": {"description": "JSON value (passed as is, not as a string) for set/append/merge. Not needed for delete."},
			"extend": {"type": "boolean", "description": "With append: if value is an array, adds its elements one by one instead of adding it as a single element."}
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
			return "", fmt.Errorf("arguments truncated (%d bytes received): your response probably hit the output limit in the middle of the call. Nothing was written. Retry with a MUCH smaller chunk in \"value\" (a few dozen elements at most) and chain several op \"append\"/\"merge\" calls", len(argsJSON))
		}
		return "", err
	}
	if args.Path == "" {
		return "", fmt.Errorf(`parameter "path" required`)
	}
	args.Path = cleanModelPath(args.Path)
	if err := requireAbsolutePath("path", args.Path); err != nil {
		return "", err
	}
	switch args.Op {
	case "set", "append", "merge", "delete":
	default:
		return "", fmt.Errorf(`"op" must be "set", "append", "merge" or "delete"`)
	}
	toks, err := parseJSONPointer(args.Pointer)
	if err != nil {
		return "", err
	}
	var value any
	if args.Op != "delete" {
		if len(bytes.TrimSpace(args.Value)) == 0 {
			return "", fmt.Errorf(`parameter "value" required for "%s"`, args.Op)
		}
		maxVal := t.MaxValueBytes
		if maxVal <= 0 {
			maxVal = 4 << 10
		}
		if len(args.Value) > maxVal {
			return "", fmt.Errorf("\"value\" too large (%d bytes, max %d per call): split it into several calls (op \"append\" with \"extend\" for an array, op \"merge\" for an object, or op \"set\" on different subpaths). Nothing was written", len(args.Value), maxVal)
		}
		if value, err = decodeJSONValue(args.Value); err != nil {
			return "", fmt.Errorf(`parameter "value": invalid JSON: %w`, err)
		}
		if s, ok := value.(string); ok && args.Op != "set" {
			return "", fmt.Errorf(`"value" is a string (%q): pass the JSON object/array directly, not JSON encoded in a string`, truncateForError(s))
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
			return "", fmt.Errorf("reading %q: %w", args.Path, err)
		}
		if args.Op != "set" || len(toks) != 0 {
			return "", fmt.Errorf("%q does not exist: create it first with op \"set\", pointer \"\" and value {} (or [])", args.Path)
		}
		creating = true
	} else if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not a regular file", args.Path)
	}
	maxBytes := t.MaxBytes
	if maxBytes <= 0 {
		maxBytes = 8 << 20
	}
	if !creating && info.Size() > int64(maxBytes) {
		return "", fmt.Errorf("%q is too large for edit_json (%d bytes, max %d)", args.Path, info.Size(), maxBytes)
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
			return "", fmt.Errorf("reading %q: %w", args.Path, err)
		}
		doc, err = decodeJSONValue(raw)
		if err != nil {
			return "", fmt.Errorf("%q is not valid JSON (%v): fix it with edit_file", args.Path, err)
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
		return "", fmt.Errorf("serialization: %w", err)
	}
	if err := writeAndSync(t.Sandboxed, resolved, buf.Bytes(), "edit_json"); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s in %q (file: %d bytes)", msg, args.Path, buf.Len()), nil
}

func decodeJSONValue(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber() // préserve les nombres tels quels (pas de float64)
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("data after the JSON value")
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
		return nil, fmt.Errorf(`"pointer" must be "" (root) or start with "/" (e.g. "/users/0/name")`)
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
		return 0, fmt.Errorf("invalid array index %q", tok)
	}
	if i > n || (i == n && !allowEnd) {
		return 0, fmt.Errorf("index %d out of the array (length %d)", i, n)
	}
	return i, nil
}

// applyJSONOp applique op sur doc au chemin toks et retourne le nouveau doc.
func applyJSONOp(doc any, toks []string, op string, value any, extend bool) (any, string, error) {
	if len(toks) == 0 {
		switch op {
		case "set":
			return value, "root replaced", nil
		case "delete":
			return nil, "", fmt.Errorf("cannot delete the root")
		default:
			return applyLeaf(doc, op, value, extend, "root")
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
					msg = fmt.Sprintf("%q set", where)
				case "delete":
					if !exists {
						return nil, fmt.Errorf("%s: key not found", where)
					}
					delete(n, tok)
					msg = fmt.Sprintf("%q deleted", where)
				default:
					if !exists {
						return nil, fmt.Errorf("%s: target not found (create it first with op \"set\")", where)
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
					return nil, fmt.Errorf("%s: path not found", where)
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
					msg = fmt.Sprintf("%q set", where)
				case "delete":
					n = append(n[:idx], n[idx+1:]...)
					msg = fmt.Sprintf("%q deleted", where)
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
			return nil, fmt.Errorf("%s: the parent is neither an object nor an array", where)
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
			return nil, "", fmt.Errorf("%s is not an array: cannot append", where)
		}
		if extend {
			add, ok := value.([]any)
			if !ok {
				return nil, "", fmt.Errorf(`"extend" requires an array "value"`)
			}
			return append(arr, add...), fmt.Sprintf("%d element(s) added to %s", len(add), where), nil
		}
		return append(arr, value), fmt.Sprintf("1 element added to %s", where), nil
	case "merge":
		obj, ok := target.(map[string]any)
		if !ok {
			return nil, "", fmt.Errorf("%s is not an object: cannot merge", where)
		}
		add, ok := value.(map[string]any)
		if !ok {
			return nil, "", fmt.Errorf(`merge requires an object "value"`)
		}
		for k, v := range add {
			obj[k] = v
		}
		return obj, fmt.Sprintf("%d key(s) merged into %s", len(add), where), nil
	}
	return nil, "", fmt.Errorf("operation %q invalid here", op)
}
