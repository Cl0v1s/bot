package imapclient

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// fakeIMAP répond au script : sizeLine (réponse à FETCH RFC822.SIZE, "" = aucune
// information de taille) puis un littéral de litSize octets pour BODY.PEEK[].
func fakeIMAP(t *testing.T, sizeLine string, litSize int, gotBodyFetch *bool) *Client {
	t.Helper()
	srv, cli := net.Pipe()
	t.Cleanup(func() { srv.Close(); cli.Close() })
	go func() {
		r := bufio.NewReader(srv)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			f := strings.Fields(line)
			tag := f[0]
			switch {
			case strings.Contains(line, "RFC822.SIZE"):
				if sizeLine != "" {
					fmt.Fprintf(srv, "* 1 FETCH (RFC822.SIZE %s)\r\n", sizeLine)
				}
				fmt.Fprintf(srv, "%s OK done\r\n", tag)
			case strings.Contains(line, "BODY.PEEK"):
				*gotBodyFetch = true
				fmt.Fprintf(srv, "* 1 FETCH (BODY[] {%d}\r\n", litSize)
				chunk := []byte(strings.Repeat("x", 64<<10))
				for left := litSize; left > 0; {
					n := min(left, len(chunk))
					if _, err := srv.Write(chunk[:n]); err != nil {
						return
					}
					left -= n
				}
				fmt.Fprintf(srv, ")\r\n%s OK done\r\n", tag)
			}
		}
	}()
	return &Client{conn: cli, r: bufio.NewReader(cli), timeout: 10 * time.Second}
}

func TestFetchRFC822Small(t *testing.T) {
	var got bool
	c := fakeIMAP(t, "5", 5, &got)
	b, err := c.FetchRFC822(1)
	if err != nil || string(b) != "xxxxx" {
		t.Fatalf("b=%q err=%v", b, err)
	}
}

// Taille annoncée trop grande : refusé AVANT de télécharger le corps.
func TestFetchRFC822RefusesOversizedBeforeDownload(t *testing.T) {
	var got bool
	c := fakeIMAP(t, fmt.Sprint(MaxMessageBytes+1), 10, &got)
	_, err := c.FetchRFC822(1)
	if !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("err = %v", err)
	}
	if got {
		t.Fatal("le corps a été demandé malgré la taille annoncée")
	}
}

// Serveur qui ne donne pas la taille (ou ment) : le littéral est jeté, jamais alloué,
// et le flux reste synchronisé pour la commande suivante.
func TestFetchRFC822DiscardsOversizedLiteral(t *testing.T) {
	var got bool
	c := fakeIMAP(t, "", MaxMessageBytes+1024, &got)
	_, err := c.FetchRFC822(1)
	if !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("err = %v", err)
	}
	if c.r.Buffered() != 0 { // rien ne doit rester à lire : flux synchronisé
		t.Fatalf("%d octets résiduels", c.r.Buffered())
	}
}
