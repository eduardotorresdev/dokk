package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func setBasePath(t *testing.T, b string) {
	t.Helper()
	old := basePath
	basePath = b
	t.Cleanup(func() { basePath = old })
}

func TestNormalizeBasePath(t *testing.T) {
	ok := map[string]string{"": "", "/": "", "panel": "/panel", "/panel": "/panel", "/panel/": "/panel", " /a/b/ ": "/a/b"}
	for in, want := range ok {
		if got, err := normalizeBasePath(in); err != nil || got != want {
			t.Errorf("normalizeBasePath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"/a//b", "/../x", "/a?b", "/a b", "/a#b", "/%2e"} {
		if _, err := normalizeBasePath(in); err == nil {
			t.Errorf("normalizeBasePath(%q) devia falhar", in)
		}
	}
}

func TestWithBasePathRouting(t *testing.T) {
	var seen string
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = r.URL.Path })
	h := withBasePath("/panel", inner)
	cases := []struct {
		path     string
		status   int
		seen     string
		location string
	}{
		{"/panel/", 200, "/", ""},
		{"/panel/api/session", 200, "/api/session", ""},
		{"/panel/apps/foo", 200, "/apps/foo", ""},
		{"/panel", 301, "", "/panel/"},
		{"/panel?x=1", 301, "", "/panel/?x=1"},
		{"/", 404, "", ""},
		{"/api/session", 404, "", ""},
		{"/panelx/api", 404, "", ""},
	}
	for _, c := range cases {
		seen = ""
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", c.path, nil))
		if rec.Code != c.status || seen != c.seen || rec.Header().Get("Location") != c.location {
			t.Errorf("%s: status %d seen %q loc %q; want %d %q %q", c.path, rec.Code, seen, rec.Header().Get("Location"), c.status, c.seen, c.location)
		}
	}
	if withBasePath("", inner) == nil {
		t.Fatal("sem prefixo devia devolver o próprio handler")
	}
}

func TestUIHandlerWithBasePath(t *testing.T) {
	setBasePath(t, "/panel")
	ui, _ := fs.Sub(uiFiles, "ui")
	h := withBasePath(basePath, uiHandler(ui))
	get := func(p string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		return rec
	}
	idx := get("/panel/apps/foo")
	body := idx.Body.String()
	if idx.Code != 200 || !strings.Contains(body, `<meta name="dokk-base" content="/panel">`) {
		t.Fatalf("index sem meta dokk-base: %d", idx.Code)
	}
	for _, want := range []string{`href="/panel/src/style.css"`, `src="/panel/src/main.js"`, `"shablon": "/panel/node_modules/shablon/index.js"`, `href="/panel/api/apps"`} {
		if !strings.Contains(body, want) {
			t.Errorf("index sem %s", want)
		}
	}
	if strings.Contains(body, `href="/src`) || strings.Contains(body, `src="/src`) {
		t.Error("index ainda tem referência sem prefixo")
	}
	if strings.Contains(body, "https://fonts.googleapis.com") == false {
		t.Error("URL externa não devia mudar")
	}
	if r := get("/panel/src/main.js"); r.Code != 200 {
		t.Errorf("asset: %d", r.Code)
	}
	m := get("/panel/assets/manifest.webmanifest")
	if !strings.Contains(m.Body.String(), `"start_url": "/panel/"`) || !strings.Contains(m.Body.String(), `"/panel/assets/icon-192.png"`) {
		t.Errorf("manifest sem prefixo: %s", m.Body.String())
	}
}

func TestUIHandlerRootUnchanged(t *testing.T) {
	setBasePath(t, "")
	ui, _ := fs.Sub(uiFiles, "ui")
	raw, _ := fs.ReadFile(ui, "index.html")
	rec := httptest.NewRecorder()
	uiHandler(ui).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Body.String() != string(raw) {
		t.Fatal("sem base path o index.html devia sair intacto")
	}
}

func TestCookieAndRedirectsWithBasePath(t *testing.T) {
	setBasePath(t, "/panel")
	a, _ := newAuth(t.TempDir())
	rec := httptest.NewRecorder()
	a.startSession(rec, httptest.NewRequest("POST", "/api/login", nil), &user{ID: "u", SessionKey: randomBytes(32)})
	c := rec.Result().Cookies()
	if len(c) != 1 || c[0].Path != "/panel/" {
		t.Fatalf("cookie path = %+v; want /panel/", c)
	}

	gl, _ := newGitLab(t.TempDir())
	mux := http.NewServeMux()
	gitlabRoutes(mux, gl, a)
	gh, _ := newGitHub(t.TempDir(), "")
	connectRoutes(mux, manifestRoutes(mux, gh, a, ""), func(context.Context, string) (bool, error) { return false, nil })
	h := withBasePath(basePath, mux)
	for _, p := range []string{"/panel/gitlab/callback", "/panel/github/installed"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if loc := rec.Header().Get("Location"); loc != "/panel/login" {
			t.Errorf("%s: Location %q; want /panel/login", p, loc)
		}
	}
}

func TestServerURLsWithBasePath(t *testing.T) {
	setBasePath(t, "/panel")
	setTrustProxy(t)
	a, _ := newAuth(t.TempDir())
	mux := http.NewServeMux()
	oauthRoutes(mux, a, http.NotFoundHandler())
	h := withBasePath(basePath, mux)
	req := httptest.NewRequest("GET", "/panel/.well-known/oauth-authorization-server", nil)
	req.Host = "seletivos.fiema.org.br"
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var md map[string]any
	json.NewDecoder(rec.Body).Decode(&md)
	base := "https://seletivos.fiema.org.br/panel"
	if md["issuer"] != base || md["authorization_endpoint"] != base+"/oauth/authorize" || md["token_endpoint"] != base+"/oauth/token" {
		t.Fatalf("metadata: %v", md)
	}

	// Página de erro do authorize: assets com prefixo.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/panel/oauth/authorize", nil))
	b, _ := io.ReadAll(rec.Body)
	if !strings.Contains(string(b), `href="/panel/src/style.css"`) || strings.Contains(string(b), `href="/src`) {
		t.Errorf("página de erro sem prefixo")
	}

	// GitLab e GitHub: redirect/callback com o prefixo.
	if u := manifestFor(base)["redirect_url"]; u != base+"/github/callback" {
		t.Errorf("github redirect_url %v", u)
	}
	gl, _ := newGitLab(t.TempDir())
	if u := gl.publicJSON(base)["redirectUri"]; u != base+"/gitlab/callback" {
		t.Errorf("gitlab redirectUri %v", u)
	}
	r := httptest.NewRequest("GET", "/x", nil)
	r.Host = "h"
	if panelURL(r) != "http://h/panel" {
		t.Errorf("panelURL = %q", panelURL(r))
	}
}

// O import map precisa vir antes dos modulepreload: o navegador começa a
// carregar os módulos na hora e, sem o mapa, "shablon" não resolve (a página
// fica em branco de vez em quando).
func TestIndexImportMapBeforePreloads(t *testing.T) {
	b, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	im, pre := bytes.Index(b, []byte(`<script type="importmap">`)), bytes.Index(b, []byte(`rel="modulepreload"`))
	if im < 0 || pre < 0 || im > pre {
		t.Fatalf("importmap em %d, primeiro modulepreload em %d", im, pre)
	}
}
