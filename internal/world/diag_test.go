package world

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func scenario(t *testing.T) *World {
	t.Helper()
	w := New()
	edit := Policy{Dedupe: true, Mutates: ScopeArgs}
	do(t, w, "read_file", `{"path":"/d/a.txt"}`, pureRead, "avant", nil)                                    // 1
	do(t, w, "read_file", `{"path":"/d/b.txt"}`, pureRead, "", errors.New("accès refusé"))                  // 2
	do(t, w, "read_file", `{"path":"/d/b.txt"}`, pureRead, "", nil)                                         // 3 dup de 2
	do(t, w, "read_file", `{"path":"/d/c.txt"}`, pureRead, "", errors.New("accès refusé"))                  // 4
	do(t, w, "read_file", `{"path":"/d/e.txt"}`, pureRead, "", errors.New("accès refusé"))                  // 5
	do(t, w, "edit_file", `{"path":"/d/a.txt","old_string":"avant","new_string":"après"}`, edit, "ok", nil) // 6 périme 1
	do(t, w, "read_file", `{"path":"/d/a.txt"}`, pureRead, "après", nil)                                    // 7 refait
	do(t, w, "request_directory_access", `{"directory":"/d"}`, edit, "ok", nil)                             // 8 périme 2,4,5
	do(t, w, "read_file", `{"path":"/d/b.txt"}`, pureRead, "b", nil)                                        // 9 refait
	return w
}

func TestQueryRequetesEtFormat(t *testing.T) {
	w := scenario(t)
	cases := []struct{ q, want string }{
		{"error(Id, T, R)", "Id = 2, T = read_file, R = 'accès refusé'"},
		{"stale_by(1, M)", "M = 6"},
		{"reexecuted(A, B), A == 1", "A = 1, B = 7"},
		{"dup(3, X)", "X = 2"},
		{"findall(I, error(I, _, _), L)", "L = [2, 4, 5]"},
		{"call_arg(2, path, P), lie(P, '/d')", "P = '/d/b.txt'"},
		{"success(1, _, _)", "oui"},
		{"error(1, _, _)", "non (aucune solution)"},
		{"stale_by(R, 8), R > 4", "R = 5"},
	}
	for _, c := range cases {
		got, err := w.Query(c.q, 0)
		if err != nil || !strings.Contains(got, c.want) {
			t.Errorf("%s\n  got  %q (err %v)\n  want %q", c.q, got, err, c.want)
		}
	}
	// limite
	got, _ := w.Query("call_tool(I, _)", 2)
	if strings.Count(got, "I = ") != 2 || !strings.Contains(got, "il peut y en avoir d'autres") {
		t.Errorf("limit : %q", got)
	}
}

func TestQueryLectureSeule(t *testing.T) {
	w := scenario(t)
	for _, q := range []string{
		"assertz(call_tool(99, x))", "retract(call_tool(1, _))", "retractall(error(_,_,_))",
		"abolish(call_tool/2)", "consult('/etc/passwd')", "open('/etc/passwd', read, S)",
		"halt", "call(assertz(x))", "G = assertz(x), call(G)", "X",
		"findall(X, assertz(y(X)), L)", "\\+ retract(stale(_))", "call_tool(_, _) ; assertz(z)",
		"set_prolog_flag(double_quotes, codes)", "bagof(X, Y^assertz(Y), L)", "repeat",
	} {
		if out, err := w.Query(q, 0); err == nil {
			t.Errorf("%q accepté : %q", q, out)
		}
	}
	if ok, _ := w.Holds("call_tool(99, _)"); ok {
		t.Fatal("le monde a été modifié par une requête")
	}
	if _, err := w.Query("error(Id,T,R", 0); err == nil || !strings.Contains(err.Error(), "syntaxe") {
		t.Errorf("syntaxe : %v", err)
	}
}

func TestQueryTimeout(t *testing.T) {
	w := New()
	old := queryTimeout
	queryTimeout = 150 * time.Millisecond
	defer func() { queryTimeout = old }()
	out, err := w.Query("between(1, 100000000, X), X < 0", 0)
	if err == nil && !strings.Contains(out, "interrompue") {
		t.Fatalf("la requête doit être interrompue : %q", out)
	}
}

func TestRegleResolvedUnresolved(t *testing.T) {
	w := scenario(t)
	for _, c := range []struct{ q, want string }{
		{"resolved(2, L)", "L = 9"},
		{"unresolved(Id)", "Id = 4"},
		{"findall(Id, unresolved(Id), L)", "L = [4, 5]"},
		{"bagof(I, error(I, T, _), L)", "T = read_file, L = [2, 4, 5]"},
		{"dup(Id, Old), call_tool(Old, T)", "Id = 3, Old = 2, T = read_file"},
		{"reexecuted(A, B), call_tool(B, T), B > 8", "A = 2, B = 9, T = read_file"},
	} {
		got, err := w.Query(c.q, 0)
		if err != nil || !strings.Contains(got, c.want) {
			t.Errorf("%s\n  got  %q (err %v)\n  want %q", c.q, got, err, c.want)
		}
	}
	if !strings.Contains(Schema, "unresolved(Id)") || !strings.Contains(Schema, "resolved(Id, Plus_tard)") {
		t.Error("schéma sans les règles de diagnostic")
	}
}

func TestInvalidateEtCallText(t *testing.T) {
	w := New()
	do(t, w, "read_file", `{"path":"/d/a"}`, pureRead, "contenu", nil)
	do(t, w, "read_file", `{"path":"/d/b"}`, pureRead, "b", nil)
	do(t, w, "list_dir", `{"path":"/d"}`, pureRead, "a b", nil)
	if err := w.Invalidate(1, "le fichier a changé"); err != nil {
		t.Fatal(err)
	}
	if w.Invalidate(1, "encore") == nil || w.Invalidate(99, "x") == nil {
		t.Fatal("Invalidate : refus attendu (déjà périmé / inconnu)")
	}
	if _, _, _, rep := do(t, w, "read_file", `{"path":"/d/a"}`, pureRead, "contenu2", nil); rep {
		t.Fatal("résultat invalidé : à ré-exécuter")
	}
	ids, err := w.InvalidateWhere("read_file", "/d", "dossier modifié")
	if err != nil || len(ids) != 2 { // #2 (b) et le nouveau #4 (a) — #1 déjà périmé
		t.Fatalf("InvalidateWhere = %v", ids)
	}
	if got, _ := w.InvalidateWhere("list_dir", "/ailleurs", "x"); len(got) != 0 {
		t.Fatalf("chemin sans lien : %v", got)
	}
	txt, ok := w.CallText(1)
	if !ok || !strings.Contains(txt, "contenu") || !strings.Contains(txt, "invalidé à la demande du modèle (raison : le fichier a changé)") {
		t.Fatalf("CallText = %q", txt)
	}
	if _, ok := w.CallText(404); ok {
		t.Fatal("appel inconnu")
	}
	if !strings.Contains(w.JournalText(0), "#3 list_dir(path=/d) — succès") {
		t.Fatalf("journal : %s", w.JournalText(0))
	}
}

func TestInvalidateGardeFous(t *testing.T) {
	w := New()
	do(t, w, "read_file", `{"path":"/d/a"}`, pureRead, "A", nil)                      // 1
	do(t, w, "read_file", `{"path":"/d/b"}`, pureRead, "", errors.New("introuvable")) // 2
	if err := w.Invalidate(1, "  "); err == nil || !strings.Contains(err.Error(), "reason") {
		t.Fatalf("raison vide acceptée : %v", err)
	}
	if err := w.Invalidate(2, "je veux réessayer"); err == nil || !strings.Contains(err.Error(), "erreur") {
		t.Fatalf("erreur périmée : %v", err)
	}
	// ré-appel au même résultat : péremption inutile, signalée
	if err := w.Invalidate(1, "doute"); err != nil {
		t.Fatal(err)
	}
	_, note, _, rep := do(t, w, "read_file", `{"path":"/d/a"}`, pureRead, "A", nil) // 3
	if rep || !strings.Contains(note, "inutile") {
		t.Fatalf("note attendue, rep=%v note=%q", rep, note)
	}
	if s := w.Summary(); !strings.Contains(s, "Péremptions demandées par le modèle") || !strings.Contains(s, "INUTILE") {
		t.Fatalf("summary : %s", s)
	}
	if ok, _ := w.Holds("invalidated(1, doute)"); !ok {
		t.Fatal("fait invalidated/2 absent")
	}
	// débit : 3 sur 10 appels
	for _, p := range []string{"x", "y"} {
		do(t, w, "read_file", `{"path":"/d/`+p+`"}`, pureRead, p, nil)
	}
	for id := 4; id <= 5; id++ {
		if err := w.Invalidate(id, "r"); err != nil {
			t.Fatal(err)
		}
	}
	// 3 déjà consommées (#1, #4, #5)
	if err := w.Invalidate(3, "r"); err == nil || !strings.Contains(err.Error(), "trop") {
		t.Fatalf("débit non limité : %v", err)
	}
}

func TestQueryArityErronee(t *testing.T) {
	w := scenario(t)
	_, err := w.Query(`call_tool(Id, "run_shell", T, R)`, 0)
	if err == nil || !strings.Contains(err.Error(), "call_tool/4") || !strings.Contains(err.Error(), "call_tool/2") {
		t.Fatalf("suggestion d'arité attendue : %v", err)
	}
}
