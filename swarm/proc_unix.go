//go:build !windows

package swarm

import (
	"bytes"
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

// killMarked mata, em todo o host, os processos que têm DOKK_EXEC=<id> no
// ambiente. `docker exec` não leva o cancelamento ao processo de dentro do
// container: matar o cliente deixava um exec longo rodando lá. A marca vai no
// ambiente do exec e passa aos filhos dele. Só enxerga o que o /proc deixa ler
// (o painel roda como root); onde não há /proc, não faz nada.
func killMarked(id string) int {
	want := []byte("DOKK_EXEC=" + id + "\x00")
	ents, _ := os.ReadDir("/proc")
	n := 0
	for _, e := range ents {
		pid := 0
		for _, c := range e.Name() {
			if c < '0' || c > '9' {
				pid = -1
				break
			}
			pid = pid*10 + int(c-'0')
		}
		if pid <= 1 || pid == os.Getpid() {
			continue
		}
		if env, err := os.ReadFile("/proc/" + e.Name() + "/environ"); err == nil && bytes.Contains(env, want) {
			if syscall.Kill(pid, syscall.SIGKILL) == nil {
				n++
			}
		}
	}
	return n
}
