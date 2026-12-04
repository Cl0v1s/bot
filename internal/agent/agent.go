// Package agent exécute la boucle d'appel LLM + tool calls : à chaque tour,
// si le modèle demande l'exécution d'un ou plusieurs outils, ceux-ci sont
// exécutés et leurs résultats renvoyés au modèle, jusqu'à une réponse finale
// sans tool_calls (ou l'atteinte du nombre maximal d'étapes).
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"bot/internal/convo"
	"bot/internal/llm"
	"bot/internal/reason"
	"bot/internal/tools"
)

const defaultMaxSteps = 8

// maxOverflowRetries / overflowDropFraction : quand le serveur refuse une
// requête pour dépassement de contexte, nombre max de nouvelles tentatives
// dans une même étape, et part des plus vieux messages supprimée avant
// chacune (voir Run).
const (
	maxOverflowRetries   = 4
	overflowDropFraction = 0.25
)

// ToolUsagePrompt rappelle au modèle d'essayer un outil plutôt que de
// deviner s'il y a accès ou de demander la permission lui-même en langage
// naturel : sans ce rappel, un modèle prudent tend à répondre "je n'ai pas
// accès, voulez-vous que j'essaie ?" au lieu d'appeler l'outil — qui
// indiquera de toute façon explicitement s'il manque une autorisation
// (l'utilisateur est alors sollicité automatiquement, voir
// request_directory_access).
const ToolUsagePrompt = `Tools are available. Usage rules:
- Act, do not describe: when a request can be satisfied by a tool (read a file, run a command, make an HTTP request...), call it directly instead of describing what you would do or asking for permission yourself. The tool explicitly says if an authorization is missing, in which case the user is prompted automatically.
- Never guess whether you have access to something: try the tool and adapt your answer to the actual result.
- Files: the context is limited. Read with read_file using "search" or "offset"/"length" rather than whole; modify with edit_file (targeted replacement); create with create_file.
- JSON: use edit_json (never create_file). If the file is large (risk of exceeding your output limit), create a minimal skeleton (op "set", pointer "", value {} or []), then add the content in modest chunks (op append/set/merge at the desired path), one chunk per call.
- Presentation: a synthesis, report, summary, analysis or explanation is presented directly in your reply (displayed in the conversation, or sent by mail), never in a file — unless the user explicitly asks for a file (name, path or format). Use neither create_file nor the scratchpad to "show" content.
- MCP tools (Slack, etc.): only if the request explicitly concerns that service (its messages, channels, data). For a general information search, use web search (browser_fetch, or run_shell with curl).
- Language: always answer the user in the user's own language (French by default).`

// VerificationPrompt impose de valider ses hypothèses AVANT d'agir plutôt
// que de les découvrir par l'échec : chaque appel d'outil ou de commande
// externe doit reposer sur des faits observés (existence d'un fichier,
// options réellement supportées), pas sur la mémoire du modèle, qui invente
// volontiers des chemins, des flags ou des signatures de scripts.
const VerificationPrompt = `Prior verification rule: make NO assumption about the system state or a command's interface — verify it before acting.
- Files: before modifying a file (edit_file), verify it exists at that exact path (list_dir to view ONE known directory; search_files if you do not know the exact location) and read the relevant passage (read_file with "search"/"offset") to copy the exact text. Never guess a path: search for it first with search_files (by name or by content, in a single query) rather than chaining list_dir or find/grep -rn. Before create_file, verify that the file does not already exist and that the parent directory exists.
- Commands: before using a command whose syntax or options you are not absolutely certain of in THIS environment, verify it exists (command -v <cmd>) then read its help (<cmd> --help, <cmd> -h, man <cmd> | head -n 80, or <cmd> <subcommand> --help). Never invent a flag, a subcommand or an argument order.
- Project scripts and programs: before running a script (Makefile, package.json, *.sh, in-house CLI...), read it (or its --help / usage section) to learn the options, arguments and environment variables it actually accepts.
- Resources: before acting on a repository, a branch, a service, a container, a package or a version, verify its actual state (git status/branch, ls, docker ps, --version...).
- If a verification contradicts your hypothesis, drop the hypothesis and follow the observed reality. If a command fails (unknown option, file not found, usage displayed), do NOT retry a random variant: read the help or look for the real cause first.
- Group these verifications into short, cheap commands (a single shell line can check several things), and do not verify what you have just observed in this conversation (this saving only applies BEFORE acting: the final check of the results must always be redone).`

// CompletionCheckPrompt complète VerificationPrompt (qui valide les
// hypothèses AVANT d'agir) par le contrôle symétrique APRÈS : un modèle
// déclare volontiers « c'est fait » sur la foi de l'appel d'outil qu'il
// vient d'émettre, sans avoir relu l'effet réel (édition qui ne s'est pas
// appliquée, commande qui a affiché un avertissement, étape oubliée d'une
// demande en plusieurs parties). Il doit donc, avant sa réponse finale,
// refaire l'inventaire de la demande et constater chaque résultat.
const CompletionCheckPrompt = `Final verification rule: before your final answer to a task that modified something (file, command with side effects, sending, configuration...), do one last check — a successful tool call does not prove the result is right.
1. Re-read the initial request and list everything it required (each part, file, constraint). No point must be forgotten or simplified.
2. Observe the actual state of each result with a tool: re-read the modified passage, list the created file, rerun the test or command, check the exit code and read the warnings. For serial modifications, verify everything in a single command (grep -c, ls, a skill's check script...).
3. If there is a discrepancy, fix then re-verify; do not conclude while it remains.
4. Delete your working files (scratchpad, temporary files) and check there is no unwanted side effect.
5. Report faithfully: what is done AND verified (and how), what is done but not verifiable, what could not be done. Never write "done" for an unchecked point. No check is needed for a simple question or reading.`

// AppendToolUsagePrompt ajoute ToolUsagePrompt, VerificationPrompt et
// CompletionCheckPrompt au
// system prompt de conv. À appeler une fois, quand le registre d'outils de
// la session/du message n'est pas vide.
func AppendToolUsagePrompt(conv *convo.Conversation) {
	conv.SystemPrompt = strings.TrimSpace(conv.SystemPrompt + "\n\n" + ToolUsagePrompt + "\n\n" + VerificationPrompt + "\n\n" + CompletionCheckPrompt)
}

// AppendWorkingDirPrompt indique au modèle le répertoire courant du
// processus au lancement de la session : c'est là que run_shell, run_claude
// et les chemins relatifs s'exécutent par défaut.
func AppendWorkingDirPrompt(conv *convo.Conversation, dir string) {
	if dir == "" {
		return
	}
	conv.SystemPrompt = strings.TrimSpace(conv.SystemPrompt + "\n\nCurrent directory at session start: " + dir + " (your scratchpad: default working directory of shell commands and run_claude; relative paths are resolved there).")
}

// OntologyPrompt explique au modèle qu'il dispose d'une base de
// connaissances (voir internal/ontology) à consulter pendant sa réflexion.
// Ajouté, comme ToolUsagePrompt, seulement quand le tool est proposé.
const OntologyPrompt = `You have a knowledge base (ontology): a graph of concepts (people, projects, tools, methods, preferences...) and links between them, automatically extracted from your past conversations. While thinking, when the request mentions or assumes an element of the user's context (a project, a team, a tool, a person, a term from their domain), query it with query_ontology BEFORE answering or asking a question whose answer may be there: it is faster than re-reading the history. "query" is a regular expression (case-insensitive): do not limit yourself to the user's exact word, also search its synonyms, abbreviations, translations and related terms by combining them with alternatives (e.g. "LLM|language model|modèle de langage", "mail|e-mail|courriel"), and retry with other terms if the result is empty or thin; also follow the result's links (depth) to neighboring concepts. No result proves nothing (the base is incomplete); in case of doubt between the base and what the user just said, the user is right.`

// AppendOntologyPrompt ajoute OntologyPrompt au system prompt de conv. À
// appeler une fois, quand le registre contient query_ontology.
func AppendOntologyPrompt(conv *convo.Conversation) {
	conv.SystemPrompt = strings.TrimSpace(conv.SystemPrompt + "\n\n" + OntologyPrompt)
}

// ReflectionPrompt pousse le modèle à décomposer une demande non triviale en
// sous-questions et à chercher activement à les vérifier (via un outil s'il
// y en a un de pertinent, sinon par un raisonnement explicite) avant de
// conclure, plutôt que de répondre du tac au tac ou d'inventer un fait.
// Contrairement à ToolUsagePrompt, ne dépend pas de la présence d'outils :
// ajouté systématiquement au system prompt (voir main.go), en mode chat
// comme en mode mail.
const ReflectionPrompt = `Before answering a non-trivial or multi-part question, mentally break it down into sub-questions, and for each one, identify whether you already know the answer with certainty or whether you must verify it. If an available tool can resolve the doubt (read a file, run a command, make an HTTP request...), use it before concluding, rather than guessing. If no tool can help and uncertainty remains, say so explicitly in your answer rather than asserting an unverified fact as certain. Always answer the user in the user's own language (French by default).`

// TypoPrompt prévient le modèle que l'utilisateur écrit parfois avec des
// fautes d'orthographe ou de frappe : il peut corriger légèrement la demande
// pour en comprendre l'intention, sans en changer le sens.
const TypoPrompt = `The user may sometimes make spelling or typing mistakes (misspelled words, swapped letters, missing accents). You may lightly correct their request to understand what they meant (e.g. a command, file or concept name that is obviously misspelled), without changing its meaning. In case of real doubt between several interpretations, ask for clarification rather than guessing.`

// DatePrompt indique au modèle la date actuelle (les modèles n'ont aucun
// moyen fiable de la connaître), pour qu'il situe correctement « aujourd'hui »,
// « demain », « cette semaine », etc.
func DatePrompt(now time.Time) string {
	return fmt.Sprintf("Current date: %s %d %s %d (%s).", now.Weekday(), now.Day(), now.Month(), now.Year(), now.Format("2006-01-02"))
}

// WorkspacePrompt décrit l'architecture du workspace persistant du modèle
// (workspaceDir), pour qu'il sache où écrire quoi : skillsDir (déclarations
// de skills, à ne modifier que pour en ajouter une nouvelle), scratchDir
// (ses propres fichiers de travail, qu'il est censé nettoyer lui-même en fin
// de tâche) vs. /tmp (fichiers vraiment éphémères, à ne jamais faire
// s'accumuler dans le workspace). Ajouté systématiquement au system prompt
// (voir main.go), indépendamment des outils, comme ReflectionPrompt : un
// modèle sans accès fichier n'en tire simplement aucun parti.
//
// Pas de fichier de mémoire ici : la mémoire long terme est le graphe de
// connaissances (voir internal/ontology), dont les concepts pertinents sont
// ajoutés au message de l'utilisateur avant chaque requête (voir
// ontology.Store.Annotate).
func WorkspacePrompt(workspaceDir, skillsDir, scratchDir string) string {
	return fmt.Sprintf(`Your persistent workspace is %s (accessible without asking for permission). It contains:
- %s: the declared skills, to be modified only to declare a new one (see the "creer-une-skill" skill for the format).
- %s: your scratchpad, for your own working files during a task (drafts, generated files, intermediate results...). It is cleaned during the final verification of each task (see the final verification rule): do not let it accumulate from one task to the next.
- Other files at the workspace root are internal harness settings (granted permissions, sandbox git configuration...): do not modify them yourself.

For a truly ephemeral file (useful only for the duration of a command or shell pipeline, to be thrown away immediately after, never to be re-read later): use /tmp rather than the scratchpad, also accessible without permission — this avoids cluttering a space meant to remain readable from one task to the next.`, workspaceDir, skillsDir, scratchDir)
}

// EventKind distingue le début d'un appel d'outil de son résultat, pour
// permettre un affichage en deux temps (utile en mode interactif : on
// affiche l'appel avant même que le résultat soit connu).
type EventKind int

const (
	EventToolCall EventKind = iota
	EventToolResult
	// EventReasoning : commentaire du modèle avant d'appeler un ou plusieurs
	// outils (ReasoningContent s'il est fourni par le serveur, sinon Content
	// si le modèle a simplement écrit du texte avant ses tool_calls) — sans
	// ça, ce texte est silencieusement conservé dans l'historique
	// (conv.AppendRaw) mais jamais montré : seuls les tool_calls et leurs
	// résultats étaient visibles en mode interactif, pas ce qui les motive.
	EventReasoning
	// EventWarning : problème non fatal, qui n'empêche pas le tour de
	// continuer (ex: échec de la compaction automatique du contexte — voir
	// Run) — à afficher, pas à faire échouer la réponse pour autant.
	EventWarning
	// EventContentDelta / EventReasoningDelta : fragment (dans Result) du
	// texte de réponse / du raisonnement du modèle, au fil de la génération.
	// Émis uniquement quand Run est appelé avec stream=true — EventReasoning
	// n'est alors plus émis, son contenu ayant déjà été montré fragment par
	// fragment.
	EventContentDelta
	EventReasoningDelta
	// EventPlan : plan d'action déduit par le moteur de règles avant le
	// premier appel au modèle (voir addPlan), dans Result.
	EventPlan
	// EventProgress : avancement du plan (✓ fait, → en cours, · à venir) et, le
	// cas échéant, ce que le modèle y a changé (voir reason.Session.Update).
	EventProgress
)

type Event struct {
	Kind   EventKind
	Tool   string
	Args   string // JSON brut des arguments
	Result string // uniquement pour EventToolResult
	Err    error  // uniquement pour EventToolResult
}

// Format retourne une représentation texte multi-lignes de l'événement,
// nettement délimitée pour rester lisible et distincte du texte de réponse
// normal du modèle. Utilisée identiquement par le mode chat (affichage
// console) et le mode mail (journalisation), pour une présentation cohérente
// entre les deux interfaces.
func (e Event) Format() string {
	var b strings.Builder
	switch e.Kind {
	case EventWarning:
		fmt.Fprintf(&b, "\n[avertissement: %s]\n", e.Result)
	case EventPlan:
		b.WriteString("\n┄ plan (moteur de règles)\n")
		for _, line := range strings.Split(strings.TrimRight(truncateForDisplay(e.Result, 4000), "\n"), "\n") {
			fmt.Fprintf(&b, "┆ %s\n", line)
		}
	case EventProgress:
		b.WriteString("\n┄ avancement\n")
		for _, line := range strings.Split(strings.TrimRight(e.Result, "\n"), "\n") {
			fmt.Fprintf(&b, "┆ %s\n", line)
		}
	case EventReasoning:
		b.WriteString("\n┄ réflexion\n")
		for _, line := range strings.Split(strings.TrimRight(truncateForDisplay(e.Result, 4000), "\n"), "\n") {
			fmt.Fprintf(&b, "┆ %s\n", line)
		}
	case EventToolCall:
		fmt.Fprintf(&b, "\n╭─ outil › %s\n", e.Tool)
		fmt.Fprintf(&b, "│ args: %s\n", compactJSON(e.Args))
		b.WriteString("╰─ exécution…\n")
	case EventToolResult:
		fmt.Fprintf(&b, "\n╭─ résultat › %s\n", e.Tool)
		if e.Err != nil {
			fmt.Fprintf(&b, "│ erreur: %v\n", e.Err)
		} else {
			for _, line := range strings.Split(strings.TrimRight(truncateForDisplay(e.Result, 4000), "\n"), "\n") {
				fmt.Fprintf(&b, "│ %s\n", line)
			}
		}
		b.WriteString("╰─\n")
	}
	return b.String()
}

func compactJSON(s string) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(s)); err != nil {
		return s
	}
	return buf.String()
}

func truncateForDisplay(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "\n[... tronqué pour l'affichage ...]"
}

// shellFailureNudge est injecté dans la conversation (voir Run,
// maxConsecutiveShellFailures) quand run_shell a échoué N fois de suite :
// pousse le modèle à changer d'approche plutôt qu'à retenter indéfiniment
// une commande qui échoue de la même façon. Rôle "user" plutôt que "system"
// (déjà utilisé une fois en tête de conversation, réinjecter ce rôle en
// cours de route n'est pas uniformément bien supporté par tous les
// gabarits de chat) — universellement traité comme une entrée à laquelle
// répondre, quel que soit le serveur/modèle.
const shellFailureNudgeTemplate = "[harness] %d run_shell calls in a row failed for this task. Do not insist with the same command or the same approach: stop, briefly explain what failed, and choose a different method to reach the goal — another tool, another strategy, or clearly explain to the user what is blocking if you see no other option."

// shellCallFailed indique si le résultat d'un appel à "run_shell" doit
// compter comme un échec, pour maxConsecutiveShellFailures (voir Run).
// callErr non nil couvre les échecs "durs" du tool lui-même (permission
// refusée, commande bloquée, confirmation as_real_user refusée...) ; sinon,
// la commande a pu s'exécuter mais échouer (code de sortie non nul,
// timeout) — détecté via les marqueurs que tools.ShellTool.Call ajoute
// lui-même en fin de sortie plutôt que de les faire remonter comme une
// erreur Go (un run_shell qui s'exécute mais dont la commande échoue N'EST
// PAS une erreur du point de vue du tool : le modèle doit pouvoir lire
// cette sortie comme un résultat normal, pas un échec d'appel).
func shellCallFailed(result string, callErr error) bool {
	if callErr != nil {
		return true
	}
	return strings.Contains(result, "[command finished with error:") ||
		strings.Contains(result, "[command interrupted after")
}

// usageErrorMarkers : fragments (en minuscules) de sortie typiques d'une
// commande appelée avec une option, une sous-commande ou un fichier qui
// n'existent pas — la preuve qu'une supposition n'a pas été vérifiée.
var usageErrorMarkers = []string{
	"unknown option", "unrecognized option", "invalid option", "illegal option",
	"unknown flag", "unknown shorthand flag", "unknown command", "unknown subcommand",
	"no such file or directory", "command not found", "not found in path",
	"usage:", "try '--help'", "try --help", "for more information, try", "no such option",
	"no such command", "invalid choice", "unexpected argument", "unknown argument",
}

// verificationHint est ajouté au résultat d'un run_shell raté pour
// une raison qui ressemble à une supposition non vérifiée (voir
// looksLikeUnverifiedAssumption) : redirige le modèle vers l'aide/une
// recherche plutôt qu'une nouvelle variante tentée au hasard.
const verificationHint = "\n[harness] This failure looks like an unverified assumption (nonexistent option, subcommand, path or tool). Before retrying: verify the existence of the file/command (ls, find, command -v) and read the real help (<command> --help, man, or the script source) instead of trying another random variant."

// looksLikeUnverifiedAssumption indique si le résultat d'un run_shell raté
// contient les marqueurs d'une option/commande/fichier inexistant.
func looksLikeUnverifiedAssumption(result string) bool {
	low := strings.ToLower(result)
	for _, m := range usageErrorMarkers {
		if strings.Contains(low, m) {
			return true
		}
	}
	return false
}

// RetryWarning : texte d'avertissement affiché avant une relance
// automatique de la requête au LLM après une erreur transitoire (voir
// llm.WithRetryNotifier) — partagé avec le mode chat sans outils.
func RetryWarning(attempt, max int, err error) string {
	return fmt.Sprintf("échec de la requête au LLM (%v) : reprise de la requête en cours (%d/%d), la réponse partielle éventuelle est abandonnée", err, attempt, max)
}

// truncatedPlaceholder : contenu enregistré dans l'historique à la place
// d'une réponse coupée par max_tokens avant d'avoir produit le moindre texte
// (tout le budget passé en raisonnement) — un message assistant vide
// casserait l'alternance user/assistant exigée par certains gabarits de chat
// au tour suivant.
const truncatedPlaceholder = "[response interrupted: output token limit reached]"

// maxTruncationRecoveries : nombre de fois, par appel à Run, où une réponse
// coupée par max_tokens est suivie d'une relance automatique (voir
// truncationNudge) plutôt que de terminer le tour.
const maxTruncationRecoveries = 2

// truncationNudge est injecté après une réponse coupée par max_tokens, pour
// que le tour continue au lieu de s'arrêter sur une réponse inexploitable.
const truncationNudge = "[harness] Your previous response was cut off by the output token limit before completing (reasoning too long or repetitive). Do not repeat your reasoning: resume the task directly, with very brief reasoning, and call the next tool or give your answer."

// Run exécute la boucle agentique sur la conversation conv, jusqu'à une
// réponse finale sans tool_calls. onEvent (optionnel) est appelé pour
// chaque appel/résultat d'outil, afin d'en permettre un affichage séparé du
// texte de réponse au fur et à mesure.
//
// stream : chaque étape est demandée en streaming, et le texte de réponse
// et le raisonnement sont transmis à onEvent au fil de la génération
// (EventContentDelta/EventReasoningDelta) — le texte final retourné a alors
// déjà été entièrement transmis par ce biais.
//
// maxConsecutiveShellFailures : voir shellFailureNudge et
// config.Config.AgentMaxConsecutiveShellFailures. <= 0 = désactivé.
func Run(ctx context.Context, client *llm.Client, conv *convo.Conversation, registry *tools.Registry, maxSteps int, maxConsecutiveShellFailures int, stream bool, onEvent func(Event)) (string, llm.Usage, error) {
	if maxSteps <= 0 {
		maxSteps = defaultMaxSteps
	}
	// Base de faits du tour : ouverte au modèle (outils de la base de faits (schema, assert, query)), alimentée
	// par le moteur (plan) et par les retours d'outils (observations).
	dlRef := &tools.DatalogRef{}
	ctx = tools.WithDatalog(ctx, dlRef)
	// Moteur actif : le modèle ne voit et n'appelle que les outils de la base de faits (schema, assert, query).
	restricted := reasonerFromContext(ctx) != nil
	specs := registry.Specs() // liste stable : les outils bloqués sont refusés à l'appel (gateCall)
	defer func() {
		if s, ok := dlRef.Set(nil).(*reason.Session); ok {
			// Explication du tour, gardée pour le mail, /why et le tour suivant.
			if text, err := s.Explain("now", ""); err == nil {
				planLogFrom(ctx).saveTurn(text, s.TraceText())
			}
			s.Close()
		}
	}()
	if onEvent != nil {
		ctx = llm.WithRetryNotifier(ctx, func(attempt, max int, err error) {
			onEvent(Event{Kind: EventWarning, Result: RetryWarning(attempt, max, err)})
		})
	}

	complete := func() (llm.Message, llm.Usage, error) {
		if !stream {
			return client.ChatCompletion(ctx, conv.Full(), specs)
		}
		var cb llm.StreamCallbacks
		if onEvent != nil {
			cb.OnContent = func(d string) { onEvent(Event{Kind: EventContentDelta, Result: d}) }
			cb.OnReasoning = func(d string) { onEvent(Event{Kind: EventReasoningDelta, Result: d}) }
		}
		return client.ChatCompletionStream(ctx, conv.Full(), specs, cb)
	}

	var lastUsage llm.Usage
	// compactionFailed : dès qu'une tentative échoue dans cet appel à Run,
	// on arrête d'en retenter à chaque étape suivante (même avertissement,
	// même échec probable — pas la peine de payer un appel LLM par étape
	// pour ça) ; sert aussi à ne montrer l'avertissement qu'une seule fois.
	compactionFailed := false
	// consecutiveShellFailures : remis à zéro dès qu'un run_shell réussit,
	// ou dès que shellFailureNudgeTemplate est injecté (voir plus bas) — pas
	// un compteur cumulatif sur toute la durée de Run, seulement "combien
	// d'affilée en ce moment".
	consecutiveShellFailures := 0
	truncationRecoveries := 0
	replans := 0
	// Demande telle qu'écrite, avant tout ajout (plan, rappel de skill).
	userPrompt := lastUserMessage(conv.Full())
	// Plan d'action déduit par le moteur de règles (voir internal/reason) :
	// quels outils ET quelles skills, dans quel ordre, pour cette demande — les
	// skills y sont des capacités comme les autres.
	plan, _ := addPlan(ctx, conv, registry, userPrompt, func(m string) {
		if onEvent != nil {
			onEvent(Event{Kind: EventWarning, Result: m})
		}
	})
	if plan != "" && onEvent != nil {
		onEvent(Event{Kind: EventPlan, Result: plan})
	}
	if onEvent != nil {
		if s, ok := dlRef.Get().(*reason.Session); ok {
			if v := s.View(); v != "" {
				onEvent(Event{Kind: EventProgress, Result: v})
			}
		}
	}
	for step := 0; step < maxSteps; step++ {
		// Un échec de compaction ne doit JAMAIS faire échouer le tour : la
		// compaction est une optimisation de contexte, pas un prérequis pour
		// répondre. Un modèle qui échoue systématiquement à produire un
		// résumé propre (observé : échappe un tool_call en texte brut à
		// chaque tentative, de façon reproductible, pas un aléa isolé)
		// bloquerait sinon définitivement la conversation — chaque tour
		// retenterait la même compaction, échouerait de la même façon, sans
		// qu'aucun message ne puisse plus jamais aboutir. On continue donc
		// simplement sans compacter, avec l'historique complet tel quel.
		// Masquage gratuit des anciens résultats d'outils AVANT toute
		// compaction : souvent suffisant pour repasser sous le seuil, sans
		// appel LLM ni perte de résumé.
		conv.MaskOldToolResultsIfNeeded()
		if !compactionFailed {
			conv.LastCompactionDropped = 0
			_, err := conv.CompactIfNeeded(ctx, client)
			if dropped := conv.LastCompactionDropped; dropped > 0 && onEvent != nil {
				onEvent(Event{Kind: EventWarning, Result: fmt.Sprintf("compaction : %d message(s) le(s) plus ancien(s) supprimé(s) sans résumé pour tenir dans le contexte", dropped)})
			}
			if err != nil {
				compactionFailed = true
				if onEvent != nil {
					onEvent(Event{Kind: EventWarning, Result: fmt.Sprintf("échec de la compaction du contexte, poursuite sans compacter : %v", err)})
				}
			}
		}
		// Filet de sécurité de dernier recours : si l'historique dépasse
		// encore la fenêtre réelle malgré (une tentative de) compaction —
		// notamment quand compactionFailed vient de se déclencher —,
		// supprime les plus vieux messages plutôt que d'envoyer une requête
		// vouée à être rejetée par le serveur pour dépassement de contexte.
		if dropped := conv.EnsureFitsContext(); dropped > 0 && onEvent != nil {
			onEvent(Event{Kind: EventWarning, Result: fmt.Sprintf("contexte encore trop grand après compaction : %d message(s) le plus ancien(s) supprimé(s) sans résumé", dropped)})
		}

		// Si le serveur refuse quand même la requête pour dépassement de
		// contexte (l'estimation de EnsureFitsContext reste une heuristique,
		// qui ne compte notamment pas la définition des outils), on supprime
		// une part des plus vieux messages et on retente, plutôt que de
		// faire échouer tout le tour.
		msg, usage, err := complete()
		for attempt := 1; err != nil && convo.IsContextOverflow(err) && attempt <= maxOverflowRetries && ctx.Err() == nil; attempt++ {
			dropped := conv.DropOldest(overflowDropFraction)
			if dropped == 0 {
				break
			}
			if onEvent != nil {
				onEvent(Event{Kind: EventWarning, Result: fmt.Sprintf("requête refusée pour dépassement de contexte : %d message(s) le(s) plus ancien(s) supprimé(s), nouvel essai (%d/%d)", dropped, attempt, maxOverflowRetries)})
			}
			msg, usage, err = complete()
		}
		if err != nil {
			return "", lastUsage, err
		}
		lastUsage = usage

		// Réponse coupée par max_tokens : d'éventuels tool_calls sont
		// probablement incomplets (arguments JSON tronqués, ou lot
		// d'appels interrompu en cours de route) — on ne les exécute pas,
		// et le tour s'arrête sur ce qui a été produit, avec un
		// avertissement explicite plutôt qu'une réponse silencieusement
		// tronquée.
		unusableTruncation := false
		looped := msg.FinishReason == llm.FinishReasonLoop
		if msg.FinishReason == llm.FinishReasonLength || looped {
			// Rien d'exploitable (tool_calls perdus ou aucun texte) : au lieu
			// d'arrêter le tour, on relance le modèle (borné).
			unusableTruncation = len(msg.ToolCalls) > 0 || strings.TrimSpace(msg.Content) == ""
			msg.ToolCalls = nil
			if strings.TrimSpace(msg.Content) == "" {
				msg.Content = truncatedPlaceholder
			}
			if onEvent != nil {
				limit := "max_tokens"
				if client.MaxTokens > 0 {
					limit = fmt.Sprintf("max_tokens=%d", client.MaxTokens)
				}
				if looped {
					onEvent(Event{Kind: EventWarning, Result: "boucle de répétition détectée : génération interrompue"})
				} else {
					onEvent(Event{Kind: EventWarning, Result: fmt.Sprintf("réponse interrompue par la limite de tokens de sortie (%s, voir LLM_MAX_TOKENS) : le modèle est peut-être parti en boucle", limit)})
				}
			}
		}

		// Enregistré immédiatement après cet AppendRaw (avant d'ajouter les
		// résultats d'outils ci-dessous, dont le coût réel n'est pas encore
		// connu) : usage correspond exactement à l'historique jusqu'à ce
		// message assistant inclus. Fait à chaque étape, pas seulement à la
		// dernière (sans tool_calls) — sinon, pendant un tour à plusieurs
		// étapes d'outils, l'estimation de contexte reste basée sur l'usage
		// réel du tour précédent (potentiellement très périmé) pour toute la
		// durée de celui-ci, au moment même où le contexte se remplit le
		// plus vite.
		conv.AppendRaw(msg)
		conv.RecordUsage(usage)

		if (msg.FinishReason == llm.FinishReasonLength || looped) && unusableTruncation && truncationRecoveries < maxTruncationRecoveries && step+1 < maxSteps {
			truncationRecoveries++
			conv.AddUser(truncationNudge)
			continue
		}

		if len(msg.ToolCalls) == 0 {
			return msg.Content, usage, nil
		}

		// Le modèle a motivé ses appels d'outils (reasoning_content si le
		// serveur le distingue, sinon le Content écrit à côté des
		// tool_calls) : à afficher avant ceux-ci plutôt qu'à le laisser
		// invisible dans l'historique.
		if onEvent != nil && !stream {
			note := strings.TrimSpace(msg.ReasoningContent)
			if note == "" {
				note = strings.TrimSpace(msg.Content)
			}
			if note != "" {
				onEvent(Event{Kind: EventReasoning, Result: note})
			}
		}

		for _, tc := range msg.ToolCalls {
			// Annulé (Ctrl+C...) en cours de lot : les appels restants ne sont
			// PAS exécutés (un edit_file/create_file ne regarde pas ctx et
			// s'appliquerait quand même), mais chacun reçoit son résultat
			// "tool" pour respecter le contrat « une réponse par tool_call ».
			if ctx.Err() != nil {
				conv.AppendRaw(llm.Message{
					Role:       "tool",
					ToolCallID: tc.ID,
					Content:    "error: call cancelled before execution (interrupted by the user)",
				})
				continue
			}
			// Moteur actif : seuls les outils que le plan débloque (et ceux de la
			// base de faits) sont appelables ; les paramètres connus de la base
			// complètent ceux que le modèle omet.
			if restricted && !isDatalogTool(tc.Function.Name) {
				sess, _ := dlRef.Get().(*reason.Session)
				newArgs, refusal := gateCall(registry, sess, tc.Function.Name, tc.Function.Arguments)
				if refusal != "" {
					conv.AppendRaw(llm.Message{Role: "tool", ToolCallID: tc.ID, Content: refusal})
					if onEvent != nil {
						onEvent(Event{Kind: EventToolCall, Tool: tc.Function.Name, Args: tc.Function.Arguments})
						onEvent(Event{Kind: EventToolResult, Tool: tc.Function.Name, Result: refusal})
					}
					continue
				}
				tc.Function.Arguments = newArgs
			}
			modelCall := tc.Function.Name
			if onEvent != nil {
				onEvent(Event{Kind: EventToolCall, Tool: tc.Function.Name, Args: tc.Function.Arguments})
			}

			result, callErr := registry.Call(ctx, tc.Function.Name, tc.Function.Arguments)
			// Le retour d'outil enrichit la base de faits (nature des chemins
			// constatée, contenu d'un dossier...) ; les outils de la base de faits (schema, assert, query) n'y sont
			// pas consignés.
			if s, ok := dlRef.Get().(*reason.Session); ok && !reason.IsFactTool(tc.Function.Name) {
				s.Observe(tc.Function.Name, tc.Function.Arguments, result, callErr)
			}

			// Évalué sur le résultat/l'erreur d'ORIGINE, avant la réécriture
			// de result juste en dessous : shellCallFailed regarde callErr
			// indépendamment, et les marqueurs qu'elle cherche dans result
			// ne peuvent de toute façon apparaître QUE dans une sortie de
			// ShellTool (jamais dans "erreur: ..."), donc l'ordre n'affecte
			// pas le résultat ici — gardé simplement dans l'ordre le plus
			// naturel à lire.
			if tc.Function.Name == "run_shell" {
				if shellCallFailed(result, callErr) {
					consecutiveShellFailures++
				} else {
					consecutiveShellFailures = 0
				}
			}

			if callErr != nil {
				result = "error: " + callErr.Error()
			}

			// Les outils que la skill chargée nomme deviennent appelables.
			if restricted && tc.Function.Name == "load_skill" && callErr == nil {
				if s, ok := dlRef.Get().(*reason.Session); ok {
					s.Allow(skillTools(result, registry)...)
				}
			}

			// Moteur actif : après chaque outil (et chaque assert), on dit au modèle
			// ce qu'il peut appeler maintenant — sans qu'il ait à le deviner.
			if restricted && (!isDatalogTool(tc.Function.Name) || tc.Function.Name == "assert") {
				if s, ok := dlRef.Get().(*reason.Session); ok {
					result += unlockedNote(s)
				}
			}

			// Une skill vient d'être chargée : ses instructions changent
			// souvent largement le plan. On le reconstruit, et le nouveau
			// plan est joint au résultat (c'est là que le modèle le lit).
			var newPlan string
			if tc.Function.Name == "load_skill" && callErr == nil && replans < maxReplans {
				replans++
				newPlan = replanAfterSkill(ctx, conv, registry, func(m string) {
					if onEvent != nil {
						onEvent(Event{Kind: EventWarning, Result: m})
					}
				})
				if newPlan != "" {
					result += "\n\n[plan rebuilt from this skill — it replaces the initial plan]\n" + newPlan
				}
			}

			// Ajouté à conv AVANT l'événement : l'affichage du niveau de
			// contexte (déclenché par l'événement) doit déjà compter ce résultat.
			conv.AppendRaw(llm.Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Content:    result,
			})

			if onEvent != nil {
				onEvent(Event{Kind: EventToolResult, Tool: tc.Function.Name, Result: result, Err: callErr})
				// Avancement du plan après une étape exécutée ou un changement de
				// la base par le modèle.
				if restricted && (!isDatalogTool(modelCall) || modelCall == "assert") {
					if s, ok := dlRef.Get().(*reason.Session); ok {
						if txt := s.Update(); txt != "" {
							onEvent(Event{Kind: EventProgress, Result: txt})
						}
					}
				}
				if newPlan != "" {
					onEvent(Event{Kind: EventPlan, Result: newPlan})
					if s, ok := dlRef.Get().(*reason.Session); ok {
						if v := s.View(); v != "" {
							onEvent(Event{Kind: EventProgress, Result: v})
						}
					}
				}
			}
		}

		// Vérifié une fois le lot de tool_calls de cette étape entièrement
		// traité, jamais au milieu (voir la boucle ci-dessus) : l'API exige
		// une réponse "tool" pour CHAQUE tool_call demandé par le même
		// message assistant avant d'accepter le tour suivant — s'arrêter en
		// cours de lot casserait ce contrat, même pour injecter ce message.
		if maxConsecutiveShellFailures > 0 && consecutiveShellFailures >= maxConsecutiveShellFailures {
			consecutiveShellFailures = 0
			nudge := fmt.Sprintf(shellFailureNudgeTemplate, maxConsecutiveShellFailures)
			conv.AddUser(nudge)
			if onEvent != nil {
				onEvent(Event{Kind: EventWarning, Result: nudge})
			}
		}
	}

	return "", lastUsage, fmt.Errorf("nombre maximal d'étapes d'outils atteint (%d) sans réponse finale", maxSteps)
}
