package mailbot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func rawMail(headers ...string) []byte {
	return []byte(strings.Join(headers, "\r\n") + "\r\n\r\ncorps\r\n")
}

func nowDate() string { return "Date: " + time.Now().Format(time.RFC1123Z) }

func TestParseRawRejectsMultipleFrom(t *testing.T) {
	_, err := parseRaw(rawMail("From: boss@x.com", "From: evil@x.com", "Message-Id: <a@b>", nowDate(), "Subject: s"))
	if !errors.Is(err, errRejectedMail) {
		t.Fatalf("deux From doivent être rejetés, err=%v", err)
	}
	if _, err := parseRaw(rawMail("From: boss@x.com", "Message-Id: <a@b>", nowDate(), "Subject: s")); err != nil {
		t.Fatalf("un seul From doit passer: %v", err)
	}
}

func TestParseRawRejectsMissingOrStaleDate(t *testing.T) {
	cases := map[string][]byte{
		"sans Date":       rawMail("From: a@x.com", "Message-Id: <a@b>"),
		"sans Message-ID": rawMail("From: a@x.com", nowDate()),
		"trop ancien":     rawMail("From: a@x.com", "Message-Id: <a@b>", "Date: "+time.Now().Add(-30*24*time.Hour).Format(time.RFC1123Z)),
		"dans le futur":   rawMail("From: a@x.com", "Message-Id: <a@b>", "Date: "+time.Now().Add(48*time.Hour).Format(time.RFC1123Z)),
	}
	for name, raw := range cases {
		if _, err := parseRaw(raw); !errors.Is(err, errRejectedMail) {
			t.Errorf("%s: attendu errRejectedMail, err=%v", name, err)
		}
	}
}

func TestAutomatedMail(t *testing.T) {
	for _, h := range []string{"Auto-Submitted: auto-replied", "Precedence: bulk", "List-Id: <l.x.com>", "From: mailer-daemon@x.com"} {
		hdrs := []string{"From: a@x.com", "Message-Id: <a@b>", nowDate(), h}
		if strings.HasPrefix(h, "From:") {
			hdrs = []string{h, "Message-Id: <a@b>", nowDate()}
		}
		p, err := parseRaw(rawMail(hdrs...))
		if err != nil {
			t.Fatal(err)
		}
		if auto, _ := p.automated(); !auto {
			t.Errorf("%q devrait être détecté comme automatique", h)
		}
	}
	p, _ := parseRaw(rawMail("From: a@x.com", "Message-Id: <a@b>", nowDate(), "Auto-Submitted: no"))
	if auto, _ := p.automated(); auto {
		t.Error("Auto-Submitted: no n'est pas automatique")
	}
}

func TestEmptyAllowFromDeniesEveryone(t *testing.T) {
	if (Options{}).isAllowed("a@x.com") {
		t.Fatal("AllowFrom vide ne doit jamais autoriser")
	}
	if !(Options{AllowFrom: []string{"a@x.com"}}).isAllowed("A@x.com") {
		t.Fatal("adresse listée (casse ignorée) doit être autorisée")
	}
	if err := Run(context.Background(), nil, Options{}); err == nil {
		t.Fatal("Run doit refuser de démarrer sans AllowFrom")
	}
}

func TestMarkProcessedIsBounded(t *testing.T) {
	o := Options{processed: map[string]time.Time{}}
	for i := 0; i < maxProcessedIDs+50; i++ {
		o.markProcessed(fmt.Sprintf("<%d@x>", i))
	}
	if len(o.processed) > maxProcessedIDs {
		t.Fatalf("registre non borné: %d", len(o.processed))
	}
}

func TestSignsHeader(t *testing.T) {
	if !signsHeader([]string{"From", "DATE"}, "date") || signsHeader([]string{"From"}, "date") {
		t.Fatal("signsHeader incorrect")
	}
}

func TestTruncateUTF8(t *testing.T) {
	s := "aé€😀z" // 1+2+3+4+1 octets
	for n := 0; n <= len(s)+1; n++ {
		got := truncateUTF8(s, n)
		if !utf8.ValidString(got) || len(got) > n || !strings.HasPrefix(s, got) {
			t.Fatalf("n=%d: %q", n, got)
		}
	}
	if truncateUTF8(s, 4) != "aé" {
		t.Fatalf("coupure au milieu de € : %q", truncateUTF8(s, 4))
	}
}

func TestParseRawRejectsOversized(t *testing.T) {
	raw := append([]byte("From: a@b.c\r\nMessage-ID: <x@y>\r\n\r\n"), make([]byte, maxPartBytes+1)...)
	if _, err := parseRaw(raw); !errors.Is(err, errRejectedMail) {
		t.Fatalf("err = %v", err)
	}
}
