package world

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestUnresolved(t *testing.T) {
	w := New()
	mut := Policy{Dedupe: true, Mutates: ScopeArgs}
	do(t, w, "create_file", `{"path":"/avant"}`, mut, "", errors.New("ancien échec")) // hors tour
	since := w.Mark()
	if w.Unresolved(since) != "" {
		t.Fatal("aucun appel dans le tour : rien à signaler")
	}
	do(t, w, "read_file", `{"path":"/a"}`, pureRead, "x", nil)
	do(t, w, "create_file", `{"path":"/c"}`, mut, "", errors.New("permission refusée"))
	// run_shell n'est pas dédoublonné : l'appel est vraiment refait.
	w.Done(w.Begin("run_shell", `{"cmd":"x"}`), Policy{}, "", errors.New("disque plein"))
	w.Done(w.Begin("run_shell", `{"cmd":"x"}`), Policy{}, "ok", nil) // résolu
	got := w.Unresolved(since)
	if !strings.Contains(got, "/c") || !strings.Contains(got, "permission refusée") {
		t.Errorf("erreur non résolue attendue :\n%s", got)
	}
	if strings.Contains(got, "disque plein") || strings.Contains(got, "/avant") {
		t.Errorf("erreur résolue ou hors tour listée :\n%s", got)
	}
}

func TestUnprovenClaims(t *testing.T) {
	dir := t.TempDir()
	a, b := dir+"/a.md", dir+"/b.md"
	if err := os.WriteFile(a, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := New()
	since := w.Mark()
	mut := Policy{Dedupe: true, Mutates: ScopeArgs}
	w.Done(w.Begin("edit_file", `{"path":"`+a+`"}`), mut, "ok", nil)

	if got := w.Unproven(since, []Claim{{"file_modified", a}}); got != "" {
		t.Errorf("claim établie refusée : %s", got)
	}
	if got := w.Unproven(since, []Claim{{"file_modified", b}}); !strings.Contains(got, "b.md") {
		t.Errorf("claim sur un autre fichier acceptée : %q", got)
	}
	if got := w.Unproven(since, []Claim{{"file_created", a}}); got == "" {
		t.Error("file_created exige un appel create_file")
	}
	if got := w.Unproven(since, []Claim{{"bogus", a}}); !strings.Contains(got, "unknown claim kind") {
		t.Errorf("kind inconnu : %q", got)
	}
	os.Remove(a)
	if got := w.Unproven(since, []Claim{{"file_modified", a}}); got == "" {
		t.Error("fichier disparu : claim non prouvée attendue")
	}
	// Un appel shell réussi rend les claims non vérifiables : tolérées.
	w.Done(w.Begin("run_shell", `{"cmd":"touch x"}`), Policy{Also: []string{"search_files"}}, "ok", nil)
	if got := w.Unproven(since, []Claim{{"file_modified", b}}); got != "" {
		t.Errorf("claim non vérifiable tolérée attendue : %q", got)
	}
}

func TestResolvedByEquivalentCall(t *testing.T) {
	w := New()
	since := w.Mark()
	mut := Policy{Dedupe: true, Mutates: ScopeArgs}
	w.Done(w.Begin("create_file", `{"path":"/z/f.md"}`), mut, "", errors.New("dossier absent"))
	if w.Unresolved(since) == "" {
		t.Fatal("erreur attendue non résolue")
	}
	w.Done(w.Begin("edit_file", `{"path":"/z/f.md"}`), mut, "ok", nil)
	if got := w.Unresolved(since); got != "" {
		t.Errorf("résolue par un appel à effet sur le même chemin : %q", got)
	}
}

func TestTurnLog(t *testing.T) {
	w := New()
	w.Done(w.Begin("edit_file", `{"path":"/avant"}`), Policy{Dedupe: true, Mutates: ScopeArgs}, "ok", nil)
	since := w.Mark()
	w.Done(w.Begin("read_file", `{"path":"/a"}`), pureRead, "x", nil)
	w.Done(w.Begin("run_shell", `{"cmd":"x"}`), Policy{}, "", errors.New("boom"))
	got := w.TurnLog(since)
	if !strings.Contains(got, "read_file") || !strings.Contains(got, "ERROR: boom") || strings.Contains(got, "/avant") {
		t.Errorf("journal du tour : %s", got)
	}
}
