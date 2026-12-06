//go:build unix

package logic

import "syscall"

// accessOK : test d'accès OS (access(2)) — mode 4 = lecture, 2 = écriture.
func accessOK(path string, mode uint32) bool {
	return syscall.Access(path, mode) == nil
}
