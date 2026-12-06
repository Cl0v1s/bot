package main

import (
	"context"
	_ "embed" // pour go:embed defaultEnvContent ci-dessous
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"bot/internal/agent"
	"bot/internal/chat"
	"bot/internal/config"
	"bot/internal/convo"
	"bot/internal/llm"
	"bot/internal/localembed"
	"bot/internal/localnlp"
	"bot/internal/logic"
	"bot/internal/mailbot"
	"bot/internal/mcp"
	"bot/internal/ontology"
	"bot/internal/plan"
	"bot/internal/sandbox"
	"bot/internal/skills"
	"bot/internal/smtpclient"
	"bot/internal/tools"
	"bot/internal/voice"
)

// defaultEnvContent : contenu du fichier de config créé au tout premier
// lancement (voir config.EnsureConfigFile) — le même .env.example que celui
// versionné à la racine du dépôt, embarqué dans le binaire pour qu'il soit
// disponible même une fois le dépôt source absent de la machine cible (le
// binaire est censé pouvoir tourner seul).
//
//go:embed .env.example
var defaultEnvContent []byte

func main() {
	// Toujours dans le workspace, jamais relatif au répertoire courant (voir
	// config.ConfigFilePath) : lancer ./bot depuis un dossier différent d'une
	// fois sur l'autre ne doit pas faire "perdre" la configuration. Créé avec
	// des valeurs d'exemple si c'est la toute première fois qu'il est cherché
	// à cet emplacement.
	configPath := config.ConfigFilePath()
	if err := config.EnsureConfigFile(configPath, defaultEnvContent); err != nil {
		log.Fatalf("initialisation de la configuration (%s): %v", configPath, err)
	}
	if err := config.LoadDotEnv(configPath); err != nil {
		log.Fatalf("chargement de %s: %v", configPath, err)
	}
	cfg := config.Load()

	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}
	// Client du socket de contrôle vocal : doit répondre instantanément
	// (lancé par un raccourci clavier), donc avant tout le reste.
	if os.Args[1] == "voice" {
		os.Exit(runVoiceCommand(os.Args[2:]))
	}

	// Le workspace (et son sous-répertoire skills/) est créé au démarrage et
	// toujours accessible en lecture/écriture au modèle (voir
	// tools.DirPermissions.AlwaysAllow ci-dessous), qu'il s'agisse du mode
	// chat ou du mode mail, sans passer par request_directory_access.
	if err := os.MkdirAll(cfg.SkillsDir(), 0o755); err != nil {
		log.Fatalf("création du workspace %q: %v", cfg.WorkspaceDir, err)
	}
	// scratchpad/ : fichiers de travail du modèle lui-même (voir
	// agent.WorkspacePrompt) — créé dès le démarrage comme skills/, pour
	// qu'il existe avant même que le modèle y écrive quoi que ce soit.
	if err := os.MkdirAll(cfg.ScratchpadDir(), 0o755); err != nil {
		log.Fatalf("création du scratchpad %q: %v", cfg.ScratchpadDir(), err)
	}
	// Le bot démarre toujours dans son scratchpad : c'est son répertoire
	// courant par défaut (run_shell, run_claude, chemins relatifs), annoncé
	// au modèle par agent.AppendWorkingDirPrompt. Chemins rendus absolus
	// avant le chdir pour ne pas casser les chemins relatifs de la config.
	if abs, err := filepath.Abs(cfg.WorkspaceDir); err == nil {
		cfg.WorkspaceDir = abs
	}
	if err := os.Chdir(cfg.ScratchpadDir()); err != nil {
		log.Fatalf("cd vers le scratchpad %q: %v", cfg.ScratchpadDir(), err)
	}
	// Le dossier skills/ contient toujours d'office une skill expliquant
	// comment en déclarer de nouvelles (voir skills.EnsureDefaults).
	// Skills : chargées et annoncées, mais lues via l'outil load_skill (qui
	// les convertit en plan Prolog validé, voir internal/plan). Le rappel
	// agent.skillgate reste débranché (WithSkills(nil) plus bas).
	const skillsEnabled = true
	// Outils généraux (shell, fichiers, http...) : réactivés (selon
	// CHAT_TOOLS_ENABLED / MAIL_TOOLS_ENABLED).
	const toolsEnabled = true
	// Idem pour les serveurs MCP (indépendant de toolsEnabled : MCP reste coupé
	// même si des outils sont rebranchés). true pour les recharger.
	const mcpEnabled = false
	mcpConfigPath := ""
	if mcpEnabled {
		mcpConfigPath = filepath.Join(cfg.WorkspaceDir, mcp.ConfigFileName)
	}
	var loadedSkills []skills.Skill
	if skillsEnabled {
		if err := skills.EnsureDefaults(cfg.SkillsDir()); err != nil {
			log.Printf("création de la skill par défaut (%s): %v", cfg.SkillsDir(), err)
		}
		var err error
		loadedSkills, err = skills.Load(cfg.SkillsDir())
		if err != nil {
			log.Printf("chargement des skills (%s): %v", cfg.SkillsDir(), err)
		}
	}
	systemPrompt := cfg.SystemPrompt
	if summary := skills.SummaryWithLoad(loadedSkills); summary != "" {
		systemPrompt += "\n\n" + summary
	}
	// Ajoutés systématiquement (indépendant des outils, contrairement à
	// agent.ToolUsagePrompt qui n'est ajouté que si des outils sont
	// effectivement proposés) : voir agent.ReflectionPrompt/WorkspacePrompt.
	systemPrompt += "\n\n" + agent.ReflectionPrompt
	systemPrompt += "\n\n" + agent.TypoPrompt
	systemPrompt += "\n\n" + agent.DatePrompt(time.Now())
	systemPrompt += "\n\n" + agent.WorkspacePrompt(cfg.WorkspaceDir, cfg.SkillsDir(), cfg.ScratchpadDir(), skillsEnabled)

	client := llm.New(cfg.LLMBaseURL, cfg.LLMAPIKey, cfg.LLMModel)
	client.HTTPClient.Timeout = cfg.LLMTimeout
	client.ContextTokens = cfg.ContextMaxTokens
	client.Parallel = cfg.LLMParallel
	client.CacheRAMMiB = cfg.LLMCacheRAMMiB
	client.DisableVision = cfg.LLMDisableVision
	client.MaxTokens = cfg.LLMMaxTokens
	client.EnableThinking = cfg.LLMEnableThinking
	client.ReasoningEffort = cfg.LLMReasoningEffort
	client.MaxRetries = cfg.LLMMaxRetries

	// Dans le workspace, pas relatif au répertoire depuis lequel ./bot est
	// lancé : sinon, lancer le programme depuis un dossier différent d'une
	// fois sur l'autre fait "oublier" les répertoires déjà accordés (rien à
	// voir avec le workspace lui-même, qui a un chemin absolu stable).
	allowedDirsFile := filepath.Join(cfg.WorkspaceDir, tools.DefaultAllowedDirsFile)
	whitelistFile := filepath.Join(cfg.WorkspaceDir, tools.DefaultWhitelistedCommandsFile)

	// Graphe de connaissances (voir internal/ontology) : indisponible =
	// simple avertissement, le reste du programme fonctionne sans.
	// Système de décision Prolog (voir internal/logic) : tout en mémoire, le
	// temps de la session. Ses providers fichiers (exists, readable, listed,
	// read...) passent par les mêmes permissions de répertoires que les tools
	// fichiers (lecture seule, non interactif : un chemin non accordé reste
	// « unknown », et un chemin protégé — .env, ~/.ssh — est refusé).
	logicPerms := tools.NewDirPermissions(nil)
	if err := logicPerms.WithPersistence(allowedDirsFile); err != nil {
		log.Printf("logic: permissions de répertoires: %v", err)
	}
	logicPerms.AlwaysAllow(cfg.WorkspaceDir, "/tmp", os.TempDir())
	// Plans (load_skill, complex_task) : le gestionnaire sert aussi de
	// fournisseur de faits « LLM » au moteur (sous-agent vérificateur).
	planMgr := plan.NewManager(plan.Config{
		Client:    client,
		Skills:    loadedSkills,
		CacheFile: filepath.Join(cfg.WorkspaceDir, sandbox.PlanCacheFileName),
		NewConv: func(system string) *convo.Conversation {
			c := convo.New(system, cfg.ContextMaxTokens, cfg.ContextCompactAt, cfg.ContextKeepLastMsg)
			c.MaskAt, c.KeepToolResults = cfg.ContextMaskAt, cfg.ContextKeepToolRes
			return c
		},
	})
	logicEngine, err := logic.New(logic.WithFSGuard(logicPerms.CheckPathRead), logic.WithAsker(planMgr.Ask))
	if err != nil {
		log.Fatalf("système logique: %v", err)
	}
	planMgr.SetEngine(logicEngine)
	var ontoStore *ontology.Store
	if cfg.OntologyEnabled && (os.Args[1] == "chat" || os.Args[1] == "mail") {
		st, err := ontology.Open(cfg.OntologyFile())
		if err != nil {
			log.Printf("ontologie désactivée: %v", err)
		} else {
			ontoStore = st
			defer st.Close()
			if cfg.OntologyEmbeddingModel != "" {
				emb := &localembed.Local{Dir: filepath.Join(cfg.WorkspaceDir, "embeddings"), Model: cfg.OntologyEmbeddingModel, IdleTimeout: 5 * time.Minute}
				defer emb.Close()
				st.Embedder = emb
				st.RelationSimilarity = cfg.OntologyRelationSimilarity
			}
			// NER/POS sur CPU pour le rappel automatique de la mémoire (REPL et
			// mode mail) : téléchargés (~250 Mo, une fois) et chargés en tâche
			// de fond dès le démarrage, pour que le premier message n'attende
			// pas ; déchargés après 5 min d'inactivité, rechargés à la demande.
			if cfg.OntologyNERModel != "" || cfg.OntologyPOSModel != "" {
				tg := &localnlp.Tagger{Dir: filepath.Join(cfg.WorkspaceDir, "nlp"), NERModel: cfg.OntologyNERModel, POSModel: cfg.OntologyPOSModel, IdleTimeout: 5 * time.Minute}
				defer tg.Close()
				st.Tagger = tg
				go func() {
					if err := tg.Warmup(context.Background()); err != nil {
						log.Printf("ontologie: NER/POS indisponibles, heuristiques seules: %v", err)
					}
				}()
			}
			if cfg.OntologyCleanOnStart {
				rep, err := st.Clean(context.Background(), ontology.CleanOptions{
					Apply:        true,
					OrphanMaxAge: time.Duration(cfg.OntologyOrphanDays) * 24 * time.Hour,
				})
				switch {
				case err != nil:
					log.Printf("ontologie: nettoyage au démarrage échoué: %v", err)
				case rep.Applied:
					log.Printf("ontologie: nettoyage au démarrage : %s (sauvegarde : %s)", rep.Summary(), rep.BackupPath)
				}
			}
		}
	}

	if cfg.SandboxUserEnabled && (os.Args[1] == "chat" || os.Args[1] == "mail") {
		// ACL de traversée (home compris) laissées par un processus précédent
		// mort sans nettoyage ; celles de cette session sont retirées à la
		// sortie. Rejouées à la demande par GrantDirectory (voir sandbox.ReleaseTraversal).
		if err := sandbox.ReleaseTraversal(); err != nil {
			log.Printf("sandbox: nettoyage des ACL de traversée résiduelles: %v", err)
		}
		defer func() {
			if err := sandbox.ReleaseTraversal(); err != nil {
				log.Printf("sandbox: retrait des ACL de traversée: %v", err)
			}
		}()
	}

	switch os.Args[1] {
	case "chat":
		conv := convo.New(systemPrompt, cfg.ContextMaxTokens, cfg.ContextCompactAt, cfg.ContextKeepLastMsg)
		conv.MaskAt, conv.KeepToolResults = cfg.ContextMaskAt, cfg.ContextKeepToolRes

		var tts *voice.Speaker
		if cfg.VoiceTTSEnabled && len(cfg.VoiceTTSCmd) > 0 {
			tts = &voice.Speaker{Cmd: cfg.VoiceTTSCmd}
		}
		toolsCfg := chat.ToolsConfig{
			Enabled:                     toolsEnabled && cfg.ChatToolsEnabled,
			Logic:                       logicEngine,
			Plan:                        planMgr,
			MCPConfigFile:               mcpConfigPath,
			AllowedDirsFile:             allowedDirsFile,
			WhitelistedCommandsFile:     whitelistFile,
			SandboxUserEnabled:          cfg.SandboxUserEnabled,
			ShellTimeout:                cfg.ToolsShellTimeout,
			ShellMaxTimeout:             cfg.ToolsShellMaxTimeout,
			ShellNotifyThreshold:        cfg.ToolsShellNotifyThreshold,
			ClaudeEnabled:               cfg.ToolsClaudeEnabled,
			ClaudeBin:                   cfg.ToolsClaudeBin,
			ClaudePermissionMode:        cfg.ToolsClaudePermissionMode,
			ClaudeTimeout:               cfg.ToolsClaudeTimeout,
			ClaudeMaxTimeout:            cfg.ToolsClaudeMaxTimeout,
			HTTPTimeout:                 cfg.ToolsHTTPTimeout,
			BrowserFetchTimeout:         cfg.ToolsBrowserFetchTimeout,
			MaxSteps:                    cfg.AgentMaxSteps,
			MaxConsecutiveShellFailures: cfg.AgentMaxConsecutiveShellFailures,
			RealUserWindow:              cfg.AgentRealUserWindow,
			WorkspaceDir:                cfg.WorkspaceDir,
			SandboxSSHKey:               cfg.SandboxSSHKey,
			Ontology:                    ontoStore,
			OntologyIdle:                cfg.OntologyIdle,
			CompactIdle:                 cfg.CompactIdle,
			OntologyOrphanAge:           time.Duration(cfg.OntologyOrphanDays) * 24 * time.Hour,
			Voice: voice.Config{
				Enabled: cfg.VoiceEnabled,
				Recorder: voice.Recorder{
					Cmd:              cfg.VoiceRecordCmd,
					MaxDuration:      cfg.VoiceMaxDuration,
					SilenceStop:      cfg.VoiceSilenceStop,
					SilenceThreshold: cfg.VoiceSilenceThreshold,
				},
				STT: voice.STT{
					BaseURL:  cfg.LLMBaseURL,
					APIKey:   cfg.LLMAPIKey,
					Model:    cfg.STTModel,
					Language: cfg.STTLanguage,
					Engine:   cfg.STTEngine,
					Device:   cfg.STTDevice,
				},
				TTS:     tts,
				Correct: cfg.VoiceCorrect,
			},
		}
		// Pas de contexte dérivé d'un signal ici : chat.Run gère lui-même
		// Ctrl+C/SIGTERM (annulation de la requête en cours si une requête
		// est en cours, sortie immédiate sinon). Un ctx pré-annulé par un
		// premier signal casserait silencieusement toutes les requêtes
		// suivantes.
		if err := chat.Run(agent.WithToolGate(agent.WithSkills(context.Background(), nil), planMgr), client, conv, toolsCfg, os.Stdin, os.Stdout); err != nil {
			log.Fatalf("mode chat: %v", err)
		}

	case "mail":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		if err := cfg.RequireMail(); err != nil {
			log.Fatalf("configuration invalide: %v", err)
		}
		smtp := &smtpclient.Client{
			Host:     cfg.SMTPHost,
			Port:     cfg.SMTPPort,
			User:     cfg.SMTPUser,
			Password: cfg.SMTPPassword,
			From:     cfg.SMTPFrom,
			TLSMode:  cfg.SMTPTLSMode,
		}
		opts := mailbot.Options{
			IMAPHost:     cfg.IMAPHost,
			IMAPPort:     cfg.IMAPPort,
			IMAPTLS:      cfg.IMAPTLS,
			IMAPUser:     cfg.IMAPUser,
			IMAPPassword: cfg.IMAPPassword,
			IMAPMailbox:  cfg.IMAPMailbox,
			SMTP:         smtp,
			PollInterval: cfg.PollInterval,
			SystemPrompt: systemPrompt,

			ContextMaxTokens:   cfg.ContextMaxTokens,
			ContextCompactAt:   cfg.ContextCompactAt,
			ContextKeepLast:    cfg.ContextKeepLastMsg,
			ContextMaskAt:      cfg.ContextMaskAt,
			ContextKeepToolRes: cfg.ContextKeepToolRes,
			Ontology:           ontoStore,

			AllowFrom:    cfg.MailAllowFrom,
			MaxBodyChars: cfg.MailMaxBodyChars,
			RequireDKIM:  cfg.MailRequireDKIM,

			AgentMaxSteps:                    cfg.AgentMaxSteps,
			AgentMaxConsecutiveShellFailures: cfg.AgentMaxConsecutiveShellFailures,
		}
		if toolsEnabled && cfg.MailToolsEnabled {
			// Mode mail : pas d'humain pour approuver une demande d'accès en
			// direct (grant=nil) — request_directory_access y renverra donc
			// toujours un refus explicite. Les répertoires accessibles sont
			// exactement ceux accordés dynamiquement ailleurs (typiquement
			// via le mode chat), relus depuis le fichier partagé à chaque
			// cycle de poll (voir pollOnce) : le mode mail ne peut jamais lui
			// -même en ajouter. ATTENTION : le corps du mail est un contenu
			// non fiable (voir MAIL_ALLOW_FROM, lui-même vulnérable au
			// spoofing de l'en-tête From) — exposer run_shell (et run_claude
			// hors sandbox) ici est un vecteur d'exécution de code par
			// injection de prompt, accepté en connaissance de cause à la
			// demande explicite de l'opérateur de ce bot.
			perms := tools.NewDirPermissions(nil)
			if err := perms.WithPersistence(allowedDirsFile); err != nil {
				log.Printf("mode mail: lecture des répertoires autorisés: %v", err)
			}
			// Le workspace (et /tmp, pour les fichiers vraiment éphémères —
			// voir agent.WorkspacePrompt) reste accessible même après un
			// Refresh() (voir pollOnce), contrairement aux répertoires
			// accordés dynamiquement.
			// "/tmp" explicitement : sur macOS, os.TempDir() est $TMPDIR
			// (/var/folders/..., privé à l'utilisateur), pas /tmp.
			perms.AlwaysAllow(cfg.WorkspaceDir, "/tmp", os.TempDir())

			toolList := []tools.Tool{
				&tools.ReadFileTool{Perms: perms},
				&tools.BrowserFetchTool{Timeout: cfg.ToolsBrowserFetchTimeout},
				&tools.RequestDirectoryAccessTool{Perms: perms},
				// list_dir n'est soumis à aucune permission (voir son
				// commentaire) : n'expose que des noms d'entrées, jamais de
				// contenu, jugé acceptable même piloté par un mail entrant
				// non fiable (voir l'avertissement MAIL_TOOLS_ENABLED
				// ci-dessus).
				&tools.ListDirTool{},
				// search_files : mêmes permissions que read_file (voir son commentaire).
				&tools.SearchFilesTool{Perms: perms},
				// math : calcul pur, aucun effet de bord ni accès externe.
				&tools.MathTool{},
			}
			if ontoStore != nil {
				// add_note aussi en mode mail, à la demande de l'opérateur : le
				// contenu d'un mail étant non fiable, un expéditeur autorisé
				// peut pousser le modèle à consigner une note persistante
				// (voir le README, section Ontologie).
				toolList = append(toolList, &tools.QueryOntologyTool{Store: ontoStore}, &tools.AddNoteTool{Store: ontoStore}, &tools.AddConceptTool{Store: ontoStore},
					// Modification/suppression de concepts et relations, aussi
					// à la demande de l'opérateur : mêmes réserves qu'add_note,
					// et un expéditeur autorisé peut ici faire effacer des
					// éléments de la mémoire.
					&tools.UpdateConceptTool{Store: ontoStore}, &tools.DeleteConceptTool{Store: ontoStore},
					&tools.UpdateRelationTool{Store: ontoStore}, &tools.DeleteRelationTool{Store: ontoStore},
					tools.NewConfirmRelationTool(ontoStore), tools.NewInfirmRelationTool(ontoStore))
			}

			// run_shell en mode mail : jamais de repli silencieux vers une
			// exécution non isolée. Si SANDBOX_USER_ENABLED est actif,
			// le sandbox doit déjà avoir été configuré (typiquement en ayant
			// lancé le mode chat au moins une fois) — mode mail n'ayant pas
			// de console, il ne peut pas demander le mot de passe sudo requis
			// pour le mettre en place lui-même. Sinon, run_shell n'est pas
			// proposé du tout cette session.
			shellAvailable := !cfg.SandboxUserEnabled
			sandboxReady := false
			if cfg.SandboxUserEnabled {
				if sandbox.Ready() {
					sandboxReady = true
					shellAvailable = true
				} else {
					log.Printf("mode mail: sandbox %q non configuré (lancez le mode chat au moins une fois pour le mettre en place), run_shell non proposé", sandbox.User)
				}
			}
			gitConfigPath := ""
			homeDir := ""
			if sandboxReady {
				sshKey, err := sandbox.ResolveSSHKey(cfg.WorkspaceDir, cfg.SandboxSSHKey)
				if err != nil {
					log.Printf("mode mail: échec de la préparation de la clé SSH dédiée : %v", err)
				} else if err := sandbox.EnsureSSHKeyAccess(sshKey); err != nil {
					log.Printf("mode mail: échec de l'octroi d'accès à la clé SSH (%s) : %v", sshKey, err)
				}
				if err := sandbox.EnsureGitConfig(cfg.WorkspaceDir, sshKey); err != nil {
					log.Printf("mode mail: échec de la préparation de la config git (%s) : %v", cfg.WorkspaceDir, err)
				}
				// Doit être créé AVANT GrantDirectory : voir le commentaire
				// équivalent dans repl.go.
				if err := sandbox.EnsureSandboxHome(cfg.WorkspaceDir); err != nil {
					log.Printf("mode mail: échec de la préparation du HOME sandbox (%s) : %v", cfg.WorkspaceDir, err)
				}
				if err := sandbox.GrantDirectory(cfg.WorkspaceDir); err != nil {
					log.Printf("mode mail: échec de l'ouverture du workspace (%s) au compte %q : %v", cfg.WorkspaceDir, sandbox.User, err)
				} else {
					gitConfigPath = sandbox.GitConfigPath(cfg.WorkspaceDir)
					homeDir = sandbox.SandboxHomeDir(cfg.WorkspaceDir)
				}
			}
			if shellAvailable {
				// Liste blanche en lecture seule (rafraîchie à chaque cycle,
				// voir mailbot.pollOnce) : pas de ConfirmRealUser, donc aucun
				// ajout possible depuis le mode mail.
				whitelist, err := tools.NewCommandWhitelist(whitelistFile)
				if err != nil {
					log.Printf("mode mail: %v", err)
				}
				opts.ToolsWhitelist = whitelist
				// Pas de NotifyThreshold en mode mail : le bot tourne sans
				// utilisateur devant l'écran, une notification de bureau n'a
				// pas de sens (0 = notifications désactivées).
				toolList = append(toolList, &tools.ShellTool{Timeout: cfg.ToolsShellTimeout, MaxTimeout: cfg.ToolsShellMaxTimeout, Sandboxed: sandboxReady, Perms: perms, GitConfigPath: gitConfigPath, HomeDir: homeDir, Whitelist: whitelist})
			}
			// create_file/edit_file en mode mail, à la demande explicite de
			// l'opérateur : mêmes contrôles de permissions/sandbox qu'en mode chat.
			toolList = append(toolList,
				&tools.CreateFileTool{Perms: perms, Sandboxed: sandboxReady},
				&tools.EditJSONTool{Perms: perms, Sandboxed: sandboxReady},
				&tools.EditFileTool{Perms: perms, Sandboxed: sandboxReady},
			)
			// run_claude tourne toujours sous l'identité réelle (voir
			// tools.ClaudeTool) : jamais proposé si le sandbox est requis,
			// pour la même raison que run_shell ci-dessus — et pas de
			// confirmation possible, personne n'étant là pour répondre.
			if cfg.ToolsClaudeEnabled && !cfg.SandboxUserEnabled {
				if _, err := exec.LookPath(cfg.ToolsClaudeBin); err != nil {
					log.Printf("mode mail: %q introuvable, run_claude non proposé", cfg.ToolsClaudeBin)
				} else {
					toolList = append(toolList, &tools.ClaudeTool{Bin: cfg.ToolsClaudeBin, PermissionMode: cfg.ToolsClaudePermissionMode, Timeout: cfg.ToolsClaudeTimeout, MaxTimeout: cfg.ToolsClaudeMaxTimeout, Perms: perms})
				}
			}

			mcpTools, mcpStatus, closeMCP := tools.LoadMCPToolsStatus(ctx, mcpConfigPath, func(m string) { log.Printf("mode mail: %s", m) })
			defer closeMCP()
			if len(mcpStatus) == 0 {
				log.Printf("mode mail: MCP : aucun serveur configuré")
			}
			for _, st := range mcpStatus {
				log.Printf("mode mail: MCP %s", st)
			}
			toolList = append(toolList, mcpTools...)

			// Plans Prolog (load_skill, complex_task) : le vérificateur de faits
			// reçoit les mêmes outils que le mail (sans ceux du plan).
			planMgr.SetBase(tools.NewRegistry(toolList...))
			toolList = append(toolList, planMgr.Tools()...)
			opts.Plan = planMgr
			opts.Tools = tools.NewRegistry(toolList...)
			opts.ToolsPerms = perms
		}
		if ontoStore != nil && cfg.OntologyIdle > 0 {
			opts.Distiller = &ontology.Distiller{Store: ontoStore, Client: client}
		}
		if err := mailbot.Run(agent.WithToolGate(agent.WithSkills(ctx, nil), planMgr), client, opts); err != nil {
			log.Fatalf("mode mail: %v", err)
		}

	default:
		usage()
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: bot <chat|mail|voice>")
	fmt.Fprintln(os.Stderr, "  chat   démarre une session interactive dans la console")
	fmt.Fprintln(os.Stderr, "  mail   démarre la boucle de lecture/réponse automatique aux mails")
	fmt.Fprintln(os.Stderr, "  voice [toggle|start|stop|cancel|status]")
	fmt.Fprintln(os.Stderr, "         pilote la commande vocale de la session chat en cours (VOICE_ENABLED=true)")
}

// runVoiceCommand envoie une commande à la session chat qui écoute la
// commande vocale et retourne le code de sortie. Sans session à l'écoute,
// l'erreur est aussi notifiée : lancé depuis un raccourci clavier, il n'y a
// pas de terminal pour la voir.
func runVoiceCommand(args []string) int {
	cmd := "toggle"
	if len(args) > 0 {
		cmd = args[0]
	}
	resp, err := voice.Send(voice.SocketPath(), cmd)
	if err != nil {
		msg := "Aucune session `bot chat` n'écoute la commande vocale (VOICE_ENABLED=true ?)."
		fmt.Fprintf(os.Stderr, "%s (%v)\n", msg, err)
		_ = exec.Command("notify-send", "-a", "bot", "-e", "--", "bot : voix indisponible", msg).Run()
		return 1
	}
	fmt.Println(resp)
	if strings.HasPrefix(resp, "err") {
		return 1
	}
	return 0
}
