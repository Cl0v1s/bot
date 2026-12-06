package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"bot/internal/sandbox"
)

// ShellTool exécute une commande shell locale via `sh -c`. La commande
// complète est passée comme un unique argument de processus (aucune
// reconstruction/interpolation de chaîne côté Go) : c'est sh qui interprète
// guillemets, pipes, etc. exactement comme si elle avait été tapée dans un
// terminal.
type ShellTool struct {
	Timeout        time.Duration
	MaxOutputBytes int
	Dir            string // répertoire de travail, optionnel (défaut: cwd du processus)

	// MaxTimeout : borne supérieure du timeout que le modèle peut demander
	// via le paramètre "timeout_seconds" (voir ParametersSchema/Call) — sans
	// plafond, une commande interactive ou bloquante par erreur pourrait
	// monopoliser le sandbox indéfiniment. <= 0 = valeur par défaut (10 min).
	MaxTimeout time.Duration

	// NotifyThreshold : au-delà de cette durée réelle d'exécution, une
	// notification de bureau (voir notify.go) est envoyée à la fin de la
	// commande — utile pour une commande longue (build, installation...)
	// lancée pendant qu'on fait autre chose. <= 0 = désactivé (aucune
	// notification, quelle que soit la durée).
	NotifyThreshold time.Duration

	// Sandboxed : si vrai, la commande est exécutée sous le compte système
	// restreint "llm" (internal/sandbox) plutôt que sous l'identité de la
	// personne qui a lancé le harnais. Ne doit être activé qu'après un
	// sandbox.Ensure() réussi.
	Sandboxed bool

	// Perms : si non nil, vérifié avant chaque exécution pour le répertoire
	// de travail (Dir, ou le cwd du processus si vide) — mêmes permissions
	// que read_file/write_file. Si l'accès n'est pas encore accordé, il est
	// demandé (RequestAccess), ce qui déclenche en mode chat la même
	// question interactive que request_directory_access.
	Perms *DirPermissions

	// GitConfigPath : si non vide (et Sandboxed actif), transmis à
	// sandbox.WrapCommand pour donner à User une configuration git
	// "globale" utilisable (voir sandbox.EnsureGitConfig).
	GitConfigPath string

	// HomeDir : si non vide (et Sandboxed actif), transmis à
	// sandbox.WrapCommand comme HOME pour la commande — User n'ayant pas de
	// répertoire personnel réel, tout outil qui a besoin d'y écrire une
	// config/un cache (ex: `glab auth login`) échoue sinon (voir
	// sandbox.SandboxHomeDir).
	HomeDir string

	// RealUserWindow : purement descriptif (voir Description/ParametersSchema)
	// — la durée réelle de la fenêtre accordée par "as_real_user_window" est
	// décidée par l'implémentation de ConfirmRealUser, pas ici. <= 0 = valeur
	// affichée par défaut (5 min).
	RealUserWindow time.Duration

	// ConfirmRealUser : si non nil (et Sandboxed actif), permet au modèle de
	// demander, via le paramètre "as_real_user" (voir ParametersSchema), à
	// exécuter UNE commande précise sous l'identité réelle plutôt que sous
	// le compte sandbox — pour un outil interactif (ex: `glab auth login`)
	// que la synchronisation de permissions entre les deux identités ne
	// suffit pas toujours à satisfaire (ex: un fichier de config que l'outil
	// exige en 600, incompatible avec un accès groupe partagé — voir
	// sandbox.GrantDirectory). Reçoit la commande exacte à exécuter et window
	// (voir le paramètre "as_real_user_window") ; appelé à CHAQUE commande
	// "as_real_user" (jamais court-circuité par ShellTool lui-même) — c'est à
	// l'implémentation de décider si/combien de temps une confirmation reste
	// valable sans redemander (ex: le mode chat, quand window est vrai,
	// accorde une fenêtre de quelques minutes pour les appels suivants —
	// oneshot ou window — plutôt que de reprompter à chaque appel ; quand
	// window est faux, la confirmation ne vaut que pour cette commande
	// précise). nil (ex: mode mail, aucun humain disponible pour confirmer)
	// désactive purement et simplement ce mode.
	//
	// whiteList indique que le modèle demande (paramètre "white_list") à ce
	// que cette commande exacte, une fois confirmée, soit ajoutée à
	// Whitelist : purement informatif pour l'affichage de la question, c'est
	// ShellTool qui fait l'ajout.
	ConfirmRealUser func(ctx context.Context, command string, window, whiteList bool) (granted bool, err error)

	// Whitelist : commandes exactes autorisées une fois pour toutes sous
	// l'identité réelle (voir CommandWhitelist et le paramètre
	// "white_list") — une commande "as_real_user" qui y figure s'exécute
	// sans appeler ConfirmRealUser. nil = "white_list" indisponible.
	// Aussi honorée quand ConfirmRealUser est nil (ex: mode mail, qui relit
	// le fichier alimenté en mode chat) : "as_real_user" y est alors limité
	// aux seules commandes de la liste, et "white_list" (qui exige une
	// confirmation pour ajouter) reste indisponible.
	Whitelist *CommandWhitelist
}

func (t *ShellTool) Name() string { return "run_shell" }

// effectiveRealUserWindow retourne t.RealUserWindow, ou 5 minutes par défaut
// si non configuré — purement pour l'afficher dans Description/
// ParametersSchema (voir le commentaire de RealUserWindow).
func (t *ShellTool) effectiveRealUserWindow() time.Duration {
	if t.RealUserWindow > 0 {
		return t.RealUserWindow
	}
	return 5 * time.Minute
}

func (t *ShellTool) Description() string {
	base := "Runs a local shell command (via `sh -c`) and returns its combined standard output and standard error. Never invent options or paths: check first (command -v, <cmd> --help, man, ls/find, reading the script) before calling a command whose syntax you are not sure of."
	if t.Sandboxed {
		base += fmt.Sprintf(" Runs under the restricted system account %q, not under the user's.", sandbox.User)
		if t.ConfirmRealUser != nil {
			base += fmt.Sprintf(" The \"as_real_user\" parameter exists for a specific case (real identity instead of the sandbox account, e.g. a tool that requires strict file permissions incompatible with shared access, like `glab auth login`) — but ONLY USE IT if the user explicitly asks you to, or if the instructions of a skill (SKILL.md) explicitly require it for that specific tool. NEVER use it on your own initiative simply because a sandboxed command fails or because it seems simpler: a sandboxed command that fails almost always has another cause (directory not granted, syntax, missing tool...) to diagnose normally first. By default (\"as_real_user_window\" omitted or false), the confirmation only applies to THIS specific command (\"oneshot\" mode): the next \"as_real_user\" call, even right after, asks again. If a skill (or the user) plans SEVERAL commands under the real identity in a row, pass \"as_real_user_window\": true on the FIRST call to open a window of %s during which subsequent \"as_real_user\" calls (oneshot or window) do not ask again — only enable this mode if you already know you will need it several times, not as a precaution.", t.effectiveRealUserWindow())
			if t.Whitelist != nil {
				base += " The \"white_list\" parameter (with \"as_real_user\") asks the user to authorize THIS exact command (arguments included) once and for all: if accepted, later calls with exactly the same command no longer ask, even in a later session — it is then no longer necessary to pass \"white_list\" (or \"as_real_user_window\") again: a command already on the whitelist runs without confirmation with just \"as_real_user\": true. Reserve it for a specific, recurring command, never as a precaution."
			}
		} else if cmds := t.Whitelist.List(); len(cmds) > 0 {
			quoted := make([]string, len(cmds))
			for i, c := range cmds {
				quoted[i] = fmt.Sprintf("%q", c)
			}
			base += " The \"as_real_user\" parameter (real identity instead of the sandbox account) is LIMITED in this session, for lack of a human to confirm (e.g. mail mode): it is accepted ONLY for the following commands, previously authorized by the user, to be reproduced EXACTLY (same string, same arguments) — any other command with \"as_real_user\" will fail: " + strings.Join(quoted, ", ") + ". Only use \"as_real_user\" if one of them matches exactly what needs to be done, and never \"white_list\" (unavailable here)."
		} else {
			base += " The \"as_real_user\" parameter (real identity instead of the sandbox account) exists but is UNAVAILABLE in this session: it requires an interactive shell to be accessible so a human can confirm, which is not the case here (e.g. mail mode, with nobody to answer) — any attempt will fail explicitly with a clear error. Do not try to work around this any other way."
		}
	} else {
		base += " Full system access: use with caution."
	}
	base += fmt.Sprintf(
		" Default timeout %s, adjustable per command via \"timeout_seconds\" (useful for a normally long command, e.g. build, package installation) up to %s maximum — beyond that, the command is interrupted and the output already produced is returned.",
		t.effectiveTimeout(), t.effectiveMaxTimeout(),
	)
	return base + " Clearly destructive commands (rm -rf/-f, formatting, raw disk writes, machine shutdown, fork bomb...) are blocked before execution: do not attempt them, they will systematically fail — to delete a file or an empty directory, use `rm`/`rmdir` without -f or -r rather than `rm -f`/`rm -rf`."
}

func (t *ShellTool) ParametersSchema() json.RawMessage {
	asRealUserDesc := "If true, runs this specific command under the real identity instead of the sandbox account (no effect if the tool is not sandboxed) — changes NO file/directory permission, only the identity of this single call. Asks the user for interactive confirmation. ONLY USE THIS PARAMETER if the user explicitly asks you to, or if the instructions of a skill explicitly require it for that specific tool (e.g. a tool whose authentication/credentials are tied to the real identity, like glab). NEVER enable it simply because a sandboxed command failed or out of reflex — diagnose the real cause of the failure first. See \"as_real_user_window\" for several commands in a row."
	asRealUserWindowDesc := fmt.Sprintf("No effect unless \"as_real_user\" is true. By default (false): \"oneshot\" confirmation, valid only for this specific command, the next \"as_real_user\" call asks again. If true: once confirmed, opens a window of %s during which subsequent \"as_real_user\" calls do not ask again — reserve it for when YOU ALREADY KNOW that several commands under the real identity will follow (typically specified by a skill), never by default/precaution.", t.effectiveRealUserWindow())
	if t.Sandboxed && t.ConfirmRealUser == nil && len(t.Whitelist.List()) > 0 {
		asRealUserDesc = "LIMITED in this session (no human to confirm): accepted only for a command from the whitelist given in the tool description, reproduced exactly. Any other command will fail."
		asRealUserWindowDesc = "UNAVAILABLE in this session, see \"as_real_user\"."
	} else if t.Sandboxed && t.ConfirmRealUser == nil {
		asRealUserDesc = "UNAVAILABLE in this session: requires an interactive shell to be accessible so a human can confirm (e.g. mail mode, nobody to answer) — not the case here. Any true value will fail explicitly, do not use it."
		asRealUserWindowDesc = "UNAVAILABLE in this session, see \"as_real_user\"."
	}
	whiteListDesc := "No effect unless \"as_real_user\" is true. If true: asks the user to permanently authorize this EXACT command (same string, same arguments) under the real identity — once accepted, it never asks for confirmation again, even in a later session; any variation (argument, space...) asks again. Reserve it for a specific, recurring command, never by default/precaution."
	if !t.Sandboxed || t.ConfirmRealUser == nil || t.Whitelist == nil {
		whiteListDesc = "UNAVAILABLE in this session. Any true value will fail explicitly, do not use it."
	}
	schema, err := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command":             map[string]any{"type": "string", "description": "Shell command to run, interpreted by sh -c."},
			"timeout_seconds":     map[string]any{"type": "integer", "description": "Timeout for this command, in seconds. Optional: defaults to the tool's standard timeout. Capped at a maximum value set by the configuration.", "minimum": 1},
			"as_real_user":        map[string]any{"type": "boolean", "description": asRealUserDesc},
			"as_real_user_window": map[string]any{"type": "boolean", "description": asRealUserWindowDesc},
			"white_list":          map[string]any{"type": "boolean", "description": whiteListDesc},
		},
		"required":             []string{"command"},
		"additionalProperties": false,
	})
	if err != nil {
		// Ne peut arriver qu'en cas d'erreur de programmation (valeur non
		// sérialisable dans la map ci-dessus, jamais le cas ici) : panic
		// plutôt qu'un schéma silencieusement vide/cassé.
		panic(fmt.Sprintf("shell: construction du schéma de paramètres: %v", err))
	}
	return schema
}

type shellArgs struct {
	Command          string `json:"command"`
	TimeoutSeconds   int    `json:"timeout_seconds"`
	AsRealUser       bool   `json:"as_real_user"`
	AsRealUserWindow bool   `json:"as_real_user_window"`
	WhiteList        bool   `json:"white_list"`
}

// effectiveTimeout retourne t.Timeout, ou 30s par défaut si non configuré.
func (t *ShellTool) effectiveTimeout() time.Duration {
	if t.Timeout > 0 {
		return t.Timeout
	}
	return 30 * time.Second
}

// effectiveMaxTimeout retourne t.MaxTimeout, ou 10 minutes par défaut si non
// configuré.
func (t *ShellTool) effectiveMaxTimeout() time.Duration {
	if t.MaxTimeout > 0 {
		return t.MaxTimeout
	}
	return 10 * time.Minute
}

func (t *ShellTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var args shellArgs
	if err := decodeArgs(argsJSON, &args); err != nil {
		return "", err
	}
	if strings.TrimSpace(args.Command) == "" {
		return "", fmt.Errorf(`parameter "command" required`)
	}
	if args.AsRealUserWindow && !args.AsRealUser {
		return "", fmt.Errorf(`"as_real_user_window" only makes sense with "as_real_user": true`)
	}
	if args.WhiteList && !args.AsRealUser {
		return "", fmt.Errorf(`"white_list" n'a de sens qu'avec "as_real_user": true`)
	}

	// Verrou appliqué dans le code, pas seulement suggéré dans le prompt :
	// voir le commentaire de dangerousShellPatterns (shell_guard.go) sur les
	// limites de ce filtre heuristique.
	if dangerous, label, segment := checkDangerousShellCommand(args.Command); dangerous {
		return "", fmt.Errorf("command blocked: dangerous pattern detected (%s) in %q — not executed", label, segment)
	}

	workDir := t.Dir
	if workDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("determining working directory: %w", err)
		}
		workDir = wd
	}

	if t.Perms != nil {
		granted, err := t.Perms.RequestAccess(ctx, workDir, "exécution d'une commande shell (run_shell) dans ce répertoire")
		if err != nil {
			return "", fmt.Errorf("checking access to %q: %w", workDir, err)
		}
		if !granted {
			return "", fmt.Errorf("access denied to working directory %q — command not executed", workDir)
		}
	}

	// runAsRealUser : cette commande précise s'exécute sous l'identité réelle
	// plutôt que sous le compte sandbox (voir ConfirmRealUser) — jamais vrai
	// si le tool n'est pas sandboxé (rien à contourner, déjà l'identité
	// réelle par défaut). Toujours reconfirmé ici (sauf commande en liste
	// blanche), jamais mémorisé d'un appel à l'autre : voir le commentaire
	// de ConfirmRealUser.
	runAsRealUser := false
	if args.AsRealUser && t.Sandboxed {
		if args.WhiteList && (t.Whitelist == nil || t.ConfirmRealUser == nil) {
			return "", fmt.Errorf(`"white_list" requested but unavailable in this session (no human to confirm the addition, or whitelist not configured) — command not executed`)
		}
		// Liste blanche : comparaison exacte de la chaîne complète, voir
		// CommandWhitelist. Suffit à elle seule, même sans ConfirmRealUser.
		listed, staleReason := t.Whitelist.Check(args.Command, workDir)
		if !listed {
			if t.ConfirmRealUser == nil {
				if staleReason != "" {
					return "", fmt.Errorf(`"as_real_user" refused: the command is whitelisted but %s (no human to confirm in this session) — command not executed`, staleReason)
				}
				return "", fmt.Errorf(`"as_real_user" requested but unavailable for this command: it is not whitelisted, and its confirmation requires an interactive shell to be accessible so a human can confirm, which is not the case in this session (e.g. mail mode) — command not executed`)
			}
			granted, err := t.ConfirmRealUser(ctx, args.Command, args.AsRealUserWindow, args.WhiteList)
			if err != nil {
				return "", fmt.Errorf("confirmation for running under the real identity: %w", err)
			}
			if !granted {
				return "", fmt.Errorf("execution under the real identity refused by the user — command not executed")
			}
			if args.WhiteList {
				if err := t.Whitelist.Add(args.Command, workDir); err != nil {
					log.Printf("run_shell: échec de l'enregistrement de la liste blanche: %v", err)
				}
			}
		}
		runAsRealUser = true
	}

	if t.Sandboxed && !runAsRealUser {
		// Resynchronise avant chaque exécution, pas seulement une fois au
		// moment de l'octroi initial : un fichier créé ou modifié depuis en
		// dehors du harnais (édition manuelle, git pull/checkout lancé hors
		// de run_shell, etc. — write_file, lui, se resynchronise déjà après
		// coup à chaque appel, voir son commentaire) garde les droits
		// classiques de l'utilisateur réel (souvent non accessibles en
		// écriture au groupe), invisibles pour le compte sandbox tant que
		// personne ne relance GrantDirectory. Best-effort : un échec ici ne
		// doit pas empêcher la commande de s'exécuter (elle échouera d'elle-
		// même si l'accès manque réellement, avec une erreur normale).
		// Inutile en mode runAsRealUser : cette commande précise n'utilise
		// pas le compte sandbox, rien à synchroniser pour elle.
		if err := sandbox.GrantDirectory(workDir); err != nil {
			log.Printf("run_shell: échec de la resynchronisation sandbox de %q: %v", workDir, err)
		}
	}

	timeout := t.effectiveTimeout()
	if args.TimeoutSeconds > 0 {
		requested := time.Duration(args.TimeoutSeconds) * time.Second
		if max := t.effectiveMaxTimeout(); requested > max {
			requested = max
		}
		timeout = requested
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	script := noTTYScript(args.Command)
	var cmd *exec.Cmd
	if t.Sandboxed && !runAsRealUser {
		cmd = sandbox.WrapCommand(cctx, script, t.GitConfigPath, t.HomeDir)
	} else {
		cmd = exec.CommandContext(cctx, "sh", "-c", script)
	}
	cmd.Dir = workDir
	// Stdin laissé à nil = /dev/null (voir exec.Cmd) : jamais le terminal
	// du harnais, même en mode chat. Voir aussi noTTYScript.
	cmd.Stdin = nil
	// Détache la commande du terminal de contrôle (nouvelle session) : sans
	// ça, une commande qui ouvre /dev/tty directement (un outil interactif
	// ignorant sciemment que son entrée standard est /dev/null — vim, less,
	// top, ssh...) peut passer le terminal en mode brut/sans echo pour sa
	// propre interface, et l'y laisser si elle ne se termine pas proprement
	// au timeout — en particulier en mode sandboxé, où tuer le "sudo" de
	// tête ne tue pas nécessairement l'enfant qui tourne sous l'autre uid
	// (voir le commentaire de WaitDelay ci-dessous) : ce petit-fils peut
	// alors survivre au bot lui-même, terminal cassé y compris après avoir
	// quitté. Après setsid, /dev/tty n'a plus de terminal de contrôle à
	// ouvrir : impossible d'atteindre le nôtre, orpheline ou non.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// Sans WaitDelay, un timeout ne tue que le process de tête (sh, ou sudo
	// en mode sandboxé) : si un petit-fils garde stdout/stderr ouverts (job
	// en arrière-plan, ou — cas sandboxé — l'enfant de sudo qui tourne sous
	// un autre uid et n'est pas atteint par le kill de sudo), Wait() ne
	// revient jamais et CombinedOutput() bloque indéfiniment, au-delà du
	// timeout demandé. WaitDelay force la fermeture des pipes après ce délai
	// pour que la sortie déjà capturée soit quand même renvoyée.
	cmd.WaitDelay = 5 * time.Second
	// Cancel (appelé par exec au timeout/annulation, avant WaitDelay) :
	// remplace le comportement par défaut (cmd.Process.Kill(), qui ne tue
	// QUE le process de tête) par un SIGKILL envoyé à tout le groupe de
	// processus — Setsid ci-dessus en fait le chef d'un nouveau groupe, donc
	// son propre pid est aussi le pgid. Sans ça, un descendant survit
	// indéfiniment au timeout (job en arrière-plan lancé par la commande,
	// pipeline...). Best-effort (erreurs ignorées) : le process a pu
	// terminer entre-temps, ou ne plus exister.
	//
	// Cas sandboxé (sudo de tête) : un SIGKILL envoyé par l'identité réelle
	// n'atteint que les processus du groupe appartenant à cette identité —
	// kill(2) ignore silencieusement, sans faire échouer l'appel, les
	// membres du groupe appartenant à un autre uid (vérifié empiriquement :
	// tuer le groupe du "sudo" de tête laisse orphelin et actif son enfant
	// tournant sous User). Il faut donc un second SIGKILL, explicitement
	// envoyé SOUS User via sudo, exactement comme WrapCommand redemande
	// sudo pour l'exécution elle-même.
	cmd.Cancel = func() error {
		if pid := cmd.Process.Pid; pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			if t.Sandboxed && !runAsRealUser {
				_ = exec.Command("sudo", "-n", "-u", sandbox.User, "kill", "-KILL", "--", fmt.Sprintf("-%d", pid)).Run()
			}
		}
		return cmd.Process.Kill()
	}

	start := time.Now()
	output, runErr := cmd.CombinedOutput()
	elapsed := time.Since(start)

	if t.NotifyThreshold > 0 && elapsed >= t.NotifyThreshold {
		title := "run_shell terminé"
		switch {
		case cctx.Err() == context.DeadlineExceeded:
			title = "run_shell : timeout"
		case runErr != nil:
			title = "run_shell : erreur"
		}
		body := fmt.Sprintf("%s (%s)", truncateForNotify(args.Command, 100), elapsed.Round(time.Second))
		go notifyOS(title, body)
	}

	maxBytes := t.MaxOutputBytes
	if maxBytes <= 0 {
		maxBytes = 20000
	}
	truncated := false
	if len(output) > maxBytes {
		output = output[:maxBytes]
		truncated = true
	}

	var b strings.Builder
	b.Write(output)
	if truncated {
		b.WriteString("\n[... output truncated ...]")
	}
	if cctx.Err() == context.DeadlineExceeded {
		b.WriteString(fmt.Sprintf("\n[command interrupted after %s (timeout)]", timeout))
	} else if runErr != nil {
		b.WriteString(fmt.Sprintf("\n[command finished with error: %v]", runErr))
	}
	return b.String(), nil
}

// noTTYEnv : variables posées avant chaque commande pour que les outils
// usuels renoncent d'eux-mêmes à toute interaction terminal (demande
// d'identifiants git, pager, questions debconf...) au lieu d'échouer — ou
// d'attendre jusqu'au timeout — en cherchant un tty qu'ils n'auront pas.
var noTTYEnv = []string{
	"GIT_TERMINAL_PROMPT=0",
	"GCM_INTERACTIVE=never",
	"DEBIAN_FRONTEND=noninteractive",
	"TERM=dumb",
	"PAGER=cat",
	"GIT_PAGER=cat",
}

// noTTYScript enveloppe command pour qu'elle ne puisse jamais obtenir de
// terminal, en complément de Setsid (voir Call) :
//
//   - Setsid seul laisse une faille : le process lancé (sh) est chef de
//     session sans terminal de contrôle, et sous Linux un chef de session
//     qui ouvre un tty sans O_NOCTTY (ex: `echo x > /dev/pts/0`) en fait
//     son terminal de contrôle. Le sh externe ne fait donc QUE lancer la
//     commande dans un sh enfant (en arrière-plan puis wait, ce qui
//     empêche sh de remplacer le chef de session par la commande via
//     exec) : un process qui n'est pas chef de session ne peut jamais
//     acquérir de terminal de contrôle, quoi qu'il ouvre. Même groupe de
//     processus, donc toujours atteint par le SIGKILL de cmd.Cancel ; le
//     code de sortie est celui de la commande (wait).
//   - noTTYEnv est exporté (via le script plutôt que cmd.Env pour
//     traverser aussi le sudo du mode sandboxé, qui réinitialise
//     l'environnement), GPG_TTY retiré.
func noTTYScript(command string) string {
	return "export " + strings.Join(noTTYEnv, " ") + "; unset GPG_TTY; " +
		"sh -c " + sandbox.ShellQuote(command) + " </dev/null & wait $!"
}

// truncateForNotify raccourcit s à max caractères, pour le corps d'une
// notification de bureau (jamais destinée à afficher une commande complète).
func truncateForNotify(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
