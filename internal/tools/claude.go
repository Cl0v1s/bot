package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// claudeNonInteractivePrompt est ajouté au prompt système de Claude Code
// (--append-system-prompt) à chaque appel : en mode -p, personne n'est là
// pour répondre à une question, qui terminerait simplement l'exécution sans
// que la tâche soit faite.
const claudeNonInteractivePrompt = "You are running in non-interactive mode, driven by another agent: nobody can answer your questions. Ask NO questions and request no confirmation or clarification. Do the requested task directly, all the way through, making reasonable choices yourself when something is ambiguous. End with a concise summary of what you did, the choices you made, and anything that failed or remains to be done."

// ClaudeTool délègue une tâche à Claude Code en mode non interactif
// (`claude -p`), dans un répertoire de travail donné.
//
// Toujours exécuté sous l'identité réelle, jamais sous le compte sandbox :
// Claude Code a besoin des identifiants de l'utilisateur (dans son vrai
// HOME), absents du HOME sandbox. C'est donc un contournement du sandbox au
// même titre que run_shell "as_real_user" — d'où Confirm, et le fait que le
// mode mail ne le propose pas quand le sandbox est requis (voir main.go).
type ClaudeTool struct {
	// Bin : exécutable Claude Code. "" = "claude" (recherché dans le PATH).
	Bin string

	// PermissionMode : valeur de --permission-mode (voir `claude --help`).
	// "" = "auto". Combiné à --permission-prompts none : tout ce qui
	// nécessiterait une confirmation est refusé automatiquement plutôt que
	// de bloquer l'exécution en attendant une réponse qui ne viendra pas.
	PermissionMode string

	Timeout        time.Duration // <= 0 = 10 min
	MaxTimeout     time.Duration // plafond de "timeout_seconds", <= 0 = 30 min
	MaxOutputBytes int           // <= 0 = 20000
	Dir            string        // répertoire de travail par défaut (défaut: cwd du processus)

	// Perms : si non nil, vérifié avant chaque exécution pour le répertoire
	// de travail, comme run_shell.
	Perms *DirPermissions

	// Confirm : si non nil, appelé avant CHAQUE exécution avec le prompt et
	// le répertoire de travail ; false = exécution refusée. nil = pas de
	// confirmation (ex: mode mail sans sandbox, où run_shell tourne déjà
	// sous l'identité réelle sans confirmation).
	Confirm func(ctx context.Context, prompt, workDir string) (bool, error)
}

func (t *ClaudeTool) Name() string { return "run_claude" }

func (t *ClaudeTool) bin() string {
	if t.Bin != "" {
		return t.Bin
	}
	return "claude"
}

func (t *ClaudeTool) permissionMode() string {
	if t.PermissionMode != "" {
		return t.PermissionMode
	}
	return "auto"
}

func (t *ClaudeTool) effectiveTimeout() time.Duration {
	if t.Timeout > 0 {
		return t.Timeout
	}
	return 10 * time.Minute
}

func (t *ClaudeTool) effectiveMaxTimeout() time.Duration {
	if t.MaxTimeout > 0 {
		return t.MaxTimeout
	}
	return 30 * time.Minute
}

func (t *ClaudeTool) Description() string {
	return fmt.Sprintf("USE THIS TOOL ONLY if the user EXPLICITLY asks you, in their message, to call on Claude Code (e.g. \"ask Claude\", \"run Claude Code\", \"use run_claude\") — NEVER on your own initiative, even for a coding task that seems suited to it, even if your other tools fail: in that case, do the task yourself with your other tools, or explain the problem to the user. An ordinary coding request is NOT a request to use Claude Code. Hands a problem to Claude Code, an autonomous coding agent, in non-interactive mode in a given directory: it does the task directly, without asking questions, and returns its answer (what it did). Claude Code has NO knowledge of the conversation: \"prompt\" must be a self-contained brief presenting the user's problem or goal and the useful context (what the user wants to achieve and why, relevant files/paths/commands/errors, what you have already observed or tried, stated constraints and preferences). Do not merely copy the user's message, but do not distort their intent and do not invent anything: do not add requirements they did not state. Once the result is received, show the user Claude Code's answer as is, in full, without rephrasing or summarizing it. Runs under the user's real identity, outside the sandbox (permission mode %q). Default timeout %s, adjustable via \"timeout_seconds\" up to %s. Each call starts from scratch, with no memory of previous calls.", t.permissionMode(), t.effectiveTimeout(), t.effectiveMaxTimeout())
}

func (t *ClaudeTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"prompt": {"type": "string", "description": "Self-contained brief for Claude Code: the user's problem or goal, plus the useful context (files, errors, what has already been observed or tried, constraints). Claude Code cannot see the conversation. Do not distort the user's intent and do not invent requirements. Call this tool only if the user explicitly asked to go through Claude Code."},
			"working_dir": {"type": "string", "description": "ABSOLUTE path of the directory in which Claude Code works (typically the root of the relevant repository). Optional: defaults to the bot's working directory."},
			"timeout_seconds": {"type": "integer", "description": "Timeout for this task, in seconds. Optional, capped by the configuration.", "minimum": 1}
		},
		"required": ["prompt"],
		"additionalProperties": false
	}`)
}

type claudeArgs struct {
	Prompt         string `json:"prompt"`
	WorkingDir     string `json:"working_dir"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

// commandArgs retourne les arguments passés à Claude Code. Le prompt n'en
// fait pas partie : il est transmis sur l'entrée standard (voir Call), ce
// qui évite qu'un prompt commençant par "-" soit pris pour une option.
func (t *ClaudeTool) commandArgs() []string {
	return []string{
		"-p",
		"--output-format", "text",
		"--permission-mode", t.permissionMode(),
		"--permission-prompts", "none",
		"--append-system-prompt", claudeNonInteractivePrompt,
	}
}

func (t *ClaudeTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var args claudeArgs
	if err := decodeArgs(argsJSON, &args); err != nil {
		return "", err
	}
	if strings.TrimSpace(args.Prompt) == "" {
		return "", fmt.Errorf(`parameter "prompt" required`)
	}

	workDir := args.WorkingDir
	if workDir != "" {
		if err := requireAbsolutePath("working_dir", workDir); err != nil {
			return "", err
		}
	} else if workDir = t.Dir; workDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("determining the working directory: %w", err)
		}
		workDir = wd
	}
	if info, err := os.Stat(workDir); err != nil || !info.IsDir() {
		return "", fmt.Errorf("working directory %q not found or invalid", workDir)
	}

	if t.Perms != nil {
		granted, err := t.Perms.RequestAccess(ctx, workDir, "exécution de Claude Code (run_claude) dans ce répertoire")
		if err != nil {
			return "", fmt.Errorf("checking access to %q: %w", workDir, err)
		}
		if !granted {
			return "", fmt.Errorf("access denied to working directory %q — Claude Code not launched", workDir)
		}
	}

	if t.Confirm != nil {
		granted, err := t.Confirm(ctx, args.Prompt, workDir)
		if err != nil {
			return "", fmt.Errorf("confirming the launch of Claude Code: %w", err)
		}
		if !granted {
			return "", fmt.Errorf("launch of Claude Code refused by the user")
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

	cmd := exec.CommandContext(cctx, t.bin(), t.commandArgs()...)
	cmd.Dir = workDir
	cmd.Stdin = strings.NewReader(args.Prompt)
	// Même traitement que run_shell (voir ses commentaires) : détaché du
	// terminal, et tout le groupe de processus tué au timeout — Claude Code
	// lance lui-même des sous-processus (shell, serveurs MCP...).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = 5 * time.Second
	cmd.Cancel = func() error {
		if pid := cmd.Process.Pid; pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
		return cmd.Process.Kill()
	}

	// stdout (la réponse de Claude Code) et stderr séparés : stderr n'est
	// renvoyé qu'en cas d'échec, pour ne pas mêler du bruit technique à la
	// réponse que le modèle doit afficher telle quelle.
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	maxBytes := t.MaxOutputBytes
	if maxBytes <= 0 {
		maxBytes = 20000
	}
	output := bytes.TrimSpace(stdout.Bytes())
	var b strings.Builder
	b.WriteString("Claude Code's answer (to be shown to the user as is, in full, without rephrasing):\n\n")
	if len(output) > maxBytes {
		// Garde la FIN plutôt que le début : le résumé final de Claude Code
		// est ce qui compte.
		b.WriteString("[... beginning of the answer truncated ...]\n")
		output = output[len(output)-maxBytes:]
	}
	if len(output) == 0 {
		b.WriteString("[no answer]")
	}
	b.Write(output)
	if runErr != nil {
		if errOut := bytes.TrimSpace(stderr.Bytes()); len(errOut) > 0 {
			if len(errOut) > 4000 {
				errOut = errOut[len(errOut)-4000:]
			}
			b.WriteString("\n\n[Claude Code error output]\n")
			b.Write(errOut)
		}
	}
	if cctx.Err() == context.DeadlineExceeded {
		b.WriteString(fmt.Sprintf("\n[Claude Code interrupted after %s (timeout) — partial changes may have been made in %s]", timeout, workDir))
	} else if runErr != nil {
		b.WriteString(fmt.Sprintf("\n[Claude Code finished with error: %v]", runErr))
	}
	return b.String(), nil
}
