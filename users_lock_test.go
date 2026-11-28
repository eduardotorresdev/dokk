package main

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

// O painel e a CLI local (`dokk user …`) gravam o users.json cada um com a
// sua cópia em memória: com a trava de arquivo, nenhuma gravação se perde.
func TestUsersFileLockNoLostWrite(t *testing.T) {
	dir := t.TempDir()
	panel, _ := newAuth(filepath.Join(dir, "auth.json"))
	if _, err := panel.createSuperuser("", "admin@x.co", "0123456789"); err != nil {
		t.Fatal(err)
	}
	const writers, each = 4, 15
	var wg sync.WaitGroup
	for w := range writers {
		// Cada escritor é um processo à parte do ponto de vista do arquivo.
		a, err := newAuth(filepath.Join(dir, "auth.json"))
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				u := user{ID: fmt.Sprintf("w%d-%d", w, i), Email: fmt.Sprintf("w%d-%d@x.co", w, i), Role: roleMember}
				if err := a.update(func(db *usersFile) error { db.Users = append(db.Users, u); return nil }); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if n := len(panel.snapshot().Users); n != 1+writers*each {
		t.Errorf("%d usuários no arquivo, quer %d: alguma gravação se perdeu", n, 1+writers*each)
	}
}
