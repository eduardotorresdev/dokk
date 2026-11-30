//go:build unix

package store

import (
	"os"
	"syscall"
)

// lockWrite trava o arquivo de trava até unlock. O flock espera no kernel e
// acorda na hora; o busy_timeout do SQLite só tenta de novo em intervalos
// crescentes, e com vários processos escrevendo um deles pode não ter vez.
func lockWrite(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}
