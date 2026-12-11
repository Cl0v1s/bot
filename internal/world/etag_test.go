package world

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readOK(t *testing.T, w *World, path, result string) (rep bool) {
	t.Helper()
	_, _, _, rep = do(t, w, "read_file", `{"path":"`+path+`"}`, pureRead, result, nil)
	return rep
}

func TestEtagFichierModifieHorsHarnais(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	f := filepath.Join(dir, "a.txt")
	os.WriteFile(f, []byte("un"), 0o644)
	w := New()
	if readOK(t, w, f, "un") {
		t.Fatal("premier appel")
	}
	if !readOK(t, w, f, "un") {
		t.Fatal("fichier inchangé : répétition attendue")
	}
	os.WriteFile(f, []byte("deux"), 0o644) // modifié hors du harnais
	if readOK(t, w, f, "deux") {
		t.Fatal("fichier modifié hors du harnais : à ré-exécuter")
	}
	if !readOK(t, w, f, "deux") {
		t.Fatal("de nouveau stable : répétition")
	}
}

func TestEtagMemeTailleMtimeRestaure(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	f := filepath.Join(dir, "a.txt")
	os.WriteFile(f, []byte("abc"), 0o644)
	fi, _ := os.Stat(f)
	w := New()
	readOK(t, w, f, "abc")
	os.WriteFile(f, []byte("xyz"), 0o644)     // même taille
	os.Chtimes(f, fi.ModTime(), fi.ModTime()) // mtime restauré (cp -p)
	if readOK(t, w, f, "xyz") {
		t.Fatal("empreinte du contenu : la réécriture doit être détectée")
	}
}

func TestEtagGrosFichierParStat(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	f := filepath.Join(dir, "gros.bin")
	os.WriteFile(f, make([]byte, hashLimit+10), 0o644)
	w := New()
	readOK(t, w, f, "g")
	if !readOK(t, w, f, "g") {
		t.Fatal("inchangé")
	}
	later := time.Now().Add(time.Hour)
	os.Chtimes(f, later, later)
	if readOK(t, w, f, "g") {
		t.Fatal("au-delà de 1 Mo : mtime modifié détecté")
	}
}

func TestEtagAbsentPuisCree(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	f := filepath.Join(dir, "plus-tard.txt")
	w := New()
	do(t, w, "read_file", `{"path":"`+f+`"}`, pureRead, "", os.ErrNotExist)
	_, _, failed, rep := do(t, w, "read_file", `{"path":"`+f+`"}`, pureRead, "", nil)
	if !rep || !failed {
		t.Fatal("fichier toujours absent : erreur répétée")
	}
	os.WriteFile(f, []byte("x"), 0o644) // créé hors du harnais
	if _, _, _, rep := do(t, w, "read_file", `{"path":"`+f+`"}`, pureRead, "x", nil); rep {
		t.Fatal("fichier créé hors du harnais : l'erreur est périmée")
	}
}

func TestEtagDossierEntreesAjoutees(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	w := New()
	do(t, w, "list_dir", `{"path":"`+dir+`"}`, pureRead, "vide", nil)
	if _, _, _, rep := do(t, w, "list_dir", `{"path":"`+dir+`"}`, pureRead, "", nil); !rep {
		t.Fatal("dossier inchangé : répétition")
	}
	os.WriteFile(filepath.Join(dir, "n.txt"), nil, 0o644)
	if _, _, _, rep := do(t, w, "list_dir", `{"path":"`+dir+`"}`, pureRead, "n.txt", nil); rep {
		t.Fatal("entrée ajoutée hors du harnais : à ré-exécuter")
	}
}

func TestEtagJournalSignaleLeChangement(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	f := filepath.Join(dir, "a.txt")
	os.WriteFile(f, []byte("un"), 0o644)
	w := New()
	readOK(t, w, f, "un")
	if j := w.Journal(0); j[0].Changed {
		t.Fatal("pas encore changé")
	}
	os.WriteFile(f, []byte("deux"), 0o644)
	if j := w.Journal(0); !j[0].Changed {
		t.Fatal("changement non signalé")
	}
	if ok, _ := w.Holds("changed(1)"); !ok {
		t.Fatal("changed/1 attendu vrai")
	}
	if !strings.HasPrefix(Etag(f), "f:") || Etag(filepath.Join(dir, "nope")) != "absent" {
		t.Fatal("format d'etag")
	}
}
