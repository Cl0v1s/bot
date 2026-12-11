package world

import (
	"fmt"
	"sort"
	"strings"
)

// callLabel : "#3 read_file(path=/x)".
func (r *rec) label() string {
	return fmt.Sprintf("#%d %s(%s)", r.id, r.tool, strings.Join(r.args, ", "))
}

// CallText détaille un appel : arguments, issue, résultat conservé (tronqué),
// état de péremption. Faux si l'appel est inconnu.
func (w *World) CallText(id int) (string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	r := w.byID[id]
	if r == nil {
		return "", false
	}
	var b strings.Builder
	b.WriteString(r.label() + "\n")
	switch {
	case r.dupOf > 0:
		fmt.Fprintf(&b, "répétition de #%d (non ré-exécutée)\n", r.dupOf)
	case r.err != "":
		fmt.Fprintf(&b, "erreur : %s\n", r.err)
	case r.done:
		fmt.Fprintf(&b, "succès, résultat conservé :\n%s\n", truncate(r.result, 4000))
	default:
		b.WriteString("en cours\n")
	}
	w.writeStale(&b, r)
	return strings.TrimRight(b.String(), "\n"), true
}

func (w *World) writeStale(b *strings.Builder, r *rec) {
	switch {
	case r.stale && r.staleBy < 0:
		fmt.Fprintf(b, "résultat périmé : invalidé à la demande du modèle (raison : %s)%s\n", r.reason, map[bool]string{true: " — péremption inutile : le ré-appel a donné le même résultat"}[r.useless])
	case r.stale:
		fmt.Fprintf(b, "résultat périmé : modifié par l'appel #%d\n", r.staleBy)
	default:
		if ok, _ := w.holdsLocked(fmt.Sprintf("changed(%d)", r.id)); ok {
			b.WriteString("résultat périmé : un chemin a été modifié hors du harnais\n")
		}
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "\n[… tronqué]"
	}
	return s
}

// JournalText liste les n derniers appels (30 par défaut), une ligne chacun.
func (w *World) JournalText(n int) string {
	if n <= 0 {
		n = 30
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	recs := w.recs
	if len(recs) > n {
		recs = recs[len(recs)-n:]
	}
	if len(recs) == 0 {
		return "aucun appel d'outil pour l'instant"
	}
	var lines []string
	for _, r := range recs {
		line := r.label() + " — "
		switch {
		case r.dupOf > 0:
			line += fmt.Sprintf("répétition de #%d", r.dupOf)
		case r.err != "":
			line += "erreur : " + truncate(r.err, 150)
		case r.done:
			line += "succès"
		default:
			line += "en cours"
		}
		var sb strings.Builder
		w.writeStale(&sb, r)
		if s := strings.TrimSpace(sb.String()); s != "" {
			line += " [" + s + "]"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// Summary établit un diagnostic de la session : volumes par outil, erreurs
// (résolues ou non), séries d'erreurs, répétitions évitées, péremptions
// demandées par le modèle, appels refaits et pourquoi (résultat périmé par quel
// appel, ou modifié hors du harnais), et les pistes qui en découlent. À lire
// pour répondre à « pourquoi ça a coincé ? ».
func (w *World) Summary() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.recs) == 0 {
		return "aucun appel d'outil pour l'instant : rien à diagnostiquer"
	}
	type stat struct{ calls, ok, err, dup int }
	stats := map[string]*stat{}
	var order []string
	var okN, errN, dupN int
	for _, r := range w.recs {
		s := stats[r.tool]
		if s == nil {
			s = &stat{}
			stats[r.tool] = s
			order = append(order, r.tool)
		}
		s.calls++
		switch {
		case r.dupOf > 0:
			s.dup++
			dupN++
		case r.err != "":
			s.err++
			errN++
		case r.done:
			s.ok++
			okN++
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d appel(s) : %d réussi(s), %d en erreur, %d répétition(s) évitée(s).\n", len(w.recs), okN, errN, dupN)
	b.WriteString("Par outil :\n")
	for _, t := range order {
		s := stats[t]
		fmt.Fprintf(&b, "  %s ×%d (%d ok, %d erreur, %d répétition)\n", t, s.calls, s.ok, s.err, s.dup)
	}

	// Erreurs : résolues si le même outil avec les mêmes arguments a réussi
	// ensuite.
	key := func(r *rec) string { return r.tool + "\x00" + strings.Join(r.args, "\x00") }
	succeededLater := map[string]int{}
	for _, r := range w.recs {
		if r.err == "" && r.done && r.dupOf == 0 {
			succeededLater[key(r)] = r.id
		}
	}
	var unresolved []*rec
	if errN > 0 {
		b.WriteString("Erreurs :\n")
		for _, r := range w.recs {
			if r.err == "" {
				continue
			}
			state := "non résolue"
			if id, ok := succeededLater[key(r)]; ok && id > r.id {
				state = fmt.Sprintf("résolue par #%d", id)
			} else {
				unresolved = append(unresolved, r)
			}
			fmt.Fprintf(&b, "  %s : %s [%s]\n", r.label(), truncate(r.err, 160), state)
		}
	}

	// Séries d'erreurs consécutives d'un même outil.
	var streaks []string
	for i := 0; i < len(w.recs); {
		r := w.recs[i]
		j := i
		for j+1 < len(w.recs) && w.recs[j+1].err != "" && r.err != "" && w.recs[j+1].tool == r.tool {
			j++
		}
		if r.err != "" && j-i+1 >= 3 {
			streaks = append(streaks, fmt.Sprintf("%s ×%d (#%d à #%d)", r.tool, j-i+1, r.id, w.recs[j].id))
		}
		i = j + 1
	}
	if len(streaks) > 0 {
		b.WriteString("Séries d'erreurs consécutives : " + strings.Join(streaks, "; ") + "\n")
	}

	var manual, useless []*rec
	for _, r := range w.recs {
		if r.stale && r.staleBy < 0 && r.reason != "" {
			manual = append(manual, r)
			if r.useless {
				useless = append(useless, r)
			}
		}
	}
	if len(manual) > 0 {
		b.WriteString("Péremptions demandées par le modèle (invalidate_calls) :\n")
		for _, r := range manual {
			extra := ""
			if r.useless {
				extra = " — INUTILE : le ré-appel a donné le même résultat"
			}
			fmt.Fprintf(&b, "  %s : %s%s\n", r.label(), r.reason, extra)
		}
	}

	if dupN > 0 {
		b.WriteString("Répétitions évitées (même appel rappelé, résultat conservé) :\n")
		for _, r := range w.recs {
			if r.dupOf > 0 {
				fmt.Fprintf(&b, "  %s = appel #%d\n", r.label(), r.dupOf)
			}
		}
	}

	// Appels refaits : mêmes arguments exécutés plusieurs fois.
	groups := map[string][]*rec{}
	var gOrder []string
	for _, r := range w.recs {
		if r.dupOf == 0 && r.done {
			k := key(r)
			if _, ok := groups[k]; !ok {
				gOrder = append(gOrder, k)
			}
			groups[k] = append(groups[k], r)
		}
	}
	var redo []string
	for _, k := range gOrder {
		g := groups[k]
		for i := 0; i+1 < len(g); i++ {
			why := "outil non dédoublonné (run_shell, MCP…)"
			switch {
			case g[i].stale && g[i].staleBy < 0:
				why = "invalidé à la demande du modèle : " + g[i].reason
			case g[i].stale:
				why = fmt.Sprintf("périmé par l'appel #%d", g[i].staleBy)
			case func() bool { ok, _ := w.holdsLocked(fmt.Sprintf("changed(%d)", g[i].id)); return ok }():
				why = "chemin modifié hors du harnais"
			}
			redo = append(redo, fmt.Sprintf("  %s refait en #%d : %s", g[i].label(), g[i+1].id, why))
		}
	}
	if len(redo) > 0 {
		b.WriteString("Appels refaits (mêmes arguments exécutés plusieurs fois) :\n" + strings.Join(redo, "\n") + "\n")
	}

	// Pistes.
	var hints []string
	if len(streaks) > 0 {
		hints = append(hints, "une série d'erreurs d'affilée sur le même outil : l'approche n'a pas changé entre les essais")
	}
	if dupN >= 2 {
		hints = append(hints, fmt.Sprintf("%d appels identiques rappelés : les résultats déjà obtenus n'ont pas été réutilisés", dupN))
	}
	if len(redo) >= 3 {
		hints = append(hints, "beaucoup d'appels refaits : des modifications ont périmé des résultats lus plus tôt")
	}
	if len(useless) > 0 {
		hints = append(hints, fmt.Sprintf("%d péremption(s) demandée(s) par le modèle pour rien (même résultat au ré-appel) : le modèle doutait à tort de ses résultats", len(useless)))
	}
	if len(manual) >= maxManual {
		hints = append(hints, "le modèle a beaucoup fait périmer ses résultats : il cherchait peut-être un résultat différent en rejouant les mêmes appels")
	}
	reasons := map[string]int{}
	for _, r := range unresolved {
		reasons[truncate(r.err, 60)]++
	}
	var rk []string
	for k, n := range reasons {
		if n >= 2 {
			rk = append(rk, k)
		}
	}
	sort.Strings(rk)
	for _, k := range rk {
		hints = append(hints, fmt.Sprintf("même erreur non résolue répétée : %s", strings.Split(k, "\n")[0]))
	}
	if len(hints) > 0 {
		b.WriteString("Pistes :\n")
		for _, h := range hints {
			b.WriteString("  - " + h + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
