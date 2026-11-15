package tools

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func proxiedClient(t *testing.T, p *ssrfProxy) *http.Client {
	t.Helper()
	pu, _ := url.Parse("http://" + p.addr)
	return &http.Client{
		Timeout:       5 * time.Second,
		Transport:     &http.Transport{Proxy: http.ProxyURL(pu)},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Une cible interne (ici un httptest.Server sur 127.0.0.1) doit être refusée
// par le proxy, en HTTP simple comme via CONNECT — c'est ce qui couvre
// redirections, rebinding et sous-ressources côté navigateur.
func TestSSRFProxyBlocksInternalTargets(t *testing.T) {
	old := allowPrivateDestinations
	allowPrivateDestinations = false
	defer func() { allowPrivateDestinations = old }()

	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true }))
	defer srv.Close()

	p, err := startSSRFProxy()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	resp, err := proxiedClient(t, p).Get(srv.URL)
	if err != nil {
		t.Fatalf("GET via proxy: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("HTTP simple: statut %d, attendu 403", resp.StatusCode)
	}
	if hit {
		t.Error("la cible interne a été jointe malgré le filtre")
	}

	// CONNECT à la main.
	c, err := net.Dial("tcp", p.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", srv.Listener.Addr(), srv.Listener.Addr())
	line, _ := bufio.NewReader(c).ReadString('\n')
	if want := "HTTP/1.1 403"; len(line) < len(want) || line[:len(want)] != want {
		t.Errorf("CONNECT: %q, attendu un 403", line)
	}
}

// Hors filtrage (mode test), le proxy relaie, et ne suit pas les redirections :
// elles sont rendues telles quelles au navigateur, qui repasse par le proxy.
func TestSSRFProxyForwardsAndKeepsRedirects(t *testing.T) {
	old := allowPrivateDestinations
	allowPrivateDestinations = true
	defer func() { allowPrivateDestinations = old }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redir" {
			http.Redirect(w, r, "http://169.254.169.254/", http.StatusFound)
			return
		}
		io.WriteString(w, "ok")
	}))
	defer srv.Close()

	p, err := startSSRFProxy()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	cl := proxiedClient(t, p)

	resp, err := cl.Get(srv.URL + "/page")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "ok" {
		t.Errorf("corps %q, attendu ok", b)
	}

	resp, err = cl.Get(srv.URL + "/redir")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "http://169.254.169.254/" {
		t.Errorf("redirection non transmise telle quelle: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestIsBlockedIPTunnelingRanges(t *testing.T) {
	old := allowPrivateDestinations
	allowPrivateDestinations = false
	defer func() { allowPrivateDestinations = old }()
	for _, s := range []string{"2002:7f00:1::1", "2001:0:4136:e378:8000:63bf:3fff:fdd2", "::ffff:127.0.0.1", "169.254.169.254"} {
		ip, _ := netipParse(s)
		if !isBlockedIP(ip) {
			t.Errorf("%s devrait être bloquée", s)
		}
	}
}

func netipParse(s string) (netip.Addr, error) { return netip.ParseAddr(s) }

// Un FIFO ne doit jamais bloquer la lecture : refus immédiat.
func TestOpenRegularFileRejectsFIFO(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "p")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("mkfifo indisponible:", err)
	}
	done := make(chan error, 1)
	go func() { _, err := openRegularFile(fifo); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("un FIFO doit être refusé")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("openRegularFile bloque sur un FIFO")
	}
	reg := filepath.Join(dir, "f")
	os.WriteFile(reg, []byte("ok"), 0o600)
	if b, err := readRegularFile(reg, 10); err != nil || string(b) != "ok" {
		t.Fatalf("fichier régulier: %q %v", b, err)
	}
}
