package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// DateTool donne la date courante, convertit une date en timestamp (et
// inversement) et fait du calcul de date (ajout de durées, écart entre deux
// dates). Calcul pur : aucun accès fichier/réseau, donc ni permission ni
// sandbox. Évite que le modèle calcule les jours de la semaine, les années
// bissextiles ou les timestamps "de tête".
type DateTool struct{}

func (t *DateTool) Name() string { return "date" }

func (t *DateTool) Description() string {
	return "Date et heure : date courante, conversion date ↔ timestamp Unix, calcul de dates (à préférer à un calcul de tête). " +
		"Opérations : \"now\" (date courante) ; \"convert\" (date → timestamps, jour de la semaine, semaine ISO, etc. ; accepte aussi un timestamp Unix en entrée) ; " +
		"\"add\" (ajoute years/months/days/hours/minutes/seconds, négatifs pour soustraire, à date ou à maintenant) ; \"diff\" (écart entre date et date2). " +
		"Formats de date acceptés : RFC 3339 (2026-03-15T10:30:00+01:00), 2026-03-15, 2026-03-15 10:30[:05], 15/03/2026[ 10:30], ou timestamp Unix (secondes ou millisecondes). " +
		"Sans fuseau dans la date, \"timezone\" s'applique (nom IANA, ex: Europe/Paris, UTC ; défaut : fuseau local)."
}

func (t *DateTool) ParametersSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"operation": {"type": "string", "enum": ["now", "convert", "add", "diff"], "description": "Opération à effectuer."},
			"date": {"type": "string", "description": "Date d'entrée (convert, diff : début ; add : date de départ, défaut maintenant)."},
			"date2": {"type": "string", "description": "Seconde date (diff : fin ; défaut maintenant)."},
			"timezone": {"type": "string", "description": "Fuseau IANA pour interpréter les dates sans fuseau et afficher les résultats, ex: Europe/Paris. Défaut : local."},
			"years": {"type": "integer"},
			"months": {"type": "integer"},
			"days": {"type": "integer"},
			"hours": {"type": "integer"},
			"minutes": {"type": "integer"},
			"seconds": {"type": "integer"}
		},
		"required": ["operation"],
		"additionalProperties": false
	}`)
}

type dateArgs struct {
	Operation string `json:"operation"`
	Date      string `json:"date"`
	Date2     string `json:"date2"`
	Timezone  string `json:"timezone"`
	Years     int    `json:"years"`
	Months    int    `json:"months"`
	Days      int    `json:"days"`
	Hours     int    `json:"hours"`
	Minutes   int    `json:"minutes"`
	Seconds   int    `json:"seconds"`
}

func (t *DateTool) Call(ctx context.Context, argsJSON string) (string, error) {
	var a dateArgs
	if err := decodeArgs(argsJSON, &a); err != nil {
		return "", err
	}
	loc := time.Local
	if tz := strings.TrimSpace(a.Timezone); tz != "" {
		l, err := time.LoadLocation(tz)
		if err != nil {
			return "", fmt.Errorf("fuseau %q inconnu (attendu : nom IANA, ex: Europe/Paris)", tz)
		}
		loc = l
	}
	now := time.Now().In(loc)
	opt := func(s string) (time.Time, error) {
		if strings.TrimSpace(s) == "" {
			return now, nil
		}
		return parseDate(s, loc)
	}
	switch strings.ToLower(strings.TrimSpace(a.Operation)) {
	case "now":
		return describeDate(now), nil
	case "convert":
		if strings.TrimSpace(a.Date) == "" {
			return "", fmt.Errorf(`paramètre "date" requis pour convert`)
		}
		d, err := parseDate(a.Date, loc)
		if err != nil {
			return "", err
		}
		return describeDate(d), nil
	case "add":
		d, err := opt(a.Date)
		if err != nil {
			return "", err
		}
		if a.Years == 0 && a.Months == 0 && a.Days == 0 && a.Hours == 0 && a.Minutes == 0 && a.Seconds == 0 {
			return "", fmt.Errorf("add : au moins un de years, months, days, hours, minutes, seconds est requis (non nul)")
		}
		// Années/mois/jours en calendrier (heure locale conservée à travers
		// les changements d'heure), heures/minutes/secondes en durée absolue.
		r := d.AddDate(a.Years, a.Months, a.Days).Add(
			time.Duration(a.Hours)*time.Hour + time.Duration(a.Minutes)*time.Minute + time.Duration(a.Seconds)*time.Second)
		return describeDate(r), nil
	case "diff":
		from, err := opt(a.Date)
		if err != nil {
			return "", err
		}
		to, err := opt(a.Date2)
		if err != nil {
			return "", err
		}
		return describeDiff(from, to), nil
	case "":
		return "", fmt.Errorf(`paramètre "operation" requis (now, convert, add, diff)`)
	}
	return "", fmt.Errorf("opération %q inconnue (now, convert, add, diff)", a.Operation)
}

var dateLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05",
	"2006-01-02T15:04",
	"2006-01-02 15:04:05",
	"2006-01-02 15:04",
	"2006-01-02",
	"02/01/2006 15:04:05",
	"02/01/2006 15:04",
	"02/01/2006",
}

// parseDate lit une date ; loc sert quand la date n'indique pas de fuseau.
func parseDate(s string, loc *time.Location) (time.Time, error) {
	s = strings.TrimSpace(s)
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && (len(s) != 4 || strings.HasPrefix(s, "-")) {
		// Au-delà de ~année 5138 en secondes : c'est des millisecondes.
		if n > 99999999999 || n < -99999999999 {
			return time.UnixMilli(n).In(loc), nil
		}
		return time.Unix(n, 0).In(loc), nil
	}
	for _, l := range dateLayouts {
		if d, err := time.ParseInLocation(l, s, loc); err == nil {
			return d.In(loc), nil
		}
	}
	return time.Time{}, fmt.Errorf("date %q non reconnue (formats : RFC 3339, YYYY-MM-DD[ HH:MM[:SS]], DD/MM/YYYY[ HH:MM], timestamp Unix)", s)
}

var weekdaysFR = [...]string{"dimanche", "lundi", "mardi", "mercredi", "jeudi", "vendredi", "samedi"}

func describeDate(d time.Time) string {
	y, w := d.ISOWeek()
	zone, off := d.Zone()
	var b strings.Builder
	fmt.Fprintf(&b, "ISO 8601 : %s\n", d.Format(time.RFC3339))
	fmt.Fprintf(&b, "Timestamp Unix (secondes) : %d\n", d.Unix())
	fmt.Fprintf(&b, "Timestamp Unix (millisecondes) : %d\n", d.UnixMilli())
	fmt.Fprintf(&b, "UTC : %s\n", d.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "Jour de la semaine : %s\n", weekdaysFR[d.Weekday()])
	fmt.Fprintf(&b, "Jour de l'année : %d\n", d.YearDay())
	fmt.Fprintf(&b, "Semaine ISO : %d-W%02d\n", y, w)
	fmt.Fprintf(&b, "Fuseau : %s (UTC%+03d:%02d)", zone, off/3600, abs(off%3600)/60)
	return b.String()
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func describeDiff(from, to time.Time) string {
	d := to.Sub(from)
	sign := ""
	if d < 0 {
		sign = "-"
		from, to = to, from
		d = -d
	}
	// Décomposition calendaire (années, mois, jours) puis reste en h/m/s.
	y, m := 0, 0
	cur := from
	for {
		n := cur.AddDate(1, 0, 0)
		if n.After(to) {
			break
		}
		cur, y = n, y+1
	}
	for {
		n := cur.AddDate(0, 1, 0)
		if n.After(to) {
			break
		}
		cur, m = n, m+1
	}
	rest := to.Sub(cur)
	days := int(rest / (24 * time.Hour))
	rest -= time.Duration(days) * 24 * time.Hour
	h := int(rest / time.Hour)
	rest -= time.Duration(h) * time.Hour
	mi := int(rest / time.Minute)
	s := int((rest - time.Duration(mi)*time.Minute) / time.Second)
	var b strings.Builder
	if sign != "" {
		b.WriteString("(date2 est antérieure à date ; écart pris en valeur absolue, signe négatif ci-dessous)\n")
	}
	fmt.Fprintf(&b, "Écart : %s%d an(s), %d mois, %d jour(s), %d h, %d min, %d s\n", sign, y, m, days, h, mi, s)
	fmt.Fprintf(&b, "Total secondes : %s%d\n", sign, int64(d/time.Second))
	fmt.Fprintf(&b, "Total minutes : %s%d\n", sign, int64(d/time.Minute))
	fmt.Fprintf(&b, "Total heures : %s%.2f\n", sign, d.Hours())
	fmt.Fprintf(&b, "Total jours : %s%.2f", sign, d.Hours()/24)
	return b.String()
}
