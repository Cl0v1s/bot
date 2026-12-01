package tools

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// cdpMessage : forme générique d'un message JSON du protocole DevTools
// (CDP) — soit la réponse à une commande envoyée (ID + Result/Error), soit
// un événement (Method + Params) : les deux arrivent entrelacés sur la même
// connexion WebSocket, sans ordre garanti entre eux.
type cdpMessage struct {
	ID     int             `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// cdpSession pilote une session CDP le temps d'une navigation : envoi de
// commandes (chacune avec un id croissant) et lecture séquentielle des
// messages qui arrivent.
type cdpSession struct {
	ws        cdpTransport
	nextID    int
	sessionID string // session CDP "à plat" (flatten) de la page ; "" = niveau navigateur
}

// cdpTransport : canal de messages CDP complets (un message JSON par appel).
// Implémenté par pipeTransport (Chrome réel) et wsConn (tests).
type cdpTransport interface {
	WriteText(payload []byte) error
	ReadMessage() ([]byte, error)
}

func newCDPSession(ws cdpTransport) *cdpSession { return &cdpSession{ws: ws} }

// maxCDPMessageBytes borne un message reçu de Chrome (le corps d'un média
// transite en base64 dans une seule réponse : 25 Mio de média ≈ 34 Mio).
const maxCDPMessageBytes = 128 << 20

// pipeTransport parle CDP sur les deux descripteurs hérités par Chrome avec
// --remote-debugging-pipe (fd 3 : commandes vers Chrome ; fd 4 : réponses et
// événements), messages JSON terminés par un octet NUL. Aucun port réseau :
// rien n'est joignable par un autre processus de la machine.
type pipeTransport struct {
	w  *os.File // vers Chrome
	r  *os.File // depuis Chrome
	br *bufio.Reader
}

func (p *pipeTransport) WriteText(payload []byte) error {
	_, err := p.w.Write(append(append([]byte(nil), payload...), 0))
	return err
}

func (p *pipeTransport) ReadMessage() ([]byte, error) {
	var msg []byte
	for {
		chunk, err := p.br.ReadSlice(0)
		msg = append(msg, chunk...)
		if len(msg) > maxCDPMessageBytes {
			return nil, fmt.Errorf("message CDP trop volumineux (> %d octets)", maxCDPMessageBytes)
		}
		switch {
		case err == nil:
			return msg[:len(msg)-1], nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		default:
			return nil, err
		}
	}
}

func (p *pipeTransport) setDeadline(t time.Time) error {
	if err := p.r.SetReadDeadline(t); err != nil {
		return err
	}
	return p.w.SetWriteDeadline(t)
}

func (p *pipeTransport) Close() error {
	p.w.Close()
	return p.r.Close()
}

func (s *cdpSession) send(method string, params any) (int, error) {
	s.nextID++
	id := s.nextID
	m := map[string]any{"id": id, "method": method, "params": params}
	if s.sessionID != "" {
		m["sessionId"] = s.sessionID
	}
	payload, err := json.Marshal(m)
	if err != nil {
		return 0, err
	}
	if err := s.ws.WriteText(payload); err != nil {
		return 0, err
	}
	return id, nil
}

func (s *cdpSession) next() (cdpMessage, error) {
	raw, err := s.ws.ReadMessage()
	if err != nil {
		return cdpMessage{}, err
	}
	var msg cdpMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		return cdpMessage{}, fmt.Errorf("message CDP invalide: %w", err)
	}
	return msg, nil
}

// call envoie method/params et attend SPÉCIFIQUEMENT sa réponse (même id),
// en relayant à onEvent tout événement reçu entre-temps (voir le
// commentaire de cdpMessage sur l'entrelacement) — onEvent ne doit jamais
// être nil ; utiliser une closure no-op si les événements reçus pendant cet
// appel précis n'ont pas besoin d'être traités.
func (s *cdpSession) call(method string, params any, onEvent func(cdpMessage)) (json.RawMessage, error) {
	id, err := s.send(method, params)
	if err != nil {
		return nil, err
	}
	for {
		msg, err := s.next()
		if err != nil {
			return nil, err
		}
		if msg.ID == id {
			if msg.Error != nil {
				return nil, fmt.Errorf("%s: %s", method, msg.Error.Message)
			}
			return msg.Result, nil
		}
		if msg.Method != "" {
			onEvent(msg)
		}
	}
}

// browserFetchResult décrit ce qu'une navigation pilotée par CDP (voir
// fetchWithChromeCDP) a produit : soit du HTML rendu (page normale), soit
// un média identifié via le Content-Type réel de la réponse réseau
// (mediaBody/mediaContentType) — jamais les deux à la fois.
type browserFetchResult struct {
	html             string
	mediaBody        []byte
	mediaContentType string
}

// chromeProfileMu sérialise les lancements de Chrome sur le profil
// persistant (voir browserProfileDir).
var chromeProfileMu sync.Mutex

// browserProfileDir : profil Chrome du bot — $TOOLS_BROWSER_PROFILE_DIR, à
// défaut ~/.cache/bot-chrome-profile.
func browserProfileDir() string {
	if dir := os.Getenv("TOOLS_BROWSER_PROFILE_DIR"); dir != "" {
		return dir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".cache", "bot-chrome-profile")
}

// clearStaleChromeLock supprime les fichiers Singleton* d'un profil Chrome
// quand leur propriétaire n'existe plus. Chrome est tué en SIGKILL à chaque
// appel (voir fetchWithChromeCDP) et laisse alors son SingletonLock : si le
// PID a été réutilisé, ou si le hostname a changé (conteneur), Chrome refuse
// le profil (« déverrouillez le profil et recommencez »). On est sous
// chromeProfileMu : aucun autre Chrome du bot n'utilise le profil. Un Chrome
// visible lancé à la main (processus vivant sur cet hôte, nom « chrome »)
// reste respecté.
func clearStaleChromeLock(dir string) {
	target, err := os.Readlink(filepath.Join(dir, "SingletonLock"))
	if err != nil {
		return // pas de verrou
	}
	if i := strings.LastIndex(target, "-"); i > 0 {
		host, pidStr := target[:i], target[i+1:]
		if h, _ := os.Hostname(); h == host {
			if pid, err := strconv.Atoi(pidStr); err == nil && pid > 0 {
				comm, _ := os.ReadFile("/proc/" + pidStr + "/comm")
				if c := strings.ToLower(string(comm)); strings.Contains(c, "chrom") {
					return // verrou tenu par un vrai Chrome vivant
				}
			}
		}
	}
	for _, n := range []string{"SingletonLock", "SingletonCookie", "SingletonSocket"} {
		_ = os.Remove(filepath.Join(dir, n))
	}
}

// cdpTarget représente une entrée de la liste JSON exposée par le port de
// debug HTTP de Chrome (voir chromeDebugTargets).
type cdpTarget struct {
	ID   string `json:"targetId"`
	Type string `json:"type"`
}

// fetchWithChromeCDP pilote Chrome via le protocole DevTools (CDP, en
// WebSocket — voir wsConn) plutôt que via `--dump-dom` (voir fetchWithChrome,
// utilisé jusqu'ici) : seule cette voie donne accès au CONTENU RÉEL d'un
// fichier média (image, vidéo, audio, PDF) — sa réponse réseau exacte, via
// Network.getResponseBody — plutôt qu'à son rendu HTML.
//
// Nécessaire empiriquement : Chrome affiche ces contenus INLINE lors d'une
// navigation directe (testé avec Browser.setDownloadBehavior, y compris en
// behavior "allow" — aucun événement Page.downloadWillBegin ne se déclenche
// pour une image/vidéo/audio/PDF, seulement pour un contenu qu'il ne sait
// PAS afficher lui-même). Il n'existe donc pas de "téléchargement" au sens
// propre à intercepter pour ces types : la seule façon d'obtenir les octets
// exacts que le navigateur a reçus, sans repasser par une requête HTTP
// séparée, est de les lire directement depuis sa pile réseau via CDP —
// l'équivalent, pour un contexte headless sans aucune interface (donc sans
// "Ctrl+S" ni boîte de dialogue possibles), de ce qu'un "Enregistrer sous"
// ferait dans un navigateur avec interface : récupérer ce que le navigateur
// a déjà lui-même obtenu, jamais le redemander de son propre chef.
//
// Client WebSocket écrit à la main (voir websocket.go) plutôt que via une
// dépendance Go existante : cohérent avec le reste du fichier (fetchWithFirefox
// est, de la même façon, sans dépendance externe au-delà de la bibliothèque
// standard).
func fetchWithChromeCDP(ctx context.Context, bin, target string, maxMediaBytes int, proxyAddr string) (browserFetchResult, error) {
	// --user-data-dir dédié et jetable : requis pour que --remote-debugging-port
	// fonctionne de façon fiable (Chrome le refuse silencieusement avec le
	// profil par défaut dans certaines versions récentes, pour des raisons de
	// sécurité — un profil existant pourrait être partagé avec une session
	// utilisateur réelle), et évite au passage tout conflit avec une autre
	// invocation concurrente de ce même tool.
	//
	// Profil persistant par défaut (voir browserProfileDir), jamais supprimé :
	// garde cookies et sessions entre appels — ex: un captcha résolu à la
	// main dans ce même profil ouvert avec interface (voir botChallengeHelp),
	// pris en compte dès l'appel suivant, sans relancer le bot. Un seul Chrome
	// à la fois peut l'utiliser (verrou SingletonLock) : appels sérialisés par
	// chromeProfileMu, et la fenêtre visible doit être fermée avant.
	userDataDir := browserProfileDir()
	if err := os.MkdirAll(userDataDir, 0o700); err != nil {
		return browserFetchResult{}, fmt.Errorf("création du profil Chrome %q: %w", userDataDir, err)
	}
	chromeProfileMu.Lock()
	defer chromeProfileMu.Unlock()
	clearStaleChromeLock(userDataDir)

	cmd := exec.CommandContext(ctx, bin,
		"--headless=new",
		"--disable-gpu",
		"--disable-dev-shm-usage",
		// navigator.webdriver = false (au lieu de true en mode automatisé).
		"--disable-blink-features=AutomationControlled",
		// Canal de debug par tube (fd 3/4 hérités), JAMAIS par port TCP : un
		// port 127.0.0.1 sans authentification serait pilotable par tout
		// processus local (dont le compte sandbox).
		"--remote-debugging-pipe",
		// Tout le trafic via le proxy de filtrage SSRF (voir ssrfProxy).
		// "<-loopback>" retire l'exception implicite de Chrome pour
		// localhost/127.0.0.1/::1 : sans lui, une redirection vers le
		// loopback contournerait le proxy. QUIC (UDP) et WebRTC ne passent
		// pas par un proxy HTTP : coupés pour ne laisser aucune voie directe.
		"--proxy-server=http://"+proxyAddr,
		"--proxy-bypass-list=<-loopback>",
		"--disable-quic",
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
		"--user-data-dir="+userDataDir,
		"about:blank",
	)
	// Nouveau groupe de processus (comme ShellTool, voir son commentaire sur
	// Setsid) : Chrome démarre plusieurs sous-processus (zygote, GPU,
	// utilitaire réseau...) qui ne sont pas nécessairement tués avec lui —
	// observé empiriquement : sans ça, ces sous-processus restent parfois en
	// vie assez longtemps après le Kill() ci-dessous pour empêcher
	// RemoveAll(userDataDir) de vraiment vider le dossier (fichiers recréés
	// entre le listing et la suppression), laissant une coquille vide
	// s'accumuler dans /tmp à chaque appel. Tuer le groupe entier plutôt que
	// le seul PID de tête évite ça.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	toChromeR, toChromeW, err := os.Pipe()
	if err != nil {
		return browserFetchResult{}, fmt.Errorf("tube de debug Chrome: %w", err)
	}
	fromChromeR, fromChromeW, err := os.Pipe()
	if err != nil {
		toChromeR.Close()
		toChromeW.Close()
		return browserFetchResult{}, fmt.Errorf("tube de debug Chrome: %w", err)
	}
	cmd.ExtraFiles = []*os.File{toChromeR, fromChromeW} // fd 3 (lu par Chrome), fd 4 (écrit par Chrome)
	pipe := &pipeTransport{w: toChromeW, r: fromChromeR, br: bufio.NewReaderSize(fromChromeR, 64<<10)}
	defer pipe.Close()
	if err := cmd.Start(); err != nil {
		toChromeR.Close()
		fromChromeW.Close()
		return browserFetchResult{}, fmt.Errorf("démarrage de %s: %w (le sandbox Chrome est actif : il requiert les user namespaces et un utilisateur non-root ; lancer le bot sous le compte « llm » ou dans un conteneur autorisant les user namespaces)", bin, err)
	}
	// Côté Chrome seulement : le processus en détient sa propre copie.
	toChromeR.Close()
	fromChromeW.Close()
	defer func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		_ = cmd.Wait()
	}()

	// Budget large pour couvrir à la fois le chargement réseau et le rendu
	// JS différé (voir plus bas) — browserRenderBudget seul suffit pour le
	// second, mais pas nécessairement pour une page lente à charger.
	deadline := time.Now().Add(browserRenderBudget + 20*time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := pipe.setDeadline(deadline); err != nil {
		return browserFetchResult{}, err
	}
	// Interrompt les lectures bloquantes à l'annulation du contexte.
	stop := context.AfterFunc(ctx, func() { _ = pipe.setDeadline(time.Now()) })
	defer stop()

	browser := newCDPSession(pipe)
	uaParams, err := headlessUserAgentParams(browser)
	if err != nil {
		return browserFetchResult{}, err
	}
	targetID, err := chromePageTargetCDP(browser)
	if err != nil {
		return browserFetchResult{}, err
	}
	raw, err := browser.call("Target.attachToTarget", map[string]any{"targetId": targetID, "flatten": true}, func(cdpMessage) {})
	if err != nil {
		return browserFetchResult{}, fmt.Errorf("attache à la page: %w", err)
	}
	var att struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &att); err != nil || att.SessionID == "" {
		return browserFetchResult{}, fmt.Errorf("réponse Target.attachToTarget invalide")
	}
	sess := newCDPSession(pipe)
	sess.sessionID = att.SessionID
	sess.nextID = browser.nextID
	if uaParams != nil {
		if _, err := sess.call("Emulation.setUserAgentOverride", uaParams, func(cdpMessage) {}); err != nil {
			return browserFetchResult{}, fmt.Errorf("Emulation.setUserAgentOverride: %w", err)
		}
	}
	return driveChromeNavigation(sess, targetID, target, maxMediaBytes)
}

// overrideHeadlessUserAgentPipe remplace le user-agent "HeadlessChrome/<v>" que
// Chrome headless annonce par défaut par celui du même Chrome avec interface,
// plateforme Linux comprise (Client Hints sec-ch-ua* inclus) — dérivé de la
// version réellement lancée (Browser.getVersion) plutôt que codé en dur : un
// UA figé incohérent avec le navigateur et la machine réels se détecte.
// Émulation appliquée au niveau navigateur (s'applique aux pages créées ensuite
// comme à la page déjà ouverte via Emulation sur la session de la page : voir
// applyUserAgent).
func headlessUserAgentParams(browser *cdpSession) (map[string]any, error) {
	raw, err := browser.call("Browser.getVersion", map[string]any{}, func(cdpMessage) {})
	if err != nil {
		return nil, fmt.Errorf("version de Chrome: %w", err)
	}
	var v struct {
		Product string `json:"product"` // "HeadlessChrome/131.0.6778.33"
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("réponse Browser.getVersion invalide: %w", err)
	}
	_, full, _ := strings.Cut(v.Product, "/")
	major, _, _ := strings.Cut(full, ".")
	if major == "" {
		return nil, nil // version illisible : UA par défaut plutôt qu'un échec
	}
	return userAgentParams(full, major), nil
}

func userAgentParams(full, major string) map[string]any {
	return map[string]any{
		"userAgent": "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + full + " Safari/537.36",
		"platform":  "Linux x86_64",
		"userAgentMetadata": map[string]any{
			"brands": []map[string]string{
				{"brand": "Chromium", "version": major},
				{"brand": "Google Chrome", "version": major},
				{"brand": "Not_A Brand", "version": "24"},
			},
			"fullVersion":     full,
			"platform":        "Linux",
			"platformVersion": "",
			"architecture":    "x86",
			"model":           "",
			"mobile":          false,
		},
	}
}

// chromePageTargetCDP retourne l'id de l'unique cible de type "page" connue
// de Chrome — la page "about:blank" avec laquelle il a été lancé. Les autres
// cibles (service workers, popups internes chrome://...) ne sont jamais de
// type "page".
func chromePageTargetCDP(browser *cdpSession) (string, error) {
	raw, err := browser.call("Target.getTargets", map[string]any{}, func(cdpMessage) {})
	if err != nil {
		return "", fmt.Errorf("liste des cibles Chrome: %w", err)
	}
	var res struct {
		TargetInfos []cdpTarget `json:"targetInfos"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("réponse de liste des cibles Chrome invalide: %w", err)
	}
	return pickPageTarget(res.TargetInfos)
}

func pickPageTarget(targets []cdpTarget) (string, error) {
	for _, t := range targets {
		if t.Type == "page" {
			return t.ID, nil
		}
	}
	return "", fmt.Errorf("aucune cible de type \"page\" trouvée parmi %d cible(s)", len(targets))
}

// driveChromeNavigation navigue vers target dans la page identifiée par
// targetID (voir chromePageTarget) et retourne soit son HTML rendu, soit le
// média détecté (voir browserFetchResult) — decidé uniquement à partir du
// Content-Type RÉEL de la réponse réseau de la navigation elle-même
// (Network.responseReceived), jamais deviné.
//
// targetID sert directement de frameId attendu (vérifié empiriquement : le
// frameId du cadre principal d'une cible Chrome, tel que rapporté par les
// événements Page/Network, est exactement l'id de cette cible listée via
// /json/list) — plutôt que d'attendre la réponse de Page.navigate pour
// l'apprendre, ce qui laisserait une fenêtre où un événement arrivé avant
// cette réponse (l'ordre entre eux n'est pas garanti, voir cdpMessage)
// serait ignoré à tort faute de savoir encore à quel frameId le rattacher.
func driveChromeNavigation(sess *cdpSession, targetID, target string, maxMediaBytes int) (browserFetchResult, error) {
	if maxMediaBytes <= 0 {
		maxMediaBytes = 25 << 20 // 25 Mio
	}

	noop := func(cdpMessage) {}
	if _, err := sess.call("Network.enable", map[string]any{}, noop); err != nil {
		return browserFetchResult{}, fmt.Errorf("Network.enable: %w", err)
	}
	if _, err := sess.call("Page.enable", map[string]any{}, noop); err != nil {
		return browserFetchResult{}, fmt.Errorf("Page.enable: %w", err)
	}

	var (
		docRequestID     string
		docMimeType      string
		docContentLength int64 = -1
		docReady         bool
		pageLoaded       bool
	)
	onEvent := func(msg cdpMessage) {
		switch msg.Method {
		case "Network.responseReceived":
			var p struct {
				FrameID   string `json:"frameId"`
				Type      string `json:"type"`
				RequestID string `json:"requestId"`
				Response  struct {
					MimeType string            `json:"mimeType"`
					Headers  map[string]string `json:"headers"`
				} `json:"response"`
			}
			if json.Unmarshal(msg.Params, &p) == nil && p.FrameID == targetID && p.Type == "Document" {
				// Reprend à zéro à chaque nouvelle réponse "Document" pour ce
				// cadre (ex: une redirection produit plusieurs de ces
				// événements successifs pour le même requestId, avant la
				// réponse finale) : docReady, lui, n'est (re)mis à true que
				// par Network.loadingFinished pour CE requestId précis.
				docRequestID = p.RequestID
				docMimeType = p.Response.MimeType
				docContentLength = headerContentLength(p.Response.Headers)
				docReady = false
			}
		case "Network.loadingFinished":
			var p struct {
				RequestID string `json:"requestId"`
			}
			if json.Unmarshal(msg.Params, &p) == nil && docRequestID != "" && p.RequestID == docRequestID {
				docReady = true
			}
		case "Page.loadEventFired":
			pageLoaded = true
		}
	}

	navRaw, err := sess.call("Page.navigate", map[string]any{"url": target}, onEvent)
	if err != nil {
		return browserFetchResult{}, fmt.Errorf("Page.navigate: %w", err)
	}
	var navResult struct {
		ErrorText string `json:"errorText"`
	}
	if err := json.Unmarshal(navRaw, &navResult); err != nil {
		return browserFetchResult{}, fmt.Errorf("réponse Page.navigate invalide: %w", err)
	}
	if navResult.ErrorText != "" {
		return browserFetchResult{}, fmt.Errorf("navigation échouée: %s", navResult.ErrorText)
	}

	for !docReady {
		msg, err := sess.next()
		if err != nil {
			return browserFetchResult{}, fmt.Errorf("attente de la réponse réseau de %q: %w", target, err)
		}
		if msg.Method != "" {
			onEvent(msg)
		}
	}

	if isMediaContentType(docMimeType) {
		// Rejeté avant même d'appeler Network.getResponseBody quand la taille
		// est déjà connue via Content-Length : contrairement à une requête
		// HTTP normale (io.LimitReader), CDP ne permet pas d'interrompre en
		// cours de route un corps déjà entièrement reçu par le navigateur —
		// getResponseBody le renvoie toujours intégralement d'un coup. Autant
		// éviter de le rapatrier pour rien quand on sait déjà qu'il est trop
		// gros.
		if docContentLength > int64(maxMediaBytes) {
			return browserFetchResult{}, fmt.Errorf("média (%s) trop volumineux (%d octets > %d), non téléchargé", docMimeType, docContentLength, maxMediaBytes)
		}

		bodyRaw, err := sess.call("Network.getResponseBody", map[string]any{"requestId": docRequestID}, onEvent)
		if err != nil {
			return browserFetchResult{}, fmt.Errorf("Network.getResponseBody: %w", err)
		}
		var body struct {
			Body          string `json:"body"`
			Base64Encoded bool   `json:"base64Encoded"`
		}
		if err := json.Unmarshal(bodyRaw, &body); err != nil {
			return browserFetchResult{}, fmt.Errorf("réponse Network.getResponseBody invalide: %w", err)
		}
		mediaBody := []byte(body.Body)
		if body.Base64Encoded {
			mediaBody, err = base64.StdEncoding.DecodeString(body.Body)
			if err != nil {
				return browserFetchResult{}, fmt.Errorf("décodage du corps du média (base64): %w", err)
			}
		}
		// Garde-fou pour le cas où Content-Length était absent ou mensonger
		// (ex: réponse en chunked-encoding) : docContentLength ci-dessus ne
		// couvre alors rien.
		if len(mediaBody) > maxMediaBytes {
			return browserFetchResult{}, fmt.Errorf("média (%s) trop volumineux (%d octets > %d), non téléchargé", docMimeType, len(mediaBody), maxMediaBytes)
		}
		return browserFetchResult{mediaBody: mediaBody, mediaContentType: docMimeType}, nil
	}

	for !pageLoaded {
		msg, err := sess.next()
		if err != nil {
			return browserFetchResult{}, fmt.Errorf("attente du chargement de la page %q: %w", target, err)
		}
		if msg.Method != "" {
			onEvent(msg)
		}
	}
	// Laisse le JavaScript différé de la page (redirection JS, contenu
	// chargé en différé...) tourner avant de capturer le DOM — équivalent
	// du --virtual-time-budget de l'ancienne implémentation CLI (voir
	// fetchWithChrome), qui n'a pas d'équivalent direct exposé par CDP.
	time.Sleep(browserRenderBudget)

	evalRaw, err := sess.call("Runtime.evaluate", map[string]any{
		"expression":    "document.documentElement.outerHTML",
		"returnByValue": true,
	}, onEvent)
	if err != nil {
		return browserFetchResult{}, fmt.Errorf("Runtime.evaluate: %w", err)
	}
	var evalResult struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(evalRaw, &evalResult); err != nil {
		return browserFetchResult{}, fmt.Errorf("réponse Runtime.evaluate invalide: %w", err)
	}
	if evalResult.ExceptionDetails != nil {
		return browserFetchResult{}, fmt.Errorf("Runtime.evaluate: %s", evalResult.ExceptionDetails.Text)
	}
	return browserFetchResult{html: evalResult.Result.Value}, nil
}

// headerContentLength cherche un en-tête "Content-Length" dans headers
// (recherche insensible à la casse : HTTP/2, notamment, les transmet en
// minuscules) et retourne sa valeur, ou -1 si absent ou invalide — jamais 0,
// pour ne pas confondre "absent" avec "un média de taille nulle" dans la
// comparaison de driveChromeNavigation (docContentLength > maxMediaBytes
// serait toujours fausse pour -1 comme pour 0, mais -1 documente mieux
// l'intention pour un futur appelant).
func headerContentLength(headers map[string]string) int64 {
	for name, value := range headers {
		if strings.EqualFold(name, "Content-Length") {
			if n, err := strconv.ParseInt(value, 10, 64); err == nil {
				return n
			}
		}
	}
	return -1
}
