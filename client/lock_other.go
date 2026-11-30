//go:build !unix

package client

import (
	"errors"
	"os"
	"path/filepath"
	"time"
)

// lockFile trava criando path com O_EXCL (sem flock fora do Unix). Uma trava
// mais velha que lockStale é de um processo que morreu segurando: é tomada.
const lockStale = 30 * time.Second

func lockFile(path string) (unlock func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	for deadline := time.Now().Add(2 * lockStale); ; {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			f.Close()
			return func() { os.Remove(path) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if st, err := os.Stat(path); err == nil && time.Since(st.ModTime()) > lockStale {
			os.Remove(path)
			continue
		}
		if time.Now().After(deadline) {
			return nil, errors.New("credentials.json travado por outro processo dokk")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
