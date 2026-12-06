//go:build !unix

package logic

import "os"

// accessOK : repli sans access(2) — lecture : ouverture ; écriture : bit
// d'écriture du mode (approximatif).
func accessOK(path string, mode uint32) bool {
	fi, err := os.Stat(path)
	if err != nil {
		return false
	}
	if mode == 4 {
		f, err := os.Open(path)
		if err != nil {
			return false
		}
		f.Close()
		return true
	}
	return fi.Mode().Perm()&0o200 != 0
}
