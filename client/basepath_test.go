package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Painel num sub-caminho (https://host/panel): as chamadas mantêm o prefixo.
func TestBasePathURLJoin(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/panel/.well-known/oauth-authorization-server" {
			w.Write([]byte(`{"authorization_endpoint":"/panel/oauth/authorize","token_endpoint":"/panel/oauth/token"}`))
			return
		}
		w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	base := NormalizeURL(srv.URL + "/panel/")
	if _, err := (&Client{URL: base}).Do(context.Background(), "GET", "/api/apps", nil); err != nil {
		t.Fatal(err)
	}
	m, err := fetchMetadata(context.Background(), srv.Client(), base)
	if err != nil {
		t.Fatal(err)
	}
	if m.TokenEndpoint != srv.URL+"/panel/oauth/token" {
		t.Errorf("token endpoint %q", m.TokenEndpoint)
	}
	if paths[0] != "/panel/api/apps" || paths[1] != "/panel/.well-known/oauth-authorization-server" {
		t.Errorf("paths %v", paths)
	}
}
