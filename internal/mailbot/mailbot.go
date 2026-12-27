// Package mailbot lit périodiquement les mails non lus d'une boîte IMAP,
// génère une réponse via le LLM et l'envoie automatiquement par SMTP.
package mailbot

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"bot/internal/agent"
	"bot/internal/convo"
	"bot/internal/imapclient"
	"bot/internal/llm"
	"bot/internal/mdfmt"
	"bot/internal/ontology"
	"bot/internal/smtpclient"
	"bot/internal/tools"
	"bot/internal/world"
)

type Options struct {
	IMAPHost     string
	IMAPPort     string
	IMAPTLS      bool
	IMAPUser     string
	IMAPPassword string
	IMAPMailbox  string

	SMTP *smtpclient.Client

	PollInterval time.Duration
	SystemPrompt string
	// DateLine : ligne de date (agent.DatePrompt) contenue dans SystemPrompt au
	// démarrage, remplacée par la date du jour à la création d'un fil et
	// rafraîchie par refreshDate pour un fil qui dure.
	DateLine string

	ContextMaxTokens   int
	ContextCompactAt   float64
	ContextKeepLast    int
	ContextMaskAt      float64
	ContextKeepToolRes int

	// Ontology : si non nil, les concepts clés de chaque mail reçu sont
	// recherchés dans le graphe de connaissances, et ce qu'il en sait est
	// ajouté au message transmis au modèle comme sa « mémoire » (voir
	// ontology.Store.Annotate).
	Ontology *ontology.Store

	// Conversations : historique de conversation par fil de discussion (voir
	// threadKey/normalizeSubject), pour qu'une réponse dans un fil en cours
	// reprenne le contexte des échanges précédents au lieu de repartir de
	// zéro à chaque mail — comme le fait déjà le mode chat entre deux
	// messages d'une même session. Un fil est identifié par (expéditeur,
	// sujet normalisé) : le sujet seul ne suffit pas, sous peine de mélanger
	// le contexte de deux personnes différentes qui écrivent avec le même
	// sujet (ou sans sujet). Initialisé automatiquement si nil par Run.
	// Vit en mémoire du process : perdu au redémarrage, pas persisté sur
	// disque, comme le reste de l'état du mode mail (et du mode chat).
	Conversations map[string]*convo.Conversation

	// World : active le monde du harnais (voir internal/world). Un monde par
	// fil de discussion (même clé que Conversations : expéditeur + sujet
	// normalisé), qui vit et meurt avec la conversation : une réponse dans un
	// fil retrouve les appels d'outils déjà réalisés, un autre sujet repart
	// d'un monde vierge. Worlds est initialisé par Run.
	World  bool
	Worlds map[string]*world.World

	// Distiller : si non nil, alimente le graphe de connaissances (voir
	// internal/ontology) avec les échanges des fils qui ont reçu une réponse
	// pendant un cycle de poll. L'extraction a lieu à la fin du cycle, une
	// fois tous les mails traités, pour ne pas retarder les réponses ni
	// concurrencer leur génération sur le serveur LLM. Comme pour le rappel (Ontology),
	// le contenu des mails est non fiable : seuls les expéditeurs autorisés
	// (AllowFrom) sont traités, mais un mail peut tout de même y injecter de
	// faux "faits" — accepté à la demande explicite de l'opérateur.
	Distiller *ontology.Distiller
	// distilled : dernier message déjà analysé par fil ; pendingDistill : fils
	// à analyser à la fin du cycle. Initialisés par Run ; en mémoire.
	distilled      map[string]*llm.Message
	pendingDistill map[string]bool

	// Failures : nombre d'échecs de génération de réponse (erreur LLM/agent)
	// par mail, indexé par mailKey. Un mail en échec reste non lu et est
	// retenté au poll suivant ; au bout de maxLLMFailures échecs, on répond
	// à l'expéditeur que la demande n'a pas pu être traitée (voir
	// handleLLMFailure) au lieu de boucler indéfiniment sur la même erreur.
	// Initialisé automatiquement si nil par Run ; en mémoire du process.
	Failures map[string]int

	// pendingReplies : réponse déjà générée (outils exécutés) dont l'envoi a
	// échoué, par mailKey. Au poll suivant on ne renvoie que l'envoi, sans
	// relancer l'agent : sinon chaque tentative rejouerait tous les effets de
	// bord des outils (commandes, écritures de fichiers...).
	pendingReplies map[string]string
	// processed : Message-ID déjà traités (borné, voir markProcessed), pour ne
	// pas ré-exécuter un mail légitime rejoué. En mémoire : perdu au
	// redémarrage (la fenêtre de fraîcheur de parseRaw borne alors le rejeu).
	processed map[string]time.Time

	// AllowFrom : liste blanche d'adresses (en minuscules) autorisées à
	// déclencher une réponse automatique. OBLIGATOIRE : vide, Run refuse de
	// démarrer et isAllowed refuse tout le monde.
	AllowFrom    []string
	MaxBodyChars int

	// RequireDKIM : si vrai, un mail sans signature DKIM valide et alignée
	// sur le domaine du From est ignoré (marqué lu, jamais répondu). Protège
	// AllowFrom du spoofing de l'en-tête From.
	RequireDKIM bool

	// Tools : registre d'outils optionnel (nil/vide = pas de tool calling).
	// ATTENTION : le corps du mail est un contenu non fiable — inclure
	// run_shell/write_file ici est un vecteur d'exécution de code arbitraire
	// par injection de prompt, à n'accepter qu'en connaissance de cause (voir
	// la mise en garde dans main.go et MAIL_ALLOW_FROM/le sandbox système).
	Tools *tools.Registry
	// StartupTasks : entretien lancé une fois au démarrage, avant le premier
	// poll (voir agent.RunnableStartupTasks), journalisé.
	StartupTasks []agent.StartupTask
	ToolsPerms   *tools.DirPermissions // rafraîchi depuis le fichier partagé à chaque cycle de poll
	// ToolsWhitelist : commandes "as_real_user" autorisées en mode chat (voir
	// tools.CommandWhitelist), rafraîchi à chaque cycle comme ToolsPerms.
	ToolsWhitelist *tools.CommandWhitelist
	AgentMaxSteps  int
	// AgentMaxConsecutiveShellFailures : voir agent.Run — <= 0 désactive.
	AgentMaxConsecutiveShellFailures int
}

// logBlock journalise body sous forme de bloc encadré, nettement délimité
// des autres lignes de log — même style que les événements d'outils
// (internal/agent.Event.Format), pour que les requêtes reçues et les
// réponses renvoyées soient faciles à repérer dans les logs du mode mail.
func logBlock(title, body string) {
	var b strings.Builder
	fmt.Fprintf(&b, "\n╭─ %s\n", title)
	for _, line := range strings.Split(strings.TrimRight(body, "\n"), "\n") {
		fmt.Fprintf(&b, "│ %s\n", line)
	}
	b.WriteString("╰─")
	log.Print(b.String())
}

func (o Options) isAllowed(fromAddress string) bool {
	if len(o.AllowFrom) == 0 {
		return false // jamais de mode "tout le monde"
	}
	fromAddress = strings.ToLower(fromAddress)
	for _, allowed := range o.AllowFrom {
		if fromAddress == allowed {
			return true
		}
	}
	return false
}

func (o Options) imapAddr() string {
	return net.JoinHostPort(o.IMAPHost, o.IMAPPort)
}

// subjectPrefixRe reconnaît un préfixe de réponse/transfert en tête de
// sujet (Re:, Fwd:, Fw:, Tr:...), pour le retirer lors de la normalisation.
var subjectPrefixRe = regexp.MustCompile(`(?i)^(re|fwd?|tr)\s*:\s*`)

// normalizeSubject réduit un sujet de mail à sa forme canonique pour
// regrouper les mails d'un même fil de discussion : préfixes de réponse/
// transfert retirés (répétés, ex: "Re: Fwd: Question"), espaces superflus et
// casse normalisés. Correspondance approximative par sujet — pas le suivi
// RFC des en-têtes References/In-Reply-To (plus robuste mais plus complexe),
// choisi ici parce que c'est ce qu'un humain considère spontanément comme
// "le même sujet".
func normalizeSubject(subject string) string {
	s := strings.TrimSpace(subject)
	for {
		trimmed := strings.TrimSpace(subjectPrefixRe.ReplaceAllString(s, ""))
		if trimmed == s {
			break
		}
		s = trimmed
	}
	return strings.ToLower(s)
}

// threadKey identifie un fil de discussion par (expéditeur, sujet
// normalisé) : le sujet seul ne suffit pas, sous peine de mélanger le
// contexte de deux personnes différentes qui écrivent avec le même sujet
// (fréquent avec un sujet vide, ex: toujours "" pour qui n'en met jamais).
func threadKey(senderAddr, subject string) string {
	return strings.ToLower(senderAddr) + "\x00" + normalizeSubject(subject)
}

// maxLLMFailures : nombre d'échecs de génération tolérés pour un même mail
// avant d'abandonner et de répondre un message d'échec (voir Failures). 2 =
// une seule nouvelle tentative, pour absorber une erreur ponctuelle du
// serveur LLM sans répéter indéfiniment une erreur déterministe (ex: appel
// d'outil au JSON invalide, qui se reproduit à l'identique à chaque essai).
const maxLLMFailures = 2

// failureReply : corps du mail envoyé quand une demande n'a pas pu être
// traitée après maxLLMFailures tentatives.
const failureReply = "Désolé, je n'ai pas pu traiter cette demande : une erreur s'est produite à plusieurs reprises pendant la génération de la réponse.\n\nLe plus simple est de démarrer un nouveau sujet (nouveau mail, avec un autre objet), en reformulant ou en découpant la demande si elle est volumineuse."

// mailKey identifie un mail pour le suivi des échecs (Options.Failures) :
// son Message-ID, stable d'un poll à l'autre contrairement au numéro de
// séquence IMAP ; à défaut (mail sans Message-ID), le numéro de séquence.
func mailKey(messageID string, seq int) string {
	if messageID != "" {
		return messageID
	}
	return fmt.Sprintf("seq:%d", seq)
}

// getOrCreateConversation retourne la conversation existante pour le fil
// (senderAddr, subject) si ce fil est déjà en cours, ou en crée une
// nouvelle sinon (et l'enregistre pour les mails suivants du même fil). Le
// rappel de l'usage des outils (voir agent.AppendToolUsagePrompt) n'est
// ajouté qu'à la création : le répéter à chaque réutilisation grossirait le
// system prompt inutilement à chaque mail du fil.
func (o Options) getOrCreateConversation(senderAddr, subject string) *convo.Conversation {
	key := threadKey(senderAddr, subject)
	if conv, ok := o.Conversations[key]; ok {
		return conv
	}

	systemPrompt := o.SystemPrompt
	dateLine := o.DateLine
	if dateLine != "" {
		// Le démon vit des jours : la date du prompt système construit au
		// démarrage serait périmée pour un fil créé plus tard.
		dateLine = agent.DatePrompt(time.Now())
		systemPrompt = strings.Replace(systemPrompt, o.DateLine, dateLine, 1)
	}
	conv := convo.New(systemPrompt, o.ContextMaxTokens, o.ContextCompactAt, o.ContextKeepLast)
	conv.DateLine = dateLine
	conv.MaskAt, conv.KeepToolResults = o.ContextMaskAt, o.ContextKeepToolRes
	if !o.Tools.Empty() {
		agent.AppendToolUsagePrompt(conv)
		if o.World {
			agent.AppendWorldPrompt(conv)
		}
		if o.Tools.Has(tools.QueryOntologyToolName) {
			agent.AppendOntologyPrompt(conv)
		}
	}
	o.Conversations[key] = conv
	return conv
}

// worldFor retourne le monde du fil (créé à la demande), ou nil si le monde
// est désactivé ou s'il n'y a pas d'outils.
func (o Options) worldFor(senderAddr, subject string) *world.World {
	if !o.World || o.Tools.Empty() {
		return nil
	}
	key := threadKey(senderAddr, subject)
	if w, ok := o.Worlds[key]; ok {
		return w
	}
	w := world.New()
	o.Worlds[key] = w
	return w
}

// Run boucle indéfiniment (jusqu'à annulation du contexte) en interrogeant
// la boîte mail toutes les PollInterval.
func Run(ctx context.Context, client *llm.Client, opts Options) error {
	if len(opts.AllowFrom) == 0 {
		return fmt.Errorf("mailbot: AllowFrom (MAIL_ALLOW_FROM) est vide : refus de démarrer, une liste d'expéditeurs autorisés est obligatoire")
	}
	log.Printf("mailbot: démarrage — boîte %s@%s, poll toutes les %s", opts.IMAPUser, opts.imapAddr(), opts.PollInterval)

	if opts.Conversations == nil {
		opts.Conversations = make(map[string]*convo.Conversation)
	}
	if opts.Worlds == nil {
		opts.Worlds = make(map[string]*world.World)
	}
	opts.distilled = make(map[string]*llm.Message)
	opts.pendingDistill = make(map[string]bool)
	if opts.Failures == nil {
		opts.Failures = make(map[string]int)
	}
	opts.pendingReplies = make(map[string]string)
	opts.processed = make(map[string]time.Time)

	for _, t := range agent.RunnableStartupTasks(client, opts.Tools, opts.StartupTasks) {
		if ctx.Err() != nil {
			break
		}
		log.Printf("mailbot: startup — %s", t.Explain)
		if summary, err := t.Run(ctx); err != nil {
			log.Printf("mailbot: startup — failed: %v", err)
		} else if summary != "" {
			log.Printf("mailbot: startup — %s", summary)
		}
	}

	ticker := time.NewTicker(opts.PollInterval)
	defer ticker.Stop()

	for {
		if err := pollOnce(ctx, client, opts); err != nil {
			log.Printf("mailbot: erreur pendant le poll: %v", err)
		}

		select {
		case <-ctx.Done():
			log.Printf("mailbot: arrêt demandé")
			return nil
		case <-ticker.C:
		}
	}
}

func pollOnce(ctx context.Context, client *llm.Client, opts Options) error {
	// Relit les répertoires accordés par ailleurs (ex: via le mode chat)
	// depuis le fichier partagé, sans jamais pouvoir en ajouter soi-même
	// (Options.ToolsPerms n'a pas de DirGrantFunc en mode mail).
	if opts.ToolsPerms != nil {
		if err := opts.ToolsPerms.Refresh(); err != nil {
			log.Printf("mailbot: échec du rafraîchissement des répertoires autorisés: %v", err)
		}
	}
	if err := opts.ToolsWhitelist.Refresh(); err != nil {
		log.Printf("mailbot: échec du rafraîchissement de la liste blanche run_shell: %v", err)
	}

	ic, err := imapclient.Dial(opts.imapAddr(), opts.IMAPTLS)
	if err != nil {
		return fmt.Errorf("connexion IMAP: %w", err)
	}
	defer ic.Close()

	if err := ic.Login(opts.IMAPUser, opts.IMAPPassword); err != nil {
		return fmt.Errorf("login IMAP: %w", err)
	}
	defer ic.Logout()

	if err := ic.Select(opts.IMAPMailbox); err != nil {
		return fmt.Errorf("select %s: %w", opts.IMAPMailbox, err)
	}

	ids, err := ic.SearchUnseen()
	if err != nil {
		return fmt.Errorf("search unseen: %w", err)
	}
	if len(ids) == 0 {
		return nil
	}
	log.Printf("mailbot: %d message(s) non lu(s)", len(ids))

	for _, seq := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := safeHandleMessage(ctx, client, ic, opts, seq); err != nil {
			log.Printf("mailbot: erreur sur le message #%d: %v", seq, err)
		}
	}
	opts.distillPending(ctx)
	return nil
}

// distillPending analyse les nouveaux messages des fils marqués par
// handleMessage et les fusionne dans le graphe de connaissances. Best-effort :
// une erreur est journalisée ; les messages concernés seront de nouveau
// pris en compte à l'extraction suivante du fil (voir ontology.Since).
func (o Options) distillPending(ctx context.Context) {
	if o.Distiller == nil {
		return
	}
	for key := range o.pendingDistill {
		delete(o.pendingDistill, key)
		if ctx.Err() != nil {
			return
		}
		conv, ok := o.Conversations[key]
		if !ok {
			continue // fil réinitialisé après échecs
		}
		fresh := ontology.Since(conv.Messages, o.distilled[key])
		if len(fresh) == 0 {
			continue
		}
		fresh = append([]llm.Message(nil), fresh...)
		st, err := o.Distiller.Run(ctx, fresh)
		if err != nil {
			log.Printf("mailbot: ontologie: %v", err)
			continue
		}
		last := fresh[len(fresh)-1]
		o.distilled[key] = &last
		if !st.Empty() {
			log.Printf("mailbot: ontologie: %s", st)
		}
	}
}

// safeHandleMessage convertit un panic (parsing d'un mail malformé, outil...)
// en erreur comptabilisée : un seul mail ne doit pas faire tomber le bot, et
// un mail "poison" est ensuite abandonné comme toute autre erreur de lecture.
func safeHandleMessage(ctx context.Context, client *llm.Client, ic *imapclient.Client, opts Options, seq int) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = opts.failOrDrop(ic, seq, fmt.Sprintf("seq:%d#panic", seq), maxIngestFailures, fmt.Errorf("panic: %v", r))
		}
	}()
	return handleMessage(ctx, client, ic, opts, seq)
}

func handleMessage(ctx context.Context, client *llm.Client, ic *imapclient.Client, opts Options, seq int) error {
	raw, err := ic.FetchRFC822(seq)
	if errors.Is(err, imapclient.ErrMessageTooLarge) {
		// Définitif : jamais chargé en mémoire, jamais retenté à chaque poll.
		log.Printf("mailbot: %v, mail ignoré", err)
		if err := ic.MarkSeen(seq); err != nil {
			return fmt.Errorf("marquage lu: %w", err)
		}
		return nil
	}
	if err != nil {
		return opts.failOrDrop(ic, seq, fmt.Sprintf("seq:%d#fetch", seq), maxIngestFailures, fmt.Errorf("fetch: %w", err))
	}

	parsed, err := parseRaw(raw)
	if err != nil {
		if errors.Is(err, errRejectedMail) {
			// Refus définitif (ex: deux From) : inutile de retenter.
			log.Printf("mailbot: %v, mail ignoré", err)
			if err := ic.MarkSeen(seq); err != nil {
				return fmt.Errorf("marquage lu: %w", err)
			}
			return nil
		}
		return opts.failOrDrop(ic, seq, fmt.Sprintf("seq:%d#parse", seq), maxIngestFailures, fmt.Errorf("parsing: %w", err))
	}
	log.Printf("mailbot: traitement du mail de %s — %q", parsed.From, parsed.Subject)

	ignore := func(format string, args ...any) error {
		log.Printf("mailbot: "+format, args...)
		if err := ic.MarkSeen(seq); err != nil {
			return fmt.Errorf("marquage lu: %w", err)
		}
		return nil
	}

	senderAddr := extractAddress(parsed.From)
	if opts.RequireDKIM {
		domain, err := verifyDKIM(raw, parsed.From)
		if err != nil {
			return ignore("DKIM refusé pour %s (%v), mail ignoré", senderAddr, err)
		}
		log.Printf("mailbot: DKIM valide (d=%s)", domain)
	}
	if !opts.isAllowed(senderAddr) {
		return ignore("expéditeur %s non autorisé (allowFrom), mail ignoré", senderAddr)
	}
	if auto, why := parsed.automated(); auto {
		return ignore("mail automatique de %s (%s), ignoré sans réponse", senderAddr, why)
	}
	mailID := mailKey(parsed.MessageID, seq)
	if _, dup := opts.processed[parsed.MessageID]; dup {
		return ignore("Message-ID %s déjà traité (rejeu ?), mail ignoré", parsed.MessageID)
	}

	// Réponse déjà générée lors d'un poll précédent mais jamais envoyée :
	// on ne refait que l'envoi (voir Options.pendingReplies).
	if pending, ok := opts.pendingReplies[mailID]; ok {
		return opts.deliver(ic, seq, parsed, senderAddr, pending)
	}

	body := parsed.Body
	if opts.MaxBodyChars > 0 && len(body) > opts.MaxBodyChars {
		body = truncateUTF8(body, opts.MaxBodyChars) + "\n[... contenu tronqué ...]"
	}

	// Volontairement aucun framing ni métadonnée (pas de "De:"/"Sujet:", pas
	// de mention qu'il s'agit d'un mail) : seul le corps est transmis au
	// modèle. Le savoir pousse le modèle vers un style email trop formel
	// (formules de politesse, signature...).
	userMessage := body
	logBlock(fmt.Sprintf("requête mail › de %s", senderAddr), userMessage)

	conv := opts.getOrCreateConversation(senderAddr, parsed.Subject)
	// Fil existant dont la date a changé depuis plus d'une heure sans mail :
	// compaction puis mise à jour de la date du prompt système (comme en mode
	// chat). Avant l'instantané ci-dessous, pour qu'il porte l'historique compacté.
	if now := time.Now(); conv.DateStale(now, agent.DatePrompt(now)) {
		if _, err := conv.Compact(ctx, client); err != nil {
			log.Printf("mailbot: échec compaction (changement de date): %v", err)
		}
		conv.RefreshDate(agent.DatePrompt(now))
	}
	// Instantané de l'historique avant ce mail, restauré en cas d'échec de
	// génération : sinon chaque nouvelle tentative réempilerait le même
	// message utilisateur (et les éventuels appels d'outils à moitié faits).
	// Copie complète plutôt qu'une simple longueur, car une compaction
	// pendant le tour peut réécrire conv.Messages.
	saved := append([]llm.Message(nil), conv.Messages...)
	annotated, recalled := opts.Ontology.AnnotateNames(ctx, userMessage)
	conv.AddUser(annotated)
	// En-tête du mail envoyé : concepts récupérés dans l'ontologie.
	memHeader := ""
	if len(recalled) > 0 {
		memHeader = "[" + strings.Join(recalled, ", ") + "]\n\n"
		log.Printf("mailbot: mémoire %s", strings.TrimSpace(memHeader))
	}

	var reply string
	var accesses accessLog
	if !opts.Tools.Empty() {
		// Les appels d'outils et leurs résultats sont journalisés à part,
		// nettement séparés du texte de la réponse envoyée par mail.
		runCtx := ctx
		if w := opts.worldFor(senderAddr, parsed.Subject); w != nil {
			runCtx = world.WithWorld(ctx, w)
		}
		reply, _, err = agent.Run(runCtx, client, conv, opts.Tools, opts.AgentMaxSteps, opts.AgentMaxConsecutiveShellFailures, false, func(e agent.Event) {
			accesses.handle(e)
			if e.Kind != agent.EventPhase {
				log.Print(strings.TrimRight(e.Format(), "\n"))
			}
		})
		if err != nil {
			conv.Messages = saved
			return opts.handleLLMFailure(ctx, ic, seq, parsed, senderAddr, fmt.Errorf("agent LLM: %w", err))
		}
	} else {
		if _, err := conv.CompactIfNeeded(ctx, client); err != nil {
			log.Printf("mailbot: échec compaction contexte: %v", err)
		}
		// Filet de sécurité de dernier recours : voir le commentaire de
		// convo.Conversation.EnsureFitsContext.
		if dropped := conv.EnsureFitsContext(); dropped > 0 {
			log.Printf("mailbot: contexte encore trop grand après compaction : %d message(s) le plus ancien(s) supprimé(s) sans résumé", dropped)
		}
		var usage llm.Usage
		var msg llm.Message
		msg, usage, err = client.ChatCompletion(ctx, conv.Full(), nil)
		if err != nil {
			conv.Messages = saved
			return opts.handleLLMFailure(ctx, ic, seq, parsed, senderAddr, fmt.Errorf("appel LLM: %w", err))
		}
		reply = msg.Content
		conv.AddAssistant(reply)
		conv.RecordUsage(usage)
	}

	delete(opts.Failures, mailKey(parsed.MessageID, seq))
	logBlock(fmt.Sprintf("réponse mail › à %s", senderAddr), reply)
	// La liste des accès n'est ajoutée qu'au mail envoyé, pas à l'historique
	// de la conversation (déjà alimenté par agent.Run avec la réponse seule).
	full := memHeader + reply + accesses.format()
	// Mémorisée AVANT l'envoi : si celui-ci échoue, le poll suivant ne renvoie
	// que cette réponse au lieu de relancer l'agent et ses outils.
	opts.pendingReplies[mailID] = full
	if err := opts.deliver(ic, seq, parsed, senderAddr, full); err != nil {
		return err
	}
	if opts.Distiller != nil {
		opts.pendingDistill[threadKey(senderAddr, parsed.Subject)] = true
	}
	return nil
}

// maxIngestFailures : échecs tolérés pour la lecture/le parsing d'un même mail
// avant de le marquer lu (sinon un mail "poison" est retenté à chaque poll,
// indéfiniment). maxSendFailures : idem pour l'envoi de la réponse (SMTP).
const (
	maxIngestFailures = 3
	maxSendFailures   = 5
)

// failOrDrop comptabilise un échec non lié au LLM (lecture, parsing, envoi) :
// tant que max n'est pas atteint, retourne l'erreur en laissant le mail non
// lu ; ensuite, le marque lu et l'abandonne.
func (o Options) failOrDrop(ic *imapclient.Client, seq int, key string, max int, cause error) error {
	o.Failures[key]++
	if o.Failures[key] < max {
		return fmt.Errorf("%w (tentative %d/%d, nouvel essai au prochain poll)", cause, o.Failures[key], max)
	}
	delete(o.Failures, key)
	log.Printf("mailbot: abandon du message #%d après %d échecs (%v) — marqué lu", seq, max, cause)
	if err := ic.MarkSeen(seq); err != nil {
		return fmt.Errorf("marquage lu: %w", err)
	}
	return cause
}

// deliver envoie la réponse et, en cas de succès, enregistre le mail comme
// traité. Un échec d'envoi est comptabilisé : au bout de maxSendFailures, le
// mail est marqué lu et la réponse abandonnée.
func (o Options) deliver(ic *imapclient.Client, seq int, parsed *parsedMail, senderAddr, body string) error {
	mailID := mailKey(parsed.MessageID, seq)
	if err := o.sendReply(ic, seq, parsed, senderAddr, body); err != nil {
		if abandoned := o.Failures[mailID+"#send"]+1 >= maxSendFailures; abandoned {
			delete(o.pendingReplies, mailID)
		}
		return o.failOrDrop(ic, seq, mailID+"#send", maxSendFailures, err)
	}
	delete(o.Failures, mailID+"#send")
	delete(o.pendingReplies, mailID)
	o.markProcessed(parsed.MessageID)
	return nil
}

// maxProcessedIDs : taille max du registre des Message-ID traités.
const maxProcessedIDs = 2000

func (o Options) markProcessed(messageID string) {
	if messageID == "" {
		return
	}
	if len(o.processed) >= maxProcessedIDs {
		var oldestID string
		var oldest time.Time
		for id, t := range o.processed {
			if oldestID == "" || t.Before(oldest) {
				oldestID, oldest = id, t
			}
		}
		delete(o.processed, oldestID)
	}
	o.processed[messageID] = time.Now()
}

// handleLLMFailure comptabilise un échec de génération pour ce mail. Tant
// que maxLLMFailures n'est pas atteint, retourne l'erreur en laissant le
// mail non lu (retenté au prochain poll). Ensuite, répond à l'expéditeur
// qu'il vaut mieux démarrer un nouveau sujet, marque le mail lu et oublie la
// conversation du fil : un historique qui fait échouer le modèle à chaque
// fois (typiquement un contexte trop lourd) bloquerait aussi les mails
// suivants du même fil. Une annulation (arrêt du programme) n'est jamais
// comptée comme un échec.
func (o Options) handleLLMFailure(ctx context.Context, ic *imapclient.Client, seq int, parsed *parsedMail, senderAddr string, cause error) error {
	if ctx.Err() != nil {
		return cause
	}
	key := mailKey(parsed.MessageID, seq)
	o.Failures[key]++
	if o.Failures[key] < maxLLMFailures {
		return fmt.Errorf("%w (tentative %d/%d, nouvel essai au prochain poll)", cause, o.Failures[key], maxLLMFailures)
	}
	delete(o.Failures, key)
	delete(o.Conversations, threadKey(senderAddr, parsed.Subject))
	delete(o.Worlds, threadKey(senderAddr, parsed.Subject))
	log.Printf("mailbot: abandon du message #%d après %d échecs (%v) — réponse d'échec envoyée, conversation du fil réinitialisée", seq, maxLLMFailures, cause)
	logBlock(fmt.Sprintf("réponse mail (échec) › à %s", senderAddr), failureReply)
	return o.sendReply(ic, seq, parsed, senderAddr, failureReply)
}

// sendReply envoie body en réponse au mail parsed, puis marque ce dernier lu.
func (o Options) sendReply(ic *imapclient.Client, seq int, parsed *parsedMail, senderAddr, body string) error {
	// Même sujet que le mail original, sans préfixe "Re:". Le threading
	// (affichage "conversation" côté client, ex. Thunderbird) repose sur les
	// en-têtes In-Reply-To/References, pas sur le préfixe du sujet.
	references := parsed.MessageID
	if parsed.References != "" {
		references = parsed.References + " " + parsed.MessageID
	}

	// Corps texte : tableaux markdown réalignés en ASCII ; version HTML en
	// alternative (tableaux rendus, liens cliquables) pour les clients riches.
	// Si la conversion HTML échoue, on envoie le texte seul.
	plain := mdfmt.FormatText(body, mdfmt.Options{Width: func() int { return 100 }})
	htmlBody, herr := mdfmt.HTML(body)
	if herr != nil {
		log.Printf("mailbot: conversion HTML impossible (%v), envoi en texte seul", herr)
		htmlBody = ""
	}

	err := o.SMTP.Send(smtpclient.Mail{
		To:          senderAddr,
		Subject:     parsed.Subject,
		Body:        plain,
		HTML:        htmlBody,
		InReplyTo:   parsed.MessageID,
		References:  references,
		AutoReplied: true,
	})
	if err != nil {
		return fmt.Errorf("envoi réponse: %w", err)
	}

	if err := ic.MarkSeen(seq); err != nil {
		return fmt.Errorf("marquage lu: %w", err)
	}

	log.Printf("mailbot: réponse envoyée à %s", senderAddr)
	return nil
}

// truncateUTF8 coupe s à n octets au plus, sans jamais couper un caractère
// multi-octets en deux.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
