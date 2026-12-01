package mailbot

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"time"
)

type parsedMail struct {
	From       string
	Subject    string
	MessageID  string
	References string
	Body       string

	Date time.Time // en-tête Date, déjà validé par parseRaw

	// En-têtes de mail automatique (RFC 3834 & usages) : voir automated().
	autoSubmitted string
	precedence    string
	listID        string
}

// errRejectedMail : mail refusé de façon définitive (jamais retraité, quel que
// soit le nombre d'essais) — l'appelant le marque lu au lieu de le retenter.
var errRejectedMail = errors.New("mail rejeté")

// maxPartBytes borne ce qu'on lit d'une partie de mail (avant et après
// décodage base64/quoted-printable). Les mails entiers sont déjà plafonnés à
// imapclient.MaxMessageBytes ; ceci protège en profondeur (parseRaw est
// appelable avec n'importe quelle source).
const maxPartBytes = 12 << 20

// readCapped lit tout r, ou échoue avec errRejectedMail au-delà de maxPartBytes.
func readCapped(r io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxPartBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxPartBytes {
		return nil, fmt.Errorf("%w: partie de mail trop volumineuse (> %d octets)", errRejectedMail, maxPartBytes)
	}
	return raw, nil
}

// automated indique un mail envoyé par une machine (réponse automatique,
// liste de diffusion, notification...) : on n'y répond jamais, sans quoi deux
// robots se répondraient indéfiniment (garde anti-boucle, RFC 3834).
func (p *parsedMail) automated() (bool, string) {
	if v := strings.ToLower(strings.TrimSpace(p.autoSubmitted)); v != "" && v != "no" {
		return true, "Auto-Submitted: " + v
	}
	switch v := strings.ToLower(strings.TrimSpace(p.precedence)); v {
	case "bulk", "junk", "list", "auto_reply":
		return true, "Precedence: " + v
	}
	if strings.TrimSpace(p.listID) != "" {
		return true, "List-Id présent"
	}
	local := strings.ToLower(extractAddress(p.From))
	if at := strings.LastIndex(local, "@"); at >= 0 {
		local = local[:at]
	}
	switch local {
	case "mailer-daemon", "postmaster", "noreply", "no-reply", "donotreply", "do-not-reply":
		return true, "expéditeur automatique (" + local + ")"
	}
	return false, ""
}

const (
	// maxMailAge : au-delà, un mail est refusé — borne la fenêtre de rejeu d'un
	// mail légitime (DKIM-signé, donc re-livrable tel quel par qui le détient).
	maxMailAge = 7 * 24 * time.Hour
	// maxMailFutureSkew : tolérance d'horloge pour un Date dans le futur.
	maxMailFutureSkew = time.Hour
)

func parseRaw(raw []byte) (*parsedMail, error) {
	if len(raw) > maxPartBytes {
		return nil, fmt.Errorf("%w: mail trop volumineux (%d octets)", errRejectedMail, len(raw))
	}
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}

	header := m.Header

	// Exactement un From : la vérification DKIM porte sur l'en-tête signé
	// (la dernière occurrence en remontant) alors que header.Get renvoie la
	// première — un attaquant ajoutant un second From pourrait faire
	// authentifier une adresse et en faire contrôler une autre.
	if n := len(header["From"]); n != 1 {
		return nil, fmt.Errorf("%w: %d en-têtes From (un seul attendu)", errRejectedMail, n)
	}
	if header.Get("Message-Id") == "" {
		return nil, fmt.Errorf("%w: pas de Message-ID", errRejectedMail)
	}
	date, err := mail.ParseDate(header.Get("Date"))
	if err != nil {
		return nil, fmt.Errorf("%w: Date absente ou illisible", errRejectedMail)
	}
	if age := time.Since(date); age > maxMailAge || age < -maxMailFutureSkew {
		return nil, fmt.Errorf("%w: Date hors fenêtre de fraîcheur (%s)", errRejectedMail, date.Format(time.RFC3339))
	}

	body, err := extractBody(header, m.Body)
	if err != nil {
		return nil, err
	}

	return &parsedMail{
		From:       header.Get("From"),
		Subject:    decodeHeader(header.Get("Subject")),
		MessageID:  header.Get("Message-Id"),
		References: header.Get("References"),
		Body:       body,
		Date:       date,

		autoSubmitted: header.Get("Auto-Submitted"),
		precedence:    header.Get("Precedence"),
		listID:        header.Get("List-Id"),
	}, nil
}

func decodeHeader(s string) string {
	dec := new(mime.WordDecoder)
	out, err := dec.DecodeHeader(s)
	if err != nil {
		return s
	}
	return out
}

func extractAddress(from string) string {
	addr, err := mail.ParseAddress(from)
	if err != nil {
		return from
	}
	return addr.Address
}

func extractBody(header mail.Header, body io.Reader) (string, error) {
	contentType := header.Get("Content-Type")
	if contentType == "" {
		contentType = "text/plain; charset=us-ascii"
	}

	plain, html, err := walkParts(contentType, header.Get("Content-Transfer-Encoding"), body)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(plain) != "" {
		return strings.TrimSpace(plain), nil
	}
	if strings.TrimSpace(html) != "" {
		return stripHTML(html), nil
	}
	return "", nil
}

// walkParts parcourt récursivement un corps de mail (potentiellement
// multipart imbriqué) et retourne le premier texte brut et le premier HTML
// trouvés. Les pièces jointes et autres types sont ignorés.
func walkParts(contentType, transferEncoding string, r io.Reader) (plain, html string, err error) {
	mediaType, params, perr := mime.ParseMediaType(contentType)
	if perr != nil {
		raw, err := readCapped(r)
		if err != nil {
			return "", "", err
		}
		return decodeTransfer(transferEncoding, raw), "", nil
	}

	if strings.HasPrefix(mediaType, "multipart/") {
		mr := multipart.NewReader(r, params["boundary"])
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return plain, html, err
			}
			p, h, err := walkParts(part.Header.Get("Content-Type"), part.Header.Get("Content-Transfer-Encoding"), part)
			if err != nil {
				return plain, html, err
			}
			if plain == "" {
				plain = p
			}
			if html == "" {
				html = h
			}
		}
		return plain, html, nil
	}

	// Pièce jointe : content-disposition attachment -> ignorée.
	raw, err := readCapped(r)
	if err != nil {
		return "", "", err
	}
	decoded := decodeTransfer(transferEncoding, raw)

	switch {
	case strings.HasPrefix(mediaType, "text/html"):
		return "", decoded, nil
	case strings.HasPrefix(mediaType, "text/plain"):
		return decoded, "", nil
	default:
		return "", "", nil
	}
}

func decodeTransfer(encoding string, raw []byte) string {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "quoted-printable":
		out, err := io.ReadAll(io.LimitReader(quotedprintable.NewReader(bytes.NewReader(raw)), maxPartBytes))
		if err != nil {
			return string(raw)
		}
		return string(out)
	case "base64":
		cleaned := strings.NewReplacer("\r", "", "\n", "").Replace(string(raw))
		out, err := base64.StdEncoding.DecodeString(cleaned)
		if err != nil {
			return string(raw)
		}
		return string(out)
	default:
		return string(raw)
	}
}

// stripHTML retire grossièrement les balises HTML pour obtenir un texte approximatif.
func stripHTML(s string) string {
	var b strings.Builder
	inTag := false
	for _, r := range s {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
		case !inTag:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}
