//go:build linux || darwin

package v6

import (
	"os"
	"path/filepath"
	"syscall"
)

// LockState блокирует каталог, а не заменяемый inode удостоверения.
func LockState(dir string) (func(), error) {
	f, e := os.OpenFile(filepath.Join(dir, ".client.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	if e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		f.Close()
		return nil, e
	}
	return func() { f.Close() }, nil
}
