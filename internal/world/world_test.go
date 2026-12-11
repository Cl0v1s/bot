package world

import (
	"errors"
	"strings"
	"testing"
)

var pureRead = Policy{Dedupe: true}

func do(t *testing.T, w *World, tool, args string, pol Policy, result string, err error) (*Call, string, bool, bool) {
	t.Helper()
	c := w.Begin(tool, args)
	if msg, failed, ok := w.Repeat(c); ok {
		return c, msg, failed, true
	}
	note := w.Done(c, pol, result, err)
	return c, note, false, false
}

func TestSuccesRepeteRejoueLeResultat(t *testing.T) {
	w := New()
	_, _, _, rep := do(t, w, "list_dir", `{"path":"/d"}`, pureRead, "a\nb", nil)
	if rep {
		t.Fatal("premier appel : pas une répétition")
	}
	// ordre des clés JSON différent, mêmes arguments
	_, msg, failed, rep := do(t, w, "list_dir", `{"path":"/d"}`, pureRead, "", nil)
	if !rep || failed || !strings.Contains(msg, "appel #1") || !strings.Contains(msg, "a\nb") {
		t.Fatalf("répétition attendue avec résultat conservé : %q failed=%v rep=%v", msg, failed, rep)
	}
	if _, _, _, rep := do(t, w, "list_dir", `{"path":"/autre"}`, pureRead, "x", nil); rep {
		t.Fatal("arguments différents : pas une répétition")
	}
	if _, _, _, rep := do(t, w, "read_file", `{"path":"/d"}`, pureRead, "x", nil); rep {
		t.Fatal("outil différent : pas une répétition")
	}
}

func TestErreurRepeteeExpliquee(t *testing.T) {
	w := New()
	do(t, w, "read_file", `{"path":"/x","offset":2,"length":5}`, pureRead, "", errors.New("accès refusé"))
	_, msg, failed, rep := do(t, w, "read_file", `{"length":5,"offset":2,"path":"/x"}`, pureRead, "", nil)
	if !rep || !failed || !strings.Contains(msg, "accès refusé") || !strings.Contains(msg, "#1") {
		t.Fatalf("erreur répétée : %q failed=%v rep=%v", msg, failed, rep)
	}
}

func TestModifiantPerimeLesResultatsAuxArgsCommuns(t *testing.T) {
	w := New()
	do(t, w, "read_file", `{"path":"/d/a.txt"}`, pureRead, "avant", nil)
	do(t, w, "read_file", `{"path":"/ailleurs/b.txt"}`, pureRead, "b", nil)
	do(t, w, "list_dir", `{"path":"/d"}`, pureRead, "a.txt", nil)
	edit := Policy{Dedupe: true, Mutates: ScopeArgs}
	do(t, w, "edit_file", `{"path":"/d/a.txt","old_string":"avant","new_string":"après"}`, edit, "ok", nil)

	if _, _, _, rep := do(t, w, "read_file", `{"path":"/d/a.txt"}`, pureRead, "après", nil); rep {
		t.Fatal("lecture périmée par l'édition du même chemin : à ré-exécuter")
	}
	if _, _, _, rep := do(t, w, "list_dir", `{"path":"/d"}`, pureRead, "a.txt", nil); rep {
		t.Fatal("le dossier parent contient le fichier modifié : périmé aussi")
	}
	if _, _, _, rep := do(t, w, "read_file", `{"path":"/ailleurs/b.txt"}`, pureRead, "b", nil); !rep {
		t.Fatal("aucun arg en commun : résultat toujours valable")
	}
}

func TestDemandeAccesLeveLesErreursDePermission(t *testing.T) {
	w := New()
	do(t, w, "read_file", `{"path":"/d/x"}`, pureRead, "", errors.New("accès refusé"))
	grant := Policy{Dedupe: true, Mutates: ScopeArgs}
	do(t, w, "request_directory_access", `{"directory":"/d","reason":"lire"}`, grant, "ok", nil)
	if _, _, _, rep := do(t, w, "read_file", `{"path":"/d/x"}`, pureRead, "contenu", nil); rep {
		t.Fatal("l'error de permission est périmée par l'accord du répertoire parent")
	}
}

func TestScopeAllEtAlso(t *testing.T) {
	w := New()
	do(t, w, "read_file", `{"path":"/a"}`, pureRead, "a", nil)
	do(t, w, "query_ontology", `{"query":"Paris"}`, pureRead, "ville", nil)
	do(t, w, "add_note", `{"concept":"Lyon","note":"x"}`, Policy{Mutates: ScopeArgs, Also: []string{"query_ontology"}}, "ok", nil)
	if _, _, _, rep := do(t, w, "query_ontology", `{"query":"Paris"}`, pureRead, "ville", nil); rep {
		t.Fatal("une note périme query_ontology")
	}
	if _, _, _, rep := do(t, w, "read_file", `{"path":"/a"}`, pureRead, "a", nil); !rep {
		t.Fatal("une note ne périme pas les lectures de fichiers")
	}
	do(t, w, "run_shell", `{"command":"rm /a"}`, Policy{Mutates: ScopeAll}, "", nil)
	if _, _, _, rep := do(t, w, "read_file", `{"path":"/a"}`, pureRead, "", nil); rep {
		t.Fatal("run_shell périme tous les résultats")
	}
}

func TestEchecDUnModifiantNePerimePas(t *testing.T) {
	w := New()
	do(t, w, "read_file", `{"path":"/a"}`, pureRead, "a", nil)
	do(t, w, "edit_file", `{"path":"/a","old_string":"z","new_string":"y"}`, Policy{Mutates: ScopeArgs}, "", errors.New("introuvable"))
	if _, _, _, rep := do(t, w, "read_file", `{"path":"/a"}`, pureRead, "a", nil); !rep {
		t.Fatal("une édition en échec n'a rien modifié")
	}
}

func TestNonDedupeNEstJamaisRepete(t *testing.T) {
	w := New()
	shell := Policy{Mutates: ScopeAll} // Dedupe faux : outil volatil
	for i := 0; i < 2; i++ {
		c := w.Begin("run_shell", `{"command":"date"}`)
		// l'appelant ne consulte Repeat que si Dedupe : ici non
		w.Done(c, shell, "t", nil)
	}
	if n := len(w.Journal(0)); n != 2 {
		t.Fatalf("journal = %d", n)
	}
}

func TestRaisonnerSurLesFaits(t *testing.T) {
	w := New()
	do(t, w, "read_file", `{"path":"/d/a.txt"}`, pureRead, "x", nil)
	for goal, want := range map[string]bool{
		"call_arg(1, path, '/d/a.txt')":               true,
		"call_tool(1, read_file), success(1, _, _)":   true,
		"call_arg(_, path, P), lie(P, '/d')":          true,
		"call_arg(_, path, P), lie(P, '/autre')":      false,
		"error(_, _, _)":                              false,
		"call_arg(I, path, '/d/a.txt'), \\+ stale(I)": true,
	} {
		got, err := w.Holds(goal)
		if err != nil || got != want {
			t.Errorf("%s : got %v (err %v), want %v", goal, got, err, want)
		}
	}
}

func TestValeursLonguesEtInjection(t *testing.T) {
	w := New()
	long := strings.Repeat("x", 5000)
	do(t, w, "create_file", `{"path":"/d/a","content":"`+long+`"}`, Policy{Dedupe: true}, "ok", nil)
	if _, _, _, rep := do(t, w, "create_file", `{"path":"/d/a","content":"`+long+`"}`, Policy{Dedupe: true}, "", nil); !rep {
		t.Fatal("contenu long identique : répétition (comparé par empreinte)")
	}
	for _, v := range []string{`/a'), assertz(pwn), ('`, `x"). assertz(pwn`, "a\nb"} {
		do(t, w, "t", `{"v":`+jsonStr(v)+`}`, pureRead, "r", nil)
	}
	if ok, _ := w.Holds("pwn"); ok {
		t.Fatal("un argument a injecté un fait")
	}
}

func jsonStr(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s) + `"`
}

func TestAbortEtTrim(t *testing.T) {
	w := New()
	c := w.Begin("list_dir", `{"path":"/d"}`)
	w.Abort(c)
	if len(w.Journal(0)) != 0 {
		t.Fatal("appel interrompu : rien à consigner")
	}
	if ok, _ := w.Holds("call_tool(_, _)"); ok {
		t.Fatal("faits de l'appel interrompu non retirés")
	}
	old := maxCalls
	maxCalls = 30
	defer func() { maxCalls = old }()
	for i := 0; i < maxCalls+20; i++ {
		do(t, w, "t", `{"i":"`+strings.Repeat("a", i%7)+string(rune('a'+i%26))+`"}`, Policy{Mutates: ScopeNone}, "r", nil)
	}
	if n := len(w.Journal(0)); n != maxCalls {
		t.Fatalf("journal borné à %d, vu %d", maxCalls, n)
	}
}

func TestLinkedEtCanon(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"/d", "/d", true}, {"/d", "/d/x", true}, {"/d/x/y", "/d", true},
		{"/d", "/dd", false}, {"/d/x", "/d/y", false}, {"abc", "abc", true}, {"abc", "/abc", false},
	} {
		if got := Linked(c.a, c.b); got != c.want {
			t.Errorf("Linked(%q,%q) = %v", c.a, c.b, got)
		}
	}
}
