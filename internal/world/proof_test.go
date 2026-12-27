package world

import (
	"errors"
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
	do(t, w, "browser_fetch", `{"url":"https://mort.invalid/"}`, pureRead, "", errors.New("no such host"))
	got := w.Unresolved(since)
	if strings.Contains(got, "browser_fetch") {
		t.Errorf("browser_fetch peut échouer sans rappel :\n%s", got)
	}
	if !strings.Contains(got, "/c") || !strings.Contains(got, "permission refusée") {
		t.Errorf("erreur non résolue attendue :\n%s", got)
	}
	if strings.Contains(got, "disque plein") || strings.Contains(got, "/avant") {
		t.Errorf("erreur résolue ou hors tour listée :\n%s", got)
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

func TestTurnTreeEmpty(t *testing.T) {
	if got := New().TurnTree(0); got != "" {
		t.Fatalf("arbre non vide sans appel : %q", got)
	}
}

func TestTurnTree(t *testing.T) {
	w := New()
	w.Done(w.Begin("edit_file", `{"path":"/avant"}`), Policy{Dedupe: true, Mutates: ScopeArgs}, "ok", nil)
	since := w.Mark()
	do(t, w, "read_file", `{"path":"/a"}`, pureRead, "x", nil)
	do(t, w, "read_file", `{"path":"/a"}`, pureRead, "x", nil) // répétition évitée
	do(t, w, "run_shell", `{"cmd":"x"}`, Policy{}, "", errors.New("boom"))
	got := w.TurnTree(since)
	t.Log("\n" + got)
	for _, want := range []string{"read_file", "répétition de #", "✗ boom", "└─"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q absent de l'arbre :\n%s", want, got)
		}
	}
	if strings.Contains(got, "/avant") {
		t.Errorf("appel hors tour dans l'arbre :\n%s", got)
	}
}
