package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
)

// dialFakeCDPSession ouvre une session cdpSession vers un fakeWSServer déjà
// accepté (voir websocket_test.go) — réutilisé par tous les tests de ce
// fichier pour ne pas dupliquer la poignée de main WebSocket.
func dialFakeCDPSession(t *testing.T) (*cdpSession, *fakeWSServer) {
	t.Helper()
	addr, accept := newFakeWSServer(t)

	dialDone := make(chan *wsConn, 1)
	go func() {
		ws, err := dialWebSocket(context.Background(), "ws://"+addr+"/")
		if err != nil {
			t.Errorf("dialWebSocket: %v", err)
			dialDone <- nil
			return
		}
		dialDone <- ws
	}()
	server := accept()
	t.Cleanup(server.Close)
	ws := <-dialDone
	if ws == nil {
		t.Fatal("dialWebSocket a échoué")
	}
	t.Cleanup(func() { ws.Close() })

	return newCDPSession(ws), server
}

// call envoie une commande et attend sa réponse : doit ignorer tout
// événement (message avec "method" mais sans "id" correspondant) reçu entre
// temps, et ne retourner qu'au message dont l'id correspond réellement —
// pas au premier message qui arrive, quel qu'il soit.
func TestCDPSessionCallIgnoresInterleavedEvents(t *testing.T) {
	sess, server := dialFakeCDPSession(t)

	var gotEvents []string
	done := make(chan struct{})
	var callErr error
	go func() {
		_, callErr = sess.call("Page.navigate", map[string]any{"url": "http://example.com"}, func(msg cdpMessage) {
			gotEvents = append(gotEvents, msg.Method)
		})
		close(done)
	}()

	// La requête envoyée par sess.call doit être lisible côté serveur avant
	// que celui-ci ne réponde quoi que ce soit.
	raw := server.readClientFrame()
	var req struct {
		ID     int    `json:"id"`
		Method string `json:"method"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("décodage de la commande envoyée: %v", err)
	}
	if req.Method != "Page.navigate" {
		t.Fatalf("method = %q, attendu Page.navigate", req.Method)
	}

	// Deux événements arrivent AVANT la réponse à la commande : call ne doit
	// pas s'arrêter dessus.
	server.writeTextFrame([]byte(`{"method":"Page.frameStartedLoading","params":{}}`))
	server.writeTextFrame([]byte(`{"method":"Network.responseReceived","params":{}}`))
	server.writeTextFrame([]byte(`{"id":` + strconv.Itoa(req.ID) + `,"result":{"frameId":"f1"}}`))

	<-done
	if callErr != nil {
		t.Fatalf("call: %v", callErr)
	}
	if len(gotEvents) != 2 || gotEvents[0] != "Page.frameStartedLoading" || gotEvents[1] != "Network.responseReceived" {
		t.Fatalf("événements relayés = %v, attendu les deux événements interlacés avant la réponse", gotEvents)
	}
}

// Une réponse CDP portant un champ "error" doit se traduire par une erreur
// Go explicite, pas un résultat vide silencieusement accepté.
func TestCDPSessionCallReturnsErrorFromCDPErrorResponse(t *testing.T) {
	sess, server := dialFakeCDPSession(t)

	done := make(chan struct{})
	var callErr error
	go func() {
		_, callErr = sess.call("Network.getResponseBody", map[string]any{"requestId": "x"}, func(cdpMessage) {})
		close(done)
	}()

	raw := server.readClientFrame()
	var req struct {
		ID int `json:"id"`
	}
	json.Unmarshal(raw, &req)

	server.writeTextFrame([]byte(`{"id":` + strconv.Itoa(req.ID) + `,"error":{"code":-32000,"message":"No resource with given identifier found"}}`))

	<-done
	if callErr == nil {
		t.Fatal("attendu une erreur")
	}
	if got := callErr.Error(); !strings.Contains(got, "No resource with given identifier found") {
		t.Fatalf("erreur = %q, attendu qu'elle contienne le message CDP", got)
	}
}

func TestHeaderContentLength(t *testing.T) {
	cases := []struct {
		headers map[string]string
		want    int64
	}{
		{map[string]string{"Content-Length": "1234"}, 1234},
		{map[string]string{"content-length": "42"}, 42}, // HTTP/2 : en-têtes en minuscules
		{map[string]string{"Content-Type": "image/png"}, -1},
		{nil, -1},
		{map[string]string{"Content-Length": "pas-un-nombre"}, -1},
	}
	for _, c := range cases {
		if got := headerContentLength(c.headers); got != c.want {
			t.Errorf("headerContentLength(%v) = %d, attendu %d", c.headers, got, c.want)
		}
	}
}

// pickPageTarget doit choisir l'entrée de type "page" parmi plusieurs
// (service workers, popups internes...) — jamais la première entrée listée.
func TestPickPageTarget(t *testing.T) {
	id, err := pickPageTarget([]cdpTarget{{ID: "sw1", Type: "service_worker"}, {ID: "page1", Type: "page"}})
	if err != nil || id != "page1" {
		t.Fatalf("id=%q err=%v, attendu page1", id, err)
	}
	if _, err := pickPageTarget([]cdpTarget{{ID: "sw1", Type: "service_worker"}}); err == nil {
		t.Fatal("attendu une erreur sans cible de type page")
	}
}

// La session de la page ajoute son sessionId à chaque commande ; pas la session navigateur.
func TestCDPSessionAddsSessionID(t *testing.T) {
	var sent [][]byte
	tr := &recordTransport{sent: &sent}
	s := newCDPSession(tr)
	s.sessionID = "S1"
	_, _ = s.send("Page.enable", map[string]any{})
	b := newCDPSession(tr)
	_, _ = b.send("Target.getTargets", map[string]any{})
	if !strings.Contains(string(sent[0]), `"sessionId":"S1"`) || strings.Contains(string(sent[1]), "sessionId") {
		t.Fatalf("messages = %s / %s", sent[0], sent[1])
	}
}

type recordTransport struct{ sent *[][]byte }

func (r *recordTransport) WriteText(p []byte) error     { *r.sent = append(*r.sent, p); return nil }
func (r *recordTransport) ReadMessage() ([]byte, error) { return nil, io.EOF }

// Le transport par tube : messages terminés par NUL, y compris plus grands que le tampon.
func TestPipeTransportRoundTrip(t *testing.T) {
	cr, cw, _ := os.Pipe() // client -> "Chrome"
	rr, rw, _ := os.Pipe() // "Chrome" -> client
	p := &pipeTransport{w: cw, r: rr, br: bufio.NewReaderSize(rr, 16)}
	defer p.Close()

	if err := p.WriteText([]byte(`{"id":1}`)); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 9)
	if _, err := io.ReadFull(cr, got); err != nil || string(got) != "{\"id\":1}\x00" {
		t.Fatalf("écrit = %q err=%v", got, err)
	}

	big := strings.Repeat("x", 1000)
	go func() {
		rw.Write([]byte(`{"a":"` + big + `"}` + "\x00" + `{"b":2}` + "\x00"))
	}()
	m1, err := p.ReadMessage()
	if err != nil || string(m1) != `{"a":"`+big+`"}` {
		t.Fatalf("m1 len=%d err=%v", len(m1), err)
	}
	m2, err := p.ReadMessage()
	if err != nil || string(m2) != `{"b":2}` {
		t.Fatalf("m2 = %q err=%v", m2, err)
	}
}
