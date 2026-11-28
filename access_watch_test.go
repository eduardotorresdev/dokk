package main

import (
	"cmp"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dokk/swarm"
)

// C24/C26 para o que já está em andamento: um exec rodando (e o stream de
// logs, que usa o mesmo watchAccess) é cortado quando quem pediu perde o
// acesso — não só conferido na largada.
func TestStreamCutWhenAccessRevoked(t *testing.T) {
	old := accessRecheck
	accessRecheck = 20 * time.Millisecond
	t.Cleanup(func() { accessRecheck = old })

	dir := t.TempDir()
	a, _ := newAuth(filepath.Join(dir, "auth.json"))
	a.tokens, _ = loadTokens(filepath.Join(dir, "tokens.json"))
	a.createSuperuser("", "admin@x.co", "0123456789")
	started := make(chan struct{}, 8)
	run := func(ctx context.Context, _ string, _ swarm.Ref, _ string, _ []string) (swarm.ExecResult, error) {
		started <- struct{}{}
		select {
		case <-ctx.Done():
			return swarm.ExecResult{}, ctx.Err()
		case <-time.After(10 * time.Second):
			return swarm.ExecResult{Output: "terminou sozinho"}, nil
		}
	}
	mux := http.NewServeMux()
	execRoutes(context.Background(), mux, a, func(w http.ResponseWriter, r *http.Request) (swarm.AppWithHistory, bool) {
		return swarm.AppWithHistory{App: swarm.App{Name: r.PathValue("name"), Env: cmp.Or(r.URL.Query().Get("env"), swarm.DefaultEnv)}}, true
	}, run)
	h := a.middleware(mux)

	// revoke roda com o exec já em andamento; o exec tem de voltar 403 logo.
	cases := map[string]func(u *user){
		"usuário removido": func(u *user) {
			a.update(func(db *usersFile) error {
				db.Users = db.Users[:1]
				return nil
			})
		},
		"acesso rebaixado para ver": func(u *user) {
			a.update(func(db *usersFile) error {
				db.Users[1].Grants = map[string]string{"web": levelView}
				return nil
			})
		},
		"app tirada do usuário": func(u *user) {
			a.update(func(db *usersFile) error {
				db.Users[1].Grants = nil
				return nil
			})
		},
		"senha trocada (sessão caiu)": func(u *user) { a.setPassword(u.ID, "another-password") },
		"2FA passou a ser exigido": func(u *user) {
			a.update(func(db *usersFile) error {
				db.Require2FA = true
				return nil
			})
		},
	}
	for name, revoke := range cases {
		t.Run(name, func(t *testing.T) {
			a.update(func(db *usersFile) error {
				db.Users, db.Require2FA = db.Users[:1], false
				return nil
			})
			u := addUser(t, a, "op@x.co", roleMember, map[string]string{"web": levelOperate})
			for _, viaToken := range []bool{false, true} {
				if viaToken && a.byID(u.ID) == nil {
					u = addUser(t, a, "op2@x.co", roleMember, map[string]string{"web": levelOperate})
				}
				u = a.byID(u.ID)
				a.update(func(db *usersFile) error {
					db.Users[1].Grants, db.Require2FA = map[string]string{"web": levelOperate}, false
					return nil
				})
				r := httptest.NewRequest("POST", "/api/apps/web/exec", strings.NewReader(`{"cmd":["sleep","600"]}`))
				if viaToken {
					_, raw, _ := a.tokens.create("t", u)
					r.Header.Set("Authorization", "Bearer "+raw)
				} else {
					r.AddCookie(&http.Cookie{Name: sessionCookie, Value: a.sign(u, time.Now().Add(time.Hour))})
				}
				w := httptest.NewRecorder()
				done := make(chan struct{})
				go func() { h.ServeHTTP(w, r); close(done) }()
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatalf("o exec não começou (token=%v): %d %s", viaToken, w.Code, w.Body)
				}
				// Com o acesso de pé, o exec segue rodando por várias reconferidas.
				select {
				case <-done:
					t.Fatalf("o exec foi cortado com o acesso de pé (token=%v): %d %s", viaToken, w.Code, w.Body)
				case <-time.After(150 * time.Millisecond):
				}
				revoke(u)
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatalf("o exec continuou depois de o acesso cair (token=%v)", viaToken)
				}
				if w.Code != http.StatusForbidden {
					t.Errorf("exec cortado (token=%v) = %d %s", viaToken, w.Code, w.Body)
				}
			}
		})
	}
}
