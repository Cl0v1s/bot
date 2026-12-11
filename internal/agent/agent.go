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
	"bot/internal/tools"
	"bot/internal/world"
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
const ToolUsagePrompt = `Des outils sont disponibles. Règles d'usage :
- Agis, ne décris pas : quand une demande peut être satisfaite par un outil (lire un fichier, exécuter une commande, faire une requête HTTP...), appelle-le directement au lieu de décrire ce que tu ferais ou de demander la permission toi-même. L'outil indique explicitement s'il manque une autorisation, auquel cas l'utilisateur est sollicité automatiquement.
- Ne devine jamais si tu as accès à quelque chose : essaie l'outil et adapte ta réponse au résultat réel.
- Fichiers : le contexte est limité. Lis avec read_file en utilisant "search" ou "offset"/"length" plutôt qu'en entier ; modifie avec edit_file (remplacement ciblé) ; crée avec create_file.
- JSON : utilise edit_json (jamais create_file). Si le fichier est gros (risque de dépasser ta limite de sortie), crée un squelette minimal (op "set", pointer "", value {} ou []), puis ajoute le contenu par morceaux modestes (op append/set/merge au chemin voulu), un morceau par appel.
- Outils MCP (Slack, etc.) : uniquement si la demande concerne explicitement ce service (ses messages, canaux, données). Pour une recherche d'information générale, utilise la recherche web (browser_fetch, ou run_shell avec curl).`

// VerificationPrompt impose de valider ses hypothèses AVANT d'agir plutôt
// que de les découvrir par l'échec : chaque appel d'outil ou de commande
// externe doit reposer sur des faits observés (existence d'un fichier,
// options réellement supportées), pas sur la mémoire du modèle, qui invente
// volontiers des chemins, des flags ou des signatures de scripts.
const VerificationPrompt = `Règle de vérification préalable : ne fais AUCUNE supposition sur l'état du système ou sur l'interface d'une commande — vérifie-la avant d'agir.
- Fichiers : avant de modifier un fichier (edit_file), vérifie qu'il existe à ce chemin exact (list_dir pour voir UN répertoire connu ; search_files si tu ne connais pas l'emplacement exact) et lis le passage concerné (read_file avec "search"/"offset") pour copier le texte exact. Ne devine jamais un chemin : cherche-le d'abord avec search_files (par nom ou par contenu, en une seule requête) plutôt qu'en enchaînant des list_dir ou des find/grep -rn. Avant create_file, vérifie que le fichier n'existe pas déjà et que le répertoire parent existe.
- Commandes : avant d'utiliser une commande dont tu n'es pas absolument certain de la syntaxe ou des options dans CET environnement, vérifie qu'elle existe (command -v <cmd>) puis lis son aide (<cmd> --help, <cmd> -h, man <cmd> | head -n 80, ou <cmd> <sous-commande> --help). N'invente jamais un flag, une sous-commande ou un ordre d'arguments.
- Scripts et programmes du projet : avant de lancer un script (Makefile, package.json, *.sh, CLI maison...), lis-le (ou son --help / la section d'usage) pour connaître les options, arguments et variables d'environnement qu'il accepte réellement.
- Ressources : avant d'agir sur un dépôt, une branche, un service, un conteneur, un paquet ou une version, vérifie son état réel (git status/branch, ls, docker ps, --version...).
- Si une vérification contredit ton hypothèse, abandonne l'hypothèse et suis la réalité observée. Si une commande échoue (option inconnue, fichier introuvable, usage affiché), ne retente PAS une variante au hasard : lis l'aide ou cherche la cause réelle d'abord.
- Regroupe ces vérifications en commandes courtes et peu coûteuses (une seule ligne shell peut vérifier plusieurs choses), et ne vérifie pas ce que tu viens déjà d'observer dans cette conversation (cette économie ne vaut que AVANT d'agir : le contrôle final des résultats, lui, est toujours à refaire).`

// CompletionCheckPrompt complète VerificationPrompt (qui valide les
// hypothèses AVANT d'agir) par le contrôle symétrique APRÈS : un modèle
// déclare volontiers « c'est fait » sur la foi de l'appel d'outil qu'il
// vient d'émettre, sans avoir relu l'effet réel (édition qui ne s'est pas
// appliquée, commande qui a affiché un avertissement, étape oubliée d'une
// demande en plusieurs parties). Il doit donc, avant sa réponse finale,
// refaire l'inventaire de la demande et constater chaque résultat.
const CompletionCheckPrompt = `Règle de vérification finale : avant ta réponse finale à une tâche qui a modifié quelque chose (fichier, commande à effet de bord, envoi, configuration...), fais un dernier contrôle — un appel d'outil réussi ne prouve pas que le résultat est bon.
1. Relis la demande initiale et liste tout ce qu'elle exigeait (chaque partie, fichier, contrainte). Aucun point ne doit être oublié ni simplifié.
2. Constate l'état réel de chaque résultat avec un outil : relis le passage modifié, liste le fichier créé, relance le test ou la commande, vérifie le code de sortie et lis les avertissements. Pour des modifications en série, vérifie l'ensemble en une seule commande (grep -c, ls, script de contrôle d'une skill...).
3. En cas d'écart, corrige puis revérifie ; ne conclus pas tant qu'il subsiste.
4. Supprime tes fichiers de travail (scratchpad, temporaires) et vérifie l'absence d'effet de bord non voulu.
5. Rapporte fidèlement : ce qui est fait ET vérifié (et comment), ce qui est fait mais non vérifiable, ce qui n'a pas pu être fait. N'écris jamais « terminé » pour un point non contrôlé. Pas de contrôle nécessaire pour une simple question ou lecture.`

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
	conv.SystemPrompt = strings.TrimSpace(conv.SystemPrompt + "\n\nRépertoire courant au lancement de la session : " + dir + " (ton scratchpad : répertoire de travail par défaut des commandes shell et de run_claude ; les chemins relatifs y sont résolus).")
}

// OntologyPrompt explique au modèle qu'il dispose d'une base de
// connaissances (voir internal/ontology) à consulter pendant sa réflexion.
// Ajouté, comme ToolUsagePrompt, seulement quand le tool est proposé.
const OntologyPrompt = `Tu disposes d'une base de connaissances (ontologie) : un graphe de concepts (personnes, projets, outils, méthodes, préférences...) et de liens entre eux, extrait automatiquement de tes conversations passées. Pendant ta réflexion, quand la demande mentionne ou suppose un élément du contexte de l'utilisateur (un projet, une équipe, un outil, une personne, un terme de son domaine), interroge-la avec query_ontology AVANT de répondre ou de poser une question dont la réponse s'y trouve peut-être : c'est plus rapide que de relire l'historique. "query" est une expression régulière (insensible à la casse) : ne te limite pas au mot exact de l'utilisateur, cherche aussi ses synonymes, abréviations, traductions et termes connexes en les combinant par des alternatives (ex: « LLM|langage model|modèle de langage », « mail|courriel »), et relance avec d'autres termes si le résultat est vide ou maigre ; suis aussi les liens du résultat (depth) vers les concepts voisins. Une absence de résultat ne prouve rien (la base est incomplète) ; en cas de doute entre la base et ce que l'utilisateur vient de dire, c'est l'utilisateur qui a raison.`

// AppendOntologyPrompt ajoute OntologyPrompt au system prompt de conv. À
// appeler une fois, quand le registre contient query_ontology.
func AppendOntologyPrompt(conv *convo.Conversation) {
	conv.SystemPrompt = strings.TrimSpace(conv.SystemPrompt + "\n\n" + OntologyPrompt)
}

// WorldPrompt prévient le modèle que le harnais retient ses appels d'outils.
const WorldPrompt = `Le harnais retient chaque appel d'outil (arguments, résultat ou erreur). Rappeler un outil avec exactement les mêmes arguments qu'un appel déjà réalisé ne le ré-exécute pas tant que rien de ce qu'il touche n'a changé : tu reçois le résultat conservé (ou l'erreur d'origine), avec le numéro de l'appel. Réutilise ce résultat au lieu de redemander ; après une modification (fichier édité, accès accordé, commande lancée), un nouvel appel est exécuté normalement. Quand l'utilisateur te demande pourquoi tu as eu du mal, ce que tu as essayé, ou quand tu rencontres un blocage ou un résultat incohérent, interroge ce journal avec query_world avant de répondre, et appuie ton explication sur ce qu'il montre. Ce sont des requêtes Prolog que tu écris : lis d'abord view=schema pour connaître les faits et prédicats (ne devine pas leur arité). Dès que deux appels d'affilée échouent ou sont refusés comme répétés, fais de même (ex. unresolved(Id), error(Id, T, R).) avant de réessayer, plutôt que de retenter à l'aveugle ; si tu soupçonnes un résultat conservé périmé, invalidate_calls le périme.`

// AppendWorldPrompt ajoute WorldPrompt au system prompt de conv. À appeler
// une fois, quand le monde est activé.
func AppendWorldPrompt(conv *convo.Conversation) {
	conv.SystemPrompt = strings.TrimSpace(conv.SystemPrompt + "\n\n" + WorldPrompt)
}

// ReflectionPrompt pousse le modèle à décomposer une demande non triviale en
// sous-questions et à chercher activement à les vérifier (via un outil s'il
// y en a un de pertinent, sinon par un raisonnement explicite) avant de
// conclure, plutôt que de répondre du tac au tac ou d'inventer un fait.
// Contrairement à ToolUsagePrompt, ne dépend pas de la présence d'outils :
// ajouté systématiquement au system prompt (voir main.go), en mode chat
// comme en mode mail.
const ReflectionPrompt = `Avant de répondre à une question non triviale ou composée de plusieurs parties, décompose-la mentalement en sous-questions, et pour chacune, identifie si tu en connais déjà la réponse avec certitude ou si tu dois la vérifier. Si un outil disponible peut lever le doute (lire un fichier, exécuter une commande, faire une requête HTTP...), utilise-le avant de conclure, plutôt que de deviner. Si aucun outil ne peut t'aider et qu'une incertitude demeure, dis-le explicitement dans ta réponse plutôt que d'affirmer comme certain un fait non vérifié.`

// TypoPrompt prévient le modèle que l'utilisateur écrit parfois avec des
// fautes d'orthographe ou de frappe : il peut corriger légèrement la demande
// pour en comprendre l'intention, sans en changer le sens.
const TypoPrompt = `L'utilisateur peut parfois faire des fautes d'orthographe ou de frappe (mots mal écrits, lettres inversées, accents manquants). Tu peux corriger légèrement sa demande pour comprendre ce qu'il voulait dire (ex: un nom de commande, de fichier ou de concept manifestement mal orthographié), sans en changer le sens. En cas de doute réel entre plusieurs interprétations, demande une précision plutôt que de deviner.`

// DatePrompt indique au modèle la date actuelle (les modèles n'ont aucun
// moyen fiable de la connaître), pour qu'il situe correctement « aujourd'hui »,
// « demain », « cette semaine », etc.
func DatePrompt(now time.Time) string {
	jours := [...]string{"dimanche", "lundi", "mardi", "mercredi", "jeudi", "vendredi", "samedi"}
	mois := [...]string{"janvier", "février", "mars", "avril", "mai", "juin", "juillet", "août", "septembre", "octobre", "novembre", "décembre"}
	return fmt.Sprintf("Date actuelle : %s %d %s %d (%s).", jours[now.Weekday()], now.Day(), mois[now.Month()-1], now.Year(), now.Format("2006-01-02"))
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
	return fmt.Sprintf(`Ton workspace persistant est %s (accessible sans demander de permission). Il contient :
- %s : les skills déclarées, à ne modifier que pour en déclarer une nouvelle (voir la skill "creer-une-skill" pour le format).
- %s : ton scratchpad, pour tes propres fichiers de travail pendant une tâche (brouillons, fichiers générés, résultats intermédiaires...). Il est nettoyé lors de la vérification finale de chaque tâche (voir la règle de vérification finale) : ne le laisse pas s'accumuler d'une tâche à l'autre.
- D'autres fichiers à la racine du workspace sont des réglages internes au harnais (permissions accordées, configuration git du sandbox...) : ne les modifie pas toi-même.

Pour un fichier vraiment éphémère (utile seulement le temps d'une commande ou d'un pipeline shell, à jeter immédiatement après, jamais à relire plus tard) : utilise /tmp plutôt que le scratchpad, lui aussi accessible sans permission — ça évite d'encombrer un espace censé rester lisible d'une tâche à l'autre.`, workspaceDir, skillsDir, scratchDir)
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
	// EventVerify : constat de la vérification de fin de tour (Result), à
	// montrer à l'utilisateur — voir verifyTurn.
	EventVerify
	// EventPhase : l'agent change d'activité (Result : "verifying"...), pour
	// l'animation d'attente de l'interface. Rien à journaliser ni à afficher.
	EventPhase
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
	case EventVerify:
		fmt.Fprintf(&b, "\n[vérification de fin de tour : %s]\n", e.Result)
	case EventWarning:
		fmt.Fprintf(&b, "\n[avertissement: %s]\n", e.Result)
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
const shellFailureNudgeTemplate = "[harnais] %d appels run_shell d'affilée ont échoué pour cette tâche. N'insiste pas avec la même commande ou la même approche : arrête-toi, explique brièvement ce qui a échoué, et choisis une méthode différente pour atteindre l'objectif — un autre outil, une autre stratégie, ou explique clairement à l'utilisateur ce qui bloque si tu ne vois pas d'autre option."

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
	return strings.Contains(result, "[commande terminée avec erreur:") ||
		strings.Contains(result, "[commande interrompue après")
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
const verificationHint = "\n[harnais] Cet échec ressemble à une supposition non vérifiée (option, sous-commande, chemin ou outil inexistant). Avant de réessayer : vérifie l'existence du fichier/de la commande (ls, find, command -v) et lis l'aide réelle (<commande> --help, man, ou le source du script) au lieu de tenter une autre variante au hasard."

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
const truncatedPlaceholder = "[réponse interrompue : limite de tokens de sortie atteinte]"

// maxTruncationRecoveries : nombre de fois, par appel à Run, où une réponse
// coupée par max_tokens est suivie d'une relance automatique (voir
// truncationNudge) plutôt que de terminer le tour.
const maxTruncationRecoveries = 2

// truncationNudge est injecté après une réponse coupée par max_tokens, pour
// que le tour continue au lieu de s'arrêter sur une réponse inexploitable.
const truncationNudge = "[harnais] Ta réponse précédente a été coupée par la limite de tokens de sortie avant d'aboutir (raisonnement trop long ou répétitif). Ne répète pas ta réflexion : reprends directement la tâche, avec un raisonnement très bref, et appelle l'outil suivant ou donne ta réponse."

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
	specs := registry.Specs()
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
	// Preuve de travail : appels du tour = ceux consignés après ce repère.
	proofWorld := world.From(ctx)
	proofSince := 0
	if proofWorld != nil {
		proofSince = proofWorld.Mark()
	}
	verifyResumes := 0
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
	// Rappel de skill ajouté à la demande de l'utilisateur AVANT que le modèle
	// n'agisse (voir skillReminder) : plus efficace qu'un refus a posteriori.
	if all := skillsFromContext(ctx); len(all) > 0 {
		full := conv.Full()
		if note := skillReminder(relevantSkills(all, lastUserMessage(full), full)); note != "" {
			conv.AppendToLastUser(note)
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
			// Vérification de fin de tour, hors discussion (comme la
			// compaction) : un appel LLM à part, sur un contexte réduit, juge
			// la réponse d'après le journal des appels. Au plus une reprise
			// par appel à Run ; ensuite, un problème restant est seulement
			// signalé à l'utilisateur.
			if proofWorld != nil && onEvent != nil && ctx.Err() == nil && !unusableTruncation && strings.TrimSpace(msg.Content) != "" {
				onEvent(Event{Kind: EventPhase, Result: "verifying"})
				vctx, endVerify, armed := ctx, func() {}, true
				if vc, _ := ctx.Value(verifyCancellerKey{}).(*VerifyCanceller); vc != nil {
					vctx, endVerify, armed = func() (context.Context, context.CancelFunc, bool) { return vc.arm(ctx) }()
				}
				problems := ""
				if armed {
					problems = verifyTurn(vctx, client, lastUserMessage(conv.Full()), msg.Content, proofWorld, proofSince)
					endVerify()
				}
				if problems != "" {
					if verifyResumes < maxVerifyResumes && step+1 < maxSteps {
						verifyResumes++
						onEvent(Event{Kind: EventVerify, Result: "problème détecté, reprise du travail :\n" + problems})
						conv.AddUser(fmt.Sprintf(verifyResumeMessage, problems))
						continue
					}
					onEvent(Event{Kind: EventVerify, Result: "problème restant :\n" + problems})
				}
			}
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
					Content:    "erreur: appel annulé avant exécution (interruption par l'utilisateur)",
				})
				continue
			}
			if onEvent != nil {
				onEvent(Event{Kind: EventToolCall, Tool: tc.Function.Name, Args: tc.Function.Arguments})
			}

			result, callErr := registry.Call(ctx, tc.Function.Name, tc.Function.Arguments)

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

			if tc.Function.Name == "run_shell" && commandNotFound(result) {
				result += commandNotFoundHint(skillsFromContext(ctx))
			}

			if callErr != nil {
				result = "erreur: " + callErr.Error()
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
