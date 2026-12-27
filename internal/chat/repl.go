// Package chat implémente le mode interactif console du harnais.
package chat

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"bot/internal/agent"
	"bot/internal/convo"
	"bot/internal/llm"
	"bot/internal/mdfmt"
	"bot/internal/ontology"
	"bot/internal/sandbox"
	"bot/internal/tools"
	"bot/internal/voice"
	"bot/internal/world"
)

// ToolsConfig paramètre les tools disponibles en mode chat.
type ToolsConfig struct {
	// HideThinking : n'affiche ni le raisonnement ni les appels d'outils
	// (conservés dans l'historique) ; seuls la réponse, les avertissements
	// et les erreurs restent visibles.
	HideThinking bool
	Enabled      bool
	// World : active le monde du harnais (voir internal/world) : journal des
	// appels d'outils, appels identiques non ré-exécutés.
	World bool
	// MCPConfigFile : configuration des serveurs MCP (voir internal/mcp).
	// "" = MCP désactivé.
	MCPConfigFile string
	// AllowedDirsFile : fichier partagé de répertoires accordés dynamiquement
	// (voir tools.DirPermissions.WithPersistence). Chaque nouvel accès
	// accordé en direct par l'utilisateur y est ajouté, et devient ainsi
	// aussi disponible pour le mode mail (qui relit ce même fichier, en
	// lecture seule).
	AllowedDirsFile string
	// WhitelistedCommandsFile : fichier de persistance des commandes
	// "as_real_user" autorisées une fois pour toutes (voir
	// tools.CommandWhitelist, paramètre "white_list" de run_shell). "" =
	// liste en mémoire seulement, pour la session.
	WhitelistedCommandsFile string
	// SandboxUserEnabled : exécute run_shell sous le compte système
	// restreint "llm" (internal/sandbox) plutôt que sous l'utilisateur
	// courant. La configuration est vérifiée (et effectuée si besoin, avec
	// confirmation) à chaque lancement.
	SandboxUserEnabled bool
	ShellTimeout       time.Duration
	// ShellMaxTimeout : borne supérieure du timeout que le modèle peut
	// demander pour une commande run_shell précise (voir
	// tools.ShellTool.MaxTimeout).
	ShellMaxTimeout time.Duration
	// ShellNotifyThreshold : voir tools.ShellTool.NotifyThreshold.
	ShellNotifyThreshold time.Duration
	// Claude* : voir tools.ClaudeTool (run_claude).
	ClaudeEnabled        bool
	ClaudeBin            string
	ClaudePermissionMode string
	ClaudeTimeout        time.Duration
	ClaudeMaxTimeout     time.Duration
	HTTPTimeout          time.Duration
	// BrowserFetchTimeout : voir tools.BrowserFetchTool.Timeout.
	BrowserFetchTimeout time.Duration
	MaxSteps            int
	// MaxConsecutiveShellFailures : voir agent.Run — <= 0 désactive.
	MaxConsecutiveShellFailures int
	// RealUserWindow : durée de la fenêtre ouverte par "as_real_user_window"
	// (voir tools.ShellTool.ConfirmRealUser) une fois confirmée — <= 0 =
	// valeur par défaut (5 min).
	RealUserWindow time.Duration
	// WorkspaceDir : répertoire toujours accessible en lecture/écriture pour
	// read_file/write_file (voir tools.DirPermissions.AlwaysAllow), sans
	// passer par request_directory_access.
	WorkspaceDir string
	// SandboxSSHKey : chemin d'une clé privée SSH de l'utilisateur réel,
	// rendue lisible par le compte sandbox pour que git (via run_shell)
	// puisse s'authentifier sur un dépôt distant — voir
	// config.SandboxSSHKey et sandbox.EnsureSSHKeyAccess. "" = désactivé.
	SandboxSSHKey string
	// Ontology : graphe de connaissances (voir internal/ontology). Non nil :
	// le tool query_ontology est proposé (si Enabled), et, si OntologyIdle > 0,
	// les concepts de la conversation y sont extraits après OntologyIdle sans
	// message de l'utilisateur.
	Ontology     *ontology.Store
	OntologyIdle time.Duration
	// CompactIdle : inactivité de l'utilisateur après laquelle le contexte
	// est compacté automatiquement (comme /compact). 0 = désactivé.
	CompactIdle time.Duration
	// OntologyOrphanAge : âge de purge des concepts orphelins par
	// /ontology clean (0 = pas de purge).
	OntologyOrphanAge time.Duration
	// StartupTasks : entretien lancé au démarrage de la session, avec une
	// explication à l'écran (voir agent.RunnableStartupTasks).
	StartupTasks []agent.StartupTask
	// Voice : commande vocale (voir internal/voice). Les transcriptions sont
	// traitées exactement comme des lignes tapées au clavier.
	Voice voice.Config
}

// chatLine est le résultat d'une lecture de ligne au clavier, transmis par
// la goroutine de lecture du terminal (voir plus bas) à la boucle
// principale. eof=true signale une fin de saisie (Ctrl+D ou erreur de
// lecture).
type chatLine struct {
	text string
	eof  bool
	// voice : la ligne vient de la commande vocale (voir internal/voice) ;
	// la réponse finale est alors lue à voix haute si la synthèse est active.
	voice bool
}

// queuedLine est un message mis en file d'attente pendant un tour, avec
// l'origine vocale de la ligne (voir chatLine.voice).
type queuedLine struct {
	text  string
	voice bool
}

// Run lance une boucle de lecture-évaluation-affichage sur la console.
// Commandes spéciales : /exit, /reset, /stats, /context, /compact, /ontology, et les
// commandes directes "!cmd" (voir direct.go : exécutées sans appel LLM).
//
// Si toolsCfg.Enabled, chaque tour passe par la boucle agentique
// (internal/agent) : les appels d'outils et leurs résultats sont affichés
// au fur et à mesure, nettement séparés (encadrés) du texte de réponse du
// modèle. Par défaut, read_file/write_file n'ont accès à aucun répertoire :
// le modèle doit appeler request_directory_access, ce qui déclenche ici une
// question interactive (o/N) à l'utilisateur — le verrouillage est appliqué
// dans les tools eux-mêmes (internal/tools.DirPermissions), pas par une
// simple instruction de prompt.
//
// Tapez ahead : chaque tour (réponse du modèle, y compris les éventuels
// appels d'outils) s'exécute en tâche de fond, ce qui permet de continuer à
// taper pendant qu'il tourne. Une ligne tapée pendant qu'un tour est en
// cours est soit mise en file d'attente (traitée automatiquement, dans
// l'ordre, dès que le tour courant se termine), soit — si le modèle demande
// une confirmation (permission de répertoire, mise en place du sandbox) —
// utilisée comme réponse à cette confirmation : voir terminalInput. Un seul
// tour à la fois est jamais exécuté, donc conv (*convo.Conversation) reste
// toujours accédée séquentiellement, sans verrou dédié. Un Ctrl+C pendant un
// tour annule ce tour et vide la file d'attente (voir doneCh ci-dessous) :
// il n'y a pas de façon d'annuler un seul message en file sans tout vider.
func Run(ctx context.Context, client *llm.Client, conv *convo.Conversation, toolsCfg ToolsConfig, in io.Reader, out io.Writer) error {
	// color est calculé sur la sortie d'origine : colorsEnabled fait un
	// type-assert vers *os.File, qui échouerait sur le syncWriter ci-dessous.
	color := colorizer(out)
	// liveCursor : même calcul, pour savoir si des séquences ANSI de
	// repositionnement de curseur (indicateur "thinking", voir
	// dispatchTurn) peuvent être utilisées sans polluer une sortie non
	// terminale (fichier, pipe, tests).
	liveCursor := colorsEnabled(out)
	// L'éditeur de ligne (édition + historique haut/bas) n'est activé que
	// si in est un vrai terminal interactif : sur une entrée redirigée
	// (pipe, fichier, tests), on garde bufio.Scanner tel quel. readLine()
	// unifie les deux : c'est la seule façon de lire une ligne dans tout le
	// reste de la fonction.
	//
	// À partir d'ici, plusieurs goroutines (streaming en tâche de fond, écho
	// clavier, boucle principale) écrivent potentiellement en parallèle vers
	// out : on le sérialise pour éviter des écritures entrelacées/coupées —
	// via console avec l'éditeur de ligne (qui garde en plus la saisie en
	// cours affichée en bas, sous la sortie, voir console.go), syncWriter
	// sinon.
	var editor *lineEditor
	var con *console
	if f, ok := in.(*os.File); ok && isTerminalFile(f) {
		con = newConsole(out, terminalWidth(f))
		if liveCursor {
			con.promptColor, con.inputColor = ansiInput, ansiInput
		}
		if ed, err := newLineEditor(f, con); err == nil {
			editor = ed
			out = con
		} else {
			con = nil
		}
		// Si stty échoue (terminal exotique), on retombe silencieusement
		// sur bufio.Scanner ci-dessous : pas d'historique/édition avancée,
		// mais le chat reste utilisable.
	}
	if editor == nil {
		out = &syncWriter{out: out}
	}

	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var scanErr error

	// Avec l'éditeur de ligne, la zone de saisie (prompt "> " compris) est
	// affichée en permanence en bas de l'écran par console, que le modèle
	// soit en train de répondre ou non : une même ligne tapée peut aussi bien
	// répondre à une confirmation qu'alimenter le prochain message de chat
	// ou la file d'attente (voir plus bas, terminalInput). Sans éditeur, le
	// prompt est affiché par la boucle principale (showPrompt).
	readLine := func() (string, bool) {
		if editor != nil {
			return editor.ReadLine("> ")
		}
		if !scanner.Scan() {
			scanErr = scanner.Err()
			return "", false
		}
		return scanner.Text(), true
	}

	// term arbitre, pour chaque ligne tapée, si elle répond à une
	// confirmation en attente (askYesNo, potentiellement appelée depuis la
	// tâche de fond d'un tour en cours) ou si elle doit être traitée comme
	// un message de chat (voir la goroutine de lecture plus bas).
	term := &terminalInput{}

	// askYesNo affiche prompt puis attend la prochaine ligne tapée comme
	// réponse, via term : sûr à appeler aussi bien depuis la boucle
	// principale (confirmations avant le début de la boucle, ex. sandbox,
	// avec le ctx de fond de Run — jamais annulé pendant cette fenêtre) que
	// depuis la tâche de fond d'un tour en cours (permission de répertoire
	// demandée par un appel d'outil, avec le reqCtx de ce tour). Le prompt
	// est affiché en violet : toute demande d'interaction utilisateur
	// (permission, confirmation) partage ce même code couleur.
	//
	// Respecte ctx : sans ça, un Ctrl+C pendant l'affichage de cette
	// question n'aurait aucun effet (annule bien reqCtx, mais la lecture
	// bloquante de term.Ask() ne s'en aperçoit jamais) — on resterait
	// bloqué là jusqu'à ce qu'une réponse soit tapée, sans aucun moyen de
	// s'en sortir au clavier.
	//
	// detail résume la demande pour la notification de bureau envoyée quand
	// la commande vocale est active (voiceSess) : on peut alors parler au bot
	// sans regarder le terminal, où s'affiche le détail complet.
	var voiceSess *voice.Session
	confirmBanner := func() {
		fmt.Fprintln(out, color(ansiBold+ansiMagenta, "\n━━━━ ⚠  CONFIRMATION REQUISE ━━━━"))
	}
	askYesNo := func(ctx context.Context, detail, prompt string) bool {
		if con != nil {
			// Zone de saisie : prompt et texte tapé en magenta gras, pour que
			// la réponse ne passe pas pour un message de chat ordinaire.
			style := ansiBold + ansiMagenta
			fmt.Fprintln(out, color(style, strings.TrimRight(prompt, " ")))
			defer con.restyle("⚠ [o/N] ", style, style)()
		} else {
			fmt.Fprint(out, color(ansiBold+ansiMagenta, prompt))
		}
		ch := term.Ask()
		if voiceSess != nil {
			voiceSess.AskNotify(detail)
		}
		select {
		case line := <-ch:
			return isYes(line)
		case <-ctx.Done():
			term.Cancel(ch)
			fmt.Fprintln(out, color(ansiYellow, "\n[demande annulée (Ctrl+C)]"))
			return false
		}
	}

	// realUserGrantWindow : durée de la fenêtre ouverte quand le modèle
	// demande explicitement "as_real_user_window" et que l'utilisateur
	// confirme (voir confirmRealUser) — une tâche qui enchaîne plusieurs
	// commandes sous l'identité réelle (ex: `glab auth login` puis une
	// vérification juste après) ne redemande pas à chaque appel tant que la
	// fenêtre est ouverte. Configurable (ToolsConfig.RealUserWindow) ;
	// volontairement court par défaut plutôt qu'une mémorisation permanente
	// comme DirPermissions : l'accès accordé ici est bien plus large
	// (n'importe quelle commande, pas un répertoire précis).
	realUserGrantWindow := toolsCfg.RealUserWindow
	if realUserGrantWindow <= 0 {
		realUserGrantWindow = 5 * time.Minute
	}
	var realUserGrantedUntil time.Time

	// confirmRealUser : voir tools.ShellTool.ConfirmRealUser. window indique
	// si le modèle demande l'ouverture d'une fenêtre de réutilisation
	// (as_real_user_window) ou une autorisation ponctuelle valable pour
	// cette seule commande.
	confirmRealUser := func(ctx context.Context, command string, window, whiteList bool) (bool, error) {
		if time.Now().Before(realUserGrantedUntil) {
			return true, nil
		}
		confirmBanner()
		fmt.Fprintln(out, color(ansiMagenta, "[run_shell] le modèle demande à exécuter cette commande sous l'identité réelle (hors sandbox, accès complet) :"))
		fmt.Fprintln(out, color(ansiMagenta, "  "+command))
		// Un seul message de portée, pour ne pas afficher "liste blanche" et
		// "ponctuelle" en même temps (white_list n'implique pas window).
		switch {
		case whiteList:
			fmt.Fprintln(out, color(ansiMagenta, "  ➜ PERMANENT (liste blanche) : répondre « o » autorise définitivement CETTE commande exacte, même aux prochains lancements, sans jamais redemander."))
		case window:
			fmt.Fprintln(out, color(ansiMagenta, fmt.Sprintf("  ➜ FENÊTRE %s : répondre « o » autorise toute commande sous l'identité réelle pendant ce délai, sans redemander.", realUserGrantWindow)))
		default:
			fmt.Fprintln(out, color(ansiMagenta, "  ➜ PONCTUEL : répondre « o » autorise uniquement cette exécution."))
		}
		if !askYesNo(ctx, "Commande sous l'identité réelle : "+command, "  autoriser ? [o/N] ") {
			return false, nil
		}
		if window {
			realUserGrantedUntil = time.Now().Add(realUserGrantWindow)
		}
		return true, nil
	}

	// confirmClaude : voir tools.ClaudeTool.Confirm — demandé à chaque
	// appel, Claude Code tournant hors sandbox sous l'identité réelle.
	confirmClaude := func(ctx context.Context, prompt, workDir string) (bool, error) {
		confirmBanner()
		fmt.Fprintln(out, color(ansiMagenta, fmt.Sprintf("[run_claude] le modèle demande à lancer Claude Code (hors sandbox, identité réelle) dans %s avec la tâche :", workDir)))
		for _, line := range strings.Split(prompt, "\n") {
			fmt.Fprintln(out, color(ansiMagenta, "  "+line))
		}
		return askYesNo(ctx, fmt.Sprintf("Lancer Claude Code dans %s : %s", workDir, prompt), "  autoriser ? [o/N] "), nil
	}

	// confirmBrowserChallenge : voir tools.BrowserFetchTool.WaitForUser — met
	// la requête en pause (même mécanisme et notification que les autres
	// confirmations) le temps que l'utilisateur résolve le défi anti-bot dans
	// son propre Chrome.
	confirmBrowserChallenge := func(ctx context.Context, host, command string) (bool, error) {
		confirmBanner()
		fmt.Fprintln(out, color(ansiMagenta, fmt.Sprintf("[browser_fetch] %s est protégé par une vérification anti-bot. Requête en pause, pour la débloquer :", host)))
		fmt.Fprintln(out, color(ansiMagenta, "  1. ouvre Chrome sur le profil du bot :"))
		fmt.Fprintln(out, color(ansiMagenta, "       "+command))
		fmt.Fprintln(out, color(ansiMagenta, "  2. résous la vérification, vérifie que la page s'affiche, puis FERME la fenêtre"))
		return askYesNo(ctx, "Résoudre la vérification anti-bot de "+host+" dans Chrome, puis confirmer", "  c'est fait ? (fenêtre fermée) [o/N] "), nil
	}

	var registry *tools.Registry
	// chatWorld : monde de la conversation courante (nil si désactivé),
	// remis à zéro par /new comme l'historique.
	var chatWorld *world.World
	if toolsCfg.Enabled {
		// shellAvailable : run_shell n'est proposé que si le sandbox n'est pas
		// requis, ou s'il a été mis en place avec succès — jamais de repli
		// silencieux vers une exécution non isolée quand l'utilisateur a
		// explicitement demandé le sandbox.
		shellAvailable := !toolsCfg.SandboxUserEnabled
		sandboxReady := false
		if toolsCfg.SandboxUserEnabled {
			if err := sandbox.Ensure(out, func(prompt string) bool { return askYesNo(ctx, "Mise en place du sandbox", prompt) }); err != nil {
				fmt.Fprintln(out, color(ansiRed, fmt.Sprintf("[sandbox] indisponible, run_shell ne sera pas proposé cette session : %v", err)))
			} else {
				sandboxReady = true
				shellAvailable = true
			}
		}

		perms := tools.NewDirPermissions(func(ctx context.Context, dir, reason string) (bool, error) {
			confirmBanner()
			fmt.Fprintln(out, color(ansiMagenta, fmt.Sprintf("[permission] le modèle demande l'accès au répertoire : %s", dir)))
			if reason != "" {
				fmt.Fprintln(out, color(ansiMagenta, fmt.Sprintf("  raison : %s", reason)))
			}
			if !askYesNo(ctx, "Accès au répertoire "+dir, "  autoriser ? [o/N] ") {
				return false, nil
			}
			if sandboxReady {
				if err := sandbox.GrantDirectory(dir); err != nil {
					return false, fmt.Errorf("échec de l'ouverture du répertoire au compte %q : %w", sandbox.User, err)
				}
			}
			return true, nil
		})
		if err := perms.WithPersistence(toolsCfg.AllowedDirsFile); err != nil {
			fmt.Fprintln(out, color(ansiRed, fmt.Sprintf("[avertissement: lecture des répertoires autorisés (%s): %v]", toolsCfg.AllowedDirsFile, err)))
		}
		// Le workspace du bot (et /tmp, pour les fichiers vraiment
		// éphémères — voir agent.WorkspacePrompt) sont toujours accessibles,
		// indépendamment des accès accordés en direct par l'utilisateur
		// (voir AlwaysAllow).
		gitConfigPath := ""
		homeDir := ""
		if toolsCfg.WorkspaceDir != "" {
			// "/tmp" explicitement : sur macOS, os.TempDir() est $TMPDIR
			// (/var/folders/..., privé à l'utilisateur), pas /tmp.
			perms.AlwaysAllow(toolsCfg.WorkspaceDir, "/tmp", os.TempDir())
			if sandboxReady {
				sshKey, err := sandbox.ResolveSSHKey(toolsCfg.WorkspaceDir, toolsCfg.SandboxSSHKey)
				if err != nil {
					fmt.Fprintln(out, color(ansiRed, fmt.Sprintf("[sandbox] échec de la préparation de la clé SSH dédiée : %v", err)))
				} else if err := sandbox.EnsureSSHKeyAccess(sshKey); err != nil {
					fmt.Fprintln(out, color(ansiRed, fmt.Sprintf("[sandbox] échec de l'octroi d'accès à la clé SSH (%s) : %v", sshKey, err)))
				}
				if err := sandbox.EnsureGitConfig(toolsCfg.WorkspaceDir, sshKey); err != nil {
					fmt.Fprintln(out, color(ansiRed, fmt.Sprintf("[sandbox] échec de la préparation de la config git (%s) : %v", toolsCfg.WorkspaceDir, err)))
				}
				// Doit être créé AVANT GrantDirectory : c'est ce dernier qui
				// pose rétroactivement les droits groupe nécessaires sur tout
				// ce qui existe déjà sous le workspace au moment où il
				// s'exécute (voir son commentaire) — un répertoire créé après
				// coup n'en bénéficierait pas.
				if err := sandbox.EnsureSandboxHome(toolsCfg.WorkspaceDir); err != nil {
					fmt.Fprintln(out, color(ansiRed, fmt.Sprintf("[sandbox] échec de la préparation du HOME sandbox (%s) : %v", toolsCfg.WorkspaceDir, err)))
				}
				if err := sandbox.GrantDirectory(toolsCfg.WorkspaceDir); err != nil {
					fmt.Fprintln(out, color(ansiRed, fmt.Sprintf("[sandbox] échec de l'ouverture du workspace (%s) au compte %q : %v", toolsCfg.WorkspaceDir, sandbox.User, err)))
				} else {
					gitConfigPath = sandbox.GitConfigPath(toolsCfg.WorkspaceDir)
					homeDir = sandbox.SandboxHomeDir(toolsCfg.WorkspaceDir)
				}
			}
		}

		toolList := []tools.Tool{
			&tools.ReadFileTool{Perms: perms},
			&tools.CreateFileTool{Perms: perms, Sandboxed: sandboxReady},
			&tools.EditJSONTool{Perms: perms, Sandboxed: sandboxReady},
			&tools.EditFileTool{Perms: perms, Sandboxed: sandboxReady},
			&tools.BrowserFetchTool{Timeout: toolsCfg.BrowserFetchTimeout, Perms: perms, Sandboxed: sandboxReady, WaitForUser: confirmBrowserChallenge},
			&tools.RequestDirectoryAccessTool{Perms: perms},
			&tools.ListDirTool{},
			&tools.SearchFilesTool{Perms: perms},
			&tools.MathTool{},
			&tools.DateTool{},
		}
		if toolsCfg.World {
			toolList = append(toolList, &tools.QueryWorldTool{}, &tools.InvalidateCallsTool{})
		}
		if shellAvailable {
			whitelist, err := tools.NewCommandWhitelist(toolsCfg.WhitelistedCommandsFile)
			if err != nil {
				fmt.Fprintln(out, color(ansiRed, fmt.Sprintf("[avertissement: %v]", err)))
			}
			toolList = append(toolList, &tools.ShellTool{Timeout: toolsCfg.ShellTimeout, MaxTimeout: toolsCfg.ShellMaxTimeout, NotifyThreshold: toolsCfg.ShellNotifyThreshold, Sandboxed: sandboxReady, Perms: perms, GitConfigPath: gitConfigPath, HomeDir: homeDir, RealUserWindow: realUserGrantWindow, ConfirmRealUser: confirmRealUser, Whitelist: whitelist})
		}
		if toolsCfg.ClaudeEnabled {
			if _, err := exec.LookPath(toolsCfg.ClaudeBin); err != nil {
				fmt.Fprintln(out, color(ansiYellow, fmt.Sprintf("[run_claude] %q introuvable dans le PATH, run_claude ne sera pas proposé cette session", toolsCfg.ClaudeBin)))
			} else {
				toolList = append(toolList, &tools.ClaudeTool{Bin: toolsCfg.ClaudeBin, PermissionMode: toolsCfg.ClaudePermissionMode, Timeout: toolsCfg.ClaudeTimeout, MaxTimeout: toolsCfg.ClaudeMaxTimeout, Perms: perms, Confirm: confirmClaude})
			}
		}
		if toolsCfg.Ontology != nil {
			toolList = append(toolList, &tools.QueryOntologyTool{Store: toolsCfg.Ontology}, &tools.AddNoteTool{Store: toolsCfg.Ontology}, &tools.AddConceptTool{Store: toolsCfg.Ontology},
				&tools.UpdateConceptTool{Store: toolsCfg.Ontology}, &tools.DeleteConceptTool{Store: toolsCfg.Ontology}, &tools.MergeConceptsTool{Store: toolsCfg.Ontology},
				&tools.UpdateRelationTool{Store: toolsCfg.Ontology}, &tools.DeleteRelationTool{Store: toolsCfg.Ontology},
				tools.NewConfirmRelationTool(toolsCfg.Ontology), tools.NewInfirmRelationTool(toolsCfg.Ontology))
		}
		mcpTools, mcpStatus, closeMCP := tools.LoadMCPToolsStatus(ctx, toolsCfg.MCPConfigFile, func(m string) {
			fmt.Fprintln(out, color(ansiYellow, "[avertissement: "+m+"]"))
		}, tools.MCPLoadOptions{Interactive: true, Notify: func(m string) {
			fmt.Fprintln(out, color(ansiYellow, m))
		}})
		defer closeMCP()
		if len(mcpStatus) == 0 && toolsCfg.MCPConfigFile != "" {
			fmt.Fprintln(out, color(ansiYellow, "Serveurs MCP : aucun configuré ("+toolsCfg.MCPConfigFile+")"))
		}
		if len(mcpStatus) > 0 {
			fmt.Fprintln(out, "Serveurs MCP :")
			for _, st := range mcpStatus {
				c := ansiGreen
				if !st.OK {
					c = ansiRed
				}
				if st.Disabled {
					c = ansiYellow
				}
				fmt.Fprintln(out, "  "+color(c, st.String()))
			}
		}
		toolList = append(toolList, mcpTools...)
		registry = tools.NewRegistry(toolList...)
		if toolsCfg.World && !registry.Empty() {
			chatWorld = world.New()
		}
		if !registry.Empty() {
			agent.AppendToolUsagePrompt(conv)
			if chatWorld != nil {
				agent.AppendWorldPrompt(conv)
			}
			if wd, err := os.Getwd(); err == nil {
				agent.AppendWorkingDirPrompt(conv, wd)
			}
		}
		if registry.Has(tools.QueryOntologyToolName) {
			agent.AppendOntologyPrompt(conv)
		}
		// Les définitions d'outils pèsent dans chaque requête : à compter
		// dans l'estimation (voir convo.Conversation.ToolsTokens).
		if specs := registry.Specs(); len(specs) > 0 {
			if raw, err := json.Marshal(specs); err == nil {
				conv.ToolsTokens = len(raw) / 3
			}
		}
	}

	// Animation d'attente : tant que le modèle travaille (tour, compaction,
	// ontologie), la ligne d'état au-dessus de la saisie porte un spinner, la
	// phase en cours et le temps écoulé. statusBase est la ligne de contexte
	// habituelle, que le spinner préfixe sans la remplacer.
	var (
		statusMu    sync.Mutex
		statusBase  string
		statusCode  string
		spinIdx     int
		workStart   time.Time
		working     atomic.Bool
		workLabel   atomic.Value // string
		verifyNote  atomic.Value // string : résultat de la dernière vérification de fin de tour
		spinnerOpts = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	)
	workLabel.Store("")
	verifyNote.Store("")
	pushStatus := func() {
		if con == nil || editor == nil {
			return
		}
		statusMu.Lock()
		defer statusMu.Unlock()
		text := statusBase
		if working.Load() {
			label, _ := workLabel.Load().(string)
			text = fmt.Sprintf("%s %s %ds  ·  %s", spinnerOpts[spinIdx%len(spinnerOpts)], label, int(time.Since(workStart).Seconds()), statusBase)
		} else if note, _ := verifyNote.Load().(string); note != "" {
			text = note + "  ·  " + statusBase
		}
		con.setStatus(text, statusCode)
	}
	setStatusBase := func(text, code string) {
		statusMu.Lock()
		statusBase, statusCode = text, code
		statusMu.Unlock()
		pushStatus()
	}
	// startWork / stopWork : bornent l'animation (appelées depuis la boucle
	// principale, avant de lancer la tâche de fond, et à sa fin).
	startWork := func(label string) {
		statusMu.Lock()
		workStart = time.Now()
		statusMu.Unlock()
		workLabel.Store(label)
		verifyNote.Store("")
		working.Store(true)
		pushStatus()
	}
	stopWork := func() {
		if working.Swap(false) {
			pushStatus()
		}
	}
	if liveCursor && con != nil && editor != nil {
		go func() {
			t := time.NewTicker(120 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if working.Load() {
						statusMu.Lock()
						spinIdx++
						statusMu.Unlock()
						pushStatus()
					}
				}
			}
		}()
	}

	promptIdle := color(ansiInput, "> ")
	// showPrompt : sans éditeur de ligne uniquement — avec, console affiche
	// déjà le prompt en permanence (voir readLine).
	showPrompt := func() {
		text, code := contextStatus(conv)
		if con != nil && editor != nil {
			setStatusBase(text, code)
		} else {
			fmt.Fprintln(out, color(code, text))
		}
		if editor == nil {
			fmt.Fprint(out, promptIdle)
		}
	}
	// refreshStatus met à jour la barre de contexte pendant un tour (appel
	// d'outil, génération en streaming) : sans ça, elle ne bougeait qu'au
	// retour du prompt. streamedChars : texte généré pas encore dans conv.
	// Appelée depuis la goroutine du tour, qui est aussi la seule à modifier
	// conv pendant ce temps.
	var lastStatusRefresh time.Time
	refreshStatus := func(streamedChars int, force bool) {
		if con == nil || editor == nil {
			return
		}
		if !force && time.Since(lastStatusRefresh) < 200*time.Millisecond {
			return
		}
		lastStatusRefresh = time.Now()
		text, code := contextStatusExtra(conv, streamedChars/4)
		setStatusBase(text, code)
	}
	errorLine := func(format string, a ...any) {
		fmt.Fprintln(out, color(ansiRed, fmt.Sprintf(format, a...)))
	}
	// reqErrorLine distingue une requête annulée par Ctrl+C (attendu, pas
	// une vraie erreur) d'une erreur normale.
	reqErrorLine := func(err error) {
		if errors.Is(err, context.Canceled) {
			fmt.Fprintln(out, color(ansiRed, "\n[requête annulée (Ctrl+C)]"))
			return
		}
		errorLine("\n[erreur LLM: %v]", err)
	}

	// editor.restore (no-op si editor est nil) doit s'exécuter sur TOUT
	// chemin de sortie, y compris l'arrêt immédiat par Ctrl+C (os.Exit saute
	// les defer, d'où le passage explicite à newInterruptController).
	defer editor.restore()
	interrupt := newInterruptController(func() {
		editor.restore()
		// os.Exit saute les defer de main : retire ici les ACL de traversée
		// du sandbox (voir sandbox.ReleaseTraversal).
		if err := sandbox.ReleaseTraversal(); err != nil {
			log.Printf("sandbox: retrait des ACL de traversée: %v", err)
		}
	})

	// runCommand traite line si c'est une commande spéciale. Retourne
	// handled=true si line était une commande (à ne donc pas traiter comme
	// un message de chat), et exit=true si le programme doit se terminer.
	// N'est appelée que quand aucun tour n'est en cours (conv accédée sans
	// verrou dédié, voir le commentaire de Run).
	runCommand := func(line string) (handled, exit bool) {
		if isThinkCommand(line) {
			runThinkCommand(out, client, strings.Fields(line)[1:])
			return true, false
		}
		if isWorldCommand(line) {
			runWorldCommand(out, chatWorld)
			return true, false
		}
		switch line {
		case "/exit", "/quit":
			return true, true
		case "/new", "/reset":
			conv.Reset()
			if chatWorld != nil {
				chatWorld = world.New()
			}
			fmt.Fprintln(out, "[historique vidé]")
			return true, false
		case "/stats":
			basis := "estimé (~4 car./token)"
			if conv.TokensAreExact() {
				basis = "exact (usage API)"
			} else if conv.LastKnownTokens > 0 {
				basis = "exact + estimation du dernier message"
			}
			fmt.Fprintf(out, "[messages=%d tokens~=%d/%d (%s)]\n", len(conv.Messages), conv.EstimateTokens(), conv.MaxContextTokens, basis)
			return true, false
		case "/context":
			runContextCommand(out, conv)
			return true, false
		case "/unload":
			if toolsCfg.Ontology != nil {
				// Modèle d'embeddings local (en RAM dans ce processus, distinct
				// du modèle du serveur d'inférence) : libéré aussi.
				if err := toolsCfg.Ontology.ReleaseEmbedder(); err != nil {
					errorLine("[déchargement du modèle d'embeddings: %v]", err)
				}
			}
			if err := client.TryUnloadModel(ctx); err != nil {
				errorLine("[déchargement modèle: %v]", err)
			} else {
				fmt.Fprintln(out, color(ansiGreen, "[modèle déchargé avec succès]"))
			}
			return true, false
		}
		return false, false
	}

	// doneCh signale la fin du tour en cours (succès, erreur, ou annulation
	// par Ctrl+C — auquel cas la valeur transmise est true). Bufferisé à 1 :
	// dispatchTurn n'est jamais rappelée avant que la précédente n'ait
	// signalé sa fin (voir la boucle principale), donc jamais plus d'un
	// envoi en attente.
	doneCh := make(chan bool, 1)
	// turnVerify : annulation de la vérification de fin de tour du tour en
	// cours, déclenchée par tout nouveau message de l'utilisateur.
	var turnVerify *agent.VerifyCanceller

	// dispatchTurn ajoute line à la conversation et exécute le tour
	// (réponse du modèle, avec ou sans outils) en tâche de fond, pour ne pas
	// bloquer la boucle principale : elle reste ainsi libre de continuer à
	// recevoir des lignes tapées (mise en file d'attente, ou réponse à une
	// confirmation demandée par un appel d'outil de ce tour). L'appelant
	// doit s'assurer qu'aucun autre tour n'est déjà en cours.
	dispatchTurn := func(line string, spoken bool) {
		// speak lit la réponse FINALE à voix haute, seulement pour un message
		// dicté : ni le raisonnement ni les appels d'outils n'y passent.
		speak := func(reply string) {
			if spoken && voiceSess != nil {
				voiceSess.Speak(reply)
			}
		}
		// reqCtx est propre à ce tour : un Ctrl+C pendant son exécution
		// n'annule que lui (endReq désarme l'annulation dès qu'il se
		// termine, pour qu'un Ctrl+C ultérieur au prompt quitte le
		// programme au lieu de casser silencieusement les tours
		// suivants). Armé ICI, de façon synchrone, avant le go : armé dans la
		// goroutine, un Ctrl+C tapé juste après l'envoi arrivait avant
		// l'armement et tuait le programme au lieu d'annuler le tour.
		reqCtx, endReq := interrupt.begin(ctx)
		vc := &agent.VerifyCanceller{}
		turnVerify = vc
		startWork("thinking")
		go func() {
			cancelled := false
			defer func() { doneCh <- cancelled }()
			defer func() {
				if r := recover(); r != nil {
					cancelled = false
					errorLine("[panic interne : %v]\n%s", r, debug.Stack())
				}
			}()
			defer endReq()

			// Changement de date après une longue pause : on compacte puis on
			// met à jour la date du prompt système (le cache du serveur est
			// de toute façon invalidé par ce changement).
			if now := time.Now(); conv.DateStale(now, agent.DatePrompt(now)) {
				if _, err := conv.Compact(reqCtx, client); err != nil {
					if errors.Is(err, context.Canceled) {
						cancelled = true
						return
					}
					errorLine("[avertissement: échec de la compaction (changement de date): %v]", err)
				} else {
					fmt.Fprintln(out, color(ansiGray, "[contexte compacté : nouvelle date]"))
				}
				conv.RefreshDate(agent.DatePrompt(now))
			}

			// Concepts clés de la demande retrouvés dans l'ontologie, ajoutés
			// comme « mémoire » (voir ontology.Store.Annotate).
			annotated, recalled := toolsCfg.Ontology.AnnotateNames(reqCtx, line)
			conv.AddUser(annotated)
			if toolsCfg.Ontology != nil {
				fmt.Fprintln(out, color(ansiGray, "["+strings.Join(recalled, ", ")+"]"))
			}

			// streamed : état de l'affichage en streaming — dernier type de
			// fragment affiché (raisonnement ou réponse), pour n'imprimer
			// l'en-tête "┄ réflexion" qu'au début d'un bloc de raisonnement
			// et séparer celui-ci de la réponse qui suit. streamAfterEvent
			// : dernier affichage = un bloc d'outil/avertissement, dont la
			// réponse qui suit est séparée par une ligne vide.
			const (
				streamNone = iota
				streamAfterEvent
				streamReasoning
				streamContent
			)
			streamed := streamNone
			// Tableaux markdown : réalignés (cadre, retour à la ligne) sur un
			// vrai terminal seulement ; sortie redirigée = texte brut inchangé.
			var content io.Writer = out
			var tables *mdfmt.StreamWriter
			if liveCursor {
				width := func() int { return 0 }
				if con != nil {
					width = con.w
				}
				tables = mdfmt.NewStreamWriter(out, mdfmt.Options{Width: width, Unicode: true, Bold: true})
				content = tables
			}
			streamedChars := 0
			onReasoning := func(d string) {
				streamedChars += len(d)
				refreshStatus(streamedChars, false)
				if toolsCfg.HideThinking {
					return
				}
				if tables != nil && streamed == streamContent {
					_ = tables.Flush()
				}
				if streamed != streamReasoning {
					fmt.Fprint(out, color(ansiGray, "\n┄ réflexion\n┆ "))
					streamed = streamReasoning
				}
				fmt.Fprint(out, color(ansiGray, strings.ReplaceAll(d, "\n", "\n┆ ")))
			}
			onContent := func(d string) {
				streamedChars += len(d)
				refreshStatus(streamedChars, false)
				switch streamed {
				case streamReasoning:
					fmt.Fprint(out, "\n\n")
				case streamAfterEvent:
					fmt.Fprint(out, "\n")
				}
				streamed = streamContent
				fmt.Fprint(content, d)
			}
			// endStream termine la ligne en cours après un streaming, pour
			// que la suite (prompt, message d'erreur) démarre proprement.
			endStream := func() {
				if tables != nil {
					_ = tables.Flush()
				}
				if streamed == streamReasoning || streamed == streamContent {
					fmt.Fprintln(out)
				}
				streamed = streamNone
			}

			if !registry.Empty() {
				runCtx := reqCtx
				runCtx = agent.WithVerifyCanceller(runCtx, vc)
				turnMark := 0
				if chatWorld != nil {
					runCtx = world.WithWorld(runCtx, chatWorld)
					turnMark = chatWorld.Mark()
				}
				reply, _, err := agent.Run(runCtx, client, conv, registry, toolsCfg.MaxSteps, toolsCfg.MaxConsecutiveShellFailures, true, func(e agent.Event) {
					switch e.Kind {
					case agent.EventReasoningDelta:
						workLabel.Store("thinking")
						onReasoning(e.Result)
						return
					case agent.EventContentDelta:
						workLabel.Store("answering")
						onContent(e.Result)
						return
					case agent.EventPhase:
						switch e.Result {
						case agent.PhaseVerifiedOK:
							workLabel.Store("✓ announced calls done")
							verifyNote.Store("✓ announced calls done")
						case agent.PhaseVerifiedMissing:
							workLabel.Store("⚠ announced calls missing")
							verifyNote.Store("⚠ announced calls missing")
						default:
							workLabel.Store("checking calls")
							verifyNote.Store("")
						}
						return
					case agent.EventToolCall:
						workLabel.Store("tool " + e.Tool)
					case agent.EventToolResult:
						workLabel.Store("thinking")
					}
					if toolsCfg.HideThinking {
						switch e.Kind {
						case agent.EventToolCall, agent.EventToolResult, agent.EventReasoning:
							return
						}
					}
					endStream()
					streamedChars = 0
					refreshStatus(0, true)
					code := ansiYellow // appel d'outil
					switch {
					case e.Kind == agent.EventReasoning:
						code = ansiGray // commentaire du modèle avant ses tool_calls
					case e.Kind == agent.EventToolResult:
						code = ansiGreen // résultat d'outil
						if e.Err != nil {
							code = ansiRed // résultat en erreur
						}
					}
					fmt.Fprint(out, color(code, e.Format()))
					streamed = streamAfterEvent
				})
				endStream()
				if chatWorld != nil {
					if tree := chatWorld.TurnTree(turnMark); tree != "" {
						fmt.Fprintln(out, color(ansiGray, tree))
					}
				}
				if err != nil {
					cancelled = errors.Is(err, context.Canceled)
					reqErrorLine(err)
					return
				}
				speak(reply)
				return
			}

			if compacted, err := conv.CompactIfNeeded(reqCtx, client); err != nil {
				errorLine("[avertissement: échec de la compaction du contexte: %v]", err)
			} else if compacted {
				fmt.Fprintln(out, "[contexte compacté automatiquement]")
			}
			// Filet de sécurité de dernier recours : voir le commentaire de
			// convo.Conversation.EnsureFitsContext.
			if dropped := conv.EnsureFitsContext(); dropped > 0 {
				errorLine("[avertissement: contexte encore trop grand après compaction : %d message(s) le plus ancien(s) supprimé(s) sans résumé]", dropped)
			}

			// Même signalement des relances automatiques que agent.Run
			// (EventWarning) : le texte partiel déjà affiché va être suivi
			// d'une nouvelle réponse complète.
			streamCtx := llm.WithRetryNotifier(reqCtx, func(attempt, max int, err error) {
				endStream()
				fmt.Fprint(out, color(ansiYellow, agent.Event{Kind: agent.EventWarning, Result: agent.RetryWarning(attempt, max, err)}.Format()))
				streamed = streamAfterEvent
			})
			msg, usage, err := client.ChatCompletionStream(streamCtx, conv.Full(), nil, llm.StreamCallbacks{OnContent: onContent, OnReasoning: onReasoning})
			endStream()
			if err != nil {
				cancelled = errors.Is(err, context.Canceled)
				reqErrorLine(err)
				return
			}

			reply := msg.Content
			if msg.FinishReason == llm.FinishReasonLoop {
				errorLine("[avertissement: boucle de répétition détectée : génération interrompue]")
				if strings.TrimSpace(reply) == "" {
					reply = "[réponse interrompue : boucle de répétition détectée]"
				}
			} else if msg.FinishReason == llm.FinishReasonLength {
				errorLine("[avertissement: réponse interrompue par la limite de tokens de sortie (max_tokens=%d, voir LLM_MAX_TOKENS) : le modèle est peut-être parti en boucle]", client.MaxTokens)
				if strings.TrimSpace(reply) == "" {
					reply = "[réponse interrompue : limite de tokens de sortie atteinte]"
				}
			}
			conv.AddAssistant(reply)
			conv.RecordUsage(usage)
			speak(reply)
		}()
	}

	var ontologyCancel context.CancelFunc // non nil pendant /ontology

	// dispatchCompact force une compaction (résumé, en
	// parallèle — voir convo.Conversation.Compact) comme si le seuil venait
	// d'être atteint, puis le filet de sécurité de dernier recours (voir
	// EnsureFitsContext), en tâche de fond comme dispatchTurn : un appel LLM,
	// ne doit donc pas bloquer la boucle principale. Contrairement à
	// dispatchTurn, ne touche jamais conv.Messages via AddUser : "/compact"
	// n'est pas un message envoyé au modèle. Une compaction automatique
	// (auto) est abandonnée si l'utilisateur écrit pendant ce temps
	// (ontologyCancel), pour ne pas retarder sa requête ; son message est
	// alors traité à la fin, la file d'attente étant conservée.
	dispatchCompact := func(auto bool) {
		ictx, endReq := interrupt.begin(ctx)
		reqCtx, cancelCompact := context.WithCancel(ictx)
		startWork("compacting")
		if auto {
			ontologyCancel = cancelCompact
		}
		go func() {
			cancelled := false
			defer func() { doneCh <- cancelled }()
			defer func() {
				if r := recover(); r != nil {
					cancelled = false
					errorLine("[panic interne : %v]\n%s", r, debug.Stack())
				}
			}()
			defer endReq()
			defer cancelCompact()

			compacted, err := conv.Compact(reqCtx, client)
			if err != nil {
				if auto && errors.Is(err, context.Canceled) && ictx.Err() == nil {
					fmt.Fprintln(out, color(ansiYellow, "[compaction automatique abandonnée : nouvelle demande]"))
					return
				}
				cancelled = errors.Is(err, context.Canceled)
				reqErrorLine(err)
				return
			}
			switch {
			case compacted && auto:
				fmt.Fprintln(out, color(ansiGray, "[contexte compacté après inactivité]"))
			case compacted:
				fmt.Fprintln(out, "[contexte compacté manuellement]")
			case !auto:
				fmt.Fprintln(out, "[rien à compacter : historique trop court, ou tout fait partie d'un même groupe d'appel d'outil]")
			}
			// Même filet de sécurité qu'après une compaction automatique :
			// voir le commentaire de convo.Conversation.EnsureFitsContext.
			if dropped := conv.EnsureFitsContext(); dropped > 0 {
				errorLine("[avertissement: contexte encore trop grand après compaction : %d message(s) le plus ancien(s) supprimé(s) sans résumé]", dropped)
			}
		}()
	}

	// dispatchOntology exécute /ontology [clean [apply]] en tâche de fond
	// (l'arbitrage des doublons est un appel LLM), comme dispatchCompact.
	// Si l'utilisateur envoie un nouveau message pendant ce temps, l'analyse
	// est abandonnée (ontologyCancel) sans être relancée.
	dispatchOntology := func(args []string) {
		scratchDir := "" // vide : répertoire temporaire du système
		if toolsCfg.WorkspaceDir != "" {
			scratchDir = filepath.Join(toolsCfg.WorkspaceDir, "scratchpad")
		}
		ictx, endReq := interrupt.begin(ctx)
		reqCtx, cancelOnto := context.WithCancel(ictx)
		startWork("memory")
		ontologyCancel = cancelOnto
		go func() {
			cancelled := false
			defer func() { doneCh <- cancelled }()
			defer func() {
				if r := recover(); r != nil {
					cancelled = false
					errorLine("[panic interne : %v]\n%s", r, debug.Stack())
				}
			}()
			defer endReq()
			defer cancelOnto()

			if err := runOntologyCommand(reqCtx, out, toolsCfg.Ontology, &ontology.Distiller{Store: toolsCfg.Ontology, Client: client}, args, toolsCfg.OntologyOrphanAge, scratchDir); err != nil {
				if errors.Is(err, context.Canceled) && ictx.Err() == nil {
					// Abandon demandé par un nouveau message : pas une
					// annulation par Ctrl+C, la file d'attente est conservée.
					fmt.Fprintln(out, color(ansiYellow, "[analyse ontologique abandonnée : nouvelle demande]"))
					return
				}
				cancelled = errors.Is(err, context.Canceled)
				reqErrorLine(err)
			}
		}()
	}

	// dispatchDirect exécute une commande directe ("!cmd") en tâche de fond
	// (peut être longue, ou demander une confirmation), sans aucun appel
	// LLM : la sortie est affichée puis ajoutée à la conversation comme
	// message utilisateur, pour que le modèle la connaisse au tour suivant.
	dispatchDirect := func(line string) {
		reqCtx, endReq := interrupt.begin(ctx) // synchrone : voir dispatchTurn
		go func() {
			cancelled := false
			defer func() { doneCh <- cancelled }()
			defer func() {
				if r := recover(); r != nil {
					cancelled = false
					errorLine("[panic interne : %v]\n%s", r, debug.Stack())
				}
			}()
			defer endReq()

			output, err := runDirectCommand(reqCtx, line)
			if err != nil {
				cancelled = errors.Is(err, context.Canceled)
				errorLine("[commande directe: %v]", err)
			}
			if strings.TrimSpace(output) != "" {
				fmt.Fprintln(out, color(ansiGreen, strings.TrimRight(output, "\n")))
			}
			if cancelled {
				return
			}
			conv.AddUser(formatDirectContext(line, output, err))
			fmt.Fprintln(out, color(ansiGray, "[sortie ajoutée au contexte]"))
		}()
	}

	// cmdTurn : le dernier élément traité est une commande /… (pas une
	// interaction : ne réarme ni compaction ni extraction ontologique).
	cmdTurn := false

	// dispatchOrHandle traite line comme une commande spéciale si elle en
	// est une, sinon lance un tour via dispatchTurn. dispatched=true signale
	// qu'un tour a été lancé (donc que la boucle principale ne doit pas
	// réafficher le prompt tout de suite : il faut attendre doneCh).
	dispatchOrHandle := func(line string, spoken bool) (dispatched, exit bool) {
		cmdTurn = isQueueCommand(line)
		if isDirectCommand(line) {
			dispatchDirect(line)
			return true, false
		}
		if line == "/compact" {
			dispatchCompact(false)
			return true, false
		}
		if isOntologyCommand(line) {
			dispatchOntology(strings.Fields(line)[1:])
			return true, false
		}
		if handled, ex := runCommand(line); handled {
			return false, ex
		}
		dispatchTurn(line, spoken)
		return true, false
	}

	// chatLinesCh reçoit les lignes tapées qui ne répondent pas à une
	// confirmation en attente (voir term). Bufferisé pour ne jamais bloquer
	// la goroutine de lecture, y compris si la boucle principale est
	// momentanément occupée à autre chose (ex. les confirmations affichées
	// avant même le début de la boucle, plus haut).
	chatLinesCh := make(chan chatLine, 64)
	go func() {
		// Un panic ici (autre goroutine que celle du REPL) ne passerait pas par
		// le defer editor.restore() de la boucle principale : terminal laissé en
		// mode brut. On le restaure, puis le panic repart tel quel.
		defer func() {
			if r := recover(); r != nil {
				editor.restore()
				panic(r)
			}
		}()
		for {
			rawLine, ok := readLine()
			if !ok {
				// Débloque une éventuelle confirmation en attente (réponse
				// "non" par défaut, comme le faisait déjà l'ancien
				// readLine() sur ok=false) avant de signaler la fin de
				// saisie à la boucle principale.
				term.Dispatch("")
				chatLinesCh <- chatLine{eof: true}
				return
			}
			if term.Dispatch(rawLine) {
				chatLinesCh <- chatLine{text: rawLine}
			}
		}
	}()

	// voiceCtx : extrait récent de la conversation pour la correction des
	// transcriptions. conv n'est lue que par la boucle principale (sans
	// verrou) : celle-ci en publie une copie texte à chaque fin de tour.
	var voiceCtx atomic.Value
	voiceCtx.Store("")
	refreshVoiceCtx := func() {
		if toolsCfg.Voice.Correct {
			voiceCtx.Store(voice.RecentContext(conv.Messages, 6, 400))
		}
	}

	// Commande vocale : chaque transcription suit le même chemin qu'une
	// ligne tapée (réponse à une confirmation en attente, sinon message de
	// chat ou commande, mis en file si un tour est en cours).
	if toolsCfg.Voice.Enabled {
		sess, err := voice.Start(ctx, toolsCfg.Voice)
		if err != nil {
			fmt.Fprintln(out, color(ansiRed, fmt.Sprintf("[voix] désactivée : %v", err)))
		} else {
			voiceSess = sess
			defer sess.Close()
			fmt.Fprintln(out, color(ansiCyan, "[voix] active : `bot voice toggle` (raccourci global) pour parler."))
			if tts := toolsCfg.Voice.TTS; tts != nil {
				if _, err := exec.LookPath(tts.Cmd[0]); err != nil {
					fmt.Fprintln(out, color(ansiYellow, fmt.Sprintf("[voix] lecture des réponses indisponible : %q introuvable dans le PATH (voir VOICE_TTS_CMD)", tts.Cmd[0])))
				} else {
					fmt.Fprintln(out, color(ansiCyan, "[voix] les réponses aux messages dictés sont lues à voix haute (`bot voice stop` pour couper, VOICE_TTS_ENABLED=false pour désactiver)."))
				}
			}
			go func() {
				defer func() {
					if r := recover(); r != nil {
						editor.restore()
						panic(r)
					}
				}()
				for {
					select {
					case text := <-sess.Transcripts():
						// Une confirmation (« oui ») n'a rien à corriger et doit
						// rester immédiate.
						if toolsCfg.Voice.Correct && !isYes(text) {
							if fixed := voice.Correct(ctx, client, voiceCtx.Load().(string), text); fixed != text {
								fmt.Fprintln(out, color(ansiCyan, "  [transcription corrigée : « "+text+" »]"))
								text = fixed
							}
						}
						fmt.Fprintln(out, color(ansiInput, "🎙 "+text))
						if term.Dispatch(text) {
							select {
							case chatLinesCh <- chatLine{text: text, voice: true}:
							case <-sess.Done():
								return
							}
						}
					case err := <-sess.Errors():
						fmt.Fprintln(out, color(ansiRed, "[voix] "+err.Error()))
					case <-sess.Done():
						return
					}
				}
			}()
		}
	}

	fmt.Fprintln(out, "Harnais LLM — mode interactif. Tapez /exit pour quitter, /new (ou /reset) pour vider l'historique, /compact pour compacter maintenant, !cmd pour exécuter une commande sans le modèle (!help).")
	// Startup maintenance (memory cleanup, tool-announcement onboarding...):
	// while it runs, prompting is disabled (see startupBusy) and the prompt
	// only appears once it is over.
	startupRun := agent.RunnableStartupTasks(client, registry, toolsCfg.StartupTasks)
	var startupBusy atomic.Bool
	if len(startupRun) == 0 {
		showPrompt()
	}

	var queue []queuedLine
	busy := false
	eofPending := false

	// Extraction du graphe de connaissances en période d'inactivité :
	// idleC se déclenche OntologyIdle après la dernière interaction (message
	// de l'utilisateur, ou fin de la réponse du modèle — un tour long ne
	// doit pas compter comme de l'inactivité). L'extraction tourne en tâche
	// de fond sur une copie des nouveaux messages, et est annulée dès que
	// l'utilisateur écrit pour ne pas retarder sa requête sur le serveur LLM.
	var (
		distiller     *ontology.Distiller
		idleTimer     *time.Timer
		idleC         <-chan time.Time
		distilling    bool
		distillCancel context.CancelFunc
		dirty         bool         // interaction depuis la dernière extraction
		lastDistilled *llm.Message // dernier message déjà analysé
	)
	type distillResult struct {
		stats ontology.Stats
		err   error
		last  llm.Message
	}
	distillCh := make(chan distillResult, 1)
	if toolsCfg.Ontology != nil && toolsCfg.OntologyIdle > 0 {
		distiller = &ontology.Distiller{Store: toolsCfg.Ontology, Client: client}
		idleTimer = time.NewTimer(toolsCfg.OntologyIdle)
		idleTimer.Stop()
		idleC = idleTimer.C
		defer idleTimer.Stop()
	}
	armIdle := func() {
		if idleTimer != nil {
			idleTimer.Reset(toolsCfg.OntologyIdle)
		}
	}

	// Compaction automatique après CompactIdle d'inactivité (mêmes règles
	// que l'extraction ontologique : un tour long ne compte pas). Une seule
	// fois par période d'inactivité (compactTimer n'est réarmé que par une
	// interaction). Si l'extraction ontologique est en cours, on diffère :
	// la compaction supprimerait les messages qu'elle analyse.
	var (
		compactTimer   *time.Timer
		compactC       <-chan time.Time
		idleCompacting bool
	)
	if toolsCfg.CompactIdle > 0 {
		compactTimer = time.NewTimer(toolsCfg.CompactIdle)
		compactTimer.Stop()
		compactC = compactTimer.C
		defer compactTimer.Stop()
	}
	armCompact := func() {
		if compactTimer != nil {
			compactTimer.Reset(toolsCfg.CompactIdle)
		}
	}

	if tasks := startupRun; len(tasks) > 0 {
		busy = true
		startupBusy.Store(true)
		ictx, endReq := interrupt.begin(ctx)
		reqCtx, cancelStartup := context.WithCancel(ictx)
		startWork(tasks[0].Label)
		go func() {
			cancelled := false
			defer func() { doneCh <- cancelled }()
			defer startupBusy.Store(false)
			defer func() {
				if r := recover(); r != nil {
					cancelled = false
					errorLine("[internal panic: %v]\n%s", r, debug.Stack())
				}
			}()
			defer endReq()
			defer cancelStartup()
			for _, t := range tasks {
				workLabel.Store(t.Label)
				summary, err := t.Run(reqCtx)
				if err != nil {
					cancelled = errors.Is(err, context.Canceled)
					errorLine("[startup] failed: %v", err)
					if cancelled {
						return
					}
					continue
				}
				if summary != "" {
					fmt.Fprintln(out, color(ansiGray, "[startup] "+summary))
				}
			}
		}()
	}

	for {
		select {
		case <-compactC:
			switch {
			case busy:
				// Une tâche (re)arme le timer à sa fin : rien à faire.
			case distilling:
				compactTimer.Reset(30 * time.Second)
			default:
				idleCompacting = true
				busy = true
				dispatchCompact(true)
			}

		case <-idleC:
			if busy || distilling || !dirty {
				continue
			}
			fresh := ontology.Since(conv.Messages, lastDistilled)
			if len(fresh) == 0 {
				dirty = false
				continue
			}
			snapshot := slices.Clone(fresh)
			tail := snapshot[len(snapshot)-1]
			dctx, cancel := context.WithCancel(ctx)
			distillCancel, distilling, dirty = cancel, true, false
			go func() {
				res := distillResult{last: tail}
				// Toujours répondre sur distillCh, même sur panic : sinon
				// "distilling" resterait vrai pour toujours.
				defer func() {
					if r := recover(); r != nil {
						res.err = fmt.Errorf("panic: %v", r)
					}
					cancel()
					distillCh <- res
				}()
				res.stats, res.err = distiller.Run(dctx, snapshot)
			}()

		case r := <-distillCh:
			distilling = false
			switch {
			case errors.Is(r.err, context.Canceled):
				// Interrompue par un message de l'utilisateur : dirty est
				// déjà revenu à true, on réessaiera après la prochaine pause.
			case r.err != nil:
				dirty = true
				fmt.Fprintln(out, color(ansiYellow, fmt.Sprintf("[ontologie: %v]", r.err)))
			default:
				last := r.last
				lastDistilled = &last
				if !r.stats.Empty() {
					fmt.Fprintln(out, color(ansiGray, "[ontologie: "+r.stats.String()+"]"))
				}
			}

		case cl := <-chatLinesCh:
			if cl.eof {
				eofPending = true
				if !busy {
					if scanErr != nil {
						return scanErr
					}
					return nil
				}
				continue
			}
			line := strings.TrimSpace(cl.text)
			if startupBusy.Load() {
				if line != "" {
					fmt.Fprintln(out, color(ansiYellow, "[startup] input disabled until done"))
				}
				continue
			}
			if line == "" {
				if !busy {
					showPrompt()
				}
				continue
			}
			// Une commande /… (ex. /unload) n'est pas une interaction : elle
			// ne doit ni réarmer les minuteurs d'inactivité (sinon /unload
			// relance une compaction, qui recharge le modèle) ni marquer la
			// conversation comme modifiée pour l'ontologie.
			// /unload va plus loin : il libère le modèle, donc les minuteurs
			// DÉJÀ armés (par le dernier vrai message) sont désarmés aussi,
			// et une extraction en cours est annulée — sinon ils expirent
			// juste après et rechargent le modèle (extraction, compaction).
			// Le prochain message les réarme ; dirty reste inchangé, les
			// messages non analysés le seront alors (ontology.Since).
			if line == "/unload" {
				if idleTimer != nil {
					idleTimer.Stop()
				}
				if compactTimer != nil {
					compactTimer.Stop()
				}
				if distillCancel != nil {
					distillCancel()
				}
			}
			if !isQueueCommand(line) {
				if distiller != nil {
					dirty = true
					if distillCancel != nil {
						distillCancel()
					}
					armIdle()
				}
				armCompact()
			}
			if ontologyCancel != nil && !isQueueCommand(line) {
				ontologyCancel()
			}
			if turnVerify != nil && !isQueueCommand(line) {
				turnVerify.Cancel()
			}
			if busy && isWorldCommand(line) {
				// Lecture seule du journal (verrou interne au monde) : utile
				// justement pendant un tour long ; inutile de la faire attendre.
				runWorldCommand(out, chatWorld)
				continue
			}
			if busy {
				queue = append(queue, queuedLine{text: line, voice: cl.voice})
				fmt.Fprintln(out, color(ansiCyan, "  [mis en file d'attente, traité après la réponse en cours]"))
				continue
			}
			dispatched, exit := dispatchOrHandle(line, cl.voice)
			if exit {
				return nil
			}
			busy = dispatched
			if !dispatched {
				refreshVoiceCtx()
				showPrompt()
			}

		case cancelled := <-doneCh:
			busy = false
			stopWork()
			ontologyCancel = nil
			turnVerify = nil
			refreshVoiceCtx()
			if idleCompacting {
				idleCompacting = false // pas de nouvelle compaction sans interaction
				armIdle()
			} else if !cmdTurn {
				armIdle()
				armCompact()
			}
			if cancelled && len(queue) > 0 {
				queue = nil
				fmt.Fprintln(out, color(ansiYellow, "[file d'attente vidée après annulation]"))
			}
			for len(queue) > 0 {
				// Une commande en file (/new, /compact, /exit...) est traitée
				// seule, à sa place : fusionner des messages de part et
				// d'autre d'un /new, par exemple, changerait le sens.
				if isQueueCommand(queue[0].text) {
					next := queue[0]
					queue = queue[1:]
					fmt.Fprintln(out, color(ansiInput, "> "+next.text))
					dispatched, exit := dispatchOrHandle(next.text, next.voice)
					if exit {
						return nil
					}
					if dispatched {
						busy = true
						break
					}
					continue
				}
				// Messages de chat consécutifs en file : fusionnés en un seul
				// envoi, plutôt qu'un tour complet par message — typiquement
				// des précisions ajoutées au fil de l'eau pendant la réponse
				// précédente, que le modèle doit lire ensemble.
				n := 1
				for n < len(queue) && !isQueueCommand(queue[n].text) {
					n++
				}
				batch := queue[:n]
				queue = queue[n:]
				// Les messages tapés peuvent être loin en arrière dans le
				// défilement du terminal (le tour précédent a pu produire
				// beaucoup de sortie) : on les rappelle au moment où leur
				// traitement démarre (même couleur que la saisie).
				texts := make([]string, len(batch))
				spoken := false
				for i, l := range batch {
					fmt.Fprintln(out, color(ansiInput, "> "+l.text))
					texts[i] = l.text
					spoken = spoken || l.voice
				}
				if n > 1 {
					fmt.Fprintln(out, color(ansiCyan, fmt.Sprintf("  [%d messages en attente fusionnés en un seul envoi]", n)))
				}
				dispatchTurn(strings.Join(texts, "\n\n"), spoken)
				busy = true
				break
			}
			if !busy {
				if eofPending {
					if scanErr != nil {
						return scanErr
					}
					return nil
				}
				showPrompt()
			}
		}
	}
}

// isYes indique si line répond oui à une confirmation. Tolérant à la
// sortie d'une transcription vocale (« Oui. », « Ouais ! »).
func isYes(line string) bool {
	answer := strings.ToLower(strings.TrimFunc(line, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r)
	}))
	switch answer {
	case "o", "oui", "ouais", "y", "yes":
		return true
	}
	return false
}

// isQueueCommand indique si line (déjà nettoyée des espaces) est une
// commande spéciale du mode chat (voir runCommand/dispatchOrHandle) plutôt
// qu'un message pour le modèle — utilisé pour ne jamais la fusionner avec
// des messages en file d'attente. À tenir à jour avec runCommand.
func isQueueCommand(line string) bool {
	if isDirectCommand(line) {
		return true
	}
	switch line {
	case "/exit", "/quit", "/new", "/reset", "/stats", "/context", "/compact", "/unload":
		return true
	}
	return isOntologyCommand(line) || isThinkCommand(line) || isWorldCommand(line)
}
