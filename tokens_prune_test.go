package main

import (
	"fmt"
	"testing"
)

// Token morto por um reset feito pela CLI (a chave do dono mudou por fora)
// não fica no banco: sai na listagem e na carga.
func TestDeadTokensPruned(t *testing.T) {
	p := newPanel(t)
	p.token("operator")
	p.token("viewer")
	keep := p.token("admin")
	data := p.a.dir
	// Outro processo troca a chave do operator e remove o viewer.
	cli, _ := newAuth(data)
	op := cli.byEmail("operator@x.co")
	err := cli.update(func(db *usersFile) error {
		for i := range db.Users {
			if db.Users[i].ID == op.ID {
				db.Users[i].SessionKey = randomBytes(32)
			}
		}
		db.Users = append(db.Users[:2:2], db.Users[3:]...) // tira o viewer
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	onDisk := func() string {
		return fmt.Sprint(len(p.a.tokens.list(nil)))
	}
	if n := onDisk(); n != "3" {
		t.Fatalf("antes da limpeza: %s tokens no banco", n)
	}
	if w := p.do("admin", "GET", "/api/tokens", ""); w.Code != 200 {
		t.Fatalf("lista = %d", w.Code)
	}
	if n := onDisk(); n != "1" {
		t.Errorf("depois da listagem: %s tokens no banco, quer só o do admin", n)
	}
	if c := p.do(keep, "GET", "/api/apps", "").Code; c != 200 {
		t.Errorf("token vivo depois da limpeza = %d", c)
	}
	// Na carga (o que o main faz ao subir).
	p.token("nobody")
	nobody := p.a.byEmail("nobody@x.co")
	p.a.update(func(db *usersFile) error {
		db.Users[1].SessionKey = randomBytes(32)
		return nil
	})
	if p.a.byID(nobody.ID).Email != "nobody@x.co" {
		t.Fatal("a ordem dos usuários mudou")
	}
	fresh, _ := newAuth(data)
	fresh.tokens, _ = loadTokens(data)
	fresh.pruneTokens()
	if n := onDisk(); n != "1" {
		t.Errorf("depois da carga: %s tokens no banco", n)
	}
}
