package intent

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeEmb : sac de mots hashé en 64 dimensions ; compte les textes embarqués.
type fakeEmb struct{ n *atomic.Int32 }

func (f fakeEmb) EmbedTransient(_ context.Context, in []string) ([][]float32, error) {
	if f.n != nil {
		f.n.Add(int32(len(in)))
	}
	out := make([][]float32, len(in))
	for i, s := range in {
		v := make([]float32, 64)
		for _, w := range strings.Fields(strings.ToLower(s)) {
			h := fnv.New32a()
			h.Write([]byte(strings.Trim(w, ".,!?")))
			v[h.Sum32()%64]++
		}
		out[i] = v
	}
	return out, nil
}

func TestSentences(t *testing.T) {
	got := Sentences("Je vais mettre à jour scenario.md. Veux-tu que je le fasse ?\n```go\nx := 1.\n```\n- Voici le résultat final !\nok")
	want := []string{"Je vais mettre à jour scenario.md.", "Voici le résultat final !"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q, want %q", got, want)
	}
	long := strings.Repeat("Une phrase de test assez longue. ", 40)
	if n := len(Sentences(long)); n != maxSentences {
		t.Fatalf("attendu %d phrases, obtenu %d", maxSentences, n)
	}
}

func fakeGen(calls *atomic.Int32) Generator {
	return func(_ context.Context, _, user string, _ json.RawMessage) (string, error) {
		calls.Add(1)
		var ann, oth []string
		if strings.Contains(user, "edit_file") {
			for _, s := range []string{"je vais modifier le fichier maintenant", "je vais éditer le fichier tout de suite", "je vais corriger le fichier ensuite", "je vais changer le fichier dans un instant", "je vais mettre à jour le fichier bientôt"} {
				ann = append(ann, s)
			}
		} else {
			for _, s := range []string{"je vais lire le dossier maintenant", "je vais lister le dossier tout de suite", "je vais ouvrir le dossier ensuite", "je vais regarder le dossier dans un instant", "je vais parcourir le dossier bientôt"} {
				ann = append(ann, s)
			}
		}
		oth = []string{"le fichier a déjà été modifié avec succès", "voici le résultat de la commande terminée", "je ne peux pas accéder à cela sans autorisation", "si tu veux je peux le faire plus tard", "il y a trois éléments dans cette liste"}
		b, _ := json.Marshal(map[string][]string{"announce": ann, "other": oth})
		return string(b), nil
	}
}

func TestOnboardAndAnnounces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ex.json")
	d := &Detector{Emb: fakeEmb{}, Path: path, Language: "French"}
	tools := map[string]string{"edit_file": "Modifie un fichier", "list_dir": "Liste un dossier"}

	if _, err := d.Announces(context.Background(), "Je vais modifier le fichier maintenant.", tools); err != ErrNotReady {
		t.Fatalf("avant onboarding : ErrNotReady attendu, obtenu %v", err)
	}
	var calls atomic.Int32
	n, err := d.Onboard(context.Background(), fakeGen(&calls), tools)
	if err != nil || n != 2 {
		t.Fatalf("Onboard: n=%d err=%v", n, err)
	}
	// Idempotent : rien à regénérer.
	if n, _ := d.Onboard(context.Background(), fakeGen(&calls), tools); n != 0 || calls.Load() != 2 {
		t.Fatalf("outils à jour regénérés : n=%d calls=%d", n, calls.Load())
	}
	// Description changée : seul cet outil est regénéré. Un autre Detector relit le fichier.
	d2 := &Detector{Emb: fakeEmb{}, Path: path, Language: "French"}
	tools["list_dir"] = "Liste le contenu d'un répertoire"
	if n, _ := d2.Onboard(context.Background(), fakeGen(&calls), tools); n != 1 {
		t.Fatalf("seul list_dir devait être regénéré, n=%d", n)
	}

	got, err := d2.Announces(context.Background(), "Je vais modifier le fichier maintenant. Le fichier a déjà été modifié avec succès.", tools)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Tool != "edit_file" {
		t.Fatalf("attendu une annonce edit_file, obtenu %+v", got)
	}
}

func TestOnboardSkipsBadGeneration(t *testing.T) {
	d := &Detector{Emb: fakeEmb{}, Path: filepath.Join(t.TempDir(), "ex.json")}
	bad := func(context.Context, string, string, json.RawMessage) (string, error) {
		return `{"announce":["x"],"other":[]}`, nil
	}
	n, err := d.Onboard(context.Background(), bad, map[string]string{"edit_file": "x"})
	if n != 0 || err == nil {
		t.Fatalf("génération invalide : n=%d err=%v", n, err)
	}
}

// Les vecteurs des exemples sont calculés à l'onboarding et relus du disque :
// une vérification n'embarque que les phrases de la réponse.
func TestVectorsPrecomputedAtOnboarding(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ex.json")
	var emb atomic.Int32
	d := &Detector{Emb: fakeEmb{&emb}, Path: path, Model: "m1"}
	tools := map[string]string{"edit_file": "Modifie un fichier"}
	var calls atomic.Int32
	if _, err := d.Onboard(context.Background(), fakeGen(&calls), tools); err != nil {
		t.Fatal(err)
	}
	if emb.Load() != 10 {
		t.Fatalf("10 exemples attendus à l'onboarding, %d embarqués", emb.Load())
	}

	// Nouveau processus : relit les vecteurs, n'embarque que la réponse.
	emb.Store(0)
	d2 := &Detector{Emb: fakeEmb{&emb}, Path: path, Model: "m1"}
	if got := d2.Pending(tools); len(got) != 0 {
		t.Fatalf("rien à faire attendu, obtenu %v", got)
	}
	if _, err := d2.Announces(context.Background(), "Je vais modifier le fichier maintenant.", tools); err != nil {
		t.Fatal(err)
	}
	if emb.Load() != 1 {
		t.Fatalf("1 phrase attendue à la vérification, %d embarquées", emb.Load())
	}

	// Modèle d'embeddings changé : vecteurs recalculés, sans nouvelle génération.
	d3 := &Detector{Emb: fakeEmb{&emb}, Path: path, Model: "m2"}
	if got := d3.Pending(tools); len(got) != 1 {
		t.Fatalf("outil à ré-embarquer attendu, obtenu %v", got)
	}
	before := calls.Load()
	if _, err := d3.Onboard(context.Background(), fakeGen(&calls), tools); err != nil || calls.Load() != before {
		t.Fatalf("ré-embarquement sans appel LLM attendu (calls %d→%d, err %v)", before, calls.Load(), err)
	}
}

// Une phrase loin de tout n'annonce rien, même si elle penche (un peu) vers
// une classe « annonce ».
func TestAnnouncesNeedsMinimumSimilarity(t *testing.T) {
	d := &Detector{vecs: map[string][][]float32{"run_claude": {{1, 0, 0}}}, otherVecs: [][]float32{{0, 1, 0}}}
	tools := map[string]string{"run_claude": "x"}
	if tool, _ := d.classify([]float32{0.4, 0.1, 0.9}, tools); tool != "" {
		t.Fatalf("phrase hors sujet signalée : %s", tool)
	}
	if tool, _ := d.classify([]float32{0.9, 0.1, 0.4}, tools); tool != "run_claude" {
		t.Fatalf("annonce proche non signalée : %q", tool)
	}
}

func TestSentencesSkipsFragments(t *testing.T) {
	got := Sentences("## Cas particuliers\n- **Barre de défilement** pour *scrollbar*\n│ text caret │ curseur texte │\n| a | b longue cellule |\n- Je relance les tests maintenant.\nJe corrige ensuite le fichier")
	want := "Je relance les tests maintenant.|Je corrige ensuite le fichier"
	if strings.Join(got, "|") != want {
		t.Fatalf("got %q", got)
	}
}
