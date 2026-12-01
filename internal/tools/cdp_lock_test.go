package tools

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestClearStaleChromeLock(t *testing.T) {
	dir := t.TempDir()
	lock := filepath.Join(dir, "SingletonLock")
	host, _ := os.Hostname()

	// PID inexistant : verrou périmé, supprimé.
	if err := os.Symlink(host+"-999999999", lock); err != nil {
		t.Fatal(err)
	}
	clearStaleChromeLock(dir)
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Fatal("verrou périmé non supprimé")
	}

	// Processus vivant mais pas Chrome (ce test) : supprimé aussi.
	os.Symlink(host+"-"+strconv.Itoa(os.Getpid()), lock)
	clearStaleChromeLock(dir)
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Fatal("verrou d'un PID réutilisé non supprimé")
	}
}
