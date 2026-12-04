package tools

import (
	"context"
	"encoding/json"
	"fmt"
)

// RequestDirectoryAccessTool est l'unique moyen pour le modèle d'obtenir
// l'accès à un répertoire pour read_file/edit_file : par défaut ces deux
// tools n'ont accès à rien, et RequestAccess (verrou appliqué dans le code,
// pas seulement demandé dans le prompt) refuse tout chemin non couvert par
// un répertoire déjà autorisé.
type RequestDirectoryAccessTool struct {
	Perms *DirPermissions
}

func (t *RequestDirectoryAccessTool) Name() string { return "request_directory_access" }

func (t *RequestDirectoryAccessTool) Description() string {
	return "Ask the user for permission to access (read/write) a local directory. Mandatory before any read_file/edit_file on a directory that is not yet authorized: those tools fail otherwise. On an already authorized directory, it reapplies the read/write permissions to all its content without asking for confirmation again: call it again if a file in that directory is denied even though the directory is authorized."
}

func (t *RequestDirectoryAccessTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"directory": {"type": "string", "description": "ABSOLUTE path of the directory to request access for. A relative path is rejected."},
			"reason": {"type": "string", "description": "Brief explanation, shown to the user, of the reason for this request."}
		},
		"required": ["directory"],
		"additionalProperties": false
	}`)
}

type requestDirArgs struct {
	Directory string `json:"directory"`
	Reason    string `json:"reason"`
}

func (t *RequestDirectoryAccessTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var args requestDirArgs
	if err := decodeArgs(argsJSON, &args); err != nil {
		return "", err
	}
	if args.Directory == "" {
		return "", fmt.Errorf(`parameter "directory" required`)
	}
	args.Directory = cleanModelPath(args.Directory)
	if err := requireAbsolutePath("directory", args.Directory); err != nil {
		return "", err
	}

	granted, err := t.Perms.RequestAccess(ctx, args.Directory, args.Reason)
	if err != nil {
		return "", err
	}
	if granted {
		return fmt.Sprintf("access granted to directory %q for the rest of the session.", args.Directory), nil
	}
	if !t.Perms.Interactive() {
		return fmt.Sprintf(
			"access denied to directory %q: no user available to answer in automatic mode. Only directories preconfigured by the administrator are accessible here.",
			args.Directory,
		), nil
	}
	return fmt.Sprintf("access to directory %q denied by the user.", args.Directory), nil
}
