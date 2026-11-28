//go:build !windows

package swarm

import (
	"os"
	"os/exec"
	"syscall"
)

// ownGroup põe o comando num grupo próprio e mata o grupo inteiro quando o
// contexto acaba (docker, apt e os filhos deles).
func ownGroup(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
}

// Flock trava path entre processos até unlock (o painel e a CLI local
// usam o mesmo arquivo de trava).
func Flock(path string) (unlock func(), err error) {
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
