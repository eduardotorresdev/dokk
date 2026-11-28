package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// C26 pelo caminho da CLI local: `dokk user reset-password` regrava o
// users.json por fora e o painel em execução passa a recusar cookie e token.
func TestCLIResetPassword(t *testing.T) {
	p := newPanel(t)
	tok := p.token("operator")
	var out, errOut bytes.Buffer
	c := &cli{stdout: &out, stderr: &errOut}
	data := filepath.Dir(p.a.path)
	if code := c.main(context.Background(), []string{"user", "reset-password", "nobody-here@x.co", "--data", data}); code != 1 {
		t.Fatalf("e-mail desconhecido = %d", code)
	}
	if code := c.main(context.Background(), []string{"user", "reset-password", "Operator@x.co", "--data", data}); code != 0 {
		t.Fatalf("reset = %d %s", code, errOut.String())
	}
	temp := strings.TrimSpace(out.String())
	if len(temp) < minPassword {
		t.Fatalf("senha temporária = %q", temp)
	}
	for _, who := range []string{"operator", tok} {
		if c := p.do(who, "GET", "/api/apps", "").Code; c != 401 {
			t.Errorf("%.8s depois do reset = %d", who, c)
		}
	}
	if w := p.do("", "POST", "/api/login", `{"email":"operator@x.co","password":"0123456789"}`); w.Code != 401 {
		t.Errorf("senha antiga depois do reset = %d", w.Code)
	}
	if w := p.do("", "POST", "/api/login", `{"email":"operator@x.co","password":"`+temp+`"}`); w.Code != 200 {
		t.Errorf("senha temporária = %d %s", w.Code, w.Body)
	}
	// Os outros usuários não são tocados.
	if c := p.do("admin", "GET", "/api/apps", "").Code; c != 200 {
		t.Errorf("admin depois do reset de outro = %d", c)
	}
}
