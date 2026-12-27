package tools

// Chrome partagé : lancé au premier appel de browser_fetch, gardé ouvert entre
// les appels (un onglet par appel, en parallèle), arrêté après
// chromeIdleTimeout sans activité.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// chromeIdleTimeout : au-delà, Chrome est fermé, ce qui libère le profil
// (un autre processus du bot, ou l'utilisateur, peut alors l'ouvrir).
const chromeIdleTimeout = 60 * time.Second

var (
	// chromeGate : tenu en lecture par chaque chargement, en écriture le temps
	// que l'utilisateur résolve un défi anti-bot dans ce même profil.
	chromeGate sync.RWMutex
	// challengeGen : nombre de défis résolus ; protégé par chromeGate.
	challengeGen int
)

var chromes struct {
	sync.Mutex
	cur    *sharedChrome
	active int
	idle   *time.Timer
}

// cdpQueue : messages reçus pour une session CDP. Non bornée, pour que la
// lecture du tube ne bloque jamais sur un onglet lent à consommer.
type cdpQueue struct {
	mu    sync.Mutex
	msgs  [][]byte
	ready chan struct{}
}

func newCDPQueue() *cdpQueue { return &cdpQueue{ready: make(chan struct{}, 1)} }

func (q *cdpQueue) push(m []byte) {
	q.mu.Lock()
	q.msgs = append(q.msgs, m)
	q.mu.Unlock()
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func (q *cdpQueue) pop() ([]byte, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.msgs) == 0 {
		return nil, false
	}
	m := q.msgs[0]
	q.msgs = q.msgs[1:]
	return m, true
}

type sharedChrome struct {
	cmd   *exec.Cmd
	pipe  *pipeTransport
	proxy *ssrfProxy
	dead  chan struct{} // fermé quand le tube n'est plus lisible

	writeMu sync.Mutex

	routesMu sync.Mutex
	routes   map[string]*cdpQueue // sessionId -> file ; "" = navigateur

	browserMu sync.Mutex // une commande de niveau navigateur à la fois
	browserID int

	uaParams map[string]any
}

// chromeConn : cdpTransport d'une session sur le Chrome partagé, borné par ctx.
type chromeConn struct {
	ctx context.Context
	c   *sharedChrome
	q   *cdpQueue
}

func (t chromeConn) WriteText(p []byte) error {
	t.c.writeMu.Lock()
	defer t.c.writeMu.Unlock()
	if err := t.c.pipe.w.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	return t.c.pipe.WriteText(p)
}

func (t chromeConn) ReadMessage() ([]byte, error) {
	for {
		if err := t.ctx.Err(); err != nil {
			return nil, err
		}
		if m, ok := t.q.pop(); ok {
			return m, nil
		}
		select {
		case <-t.q.ready:
		case <-t.ctx.Done():
			return nil, t.ctx.Err()
		case <-t.c.dead:
			return nil, errors.New("Chrome s'est arrêté")
		}
	}
}

func (c *sharedChrome) route(sessionID string) *cdpQueue {
	c.routesMu.Lock()
	defer c.routesMu.Unlock()
	q := c.routes[sessionID]
	if q == nil {
		q = newCDPQueue()
		c.routes[sessionID] = q
	}
	return q
}

func (c *sharedChrome) readLoop() {
	defer close(c.dead)
	for {
		raw, err := c.pipe.ReadMessage()
		if err != nil {
			return
		}
		var head struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(raw, &head) != nil {
			continue
		}
		c.routesMu.Lock()
		q := c.routes[head.SessionID]
		c.routesMu.Unlock()
		if q != nil { // session fermée : message ignoré
			q.push(raw)
		}
	}
}

// browserDo exécute fn avec la session de niveau navigateur.
func (c *sharedChrome) browserDo(ctx context.Context, fn func(*cdpSession) error) error {
	c.browserMu.Lock()
	defer c.browserMu.Unlock()
	s := newCDPSession(chromeConn{ctx, c, c.route("")})
	s.nextID = c.browserID
	defer func() { c.browserID = s.nextID }()
	return fn(s)
}

func launchChrome(ctx context.Context, bin string) (*sharedChrome, error) {
	// Profil persistant (voir browserProfileDir), jamais supprimé : garde
	// cookies et sessions, dont un captcha résolu à la main (botChallengeHelp).
	userDataDir := browserProfileDir()
	if err := os.MkdirAll(userDataDir, 0o700); err != nil {
		return nil, fmt.Errorf("création du profil Chrome %q: %w", userDataDir, err)
	}
	clearStaleChromeLock(userDataDir)

	proxy, err := startSSRFProxy()
	if err != nil {
		return nil, err
	}
	toChromeR, toChromeW, err := os.Pipe()
	if err != nil {
		proxy.Close()
		return nil, fmt.Errorf("tube de debug Chrome: %w", err)
	}
	fromChromeR, fromChromeW, err := os.Pipe()
	if err != nil {
		proxy.Close()
		toChromeR.Close()
		toChromeW.Close()
		return nil, fmt.Errorf("tube de debug Chrome: %w", err)
	}

	cmd := exec.Command(bin,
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
		"--proxy-server=http://"+proxy.addr,
		"--proxy-bypass-list=<-loopback>",
		"--disable-quic",
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
		// Les onglets chargés en parallèle ne doivent pas être ralentis.
		"--disable-background-timer-throttling",
		"--disable-backgrounding-occluded-windows",
		"--disable-renderer-backgrounding",
		"--user-data-dir="+userDataDir,
		"about:blank",
	)
	// Groupe de processus dédié : Chrome démarre des sous-processus qui ne
	// sont pas forcément tués avec lui ; on tue le groupe entier.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.ExtraFiles = []*os.File{toChromeR, fromChromeW} // fd 3 (lu par Chrome), fd 4 (écrit par Chrome)
	err = cmd.Start()
	// Côté Chrome seulement : le processus en détient sa propre copie.
	toChromeR.Close()
	fromChromeW.Close()
	pipe := &pipeTransport{w: toChromeW, r: fromChromeR, br: bufio.NewReaderSize(fromChromeR, 64<<10)}
	if err != nil {
		pipe.Close()
		proxy.Close()
		return nil, fmt.Errorf("démarrage de %s: %w (le sandbox Chrome est actif : il requiert les user namespaces et un utilisateur non-root ; lancer le bot sous le compte « llm » ou dans un conteneur autorisant les user namespaces)", bin, err)
	}
	c := &sharedChrome{cmd: cmd, pipe: pipe, proxy: proxy, dead: make(chan struct{}), routes: map[string]*cdpQueue{}}
	c.route("")
	go c.readLoop()

	err = c.browserDo(ctx, func(s *cdpSession) (err error) {
		c.uaParams, err = headlessUserAgentParams(s)
		return err
	})
	if err != nil {
		c.close()
		return nil, err
	}
	return c, nil
}

// close demande à Chrome de se fermer (pour qu'il écrive ses cookies), puis
// tue son groupe de processus.
func (c *sharedChrome) close() {
	s := newCDPSession(chromeConn{context.Background(), c, newCDPQueue()})
	s.nextID = 1 << 30 // hors de la plage des autres commandes
	if _, err := s.send("Browser.close", map[string]any{}); err == nil {
		select {
		case <-c.dead:
		case <-time.After(3 * time.Second):
		}
	}
	_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
	_ = c.cmd.Wait()
	_ = c.pipe.Close()
	c.proxy.Close()
}

// acquireChrome rend le Chrome partagé, en le (re)lançant au besoin ; release
// doit être appelé quand l'onglet est fermé.
func acquireChrome(ctx context.Context, bin string) (*sharedChrome, func(), error) {
	chromes.Lock()
	defer chromes.Unlock()
	if chromes.idle != nil {
		chromes.idle.Stop()
	}
	if c := chromes.cur; c != nil {
		select {
		case <-c.dead:
			c.close()
			chromes.cur = nil
		default:
		}
	}
	if chromes.cur == nil {
		c, err := launchChrome(ctx, bin)
		if err != nil {
			return nil, nil, err
		}
		chromes.cur = c
	}
	chromes.active++
	return chromes.cur, func() {
		chromes.Lock()
		defer chromes.Unlock()
		chromes.active--
		if chromes.active == 0 {
			chromes.idle = time.AfterFunc(chromeIdleTimeout, closeIdleChrome)
		}
	}, nil
}

// closeIdleChrome ferme le Chrome partagé s'il ne sert à aucun appel.
func closeIdleChrome() {
	chromes.Lock()
	defer chromes.Unlock()
	if chromes.active == 0 && chromes.cur != nil {
		chromes.cur.close()
		chromes.cur = nil
	}
}
