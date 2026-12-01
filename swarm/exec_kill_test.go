//go:build linux

package swarm

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// docker exec cancelado não leva o cancelamento ao processo de dentro do
// container: o painel o mata pela marca DOKK_EXEC=<id> do ambiente dele (e dos
// filhos). Só o processo marcado morre.
func TestKillMarkedKillsOnlyTheMarkedProcess(t *testing.T) {
	start := func(env ...string) *exec.Cmd {
		c := exec.Command("sh", "-c", "sleep 60 & wait")
		c.Env = append(os.Environ(), env...)
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Process.Kill(); c.Wait() })
		return c
	}
	marked, other := start("DOKK_EXEC=abc123"), start("DOKK_EXEC=abc1234")
	time.Sleep(200 * time.Millisecond) // o sh sobe o sleep filho
	done := make(chan error, 1)
	go func() { done <- marked.Wait() }()
	if n := killMarked("abc123"); n < 2 { // o sh e o sleep
		t.Fatalf("matou %d processos, quer o sh e o sleep", n)
	}
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("o processo marcado continuou vivo")
	}
	if err := syscall.Kill(other.Process.Pid, 0); err != nil {
		t.Fatalf("o processo de outra marca morreu: %v", err)
	}
}
