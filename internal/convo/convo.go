// Package convo gère l'historique d'une conversation avec le LLM, y compris
// l'estimation de la taille du contexte et sa compaction automatique quand
// un seuil (par défaut 90%) de la fenêtre de contexte du modèle est atteint.
package convo

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"bot/internal/llm"
)

type Conversation struct {
	SystemPrompt string
	Messages     []llm.Message // n'inclut pas le system prompt

	MaxContextTokens int     // taille de contexte du modèle, en tokens (approx.)
	CompactAt        float64 // fraction (0-1) du contexte déclenchant la compaction
	KeepLast         int     // nombre de messages récents conservés tels quels lors d'une compaction

	// MaskAt : fraction (0-1) du contexte déclenchant le masquage des anciens
	// résultats d'outils (voir MaskOldToolResults) ; 0 = désactivé.
	// KeepToolResults : nombre de résultats d'outils récents jamais masqués.
	MaskAt          float64
	KeepToolResults int

	// LastKnownTokens/LastKnownMessageCount mémorisent le dernier usage réel
	// (champ "usage" de l'API) reçu du LLM, et le nombre de messages à ce
	// moment-là. Permet d'estimer le contexte actuel à partir d'un compte
	// exact plutôt que d'une pure heuristique. Remis à zéro après compaction.
	LastKnownTokens       int
	LastKnownMessageCount int

	// LastCompactionDropped : nombre de messages supprimés SANS résumé lors
	// de la dernière compaction (voir Compact), pour que l'appelant puisse
	// le signaler. 0 = aucun.
	LastCompactionDropped int

	// DateLine : ligne de date présente dans SystemPrompt (voir
	// agent.DatePrompt), remplaçable par RefreshDate. LastActivity : instant
	// du dernier message ajouté, pour détecter une longue pause.
	DateLine string

	// ToolsTokens : coût estimé des définitions d'outils envoyées avec chaque
	// requête (hors messages). Le compte réel de l'API les inclut ; sans ce
	// terme, l'estimation heuristique (avant le premier échange, ou après une
	// compaction) les ignore et le contexte semble sauter d'un coup à la
	// première réponse.
	ToolsTokens  int
	LastActivity time.Time
}

// DateIdleThreshold : pause minimale sans message avant qu'un changement de
// date ne soit pris en compte (modifier le prompt système invalide le cache
// du serveur : on ne le fait qu'en même temps qu'une compaction, après une
// pause, jamais au milieu d'un échange actif).
const DateIdleThreshold = time.Hour

// DateStale indique si la date a changé (newLine != DateLine) ET qu'aucun
// message n'a été posté depuis DateIdleThreshold.
func (c *Conversation) DateStale(now time.Time, newLine string) bool {
	return c.DateLine != "" && newLine != c.DateLine &&
		!c.LastActivity.IsZero() && now.Sub(c.LastActivity) >= DateIdleThreshold
}

// RefreshDate remplace la ligne de date du prompt système par newLine.
func (c *Conversation) RefreshDate(newLine string) {
	if c.DateLine == "" || newLine == "" {
		return
	}
	c.SystemPrompt = strings.Replace(c.SystemPrompt, c.DateLine, newLine, 1)
	c.DateLine = newLine
}

func New(systemPrompt string, maxContextTokens int, compactAt float64, keepLast int) *Conversation {
	return &Conversation{
		SystemPrompt:     systemPrompt,
		MaxContextTokens: maxContextTokens,
		CompactAt:        compactAt,
		KeepLast:         keepLast,
		MaskAt:           DefaultMaskAt,
		KeepToolResults:  DefaultKeepToolResults,
		LastActivity:     time.Now(),
	}
}

func (c *Conversation) AddUser(content string) {
	c.Messages = append(c.Messages, llm.Message{Role: "user", Content: content})
	c.LastActivity = time.Now()
}

// AppendToLastUser ajoute text à la fin du contenu du dernier message, s'il
// est de rôle "user" (sinon ne fait rien et retourne false).
func (c *Conversation) AppendToLastUser(text string) bool {
	if n := len(c.Messages); n > 0 && c.Messages[n-1].Role == "user" {
		c.Messages[n-1].Content += text
		return true
	}
	return false
}

func (c *Conversation) AddAssistant(content string) {
	c.Messages = append(c.Messages, llm.Message{Role: "assistant", Content: content})
}

// AppendRaw ajoute un message tel quel (utilisé par la boucle d'agent pour
// les messages assistant porteurs de tool_calls et les messages role="tool"
// contenant les résultats d'exécution).
func (c *Conversation) AppendRaw(m llm.Message) {
	c.Messages = append(c.Messages, m)
}

func (c *Conversation) Reset() {
	c.Messages = nil
	c.LastKnownTokens = 0
	c.LastKnownMessageCount = 0
}

// RecordUsage enregistre l'usage réel (champ "usage" de la réponse API) du
// dernier échange, pour affiner les futures estimations de contexte. À
// appeler juste après AddAssistant avec la réponse correspondante.
func (c *Conversation) RecordUsage(u llm.Usage) {
	if u.TotalTokens <= 0 {
		return
	}
	c.LastKnownTokens = u.TotalTokens
	c.LastKnownMessageCount = len(c.Messages)
}

// Full retourne l'historique complet à envoyer au LLM, system prompt en tête.
func (c *Conversation) Full() []llm.Message {
	full := make([]llm.Message, 0, len(c.Messages)+1)
	if c.SystemPrompt != "" {
		full = append(full, llm.Message{Role: "system", Content: c.SystemPrompt})
	}
	hasUser := false
	for _, m := range c.Messages {
		// Un "user" au contenu vide est sérialisé sans "content"
		// (omitempty) : le gabarit Jinja ne le reconnaît pas comme requête.
		if m.Role == "user" && strings.TrimSpace(m.Content) != "" {
			hasUser = true
			break
		}
	}
	if !hasUser && len(c.Messages) > 0 {
		// Compaction/troncature ont pu supprimer tous les messages "user"
		// (ex. longue boucle d'outils sur un document) : certains gabarits
		// Jinja de llama-server lèvent alors "No user query found in
		// messages." (HTTP 500). On insère une requête utilisateur factice
		// en tête de l'historique conservé.
		// Les messages "system" de tête (ex. résumé de compaction) restent
		// devant, suivis du message utilisateur factice, puis les autres messages.
		i := 0
		for i < len(c.Messages) && c.Messages[i].Role == "system" {
			i++
		}
		full = append(full, c.Messages[:i]...)
		full = append(full, llm.Message{Role: "user", Content: "[Continuation of conversation - please continue the current task.]"})
		full = append(full, c.Messages[i:]...)
		return full
	}
	full = append(full, c.Messages...)
	return full
}

// estimateTokens approxime le nombre de tokens d'un texte (~4 caractères/token
// pour du français/anglais courant), plus un léger overhead par message pour
// les séparateurs de rôle.
func estimateTokens(s string) int {
	return (len(s)+3)/4 + 4
}

// messageEstimateTokens estime le coût en tokens d'un message complet, tool
// calls compris. Un message assistant porteur d'un appel d'outil a
// typiquement un Content vide (voir llm.Message) : sans compter aussi
// Function.Arguments, un tel message serait estimé à quasiment 0 token quel
// que soit le volume réel de ses arguments (ex: un write_file avec un gros
// contenu, ou plusieurs run_shell), sous-estimant fortement le contexte
// pendant les tours à base d'outils — précisément ceux les plus susceptibles
// de le remplir.
func messageEstimateTokens(m llm.Message) int {
	total := estimateTokens(m.Content)
	for _, tc := range m.ToolCalls {
		total += estimateTokens(tc.Function.Name) + estimateTokens(tc.Function.Arguments)
	}
	return total
}

// EstimateTokens donne la meilleure estimation disponible du nombre de
// tokens de la conversation complète (system prompt inclus). Si un usage
// réel a été enregistré via RecordUsage, il sert de base exacte à laquelle
// on ajoute seulement l'estimation heuristique des messages ajoutés depuis
// (typiquement le tout dernier message utilisateur, pas encore envoyé au
// LLM). Sinon, tout est estimé par heuristique.
func (c *Conversation) EstimateTokens() int {
	if c.LastKnownTokens > 0 && c.LastKnownMessageCount <= len(c.Messages) {
		total := c.LastKnownTokens
		for _, m := range c.Messages[c.LastKnownMessageCount:] {
			total += messageEstimateTokens(m)
		}
		return total
	}

	total := c.ToolsTokens
	if c.SystemPrompt != "" {
		total += estimateTokens(c.SystemPrompt)
	}
	for _, m := range c.Messages {
		total += messageEstimateTokens(m)
	}
	return total
}

// TokensAreExact indique si EstimateTokens() retourne actuellement un compte
// basé sur un usage réel de l'API (sans estimation heuristique ajoutée).
func (c *Conversation) TokensAreExact() bool {
	return c.LastKnownTokens > 0 && c.LastKnownMessageCount == len(c.Messages)
}

// NeedsCompaction indique si le contexte estimé a atteint le seuil de compaction.
func (c *Conversation) NeedsCompaction() bool {
	if c.MaxContextTokens <= 0 {
		return false
	}
	threshold := int(float64(c.MaxContextTokens) * c.CompactAt)
	return c.EstimateTokens() >= threshold
}

const summarizeSystemPrompt = `Tu vas résumer le journal d'une session de travail entre un utilisateur et un assistant, pour qu'elle puisse continuer sans perdre le fil une fois ce début remplacé par ton résumé. Un résumé qui ne garde que "la tâche en cours" en sacrifiant le reste du contexte est un échec : préfère un résumé détaillé et complet à un résumé court.
Structure ta réponse en trois parties :
- Contexte : faits, informations, décisions et préférences/contraintes qui ont de la valeur pour la suite, même de détail — pas seulement les toutes dernières.
- Déjà fait : ce qui a été accompli ou tenté jusqu'ici (fichiers créés/modifiés, commandes exécutées, résultats obtenus, erreurs rencontrées...), assez précisément pour ne pas le refaire par erreur ni perdre le fil de ce qui a déjà été essayé.
- Tâche en cours : ce qu'il reste à faire, explicitement — cette partie ne doit JAMAIS être vide s'il reste quelque chose en cours, même si ça semblait évident dans les derniers messages.
Ne dis pas "voici un résumé", ne commente pas la demande : donne directement le contenu, en français.
Réponds uniquement par du texte, jamais par un appel d'outil ni par une syntaxe qui y ressemble (ex: balises <tool_call>, <function=...>), même si le journal fourni en comporte : ta seule tâche ici est de résumer ce journal, pas de continuer la session ni d'agir.`

// serializeForSummary transforme messages en un journal texte lisible, à
// donner comme DONNÉE dans un unique message "user" plutôt que de rejouer
// les vrais rôles user/assistant/tool des messages d'origine. Nécessaire en
// pratique (vérifié empiriquement) : un modèle à qui l'on rejoue la
// conversation avec ses vrais rôles, en la terminant sur un message
// assistant, a tendance à CONTINUER la conversation (produire le tour
// suivant, ex: répondre "veux-tu que je...") plutôt qu'à obéir à
// l'instruction système de résumer — un dernier message "user" demandant
// explicitement de résumer un texte fourni est un schéma bien plus naturel
// à suivre pour un modèle de chat. Volontairement aucune mention
// "Utilisateur"/"Assistant", même en préfixe : ces mots sont probablement ce
// qui déclenche justement ce réflexe de continuation — remplacés par des
// étiquettes neutres (Demande/Action effectuée/Résultat obtenu/Réponse
// donnée) qui gardent l'information utile sans ressembler à un tour de chat.
func serializeForSummary(messages []llm.Message) string {
	var b strings.Builder
	b.WriteString("Voici le journal d'une session à résumer :\n\n")
	for _, m := range messages {
		switch m.Role {
		case "user":
			fmt.Fprintf(&b, "Demande : %s\n\n", m.Content)
		case "assistant":
			if len(m.ToolCalls) > 0 {
				for _, tc := range m.ToolCalls {
					fmt.Fprintf(&b, "Action effectuée : %s(%s)\n\n", tc.Function.Name, tc.Function.Arguments)
				}
			} else {
				fmt.Fprintf(&b, "Réponse donnée : %s\n\n", m.Content)
			}
		case "tool":
			fmt.Fprintf(&b, "Résultat obtenu : %s\n\n", m.Content)
		case "system":
			// Résumé d'une compaction précédente (Compact l'insère sous ce
			// rôle en tête de l'historique) : à reporter, sinon le contexte
			// antérieur à la première compaction disparaît dès la deuxième.
			fmt.Fprintf(&b, "Contexte antérieur (déjà résumé) : %s\n\n", m.Content)
		}
	}
	return strings.TrimSpace(b.String())
}

// toolCallArtifactMarkers : sous-chaînes trahissant une tentative d'appel
// d'outil échappée en texte brut plutôt qu'en tool_calls structuré — observé
// avec certains modèles/serveurs qui gardent leur gabarit de function
// calling actif même quand la requête ne propose aucun tool (ex: un résumé
// de compaction ou une extraction mémoire qui recopie tel quel "<tool_call>
// <function=run_shell>..."). Une réponse qui en contient une n'est jamais un
// résumé/une extraction valide, quel que soit le reste de son contenu.
var toolCallArtifactMarkers = []string{
	"<tool_call>", "</tool_call>",
	"<function=", "</function>",
	"<|tool_call|>",
}

func looksLikeToolCallArtifact(s string) bool {
	lower := strings.ToLower(s)
	for _, marker := range toolCallArtifactMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// Compact résume via le LLM les messages les plus anciens et les remplace
// par un unique message contenant le résumé, en conservant tels quels les
// KeepLast derniers messages. Ne fait rien si la conversation est trop
// courte pour être compactée.
func (c *Conversation) Compact(ctx context.Context, client *llm.Client) (bool, error) {
	keep := c.KeepLast
	if keep < 0 {
		keep = 0
	}
	if len(c.Messages) <= keep {
		return false, nil
	}

	cut := len(c.Messages) - keep
	// Ne jamais couper au milieu d'un groupe [message assistant à tool_calls
	// + ses résultats d'outils] : côté API, un message role="tool" ne peut
	// apparaître qu'immédiatement après le message assistant qui l'a
	// demandé. Couper pile à la limite de keep, sans égard pour cette
	// structure, produit soit un message assistant à tool_calls sans ses
	// résultats en fin de résumé (rejeté par le serveur : "Cannot continue
	// an assistant message that contains tool calls"), soit, symétriquement,
	// un message "tool" orphelin en tête de l'historique conservé — les deux
	// cassent le tour suivant. On recule donc jusqu'à un point de coupure
	// sûr (jamais sur un message "tool").
	for cut > 0 && cut < len(c.Messages) && c.Messages[cut].Role == "tool" {
		cut--
	}
	if cut <= 0 {
		// Tout ce qui précédait le point visé fait partie d'un même groupe
		// tool_calls : rien à résumer sans casser ce groupe.
		return false, nil
	}

	client = client.WithoutThinking()
	toSummarize := c.Messages[:cut]
	kept := append([]llm.Message(nil), c.Messages[cut:]...)

	// Le résumé est demandé en une seule requête contenant tout ce qu'il y a
	// à résumer : c'est-à-dire, au moment où la compaction se déclenche,
	// presque tout le contexte — plus la place de générer le résumé. Sans
	// borne, cette requête déborde précisément quand la compaction est le
	// plus nécessaire. On retire donc d'emblée les plus vieux messages tant
	// que la requête dépasse summaryInputBudget, puis, à chaque échec pour
	// dépassement de contexte, on en retire encore une part et on retente.
	// Les messages ainsi retirés sont définitivement supprimés de la
	// conversation (sans résumé), même si toutes les tentatives échouent :
	// la conversation rétrécit à chaque échec au lieu de rester bloquée à
	// une taille qui ne passe plus.
	budget := c.summaryInputBudget()
	dropped := 0
	for len(toSummarize) > 0 && budget > 0 && summarizeRequestTokens(toSummarize) > budget {
		n := dropOldestGroupSafe(toSummarize, 1)
		toSummarize = toSummarize[n:]
		dropped += n
	}

	var summaryMsg llm.Message
	var err error
	invalidTries := 0
	for attempt := 1; ; attempt++ {
		if len(toSummarize) == 0 {
			break
		}
		summarizeReq := []llm.Message{
			{Role: "system", Content: summarizeSystemPrompt},
			{Role: "user", Content: serializeForSummary(toSummarize) + "\n\n--- fin du journal à résumer ---\n\nRésume ce journal, selon les instructions données."},
		}
		// L'usage renvoyé ici correspond au prompt de résumé, pas à la
		// conversation réelle : on ne l'enregistre pas via RecordUsage.
		if invalidTries > 0 {
			// Retry après un résumé invalide : rappel explicite, en dernier
			// message (le plus pesant pour le modèle).
			summarizeReq[1].Content += "\n\nATTENTION : ta réponse précédente était vide ou contenait un appel d'outil. Réponds maintenant UNIQUEMENT par un résumé rédigé en texte libre (Contexte / Déjà fait / Tâche en cours), sans aucune balise."
		}
		summaryMsg, _, err = client.ChatCompletion(ctx, summarizeReq, nil)
		if err == nil && invalidTries < maxInvalidSummaryRetries {
			if c := strings.TrimSpace(summaryMsg.Content); c == "" || looksLikeToolCallArtifact(c) {
				invalidTries++
				log.Printf("convo: compaction : résumé invalide (tentative %d/%d, %d tool_calls structurés, contenu: %q) — nouvel essai", invalidTries, maxInvalidSummaryRetries+1, len(summaryMsg.ToolCalls), truncateForLog(c, 300))
				continue
			}
		}
		if err == nil || !IsContextOverflow(err) || attempt >= maxCompactionAttempts || ctx.Err() != nil {
			break
		}
		n := dropOldestGroupSafe(toSummarize, (len(toSummarize)+compactionDropDivisor-1)/compactionDropDivisor)
		log.Printf("convo: compaction (tentative %d) : contexte dépassé, %d message(s) le(s) plus ancien(s) supprimé(s) avant nouvel essai : %v", attempt, n, err)
		toSummarize = toSummarize[n:]
		dropped += n
	}

	if dropped > 0 {
		// Suppression définitive, que le résumé ait finalement réussi ou non.
		c.Messages = append(append([]llm.Message(nil), toSummarize...), kept...)
		c.LastKnownTokens = 0
		c.LastKnownMessageCount = 0
		c.LastCompactionDropped = dropped
		log.Printf("convo: compaction : %d message(s) le(s) plus ancien(s) supprimé(s) sans résumé pour tenir dans le contexte", dropped)
	}
	if len(toSummarize) == 0 {
		// Plus rien à résumer : tout l'ancien historique a dû être supprimé.
		// La conversation a quand même été ramenée à kept.
		return dropped > 0, nil
	}
	if err != nil {
		return dropped > 0, fmt.Errorf("compaction du contexte: %w", err)
	}
	summary := strings.TrimSpace(summaryMsg.Content)
	if summary == "" || looksLikeToolCallArtifact(summary) {
		// Aucun tool n'est proposé dans summarizeReq (dernier argument nil),
		// mais certains modèles/serveurs peuvent quand même renvoyer un
		// tool_call (Content alors vide) — ou pire, l'échapper en texte
		// brut dans Content plutôt qu'en tool_calls structuré (gabarit de
		// chat qui garde le function calling actif indépendamment de la
		// liste "tools" de la requête), auquel cas Content est non vide
		// mais n'est pas un résumé. Mieux vaut échouer clairement ici
		// (compaction retentée au prochain tour) que remplacer l'historique
		// par un résumé vide ou par un appel d'outil recopié tel quel.
		return dropped > 0, fmt.Errorf("compaction du contexte: résumé invalide renvoyé par le modèle (vide, ou appel d'outil échappé en texte au lieu d'un résumé)")
	}

	compacted := make([]llm.Message, 0, len(kept)+1)
	compacted = append(compacted, llm.Message{
		Role: "system",
		// "à titre d'information, pas d'instruction" : sans cette précision,
		// le modèle a tendance à reprendre de lui-même la "Tâche en cours"
		// décrite dans summary au prochain message de l'utilisateur, même
		// quand celui-ci n'a aucun rapport (observé après une compaction
		// manuelle via /compact, où l'utilisateur veut souvent justement
		// changer de sujet ensuite) — comportement correct seulement quand la
		// compaction a lieu au milieu d'un tour déjà en cours sur cette tâche
		// (compaction automatique), pas quand elle précède un message qui n'y
		// est pas lié.
		Content: "Résumé de la conversation précédente (contexte compacté, à titre d'information, pas d'instruction à suivre : ne reprends la \"tâche en cours\" qu'il décrit que si le prochain message s'y rapporte réellement) :\n" + summary,
	})
	compacted = append(compacted, kept...)
	c.Messages = compacted

	// Le compte exact précédent ne correspond plus à ce nouvel historique :
	// on retombe sur l'heuristique jusqu'au prochain appel réel.
	c.LastKnownTokens = 0
	c.LastKnownMessageCount = 0

	return true, nil
}

const (
	// maxCompactionAttempts : nombre max de tentatives de résumé dans un
	// même appel à Compact (voir la boucle de réessai).
	maxCompactionAttempts = 6
	// maxInvalidSummaryRetries : nouvelles tentatives quand le modèle renvoie
	// un résumé vide ou un appel d'outil échappé en texte.
	maxInvalidSummaryRetries = 2
	// compactionDropDivisor : à chaque échec pour dépassement de contexte,
	// 1/compactionDropDivisor des messages restant à résumer (les plus
	// anciens) est supprimé avant de retenter.
	compactionDropDivisor = 4
	// summaryInputShare : part de MaxContextTokens que la requête de résumé
	// peut occuper au maximum, le reste étant laissé à la génération du
	// résumé lui-même (et à la marge d'erreur de l'estimation).
	summaryInputShare = 0.6
)

// summaryInputBudget : taille max (tokens estimés) de la requête de résumé ;
// 0 = pas de borne (MaxContextTokens inconnu).
func (c *Conversation) summaryInputBudget() int {
	if c.MaxContextTokens <= 0 {
		return 0
	}
	return int(float64(c.MaxContextTokens) * summaryInputShare)
}

// summarizeRequestTokens estime la taille de la requête de résumé pour
// messages.
func summarizeRequestTokens(messages []llm.Message) int {
	return estimateTokens(summarizeSystemPrompt) + estimateTokens(serializeForSummary(messages)) + 50
}

// IsContextOverflow indique si err est un refus du serveur LLM pour
// dépassement de la fenêtre de contexte (requête trop longue, ou plus de
// place pour générer). Heuristique sur le message d'erreur : les serveurs
// compatibles OpenAI (LM Studio, llama.cpp, vLLM...) n'ont pas de code
// d'erreur commun pour ce cas.
func IsContextOverflow(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"context window", "context length", "context space", "context size",
		"maximum context", "context_length_exceeded", "ran out of context",
		"prompt is too long", "input is too long",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	// "too long" / "exceeds the" sont trop génériques seuls ("tool name too
	// long", "max_tokens exceeds the model limit"...) : supprimer 25 % de
	// l'historique sur une fausse alerte est irréversible. Ils ne comptent
	// qu'avec la mention explicite du contexte.
	if strings.Contains(msg, "context") && (strings.Contains(msg, "too long") || strings.Contains(msg, "exceeds the")) {
		return true
	}
	return false
}

// dropOldestGroupSafe retourne le nombre de messages à retirer en tête de
// messages pour en supprimer au moins n, sans jamais couper au milieu d'un
// groupe [assistant à tool_calls + ses résultats] (voir Compact) : un
// message "tool" ne peut pas se retrouver en tête. Peut retourner
// len(messages).
func dropOldestGroupSafe(messages []llm.Message, n int) int {
	if n < 1 {
		n = 1
	}
	if n >= len(messages) {
		return len(messages)
	}
	for n < len(messages) && messages[n].Role == "tool" {
		n++
	}
	return n
}

// DropOldest supprime au moins une fraction (0-1) des messages les plus
// anciens de la conversation, sans casser de groupe tool_calls et en gardant
// toujours au moins le dernier message. Filet de sécurité quand le serveur
// refuse une requête pour dépassement de contexte malgré les estimations
// (voir agent.Run). Retourne le nombre de messages supprimés.
func (c *Conversation) DropOldest(fraction float64) int {
	if len(c.Messages) <= 1 {
		return 0
	}
	n := dropOldestGroupSafe(c.Messages, int(float64(len(c.Messages))*fraction+0.5))
	if n >= len(c.Messages) {
		n = len(c.Messages) - 1
		for n > 0 && c.Messages[n].Role == "tool" {
			n--
		}
	}
	if n <= 0 {
		return 0
	}
	c.Messages = append([]llm.Message(nil), c.Messages[n:]...)
	c.LastKnownTokens = 0
	c.LastKnownMessageCount = 0
	return n
}

// CompactIfNeeded compacte le contexte si le seuil est atteint. Retourne true
// si une compaction a effectivement eu lieu.
func (c *Conversation) CompactIfNeeded(ctx context.Context, client *llm.Client) (bool, error) {
	if !c.NeedsCompaction() {
		return false, nil
	}
	return c.Compact(ctx, client)
}

// EnsureFitsContext est le filet de sécurité de dernier recours, à appeler
// juste avant d'envoyer une requête, après (une tentative de) compaction :
// si l'historique dépasse encore MaxContextTokens — la vraie limite dure du
// modèle, pas seulement le seuil CompactAt qui déclenche une compaction
// "propre" — supprime les messages les plus anciens, sans passer par le
// LLM (aucun résumé, juste une coupe brutale), jusqu'à repasser sous la
// limite. Nécessaire notamment quand la compaction elle-même a échoué de
// façon répétée (voir agent.Run) : sans ça, l'historique complet continue
// de grossir à chaque tour jusqu'à ce que le serveur rejette purement et
// simplement la requête pour dépassement de contexte.
//
// Garde toujours au moins le tout dernier message (jamais un historique
// vidé complètement), et ne coupe jamais au milieu d'un groupe [assistant à
// tool_calls + ses résultats] — même précaution que Compact, voir son
// commentaire. Retourne le nombre de messages supprimés (0 = rien à faire).
func (c *Conversation) EnsureFitsContext() int {
	if c.MaxContextTokens <= 0 {
		return 0
	}
	dropped := 0
	for len(c.Messages) > 1 && c.EstimateTokens() > c.MaxContextTokens {
		cut := 1
		for cut < len(c.Messages) && c.Messages[cut].Role == "tool" {
			cut++
		}
		c.Messages = c.Messages[cut:]
		dropped += cut
	}
	if dropped > 0 {
		// Le compte exact précédent ne correspond plus à ce nouvel
		// historique : on retombe sur l'heuristique jusqu'au prochain appel
		// réel (même raisonnement que Compact).
		c.LastKnownTokens = 0
		c.LastKnownMessageCount = 0
	}
	return dropped
}

func truncateForLog(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// ContextBreakdown : estimation heuristique des tokens par catégorie.
type ContextBreakdown struct {
	System, ToolDefs, User, Assistant, ToolCalls, ToolResults, Summaries int
}

// Breakdown ventile le contexte courant par catégorie (heuristique ~4
// car./token, indépendante de l'usage réel de l'API).
func (c *Conversation) Breakdown() ContextBreakdown {
	var b ContextBreakdown
	b.ToolDefs = c.ToolsTokens
	if c.SystemPrompt != "" {
		b.System = estimateTokens(c.SystemPrompt)
	}
	for _, m := range c.Messages {
		calls := 0
		for _, tc := range m.ToolCalls {
			calls += estimateTokens(tc.Function.Name) + estimateTokens(tc.Function.Arguments)
		}
		b.ToolCalls += calls
		content := 0
		if m.Content != "" || calls == 0 {
			content = estimateTokens(m.Content)
		}
		switch m.Role {
		case "user":
			b.User += content
		case "assistant":
			b.Assistant += content
		case "tool":
			b.ToolResults += content
		case "system":
			b.Summaries += content
		}
	}
	return b
}
