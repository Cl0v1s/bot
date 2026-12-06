package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
)

// ListDirTool liste les entrées d'un répertoire local (comme `ls`), sans
// jamais lire le contenu d'un fichier ni en modifier quoi que ce soit.
//
// Volontairement PAS soumis à DirPermissions (contrairement à read_file/
// write_file/run_shell) ni exécuté sous le compte sandbox restreint : lister
// des NOMS d'entrées n'expose aucun contenu et ne permet aucune écriture, un
// risque jugé assez faible pour ne nécessiter ni confirmation humaine ni
// isolation — à la différence de lire le contenu d'un fichier ou d'exécuter
// une commande. Sert notamment à explorer une arborescence avant de savoir
// quel répertoire précis demander via request_directory_access.
type ListDirTool struct {
	MaxEntries int // nombre max d'entrées retournées par appel (défaut 500)
}

func (t *ListDirTool) Name() string { return "list_dir" }

func (t *ListDirTool) Description() string {
	return "Lists the files and subdirectories of a local directory (like `ls`), without reading their contents or modifying them. Unlike the other file tools, it works on any directory readable by the process, with no prior permission or confirmation: useful to explore a tree before requesting access to a specific directory (request_directory_access) to read or write it. Do NOT use it to find a file or symbol whose location you do not know (no cascading list_dir through subdirectories): use search_files, which searches by name and by content, recursively, in a single call."
}

func (t *ListDirTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string", "description": "ABSOLUTE path of the directory to list. A relative path is rejected."}
		},
		"required": ["path"],
		"additionalProperties": false
	}`)
}

type listDirArgs struct {
	Path string `json:"path"`
}

func (t *ListDirTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var args listDirArgs
	if err := decodeArgs(argsJSON, &args); err != nil {
		return "", err
	}
	if args.Path == "" {
		return "", fmt.Errorf(`parameter "path" required`)
	}
	args.Path = cleanModelPath(args.Path)
	if err := requireAbsolutePath("path", args.Path); err != nil {
		return "", err
	}

	dir := args.Path

	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("reading %q: %w", dir, err)
	}
	if len(entries) == 0 {
		return "[empty directory]", nil
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	maxEntries := t.MaxEntries
	if maxEntries <= 0 {
		maxEntries = 500
	}
	total := len(entries)
	truncated := total > maxEntries
	if truncated {
		entries = entries[:maxEntries]
	}

	var b strings.Builder
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		b.WriteString(name)
		b.WriteString("\n")
	}
	if truncated {
		fmt.Fprintf(&b, "[... truncated: %d/%d entries shown ...]\n", maxEntries, total)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}
