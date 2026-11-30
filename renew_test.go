package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"dokk/client"
)

// T5: a CLI e o `dokk mcp` usam o mesmo credentials.json e renovam ao mesmo
// tempo. Dois processos, 50 renovações cada, sem nenhum reuso de refresh (o
// que revogaria a sessão): a trava do arquivo e a releitura fazem um adotar
// o par que o outro acabou de pegar, e o 401 de um access que o outro matou
// vira releitura + nova tentativa.
func TestRenewConcurrentProcesses(t *testing.T) {
	if cfg := os.Getenv("DOKK_RENEW_CHILD"); cfg != "" {
		t.Setenv("XDG_CONFIG_HOME", cfg) // o TestMain do filho troca o dele
		renewChild(t)
		return
	}
	p := newPanel(t)
	var refreshes, rejected atomic.Int64
	outer := http.NewServeMux()
	oauthRoutes(outer, p.a, http.NotFoundHandler())
	srvMux := http.NewServeMux()
	srvMux.HandleFunc("POST /oauth/token", func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		outer.ServeHTTP(rec, r)
		if r.PostFormValue("grant_type") == "refresh_token" {
			refreshes.Add(1)
			if rec.Code != 200 {
				rejected.Add(1)
				t.Errorf("refresh recusado: %d %s", rec.Code, rec.Body)
			}
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		w.Write(rec.Body.Bytes())
	})
	srvMux.Handle("GET /.well-known/oauth-authorization-server", outer)
	srvMux.Handle("/", p.h)
	srv := httptest.NewServer(srvMux)
	t.Cleanup(srv.Close)

	pair, err := p.a.tokens.newSession(p.a.byEmail("operator@x.co"), client.ClientID, tokenScope{Read: true, Operate: true})
	if err != nil {
		t.Fatal(err)
	}
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	path, _ := client.CredentialsPath()
	err = client.Update(path, func(c *client.Credentials) {
		c.Set(srv.URL, client.ServerCred{Token: pair.Access, Refresh: pair.Refresh, Expires: time.Now().Add(time.Hour)})
	})
	if err != nil {
		t.Fatal(err)
	}
	var cmds []*exec.Cmd
	for range 2 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRenewConcurrentProcesses$")
		cmd.Env = append(os.Environ(), "DOKK_RENEW_CHILD="+cfg, "DOKK_URL="+srv.URL, "DOKK_TOKEN=")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, cmd)
	}
	for _, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("processo filho: %v", err)
		}
	}
	if rejected.Load() != 0 || refreshes.Load() < 50 {
		t.Fatalf("renovações = %d, recusadas = %d", refreshes.Load(), rejected.Load())
	}
	// A sessão continua viva, e o par gravado funciona.
	op := p.a.byEmail("operator@x.co")
	if l := p.a.tokens.sessions(&op.ID); len(l) != 1 {
		t.Fatalf("sessões = %d", len(l))
	}
	c, _ := client.LoadCredentials(path)
	if w := p.do(c.Servers[srv.URL].Token, "GET", "/api/apps", ""); w.Code != 200 {
		t.Fatalf("par final = %d", w.Code)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatalf("credentials.json = %v", st.Mode())
	}
	t.Logf("%d renovações no servidor, nenhuma recusada", refreshes.Load())
}

func renewChild(t *testing.T) {
	ctx := context.Background()
	cl, err := client.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	path, _ := client.CredentialsPath()
	url := os.Getenv("DOKK_URL")
	for i := range 50 {
		// Força uma renovação: o access gravado agora é o "vencido".
		c, err := client.LoadCredentials(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := cl.Renew(ctx, c.Servers[url].Token); err != nil {
			t.Fatalf("renovação %d: %v", i, err)
		}
		if _, err := cl.Do(ctx, http.MethodGet, "/api/apps", nil); err != nil {
			t.Fatalf("requisição %d: %v", i, err)
		}
	}
}
