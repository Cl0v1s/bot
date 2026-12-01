package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"bot/internal/sandbox"
)

// SearchFilesTool cherche un motif (expression régulière) à la fois dans les
// NOMS des fichiers et dans leur CONTENU, récursivement sous un répertoire.
//
// Contrairement à list_dir, il peut exposer du contenu : il est donc soumis
// aux mêmes contrôles que read_file (répertoire racine autorisé, fichiers
// protégés ignorés, accès au fichier lui-même en mode sandbox). Les liens
// symboliques ne sont jamais suivis, les fichiers binaires ou trop gros sont
// ignorés.
type SearchFilesTool struct {
	Perms *DirPermissions
	// MaxResults : nombre max de résultats renvoyés (défaut 100).
	MaxResults int
	// MaxFileBytes : taille max d'un fichier dont le contenu est examiné
	// (défaut 2 Mo).
	MaxFileBytes int64
	// MaxFiles : nombre max d'entrées parcourues (défaut 200000), garde-fou
	// contre une arborescence gigantesque.
	MaxFiles int
}

func (t *SearchFilesTool) Name() string { return "search_files" }

func (t *SearchFilesTool) Description() string {
	return "Cherche un motif (expression régulière RE2/Go, ex: \"TODO|FIXME\", \"(?i)config\") récursivement sous un répertoire autorisé (voir request_directory_access) : à la fois dans les NOMS de fichiers/répertoires (résultats « [nom] chemin », le motif est testé sur le chemin relatif) et dans leur CONTENU (résultats « chemin:ligne: texte »). \"glob\" restreint les fichiers examinés (ex: \"*.go\"). Ignore .git, node_modules, fichiers binaires/trop gros et liens symboliques. À PRÉFÉRER à des list_dir successifs ou à run_shell find/grep pour retrouver un fichier (par nom) ou un symbole/texte (par contenu) : un seul appel remplace toute l'exploration. Plus économe en contexte que de lire des fichiers un par un."
}

func (t *SearchFilesTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string", "description": "Chemin ABSOLU du répertoire racine de la recherche, dans un répertoire déjà autorisé."},
			"pattern": {"type": "string", "description": "Motif à chercher (expression régulière RE2/Go). Préfixe \"(?i)\" pour ignorer la casse."},
			"glob": {"type": "string", "description": "Optionnel : ne considère que les fichiers dont le NOM de base correspond à ce glob (ex: \"*.go\", \"*.md\")."},
			"max_results": {"type": "integer", "minimum": 1, "description": "Nombre max de résultats (défaut 100, plafonné par la limite interne)."}
		},
		"required": ["path", "pattern"],
		"additionalProperties": false
	}`)
}

type searchFilesArgs struct {
	Path       string `json:"path"`
	Pattern    string `json:"pattern"`
	Glob       string `json:"glob"`
	MaxResults int    `json:"max_results"`
}

const searchMaxLineChars = 300

func (t *SearchFilesTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var args searchFilesArgs
	if err := decodeArgs(argsJSON, &args); err != nil {
		return "", err
	}
	if args.Path == "" {
		return "", fmt.Errorf(`paramètre "path" requis`)
	}
	if args.Pattern == "" {
		return "", fmt.Errorf(`paramètre "pattern" requis`)
	}
	args.Path = cleanModelPath(args.Path)
	if err := requireAbsolutePath("path", args.Path); err != nil {
		return "", err
	}
	if args.MaxResults < 0 {
		return "", fmt.Errorf(`paramètre "max_results" invalide : doit être positif`)
	}
	if args.Glob != "" {
		if _, err := filepath.Match(args.Glob, "x"); err != nil {
			return "", fmt.Errorf(`paramètre "glob" invalide : %w`, err)
		}
	}
	re, err := regexp.Compile(args.Pattern)
	if err != nil {
		return "", fmt.Errorf(`paramètre "pattern" invalide (syntaxe RE2/Go) : %w`, err)
	}
	if t.Perms == nil {
		return "", fmt.Errorf("accès refusé : aucune permission configurée")
	}

	root, err := canonicalPath(args.Path)
	if err != nil {
		return "", fmt.Errorf("chemin invalide %q: %w", args.Path, err)
	}
	if err := checkNotProtected(root); err != nil {
		return "", err
	}
	info, err := os.Stat(root)
	if err != nil {
		return "", fmt.Errorf("%q: %w", args.Path, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q n'est pas un répertoire : pour chercher dans un seul fichier, utilise read_file avec \"search\"", args.Path)
	}
	if !t.Perms.checkAccess(root, false) {
		return "", fmt.Errorf(`accès refusé : le répertoire %q n'est pas autorisé. Utilise l'outil "request_directory_access" pour demander l'accès à l'utilisateur avant de réessayer.`, root)
	}

	maxResults := t.MaxResults
	if maxResults <= 0 {
		maxResults = 100
	}
	if args.MaxResults > 0 && args.MaxResults < maxResults {
		maxResults = args.MaxResults
	}
	maxFileBytes := t.MaxFileBytes
	if maxFileBytes <= 0 {
		maxFileBytes = 2 << 20
	}
	maxFiles := t.MaxFiles
	if maxFiles <= 0 {
		maxFiles = 200000
	}

	// Phase 1 : parcours séquentiel (peu coûteux) qui applique les filtres
	// de noms et collecte les candidats dans l'ordre du parcours.
	type cand struct {
		d       fs.DirEntry
		p, rel  string
		nameHit bool
		isDir   bool
	}
	var (
		cands   []cand
		visited int
		capped  bool
	)
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if err != nil {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil // illisible : ignoré
		}
		if p == root {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if name == ".git" || name == "node_modules" || sandbox.IsProtectedName(name) {
				return fs.SkipDir
			}
		} else if sandbox.IsProtectedName(name) {
			return nil
		}
		visited++
		if visited > maxFiles {
			capped = true
			return fs.SkipAll
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return nil
		}
		if args.Glob != "" && !d.IsDir() {
			if ok, _ := filepath.Match(args.Glob, name); !ok {
				return nil
			}
		}
		// Nom : testé sur le chemin relatif (fichiers ET répertoires ; avec un
		// glob, seuls les fichiers correspondants sont considérés).
		hit := re.MatchString(rel) && (args.Glob == "" || !d.IsDir())
		if hit || !d.IsDir() {
			cands = append(cands, cand{d: d, p: p, rel: rel, nameHit: hit, isDir: d.IsDir()})
		}
		return nil
	})
	if walkErr != nil && walkErr != fs.SkipAll {
		return "", fmt.Errorf("parcours de %q: %w", root, walkErr)
	}

	// Phase 2 : lecture du contenu en parallèle (le coût dominant), puis
	// fusion dans l'ordre du parcours pour un résultat déterministe.
	// Pré-filtre : un seul passage de l'expression sur le fichier entier écarte
	// les fichiers sans correspondance sans analyser chaque ligne. Il ne doit
	// jamais écarter à tort : on l'omet pour les ancres (\A, \z, $) dont le
	// sens diffère entre « ligne » et « fichier » (ex: fins de ligne CRLF).
	var prefilter *regexp.Regexp
	if !strings.Contains(args.Pattern, `\A`) && !strings.Contains(args.Pattern, `\z`) && !strings.Contains(args.Pattern, "$") {
		prefilter, _ = regexp.Compile("(?m)" + args.Pattern)
	}
	scan := func(c cand) []string {
		fi, ierr := c.d.Info()
		if ierr != nil || !fi.Mode().IsRegular() || fi.Size() > maxFileBytes {
			return nil
		}
		f, oerr := openRegularFile(c.p)
		if oerr != nil {
			return nil
		}
		defer f.Close()
		buf, rerr := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
		if rerr != nil || int64(len(buf)) > maxFileBytes {
			return nil
		}
		if bytes.IndexByte(buf[:min(len(buf), 8000)], 0) != -1 {
			return nil // binaire
		}
		if prefilter != nil && !prefilter.Match(buf) {
			return nil
		}
		var lines []string
		lineNum := 0
		for len(buf) > 0 && len(lines) < maxResults+1 {
			var line []byte
			if i := bytes.IndexByte(buf, '\n'); i >= 0 {
				line, buf = buf[:i], buf[i+1:]
			} else {
				line, buf = buf, nil
			}
			lineNum++
			line = bytes.TrimSuffix(line, []byte("\r"))
			if !re.Match(line) {
				continue
			}
			txt := strings.TrimSpace(string(line))
			if r := []rune(txt); len(r) > searchMaxLineChars {
				txt = string(r[:searchMaxLineChars]) + "…"
			}
			lines = append(lines, fmt.Sprintf("%s:%d: %s", c.rel, lineNum, txt))
		}
		// Contrôle d'accès au fichier lui-même (sudo en mode sandbox : un
		// processus par appel) : uniquement pour les fichiers dont on s'apprête
		// à exposer des lignes, jamais pour ceux qui ne correspondent pas.
		if len(lines) > 0 && checkExistingFile(c.p, false) != nil {
			return nil
		}
		return lines
	}

	workers := runtime.NumCPU()
	if workers > 8 {
		workers = 8
	}
	slots := make([][]string, len(cands))
	done := make([]chan struct{}, len(cands))
	for i := range done {
		done[i] = make(chan struct{})
	}
	var next atomic.Int64
	var stop atomic.Bool
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= len(cands) {
					return
				}
				if !cands[i].isDir && !stop.Load() && ctx.Err() == nil {
					slots[i] = scan(cands[i])
				}
				close(done[i])
			}
		}()
	}

	var (
		out       strings.Builder
		results   int
		truncated bool
	)
	emit := func(line string) bool {
		if results >= maxResults {
			truncated = true
			return false
		}
		results++
		out.WriteString(line + "\n")
		return true
	}
merge:
	for i, c := range cands {
		<-done[i]
		if c.nameHit {
			shown := c.rel
			if c.isDir {
				shown += "/"
			}
			if !emit("[nom] " + shown) {
				break
			}
		}
		for _, l := range slots[i] {
			if !emit(l) {
				break merge
			}
		}
	}
	stop.Store(true)
	wg.Wait()
	if cerr := ctx.Err(); cerr != nil {
		return "", fmt.Errorf("parcours de %q: %w", root, cerr)
	}

	if results == 0 {
		msg := "[aucun résultat]"
		if capped {
			msg += fmt.Sprintf(" (recherche interrompue après %d entrées parcourues)", maxFiles)
		}
		return msg, nil
	}
	if truncated {
		fmt.Fprintf(&out, "[... tronqué à %d résultats : affine le motif, le glob ou le répertoire ...]\n", maxResults)
	} else if capped {
		fmt.Fprintf(&out, "[... recherche interrompue après %d entrées parcourues ...]\n", maxFiles)
	}
	return strings.TrimRight(out.String(), "\n"), nil
}
