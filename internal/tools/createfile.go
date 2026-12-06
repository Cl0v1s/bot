package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
)

// CreateFileTool crée un nouveau fichier texte local. Refuse d'écraser un
// fichier existant (voir EditFileTool pour le modifier). L'accès n'est
// autorisé que si le répertoire du fichier a été préautorisé ou accordé via
// RequestDirectoryAccessTool — voir DirPermissions.
type CreateFileTool struct {
	Perms    *DirPermissions
	MaxBytes int

	// Sandboxed : voir writesync.go (resynchronisation des droits avec le
	// compte sandbox avant et après l'écriture).
	Sandboxed bool
}

func (t *CreateFileTool) Name() string { return "create_file" }

func (t *CreateFileTool) Description() string {
	return "Creates a new local text file with the given content, in an already authorized directory (see request_directory_access). Creates parent directories if needed. Fails if the file already exists: to modify it, use edit_file (targeted replacement, or \"append\" to add at the end)."
}

func (t *CreateFileTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string", "description": "ABSOLUTE path of the file to create, in an already authorized directory. A relative path is rejected."},
			"content": {"type": "string", "description": "Complete text content of the new file."}
		},
		"required": ["path", "content"],
		"additionalProperties": false
	}`)
}

type createFileArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func (t *CreateFileTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var args createFileArgs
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

	maxBytes := t.MaxBytes
	if maxBytes <= 0 {
		maxBytes = 200000
	}
	if len(args.Content) > maxBytes {
		return "", fmt.Errorf("contenu trop volumineux (%d octets, max %d)", len(args.Content), maxBytes)
	}

	resolved, err := t.Perms.CheckFileWrite(args.Path)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(resolved); err == nil {
		return "", fmt.Errorf("%q already exists: create_file only creates new files (use edit_file to modify it)", args.Path)
	}

	if err := syncBeforeWrite(t.Sandboxed, resolved, "create_file"); err != nil {
		return "", err
	}
	if err := writeAndSync(t.Sandboxed, resolved, []byte(args.Content), "create_file"); err != nil {
		return "", err
	}
	return fmt.Sprintf("file %q created (%d bytes)", args.Path, len(args.Content)), nil
}
