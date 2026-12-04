package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// EditFileTool modifie un fichier texte local existant en remplaçant un
// passage exact par un autre, sans avoir à relire ni à renvoyer le fichier
// entier (contrairement à write_file) : bien plus économe en contexte pour
// un changement ponctuel. Mêmes permissions et même resynchronisation
// sandbox que les autres outils d'écriture — voir writesync.go.
type EditFileTool struct {
	Perms *DirPermissions
	// MaxBytes : taille maximale du fichier édité (défaut 2 Mo) — le fichier
	// est chargé en mémoire pour le remplacement.
	MaxBytes  int
	Sandboxed bool
}

func (t *EditFileTool) Name() string { return "edit_file" }

func (t *EditFileTool) Description() string {
	return "Modifies an existing text file by replacing an exact passage (\"old_string\") with another (\"new_string\"), without rereading or rewriting the rest of the file: context-efficient. " +
		"\"old_string\" must match the file's text EXACTLY (whitespace and indentation included) and be unique in the file: add a few lines of surrounding context if needed, or use \"replace_all\" to replace all occurrences. Do not assume the path or the text: check that the file exists (list_dir, or search_files if you do not know its exact location) and read the exact passage with read_file (\"search\") BEFORE calling this tool. To add text at the END of the file without rereading it (memory, log), use \"append\": true with \"new_string\" (\"old_string\" is then ignored)."
}

func (t *EditFileTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string", "description": "ABSOLUTE path of the existing file to modify, in an already authorized directory. A relative path is rejected."},
			"old_string": {"type": "string", "description": "Exact text to replace (whitespace, indentation and line breaks included). Must be unique in the file, except with \"replace_all\"."},
			"new_string": {"type": "string", "description": "Replacement text (may be empty to delete the passage)."},
			"append": {"type": "boolean", "description": "If true, appends \"new_string\" to the end of the existing file; \"old_string\" is ignored (default false)."},
			"replace_all": {"type": "boolean", "description": "Replaces all occurrences of \"old_string\" instead of requiring it to be unique (default false)."}
		},
		"required": ["path", "new_string"],
		"additionalProperties": false
	}`)
}

type editFileArgs struct {
	Path       string `json:"path"`
	OldString  string `json:"old_string"`
	NewString  string `json:"new_string"`
	ReplaceAll bool   `json:"replace_all"`
	Append     bool   `json:"append"`
}

func (t *EditFileTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var args editFileArgs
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
	if args.Append {
		if args.NewString == "" {
			return "", fmt.Errorf(`parameter "new_string" required and non-empty with "append"`)
		}
	} else if args.OldString == "" {
		return "", fmt.Errorf(`parameter "old_string" required and non-empty (or "append": true to add at the end of the file; create_file to create a file)`)
	} else if args.OldString == args.NewString {
		return "", fmt.Errorf(`"old_string" and "new_string" are identical: nothing to modify`)
	}

	resolved, err := t.Perms.CheckFileWrite(args.Path)
	if err != nil {
		return "", err
	}

	info, err := os.Stat(resolved)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("%q does not exist: edit_file only modifies an existing file (use create_file to create it)", args.Path)
		}
		return "", fmt.Errorf("reading %q: %w", args.Path, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%q is a directory, not a file", args.Path)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not a regular file (FIFO, device, socket...): edit_file refuses", args.Path)
	}
	maxBytes := t.MaxBytes
	if maxBytes <= 0 {
		maxBytes = 2 << 20
	}
	if info.Size() > int64(maxBytes) {
		return "", fmt.Errorf("%q is too large for edit_file (%d bytes, max %d)", args.Path, info.Size(), maxBytes)
	}

	if err := syncBeforeWrite(t.Sandboxed, resolved, "edit_file"); err != nil {
		return "", err
	}
	if err := checkExistingFile(resolved, false); err != nil {
		return "", err
	}

	data, err := readRegularFile(resolved, int64(maxBytes))
	if err != nil {
		return "", fmt.Errorf("reading %q: %w", args.Path, err)
	}
	if isLikelyBinaryContent(data) {
		return "", fmt.Errorf("%q appears to be a binary file: edit_file only modifies text", args.Path)
	}

	content := string(data)
	if args.Append {
		if err := writeAndSync(t.Sandboxed, resolved, append(data, args.NewString...), "edit_file"); err != nil {
			return "", err
		}
		return fmt.Sprintf("%d bytes appended to the end of %q", len(args.NewString), args.Path), nil
	}
	count := strings.Count(content, args.OldString)
	switch {
	case count == 0:
		return "", fmt.Errorf(`"old_string" not found in %q: the text must match exactly (whitespace and indentation included). Locate it with read_file ("search") before retrying`, args.Path)
	case count > 1 && !args.ReplaceAll:
		return "", fmt.Errorf(`"old_string" appears %d times in %q: add surrounding context to make it unique, or use "replace_all"`, count, args.Path)
	}

	n := 1
	if args.ReplaceAll {
		n = -1
	} else {
		count = 1
	}
	updated := strings.Replace(content, args.OldString, args.NewString, n)

	if err := writeAndSync(t.Sandboxed, resolved, []byte(updated), "edit_file"); err != nil {
		return "", err
	}
	return fmt.Sprintf("file %q modified (%d replacement(s))", args.Path, count), nil
}
