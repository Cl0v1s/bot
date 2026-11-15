package tools

import (
	"fmt"
	"io"
	"os"
	"syscall"
)

// openRegularFile ouvre path en lecture en garantissant que c'est un fichier
// régulier. Sans ça, un FIFO (mkfifo dans un dossier accordé) bloquait
// l'open(2) pour toujours — insensible à ctx, donc au Ctrl+C — et figeait tout
// l'agent. O_NONBLOCK rend l'ouverture immédiate (sans effet sur un fichier
// régulier), puis fstat sur le descripteur ouvert tranche sans fenêtre de
// substitution ; O_NOFOLLOW refuse un lien symbolique posé à la dernière
// minute (les chemins reçus ici sont déjà canoniques).
func openRegularFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%q n'est pas un fichier régulier (FIFO, périphérique, socket...)", path)
	}
	return f, nil
}

// readRegularFile lit un fichier régulier, au plus max octets (max<=0 : sans
// borne).
func readRegularFile(path string, max int64) ([]byte, error) {
	f, err := openRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var r io.Reader = f
	if max > 0 {
		r = io.LimitReader(f, max+1)
	}
	return io.ReadAll(r)
}
