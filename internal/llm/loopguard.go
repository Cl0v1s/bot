package llm

import (
	"errors"
	"strings"
	"unicode/utf8"
)

// maxLoopRecoveries : relances automatiques (par appel) après une boucle
// détectée.
const maxLoopRecoveries = 2

var errLoopDetected = errors.New("boucle de répétition détectée, génération coupée")

// loopNudge : rappel ajouté (à la requête seulement, pas à l'historique)
// pour relancer le modèle après une boucle.
const loopNudge = "[harnais] Ta génération précédente est partie en boucle (même passage répété) et a été interrompue. Ne reviens pas sur cette réflexion : tranche immédiatement, avec un raisonnement très bref, puis poursuis la tâche (appelle l'outil suivant ou donne ta réponse)."

// FinishReasonLoop : finish_reason synthétique (jamais envoyé par un
// serveur) d'une génération coupée par le client parce que le modèle
// répétait en boucle le même motif (voir repeatTail).
const FinishReasonLoop = "loop"

const (
	// loopMinPeriod / loopMaxPeriod : longueur (en octets) du motif répété
	// recherché — de "aaaa…" à un paragraphe entier.
	loopMinPeriod = 4
	loopMaxPeriod = 1500
	// loopMinSpan : taille minimale (octets) de la répétition en queue de
	// texte, et au moins loopMinRepeats fois le motif, pour conclure à une
	// boucle (évite de couper une liste ou un tableau légitimement
	// répétitif).
	loopMinSpan    = 300
	loopMinRepeats = 4
	// loopWindow : seule la fin du texte est examinée.
	loopWindow = 8192
	// loopCheckEvery : le test n'est refait qu'après autant d'octets neufs.
	loopCheckEvery = 64
)

// repeatTail indique si la fin de s est un motif répété en boucle, et
// retourne le nombre d'octets de la queue à retirer pour ne garder qu'une
// seule occurrence du motif.
func repeatTail(s string) (int, bool) {
	if len(s) > loopWindow {
		s = s[len(s)-loopWindow:]
	}
	n := len(s)
	for p := loopMinPeriod; p <= loopMaxPeriod && p*loopMinRepeats <= n; p++ {
		// Longueur du suffixe de période p : s[i] == s[i-p] jusqu'à rompre.
		run := 0
		for i := n - 1; i-p >= 0 && s[i] == s[i-p]; i-- {
			run++
		}
		if run >= loopMinSpan && run >= (loopMinRepeats-1)*p {
			cut := run
			// Ne pas couper au milieu d'un caractère UTF-8.
			for cut > 0 && !utf8.RuneStart(s[n-cut]) {
				cut--
			}
			return cut, true
		}
	}
	return lineLoopTail(s)
}

const (
	// lineLoopWindow : fin de texte examinée par lineLoopTail.
	lineLoopWindow = 3000
	// lineLoopMinLines : nombre minimal de lignes non vides dans la fenêtre.
	lineLoopMinLines = 24
	// lineLoopMinRepeats : une ligne vue au moins autant de fois est
	// "répétée".
	lineLoopMinRepeats = 4
	// lineLoopMinLen : longueur minimale (octets) d'au moins une ligne
	// répétée, pour ne pas couper "Oui." / "---" légitimes.
	lineLoopMinLen = 16
)

// lineLoopTail détecte les boucles "floues" que repeatTail rate : un cycle
// de lignes quasi identiques dont une seule varie ("Ready. / I'll go. /
// Actually, I'll just produce the response. / One last thing: <variante>").
// Une boucle = la grande majorité des lignes de la fin du texte sont des
// lignes déjà répétées, dont au moins une est longue. Retourne le nombre
// d'octets à retirer pour ne garder que le premier passage.
func lineLoopTail(s string) (int, bool) {
	if len(s) > lineLoopWindow {
		s = s[len(s)-lineLoopWindow:]
		// première ligne probablement tronquée : on l'écarte
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[i+1:]
		}
	}
	base := 0 // offset de s dans lui-même ; lignes balayées avec leur position
	type line struct {
		text string
		pos  int
	}
	var lines []line
	for pos := 0; pos < len(s); {
		end := strings.IndexByte(s[pos:], '\n')
		var l string
		next := len(s)
		if end < 0 {
			l = s[pos:]
		} else {
			l = s[pos : pos+end]
			next = pos + end + 1
		}
		if t := strings.ToLower(strings.TrimSpace(l)); t != "" {
			lines = append(lines, line{t, base + pos})
		}
		pos = next
	}
	if len(lines) < lineLoopMinLines {
		return 0, false
	}
	freq := map[string]int{}
	for _, l := range lines {
		freq[l.text]++
	}
	repeated, long := 0, false
	for _, l := range lines {
		if freq[l.text] >= lineLoopMinRepeats {
			repeated++
			if len(l.text) >= lineLoopMinLen {
				long = true
			}
		}
	}
	if !long || repeated*10 < len(lines)*7 {
		return 0, false
	}
	// Garde le premier passage : coupe dès la 2e occurrence de la première
	// ligne répétée.
	var first string
	for _, l := range lines {
		if freq[l.text] >= lineLoopMinRepeats {
			first = l.text
			break
		}
	}
	seen := 0
	for _, l := range lines {
		if l.text == first {
			if seen++; seen == 2 {
				return len(s) - l.pos, true
			}
		}
	}
	return 0, false
}

// loopGuard surveille un texte en cours de génération (réponse ou
// raisonnement).
type loopGuard struct{ checked int }

// check retourne (octets à retirer, true) quand la fin de text boucle.
func (g *loopGuard) check(text string) (int, bool) {
	if len(text)-g.checked < loopCheckEvery {
		return 0, false
	}
	g.checked = len(text)
	return repeatTail(text)
}
