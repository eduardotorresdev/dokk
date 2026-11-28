package swarm

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// fakeRunner responde pela chave "<nome> <primeiro arg>".
type fakeRunner map[string]string

func (f fakeRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	out, ok := f[name+" "+args[0]]
	if !ok {
		return "", fmt.Errorf("comando inesperado: %s %v", name, args)
	}
	return out, nil
}

// script responde pelo maior prefixo do comando ("docker service inspect")
// e grava as chamadas. Resposta com prefixo "ERR:" vira erro.
type script struct {
	mu    sync.Mutex
	rules map[string]string
	calls []string
}

func (s *script) Run(_ context.Context, name string, args ...string) (string, error) {
	cmd := strings.Join(append([]string{name}, args...), " ")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, cmd)
	best := ""
	for k := range s.rules {
		if strings.HasPrefix(cmd, k) && len(k) > len(best) {
			best = k
		}
	}
	if best == "" {
		return "", nil
	}
	out := s.rules[best]
	if e, ok := strings.CutPrefix(out, "ERR:"); ok {
		return "", fmt.Errorf("%s: exit 1: %s", cmd, e)
	}
	return out, nil
}

func (s *script) called(prefix string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}
