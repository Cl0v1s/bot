package tools

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"

	"bot/internal/sandbox"
)

// DefaultWhitelistedCommandsFile est le chemin (relatif au workspace, comme
// DefaultAllowedDirsFile) du fichier de persistance des commandes
// "as_real_user" mises en liste blanche (voir CommandWhitelist). Protégé
// contre toute modification par le compte sandbox (voir
// sandbox.ReadTrustedFile) : sinon une commande sandboxée pourrait y ajouter
// ce qu'elle veut exécuter ensuite sous l'identité réelle.
const DefaultWhitelistedCommandsFile = sandbox.WhitelistedCommandsFileName

// CommandWhitelist mémorise, de façon persistante, des commandes run_shell
// EXACTES (chaîne complète, arguments compris, comparée octet pour octet)
// que l'utilisateur a autorisées une fois pour toutes à s'exécuter sous
// l'identité réelle (voir le paramètre "white_list" de ShellTool) : une
// commande qui diffère d'un seul caractère (argument, espace...) redemande
// confirmation normalement.
//
// Chaque entrée est liée à l'empreinte (SHA-256) des fichiers locaux que la
// commande exécute ou lit (script appelé, scripts qu'il appelle à son tour,
// hooks et config du dépôt pour git — voir commandFingerprint) : sans ça, le
// compte sandbox, qui peut écrire dans ces scripts, les réécrirait puis
// lancerait la chaîne exacte autorisée pour exécuter n'importe quoi sous
// l'identité réelle. Un fichier modifié depuis l'autorisation = commande
// non reconnue, nouvelle confirmation.
type CommandWhitelist struct {
	mu   sync.Mutex
	cmds map[string]string // commande -> empreinte ("" = entrée ancien format, sans empreinte)
	path string            // "" = pas de persistance (mémoire seule)
}

// whitelistEntry : forme persistée. Les anciens fichiers ne contenaient que
// des chaînes (commande seule) : elles se chargent sans empreinte et ne
// valent que pour une commande qui ne référence aucun fichier local.
type whitelistEntry struct {
	Command     string `json:"command"`
	Fingerprint string `json:"fingerprint"`
}

// NewCommandWhitelist charge la liste depuis path (fichier absent = liste
// vide). path vide = liste en mémoire seulement, pour la session.
func NewCommandWhitelist(path string) (*CommandWhitelist, error) {
	w := &CommandWhitelist{cmds: map[string]string{}, path: path}
	return w, w.Refresh()
}

// Refresh recharge la liste depuis le fichier (no-op sans persistance) et la
// remplace intégralement : c'est le fichier qui fait foi, comme pour
// DirPermissions.Refresh. Permet au mode mail de voir les commandes ajoutées
// entre-temps en mode chat (et les révocations faites à la main dans le
// fichier). En cas d'erreur, la liste en mémoire est conservée.
func (w *CommandWhitelist) Refresh() error {
	if w == nil || w.path == "" {
		return nil
	}
	data, err := sandbox.ReadTrustedFile(w.path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("lecture de la liste blanche %q: %w", w.path, err)
	}
	var raws []json.RawMessage
	if strings.TrimSpace(string(data)) != "" {
		if err := json.Unmarshal(data, &raws); err != nil {
			return fmt.Errorf("lecture de la liste blanche %q: contenu invalide: %w", w.path, err)
		}
	}
	m := make(map[string]string, len(raws))
	for _, raw := range raws {
		var legacy string
		if json.Unmarshal(raw, &legacy) == nil {
			m[legacy] = ""
			continue
		}
		var e whitelistEntry
		if err := json.Unmarshal(raw, &e); err != nil || e.Command == "" {
			return fmt.Errorf("lecture de la liste blanche %q: entrée invalide: %s", w.path, raw)
		}
		m[e.Command] = e.Fingerprint
	}
	w.mu.Lock()
	w.cmds = m
	w.mu.Unlock()
	return nil
}

// List retourne les commandes en liste blanche, triées. Sûr sur un receveur
// nil.
func (w *CommandWhitelist) List() []string {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	cmds := make([]string, 0, len(w.cmds))
	for c := range w.cmds {
		cmds = append(cmds, c)
	}
	w.mu.Unlock()
	sort.Strings(cmds)
	return cmds
}

// Contains indique si command (exacte) est en liste blanche ET si les
// fichiers qu'elle référence (résolus depuis workDir) sont inchangés depuis
// l'autorisation. Sûr sur un receveur nil (toujours faux).
func (w *CommandWhitelist) Contains(command, workDir string) bool {
	ok, _ := w.Check(command, workDir)
	return ok
}

// Check comme Contains, mais précise la raison d'un refus pour une commande
// pourtant listée ("" si la commande n'est simplement pas dans la liste).
func (w *CommandWhitelist) Check(command, workDir string) (bool, string) {
	if w == nil {
		return false, ""
	}
	w.mu.Lock()
	want, listed := w.cmds[command]
	w.mu.Unlock()
	if !listed {
		return false, ""
	}
	got, err := commandFingerprint(command, workDir)
	if err != nil {
		return false, fmt.Sprintf("empreinte des fichiers de la commande impossible à calculer (%v)", err)
	}
	if want == "" {
		if got == "" {
			return true, ""
		}
		return false, "entrée créée avant la liaison aux fichiers (aucune empreinte) alors que la commande référence des fichiers locaux : à ré-autoriser"
	}
	if got != want {
		return false, "un fichier exécuté par la commande (script, hook git...) a changé depuis l'autorisation : à ré-autoriser"
	}
	return true, ""
}

// Add ajoute command (avec l'empreinte actuelle de ses fichiers, résolus
// depuis workDir) et persiste la liste. En cas d'échec d'écriture, la
// commande reste autorisée pour la session (seule la persistance est
// perdue) et l'erreur est retournée pour être journalisée.
func (w *CommandWhitelist) Add(command, workDir string) error {
	fp, err := commandFingerprint(command, workDir)
	if err != nil {
		return fmt.Errorf("empreinte de %q: %w", command, err)
	}
	w.mu.Lock()
	w.cmds[command] = fp
	entries := make([]whitelistEntry, 0, len(w.cmds))
	for c, f := range w.cmds {
		entries = append(entries, whitelistEntry{Command: c, Fingerprint: f})
	}
	path := w.path
	w.mu.Unlock()
	if path == "" {
		return nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Command < entries[j].Command })
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	return sandbox.WriteTrustedFile(path, data)
}
