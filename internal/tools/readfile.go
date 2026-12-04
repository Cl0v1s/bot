package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ReadFileTool lit un fichier texte local. L'accès n'est autorisé que si le
// répertoire du fichier a été préautorisé ou accordé via
// RequestDirectoryAccessTool — voir DirPermissions.
type ReadFileTool struct {
	Perms *DirPermissions
	// MaxLines : nombre maximal de lignes renvoyées par appel (défaut 200,
	// voir "offset"/"length" pour lire un fichier par portions, ou "search"
	// pour n'en extraire que les passages pertinents plutôt que de tout lire).
	MaxLines int
	// MaxBytes : garde-fou supplémentaire sur la taille totale renvoyée
	// (défaut 40000), au cas où la fenêtre de MaxLines lignes contiendrait
	// quand même un volume de texte excessif (ex: quelques lignes très
	// longues, fichier minifié...). Coupe la fenêtre avant MaxLines si
	// cette limite est atteinte en premier.
	MaxBytes int
	// MaxSearchLines : nombre maximal de lignes lues du fichier pour une
	// recherche ("search", voir Call) avant d'abandonner — garde-fou contre
	// un fichier pathologiquement gros, indépendant de MaxLines/MaxBytes qui
	// bornent la SORTIE, pas la quantité lue en entrée pour trouver les
	// correspondances. Défaut 200000.
	MaxSearchLines int
}

func (t *ReadFileTool) Name() string { return "read_file" }

func (t *ReadFileTool) Description() string {
	return "Reads the content of a local text file, in an already authorized directory (see request_directory_access). To list the content of a directory (equivalent of `ls`), use the list_dir tool, not this one: called on a directory, it fails explicitly rather than listing nothing. " +
		"A line-count limit applies to each call: for a large file, use \"offset\" (number of the first line to read, 1 = start of file) and \"length\" (number of lines, capped by that limit) to read it in portions, resuming with the follow-up offset given at the end of the result until the file is fully read. " +
		"If you are looking for something specific rather than wanting to browse the whole file, prefer \"search\" (pattern — RE2/Go regular expression syntax, e.g. \"func\\\\s+ResolveProject\"): it returns only the matching lines with a few lines of context around them, much cheaper in context than a full read. \"search\" and \"offset\"/\"length\" are mutually exclusive."
}

func (t *ReadFileTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string", "description": "ABSOLUTE path of the file to read, in an already authorized directory. A relative path is rejected."},
			"offset": {"type": "integer", "minimum": 1, "description": "Number of the first line to read (1 = start of file, default 1). Resume at the follow-up offset given by the previous call to continue reading a large file. Incompatible with \"search\"."},
			"length": {"type": "integer", "minimum": 1, "description": "Maximum number of lines to read (default: the tool's internal limit, which also caps any larger value). Incompatible with \"search\"."},
			"search": {"type": "string", "description": "Search pattern (regular expression, RE2/Go syntax — e.g. \"TODO|FIXME\", case-insensitive via the \"(?i)\" prefix). When provided, returns only the matching lines (with surrounding context, see \"context\") instead of the whole file — prefer it to a full read whenever you are looking for something specific rather than wanting to browse everything. Incompatible with \"offset\"/\"length\"."},
			"context": {"type": "integer", "minimum": 0, "description": "With \"search\": number of context lines to include before/after each matching line (default 2). No effect without \"search\"."}
		},
		"required": ["path"],
		"additionalProperties": false
	}`)
}

type readFileArgs struct {
	Path    string `json:"path"`
	Offset  int    `json:"offset"`
	Length  int    `json:"length"`
	Search  string `json:"search"`
	Context int    `json:"context"`
}

func (t *ReadFileTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var args readFileArgs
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
	if args.Offset < 0 {
		return "", fmt.Errorf(`invalid parameter "offset": must be positive or zero`)
	}
	if args.Length < 0 {
		return "", fmt.Errorf(`invalid parameter "length": must be positive`)
	}
	if args.Context < 0 {
		return "", fmt.Errorf(`invalid parameter "context": must be positive or zero`)
	}
	if args.Search != "" && (args.Offset > 0 || args.Length > 0) {
		return "", fmt.Errorf(`"search" and "offset"/"length" are mutually exclusive: use one or the other, not both`)
	}

	// Vérifié avant toute chose, y compris avant le contrôle de permission :
	// un répertoire n'a besoin d'aucune autorisation pour ça, puisque rien de
	// son contenu n'est lu ni exposé ici — list_dir (jamais soumis à
	// permission, voir son commentaire) est le bon outil, quel que soit le
	// répertoire visé, y compris un répertoire jamais accordé.
	if info, err := os.Stat(args.Path); err == nil && info.IsDir() {
		return "", fmt.Errorf("%q is a directory, not a file: use the list_dir tool to list its content", args.Path)
	}

	resolved, err := t.Perms.CheckFileRead(args.Path)
	if err != nil {
		return "", err
	}

	f, err := openRegularFile(resolved)
	if err != nil {
		if os.IsNotExist(err) {
			// Message actionnable plutôt que l'erreur système brute : le cas
			// le plus fréquent en pratique est un nom de fichier mal
			// mémorisé/deviné (ex: renommé depuis) plutôt qu'un vrai chemin
			// inconnu — list_dir (jamais soumis à permission) permet de
			// vérifier le nom exact sans autre appel avant de réessayer.
			return "", fmt.Errorf("%q does not exist. Check the exact name with list_dir on %q, or look for it with search_files (pattern = base name, on an authorized parent directory) before retrying: the name you are using may no longer be right (file renamed, for example)", args.Path, filepath.Dir(args.Path))
		}
		return "", fmt.Errorf("reading %q: %w", args.Path, err)
	}
	defer f.Close()

	if binary, err := isProbablyBinary(f); err != nil {
		return "", fmt.Errorf("reading %q: %w", args.Path, err)
	} else if binary {
		// Un PDF/image/exécutable/archive lu comme "texte" produirait un
		// résultat illisible (octets bruts, flux compressés...) tout en
		// consommant une part significative — parfois la totalité — du
		// contexte pour rien : observé en pratique avec un PDF de plusieurs
		// Mo. Mieux vaut le refuser explicitement que de renvoyer ce bruit.
		return "", fmt.Errorf("%q appears to be a binary file (non-text content: PDF, image, executable, archive...), not a text file: read_file cannot extract readable content from it as is, and reading it would waste context on raw bytes. For a PDF, try converting it to text first via run_shell (e.g. pdftotext), if the tool is available", args.Path)
	}

	maxLines := t.MaxLines
	if maxLines <= 0 {
		maxLines = 200
	}
	maxBytes := t.MaxBytes
	if maxBytes <= 0 {
		maxBytes = 40000
	}

	if args.Search != "" {
		return t.searchFile(f, args)
	}
	return t.readRange(f, args, maxLines, maxBytes)
}

func (t *ReadFileTool) readRange(f *os.File, args readFileArgs, maxLines, maxBytes int) (string, error) {
	startLine := args.Offset
	if startLine <= 0 {
		startLine = 1
	}
	length := args.Length
	if length <= 0 || length > maxLines {
		length = maxLines
	}

	// Lignes jusqu'à 1 Mo chacune : au-delà, scanner.Err() renverrait
	// bufio.ErrTooLong plutôt que de simplement tronquer — acceptable, un
	// fichier "texte" avec des lignes plus longues que ça n'en est
	// vraisemblablement pas un.
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var (
		lineNum   int
		lines     []string
		byteCount int
		hasMore   bool
	)
	for scanner.Scan() {
		lineNum++
		text := scanner.Text()
		if lineNum < startLine {
			continue
		}
		if len(lines) >= length || byteCount+len(text)+1 > maxBytes {
			hasMore = true
			break
		}
		lines = append(lines, text)
		byteCount += len(text) + 1
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("reading %q: %w", args.Path, err)
	}

	if lineNum == 0 {
		return "[empty file]", nil
	}
	if len(lines) == 0 {
		return fmt.Sprintf("[file of %d line(s); offset %d is past the end, nothing to read]", lineNum, startLine), nil
	}

	content := strings.Join(lines, "\n")
	endLine := startLine + len(lines) - 1

	// Portion couvrant tout le fichier depuis le tout début : rien à
	// signaler, comportement identique à un read_file sans pagination.
	if startLine == 1 && !hasMore {
		return content, nil
	}
	if !hasMore {
		return fmt.Sprintf("%s\n[lines %d-%d: end of file reached]", content, startLine, endLine), nil
	}
	return fmt.Sprintf("%s\n[lines %d-%d; more available with offset=%d]", content, startLine, endLine, endLine+1), nil
}

// searchBlock regroupe une ou plusieurs lignes correspondantes proches (leurs
// fenêtres de contexte se chevauchent ou se touchent) en un seul passage
// contigu du fichier, pour ne pas répéter deux fois une même ligne partagée
// entre deux correspondances voisines.
type searchBlock struct {
	start, end int          // indices 0-based dans allLines, inclusifs
	matches    map[int]bool // sous-ensemble de [start,end] : lignes réellement correspondantes (pas juste du contexte)
}

// searchFile implémente le paramètre "search" de Call : ne renvoie que les
// lignes correspondant au motif, avec quelques lignes de contexte autour,
// plutôt que le fichier entier — voir la description du paramètre.
func (t *ReadFileTool) searchFile(f *os.File, args readFileArgs) (string, error) {
	re, err := regexp.Compile(args.Search)
	if err != nil {
		return "", fmt.Errorf("invalid search pattern (RE2/Go syntax expected): %w", err)
	}

	maxSearchLines := t.MaxSearchLines
	if maxSearchLines <= 0 {
		maxSearchLines = 200000
	}
	contextLines := args.Context
	if args.Context == 0 {
		contextLines = 2
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var allLines []string
	for scanner.Scan() {
		if len(allLines) >= maxSearchLines {
			return "", fmt.Errorf("%q exceeds %d lines: too large for \"search\" (which has to read the whole file to find matches) — use run_shell (e.g. grep) directly instead", args.Path, maxSearchLines)
		}
		allLines = append(allLines, scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("reading %q: %w", args.Path, err)
	}

	if len(allLines) == 0 {
		return "[empty file]", nil
	}

	var blocks []searchBlock
	matchCount := 0
	for i, line := range allLines {
		if !re.MatchString(line) {
			continue
		}
		matchCount++
		start := max(0, i-contextLines)
		end := min(len(allLines)-1, i+contextLines)
		if n := len(blocks); n > 0 && start <= blocks[n-1].end+1 {
			if end > blocks[n-1].end {
				blocks[n-1].end = end
			}
			blocks[n-1].matches[i] = true
		} else {
			blocks = append(blocks, searchBlock{start: start, end: end, matches: map[int]bool{i: true}})
		}
	}

	if matchCount == 0 {
		return fmt.Sprintf("[0 matches for %q in %q (%d line(s) read)]", args.Search, args.Path, len(allLines)), nil
	}

	maxLines := t.MaxLines
	if maxLines <= 0 {
		maxLines = 200
	}
	maxBytes := t.MaxBytes
	if maxBytes <= 0 {
		maxBytes = 40000
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%d match(es) for %q in %q:\n", matchCount, args.Search, args.Path)
	emittedLines := 0
	blocksShown := 0
	for _, block := range blocks {
		blockLines := block.end - block.start + 1
		if emittedLines+blockLines > maxLines || b.Len() > maxBytes {
			break
		}
		fmt.Fprintf(&b, "\n--- lines %d-%d ---\n", block.start+1, block.end+1)
		for i := block.start; i <= block.end; i++ {
			marker := " "
			if block.matches[i] {
				marker = ">"
			}
			fmt.Fprintf(&b, "%d%s %s\n", i+1, marker, allLines[i])
		}
		emittedLines += blockLines
		blocksShown++
	}

	if blocksShown < len(blocks) {
		fmt.Fprintf(&b, "\n[%d/%d passage(s) shown — pattern too frequent to show everything, make it more specific to reduce matches]", blocksShown, len(blocks))
	}

	return strings.TrimRight(b.String(), "\n"), nil
}

// isProbablyBinary lit un préfixe de f pour détecter un octet NUL —
// heuristique standard (celle de git/grep -I) pour distinguer un fichier
// texte d'un format binaire (PDF, image, exécutable, archive...), qui
// contient presque toujours au moins un NUL dans ses tout premiers octets,
// contrairement à un texte légitime. Remet f au tout début avant de
// retourner, pour que l'appelant puisse le lire depuis le début ensuite.
func isProbablyBinary(f *os.File) (bool, error) {
	const sniffLen = 8000
	buf := make([]byte, sniffLen)
	n, err := f.Read(buf)
	if err != nil && err != io.EOF {
		return false, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	return bytes.IndexByte(buf[:n], 0) != -1, nil
}
