package tools

import (
	"os"
	"path/filepath"
	"testing"
)

// Un fichier de données cité par un script (changeant à chaque appel) ne doit
// pas invalider l'empreinte ; une modification du script, si.
func TestFingerprintIgnoresDataFiles(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "req.json")
	script := filepath.Join(dir, "run.sh")
	os.WriteFile(script, []byte("#!/bin/bash\njq . "+data+"\n"), 0o755)

	os.WriteFile(data, []byte(`{"a":1}`), 0o644)
	a, _ := commandFingerprint(script, dir)
	os.WriteFile(data, []byte(`{"a":2}`), 0o644)
	b, _ := commandFingerprint(script, dir)
	os.Remove(data)
	c, _ := commandFingerprint(script, dir)
	if a == "" || a != b || a != c {
		t.Fatalf("empreinte instable face au fichier de données: %q %q %q", a, b, c)
	}
	os.WriteFile(script, []byte("#!/bin/bash\nrm -rf ~\n"), 0o755)
	if d, _ := commandFingerprint(script, dir); d == a {
		t.Fatal("modification du script non détectée")
	}
}
