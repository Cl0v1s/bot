package world

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"syscall"
)

// hashLimit : taille jusqu'à laquelle l'etag d'un fichier inclut une
// empreinte de son contenu (au-delà : taille + mtime + inode seulement).
const hashLimit = 1 << 20

// Etag donne l'empreinte d'état d'un chemin, comparable d'un instant à
// l'autre pour détecter une modification faite hors du harnais :
//
//   - absent : "absent" (sa création change l'etag) ;
//   - dossier : mode + mtime (change quand des entrées sont ajoutées, retirées
//     ou renommées, pas quand le contenu d'un fichier du dossier change) ;
//   - fichier : taille + mtime en ns + inode + mode, et, jusqu'à 1 Mo, une
//     empreinte du contenu (détecte aussi une réécriture qui a restauré le
//     mtime, comme cp -p ou touch -r).
//
// Les erreurs autres qu'une absence (droits...) donnent "illisible:<erreur>" :
// stable tant que la situation ne change pas.
func Etag(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "absent"
		}
		return "illisible:" + err.Error()
	}
	if fi.IsDir() {
		return fmt.Sprintf("d:%o:%d", fi.Mode().Perm(), fi.ModTime().UnixNano())
	}
	var ino uint64
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		ino = st.Ino
	}
	tag := fmt.Sprintf("f:%d:%d:%d:%o", fi.Size(), fi.ModTime().UnixNano(), ino, fi.Mode().Perm())
	if fi.Size() <= hashLimit {
		if f, err := os.Open(path); err == nil {
			h := sha256.New()
			_, cerr := io.Copy(h, f)
			f.Close()
			if cerr == nil {
				tag += ":" + hex.EncodeToString(h.Sum(nil)[:8])
			}
		}
	}
	return tag
}
