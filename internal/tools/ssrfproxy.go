package tools

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ssrfProxy est un proxy HTTP/HTTPS local de filtrage, par lequel passe TOUT
// le trafic des navigateurs pilotés par browser_fetch (Chrome et Firefox).
//
// Pourquoi : checkPublicHost ne valide que l'hôte de l'URL initiale, en amont.
// Une page publique pouvait ensuite rediriger vers http://127.0.0.1:<port>/ ou
// http://169.254.169.254/, ou utiliser un DNS rebinding, ou charger des
// sous-ressources internes depuis son JavaScript : le navigateur, lui, ne
// filtre rien. Ici c'est le proxy qui résout les noms et ouvre les connexions,
// avec un dialer dont le Control (ssrfControl) examine l'adresse IP RÉELLE
// juste avant connect() — le même mécanisme que pour les clients HTTP Go —
// donc redirections, rebinding et sous-ressources sont tous couverts.
//
// HTTPS passe par CONNECT : le proxy ne voit que l'hôte:port, le TLS reste de
// bout en bout. Le proxy n'écoute que sur 127.0.0.1 (port éphémère) et vit le
// temps d'un appel de browser_fetch.
type ssrfProxy struct {
	ln   net.Listener
	srv  *http.Server
	addr string // "127.0.0.1:<port>"

	dialer    *net.Dialer
	transport *http.Transport

	mu    sync.Mutex
	conns map[net.Conn]struct{} // tunnels CONNECT ouverts, fermés à l'arrêt
}

func startSSRFProxy() (*ssrfProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("démarrage du proxy de filtrage SSRF: %w", err)
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: ssrfControl}
	p := &ssrfProxy{
		ln:     ln,
		addr:   ln.Addr().String(),
		dialer: dialer,
		conns:  map[net.Conn]struct{}{},
		transport: &http.Transport{
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			// Jamais de proxy d'environnement : sinon la connexion visée serait
			// celle de ce proxy-là, hors de notre contrôle.
			Proxy: nil,
		},
	}
	p.srv = &http.Server{Handler: http.HandlerFunc(p.serve), ReadHeaderTimeout: 15 * time.Second}
	go func() { _ = p.srv.Serve(ln) }()
	return p, nil
}

func (p *ssrfProxy) Close() {
	_ = p.srv.Close()
	p.transport.CloseIdleConnections()
	p.mu.Lock()
	for c := range p.conns {
		_ = c.Close()
	}
	p.mu.Unlock()
}

func (p *ssrfProxy) track(c net.Conn) func() {
	p.mu.Lock()
	p.conns[c] = struct{}{}
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		delete(p.conns, c)
		p.mu.Unlock()
		_ = c.Close()
	}
}

func (p *ssrfProxy) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.tunnel(w, r)
		return
	}
	p.forward(w, r)
}

// deny répond 403 : le navigateur affiche alors une erreur de connexion
// via proxy, et la navigation échoue côté browser_fetch.
func deny(w http.ResponseWriter, err error) {
	http.Error(w, "bloqué par le filtre SSRF: "+err.Error(), http.StatusForbidden)
}

func (p *ssrfProxy) tunnel(w http.ResponseWriter, r *http.Request) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack indisponible", http.StatusInternalServerError)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	upstream, err := p.dialer.DialContext(ctx, "tcp", r.Host)
	if err != nil {
		if strings.Contains(err.Error(), errBlockedAddress.Error()) {
			deny(w, err)
		} else {
			http.Error(w, err.Error(), http.StatusBadGateway)
		}
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}
	defer p.track(upstream)()
	defer p.track(client)()

	_, _ = client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	done := make(chan struct{}, 2)
	go func() {
		// Octets déjà lus dans le tampon du serveur HTTP avant le Hijack.
		if n := buf.Reader.Buffered(); n > 0 {
			b, _ := buf.Reader.Peek(n)
			_, _ = upstream.Write(b)
		}
		_, _ = io.Copy(upstream, client)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, upstream)
		done <- struct{}{}
	}()
	<-done // dès qu'un sens se ferme, on ferme les deux (defers)
}

// hopByHop : en-têtes propres à une connexion, jamais retransmis.
var hopByHop = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func (p *ssrfProxy) forward(w http.ResponseWriter, r *http.Request) {
	if r.URL.Host == "" || (r.URL.Scheme != "http" && r.URL.Scheme != "https") {
		http.Error(w, "requête proxy absolue attendue", http.StatusBadRequest)
		return
	}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	for _, h := range hopByHop {
		out.Header.Del(h)
	}
	resp, err := p.transport.RoundTrip(out)
	if err != nil {
		if strings.Contains(err.Error(), errBlockedAddress.Error()) {
			deny(w, err)
		} else {
			http.Error(w, err.Error(), http.StatusBadGateway)
		}
		return
	}
	defer resp.Body.Close()
	// Les redirections ne sont PAS suivies ici : elles sont renvoyées telles
	// quelles au navigateur, qui refait une requête — donc repassant par le
	// proxy et son filtrage.
	for _, h := range hopByHop {
		resp.Header.Del(h)
	}
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
