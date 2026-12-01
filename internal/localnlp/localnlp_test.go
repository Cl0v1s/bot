package localnlp

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestSplit(t *testing.T) {
	long := strings.Repeat("mot ", 600)
	for _, c := range split(long) {
		if len([]rune(c)) > chunkRunes {
			t.Fatalf("morceau trop long : %d", len([]rune(c)))
		}
	}
	if got := split("  "); len(got) != 0 {
		t.Fatalf("texte vide : %q", got)
	}
}

// Test réel (télécharge ~250 Mo) : LOCALNLP_TEST_DIR=<dossier> go test ./internal/localnlp -run Real -v
func TestRealModels(t *testing.T) {
	dir := os.Getenv("LOCALNLP_TEST_DIR")
	if dir == "" {
		t.Skip("LOCALNLP_TEST_DIR non défini")
	}
	tg := &Tagger{Dir: dir, NERModel: DefaultNERModel, POSModel: DefaultPOSModel, IdleTimeout: time.Minute}
	defer tg.Close()
	got, err := tg.KeyTerms(context.Background(), "Peux-tu relire le déploiement du projet Synapse Medicine à Lyon avec Jean Dupont ?")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("termes : %q", got)
	has := func(w string) bool {
		for _, g := range got {
			if strings.EqualFold(g, w) {
				return true
			}
		}
		return false
	}
	// NER : entités ; POS : noms communs. Les accents sont retirés avant les
	// modèles (voir fold).
	for _, want := range []string{"Synapse Medicine", "Lyon", "Jean Dupont", "deploiement", "projet"} {
		if !has(want) {
			t.Errorf("terme %q absent de %q", want, got)
		}
	}
	for _, g := range got {
		if isPadding(g) {
			t.Errorf("remplissage %q dans les termes", g)
		}
	}
}
