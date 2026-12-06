package logic

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// guardUnder n'autorise que les chemins sous root.
func guardUnder(root string) FSGuard {
	return func(p string) (string, error) {
		abs := filepath.Clean(p)
		if abs != root && !strings.HasPrefix(abs, root+string(filepath.Separator)) {
			return "", fmt.Errorf("directory %q is not among the authorized directories", abs)
		}
		return abs, nil
	}
}

func TestNativeProvidersDrivenByProlog(t *testing.T) {
	root := t.TempDir()
	docs := filepath.Join(root, "Documents") // casse préservée
	os.MkdirAll(filepath.Join(docs, "sub"), 0o755)
	os.WriteFile(filepath.Join(docs, "b.txt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(docs, "a.txt"), []byte("x"), 0o644)

	e, err := New(WithFSGuard(guardUnder(root)))
	if err != nil {
		t.Fatal(err)
	}
	// Règle en Prolog : lister exige un dossier existant, lisible, accordé.
	for _, st := range []string{"exists", "is_dir", "readable"} {
		if _, err := e.AddRule("requires", "lister_documents", "file:"+docs, st, false); err != nil {
			t.Fatal(err)
		}
	}
	e.AddRule("causes", "lister_documents", "file:"+docs, "listed", false)

	// Prolog mesure lui-même : aucun fait enregistré, pourtant POSSIBLE.
	r := e.Check("lister_documents")
	if !r.Possible {
		t.Fatalf("devrait être possible: %+v", r)
	}
	for _, c := range r.Requires {
		if c.Value != True {
			t.Errorf("%v devrait être mesuré true", c)
		}
	}

	// Listing : trié, répertoires suffixés.
	p := e.Probe("file:"+docs, "listed")
	if p.Value != True || strings.Join(p.Entries, ",") != "a.txt,b.txt,sub/" {
		t.Fatalf("listing: %+v", p)
	}

	// Le disque change : la valeur suit (pas de fait périmé).
	os.RemoveAll(docs)
	if r = e.Check("lister_documents"); r.Possible {
		t.Fatalf("dossier supprimé mais encore possible: %+v", r)
	}
	if v := e.Probe("file:"+docs, "exists").Value; v != False {
		t.Errorf("exists = %s", v)
	}
	// Plan : exists est faux et aucune action ne le cause → blocked.
	if len(r.Plan) == 0 || r.Plan[0].Kind != "blocked" {
		t.Errorf("plan = %+v", r.Plan)
	}
}

func TestMeasureWinsOverHandRecordedFact(t *testing.T) {
	root := t.TempDir()
	e, _ := New() // pas de garde : accès direct
	if v := e.Probe("file:"+root, "exists").Value; v != True {
		t.Fatalf("sans garde: %s", v)
	}
	// Un fait mesuré écrase un fait enregistré à la main.
	e.SetStatus("file:"+root, "exists", False)
	if v := e.Probe("file:"+root, "exists").Value; v != True {
		t.Errorf("fait à la main non écrasé par la mesure: %s", v)
	}
	// Atome simple : jamais mesuré sur le disque, même avec un état « exists ».
	e.SetStatus("porte", "exists", True)
	if v := e.Probe("porte", "exists").Value; v != True {
		t.Errorf("atome simple: %s", v)
	}
	// Un nom qui ressemble à un chemin est refusé (il faut file:).
	if err := e.SetStatus(root, "exists", True); err == nil || !strings.Contains(err.Error(), `file:`) {
		t.Errorf("chemin nu accepté: %v", err)
	}
	if _, err := e.AddRule("requires", "a", "relatif/dir", "x", false); err != nil {
		t.Errorf("nom simple refusé: %v", err)
	}
	if _, err := e.AddRule("requires", "a", "file:relatif/dir", "exists", false); err == nil {
		t.Error("file: relatif accepté")
	}
	// État inconnu de l'extension sur un noeud file : fait enregistré.
	e.SetStatus("file:"+root, "tagged", True)
	if v := e.Probe("file:"+root, "tagged").Value; v != True {
		t.Errorf("état non géré: %s", v)
	}
	// Tests d'accès OS.
	if v := e.Probe("file:"+root, "writable").Value; v != True {
		t.Errorf("writable = %s", v)
	}
	if v := e.Probe("file:"+filepath.Join(root, "absent"), "readable").Value; v != False {
		t.Errorf("readable absent = %s", v)
	}
}

// Le mécanisme de garde reste disponible (non branché) : refusé → unknown, et
// un fait enregistré ne le contourne pas.
func TestOptionalGuardStillWorks(t *testing.T) {
	root := t.TempDir()
	e, _ := New(WithFSGuard(guardUnder(root)))
	p := e.Probe("file:/etc", "exists")
	if p.Value != Unknown || !strings.Contains(p.Note, "not among the authorized") {
		t.Fatalf("hors garde: %+v", p)
	}
	e.SetStatus("file:/etc", "exists", True)
	if v := e.Probe("file:/etc", "exists").Value; v != Unknown {
		t.Errorf("fait à la main survit au refus: %s", v)
	}
	if v := e.Probe("file:/etc", "listed"); v.Value != Unknown || len(v.Entries) != 0 {
		t.Errorf("listing hors garde: %+v", v)
	}
}

func TestObserverReportsPrologChanges(t *testing.T) {
	root := t.TempDir()
	e, _ := New()
	e.AddRule("requires", "ancienne", "x", "y", false) // avant l'observation
	var got [][]string
	e.SetObserver(func(l []string) { got = append(got, l) })

	e.AddRule("requires", "lister", "file:"+root, "is_dir", false)
	e.AddRule("requires", "lister", "file:"+root, "is_dir", false) // doublon : rien
	e.SetStatus("porte", "ouverte", True)
	e.SetStatus("porte", "ouverte", False) // remplace
	e.Check("lister")                      // le provider écrit status(file(root), is_dir)

	want := [][]string{
		{"+ requires('lister', status(file('" + root + "'), 'is_dir'))."},
		{"+ status('porte', 'ouverte')."},
		{"- status('porte', 'ouverte').", "+ not_status('porte', 'ouverte')."},
		{"+ status(file('" + root + "'), 'is_dir')."},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	e.SetObserver(nil)
	e.SetStatus("porte", "ouverte", True) // plus d'observateur : pas de panique
}

func TestRevealGate(t *testing.T) {
	root := t.TempDir()
	e, _ := New()
	dir := "file:" + root

	g, err := e.CanReveal(dir, "listed")
	if err != nil || g.Allowed || !g.Gated || len(g.Causers) != 0 {
		t.Fatalf("sans action: %+v %v", g, err)
	}
	// Un état non divulgant n'est pas soumis au filtre.
	if g, _ = e.CanReveal(dir, "exists"); !g.Allowed || g.Gated {
		t.Errorf("exists filtré: %+v", g)
	}
	// Un atome simple n'est pas concerné.
	if g, _ = e.CanReveal("porte", "listed"); !g.Allowed {
		t.Errorf("atome filtré: %+v", g)
	}

	e.AddRule("requires", "lister", dir, "readable", false)
	e.AddRule("requires", "lister", "file:"+filepath.Join(root, "absent"), "exists", false)
	e.AddRule("causes", "lister", dir, "listed", false)
	g, _ = e.CanReveal(dir, "listed")
	if g.Allowed || len(g.Blocked) != 1 || g.Blocked[0].Action != "lister" {
		t.Fatalf("action bloquée: %+v", g)
	}

	// Une deuxième action possible débloque.
	e.AddRule("requires", "lister_v2", dir, "is_dir", false)
	e.AddRule("causes", "lister_v2", dir, "listed", false)
	if g, _ = e.CanReveal(dir, "listed"); !g.Allowed || !g.Gated {
		t.Fatalf("action possible: %+v", g)
	}
	// Un effet nié ne compte pas comme cause de « listed ».
	e2, _ := New()
	e2.AddRule("causes", "cacher", dir, "listed", true)
	if g, _ = e2.CanReveal(dir, "listed"); g.Allowed || len(g.Causers) != 0 {
		t.Errorf("effet nié pris pour une cause: %+v", g)
	}
}

// Le verdict est celui de Prolog (may_reveal/2 + can_do/1), pas du Go.
func TestMayRevealIsProlog(t *testing.T) {
	root := t.TempDir()
	e, _ := New()
	dir := "file:" + root
	ask := func(q string, args ...any) bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.qs(q, args...).Err() == nil
	}
	q := `may_reveal(file(?), listed).`
	if ask(q, root) {
		t.Fatal("may_reveal sans action déclarée")
	}
	e.AddRule("requires", "lister", dir, "is_dir", false)
	e.AddRule("causes", "lister", dir, "listed", false)
	if !ask(q, root) {
		t.Fatal("may_reveal refusé alors que can_do(lister)")
	}
	if !ask(`can_do(lister).`) {
		t.Fatal("can_do(lister) devrait réussir")
	}
	// Prérequis qui casse : le même prédicat refuse.
	e.AddRule("requires", "lister", "file:"+filepath.Join(root, "absent"), "exists", false)
	if ask(q, root) {
		t.Fatal("may_reveal autorisé avec un prérequis faux")
	}
	// Sans reveal_gate (atome simple, état non divulgant) : toujours permis.
	e.mu.Lock()
	ok := e.qs(`may_reveal(porte, listed).`).Err() == nil && e.qs(`may_reveal(file(?), exists).`, root).Err() == nil
	e.mu.Unlock()
	if !ok {
		t.Error("fait non soumis au filtre refusé")
	}
}

// Régression : un chargement de texte Prolog (une extension) laisse les
// prédicats dynamiques (assertz encore possible) et AJOUTE ses clauses au lieu
// de remplacer celles des extensions déjà chargées.
func TestAdditiveExtensions(t *testing.T) {
	root := t.TempDir()
	e, err := New()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.load("requires('a', status('x', 'y')).\nprovider(url(_), _, unknown).\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.AddRule("requires", "b", "x", "y", false); err != nil {
		t.Fatalf("requires après chargement: %v", err)
	}
	if !e.Check("a").Known || !e.Check("b").Known {
		t.Fatal("clauses chargées ou ajoutées perdues")
	}
	// Le provider d'une autre extension s'ajoute à celui des fichiers.
	if v := e.Probe("file:"+root, "exists").Value; v != True {
		t.Errorf("le provider fichiers a été écrasé par une autre extension: %s", v)
	}
}

// Afficher les effets d'une action ne doit rien mesurer sur le disque.
func TestCheckDoesNotMeasureCauses(t *testing.T) {
	root := t.TempDir()
	e, _ := New()
	e.AddRule("requires", "lister", "file:"+root, "is_dir", false)
	e.AddRule("causes", "lister", "file:"+root, "listed", false)
	var seen []string
	e.SetObserver(func(l []string) { seen = append(seen, l...) })
	e.Check("lister")
	for _, l := range seen {
		if strings.Contains(l, "listed") {
			t.Fatalf("les effets ont été mesurés (listing lu) : %v", seen)
		}
	}
	if len(seen) != 1 || !strings.Contains(seen[0], "is_dir") {
		t.Errorf("attendu seulement la mesure de is_dir: %v", seen)
	}
}

func TestReadFileMeasure(t *testing.T) {
	root := t.TempDir()
	txt := filepath.Join(root, "note.txt")
	os.WriteFile(txt, []byte("bonjour é\nligne 2\n"), 0o644)
	bin := filepath.Join(root, "x.bin")
	os.WriteFile(bin, []byte{0x89, 'P', 'N', 'G', 0, 1, 2}, 0o644)
	big := filepath.Join(root, "big.txt")
	os.WriteFile(big, []byte(strings.Repeat("é", maxRead)), 0o644) // 2 octets par caractère
	e, _ := New()

	p := e.Probe("file:"+txt, "read")
	if p.Value != True || p.Content != "bonjour é\nligne 2\n" || !strings.Contains(p.ContentNote, "bytes") {
		t.Fatalf("texte: %+v", p)
	}
	if v := e.Probe("file:"+txt, "is_file").Value; v != True {
		t.Errorf("is_file = %s", v)
	}
	if v := e.Probe("file:"+root, "is_file").Value; v != False {
		t.Errorf("is_file sur un dossier = %s", v)
	}

	// Binaire : lu (true) mais contenu jamais montré.
	p = e.Probe("file:"+bin, "read")
	if p.Value != True || p.Content != "" || !strings.Contains(p.ContentNote, "binary") {
		t.Fatalf("binaire: %+v", p)
	}

	// Gros fichier : tronqué à maxRead octets, sans casser un caractère UTF-8.
	p = e.Probe("file:"+big, "read")
	if p.Value != True || !strings.Contains(p.ContentNote, "truncated") || len(p.Content) > maxRead || !utf8.ValidString(p.Content) {
		t.Fatalf("tronqué: value=%s note=%q len=%d valid=%v", p.Value, p.ContentNote, len(p.Content), utf8.ValidString(p.Content))
	}

	// Dossier et absent : false, rien à montrer.
	if p = e.Probe("file:"+root, "read"); p.Value != False || p.Content != "" || p.Note == "" {
		t.Errorf("dossier: %+v", p)
	}
	if p = e.Probe("file:"+filepath.Join(root, "absent"), "read"); p.Value != False {
		t.Errorf("absent: %+v", p)
	}

	// Le contenu ne passe jamais par Prolog : seul « status(..., read) » y est écrit.
	e.mu.Lock()
	defer e.mu.Unlock()
	for l := range e.snapshot() {
		if strings.Contains(l, "bonjour") {
			t.Fatalf("contenu du fichier dans la base Prolog: %s", l)
		}
	}
}

func TestReadIsGated(t *testing.T) {
	root := t.TempDir()
	f := "file:" + filepath.Join(root, "a.txt")
	os.WriteFile(filepath.Join(root, "a.txt"), []byte("x"), 0o644)
	e, _ := New()
	if g, _ := e.CanReveal(f, "read"); g.Allowed || !g.Gated {
		t.Fatalf("lecture sans action: %+v", g)
	}
	e.AddRule("requires", "lire", f, "is_file", false)
	e.AddRule("requires", "lire", f, "readable", false)
	e.AddRule("causes", "lire", f, "read", false)
	if g, _ := e.CanReveal(f, "read"); !g.Allowed {
		t.Fatalf("lecture avec action possible: %+v", g)
	}
}

func TestLLMProviderFallback(t *testing.T) {
	root := t.TempDir()
	var asked []string
	e, err := New(WithAsker(func(ent, st string) (Value, string) {
		asked = append(asked, ent+"/"+st)
		if ent == "repo" && st == "propre" {
			return True, "git status vide"
		}
		return Unknown, "je ne sais pas"
	}))
	if err != nil {
		t.Fatal(err)
	}
	e.AddRule("requires", "deployer", "repo", "propre", false)
	e.AddRule("requires", "deployer", "reseau", "joignable", false)

	r := e.Check("deployer")
	if r.Possible || len(asked) != 2 {
		t.Fatalf("1er passage: possible=%v asked=%v", r.Possible, asked)
	}
	// repo/propre est maintenant connu (écrit dans status/2) : plus demandé ;
	// reseau/joignable reste inconnu : redemandé.
	asked = nil
	e.Check("deployer")
	if len(asked) != 1 || asked[0] != "reseau/joignable" {
		t.Fatalf("2e passage: asked=%v", asked)
	}
	if v := e.Probe("repo", "propre").Value; v != True {
		t.Errorf("réponse du LLM non écrite dans status/2: %s", v)
	}

	// Les états du disque ne passent JAMAIS par le LLM.
	asked = nil
	if v := e.Probe("file:"+root, "exists").Value; v != True || len(asked) != 0 {
		t.Errorf("fs: %s asked=%v", v, asked)
	}
	// Une entité file avec un état que le disque ne mesure pas : repli LLM,
	// avec l'entité sous forme canonique.
	e.Probe("file:"+root, "versionne")
	if len(asked) != 1 || asked[0] != "file:"+root+"/versionne" {
		t.Errorf("repli pour un état non mesuré: %v", asked)
	}

	// can_do (Prolog) : faux tant que reseau est inconnu, vrai une fois établi.
	if e.CanDo("deployer") {
		t.Error("CanDo avec un prérequis inconnu")
	}
	e.SetStatus("reseau", "joignable", True)
	if !e.CanDo("deployer") {
		t.Error("CanDo refusé alors que tout est vrai")
	}

	// ClearRules : les règles partent, les faits restent.
	e.ClearRules()
	if e.Check("deployer").Known {
		t.Error("règles non effacées")
	}
	if v := e.Probe("reseau", "joignable").Value; v != True {
		t.Errorf("fait perdu par ClearRules: %s", v)
	}

	// Sans demandeur : inconnu, sans erreur.
	e2, _ := New()
	if v := e2.Probe("x", "y").Value; v != Unknown {
		t.Errorf("sans demandeur: %s", v)
	}
}
