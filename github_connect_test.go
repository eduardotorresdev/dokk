package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// "Conectar GitHub" na app, contra um GitHub falso (nada do GitHub real):
// state presente, ausente (pendente da sessão), reusado, de outra sessão,
// cancelado, um repo novo, vários, nenhum, e quem pode o quê.
func TestGitHubConnectFlow(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	var mu sync.Mutex
	repos := []string{"acme/old"}
	setRepos := func(r ...string) { mu.Lock(); repos = r; mu.Unlock() }
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		p := r.URL.Path
		switch {
		case p == "/app-manifests/good/conversions":
			json.NewEncoder(w).Encode(map[string]any{"id": 77, "slug": "dokk-ops", "pem": pemKey})
		case p == "/app/installations":
			json.NewEncoder(w).Encode([]map[string]any{{"id": 1}})
		case r.Method == "POST" && p == "/app/installations/1/access_tokens":
			json.NewEncoder(w).Encode(map[string]any{"token": "ghs_1", "expires_at": time.Now().Add(time.Hour)})
		case p == "/installation/repositories":
			var list []map[string]any
			for _, n := range repos {
				list = append(list, map[string]any{"full_name": n})
			}
			json.NewEncoder(w).Encode(map[string]any{"repositories": list})
		case strings.HasPrefix(p, "/repos/") && strings.HasSuffix(p, "/installation"):
			n := strings.TrimSuffix(strings.TrimPrefix(p, "/repos/"), "/installation")
			for _, have := range repos {
				if have == n {
					json.NewEncoder(w).Encode(map[string]any{"id": 1})
					return
				}
			}
			w.WriteHeader(404)
		default:
			w.WriteHeader(401)
		}
	}))
	defer fake.Close()

	dir := t.TempDir()
	a, _ := newAuth(dir)
	a.createSuperuser("", "a@b.co", "0123456789")
	a.tokens, _ = loadTokens(dir)
	g, _ := newGitHub(dir, fake.URL)
	mux := http.NewServeMux()
	flow := manifestRoutes(mux, g, a, "https://gh.test")
	connectRoutes(mux, flow, func(_ context.Context, n string) (bool, error) { return n == "web" || n == "blog", nil })
	for pattern := range routePolicy { // o que o teste não monta responde 204
		if !strings.Contains(pattern, "github") {
			mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
		}
	}
	h := sameOrigin(a.middleware(mux))
	cookieOf := func(u *user) *http.Cookie {
		return &http.Cookie{Name: sessionCookie, Value: a.sign(u, time.Now().Add(time.Hour))}
	}
	admin := cookieOf(&a.snapshot().Users[0])
	operator := cookieOf(addUser(t, a, "op@x.co", roleMember, map[string]string{"web": levelOperate}))
	viewer := cookieOf(addUser(t, a, "vi@x.co", roleMember, map[string]string{"web": levelView}))
	operator2 := cookieOf(addUser(t, a, "op2@x.co", roleMember, map[string]string{"web": levelOperate}))
	do := func(method, path, body string, c *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-Dokk", "1")
		if c != nil {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	loc := func(w *httptest.ResponseRecorder) string { return w.Header().Get("Location") }
	start := func(c *http.Cookie, app string) (state string, w *httptest.ResponseRecorder) {
		w = do("POST", "/api/apps/"+app+"/github/connect", `{"env":"qa"}`, c)
		var out struct{ Mode, URL, Action string }
		json.Unmarshal(w.Body.Bytes(), &out)
		u, _ := url.Parse(out.URL)
		return u.Query().Get("state"), w
	}
	linked := func(app string) string { return g.link(app).Repo }

	// Sem App: o membro é mandado a um admin; o admin recebe o manifest, e a
	// volta do manifest segue direto para instalar, com o state da app.
	if w := do("POST", "/api/apps/web/github/connect", `{}`, operator); w.Code != 403 || !strings.Contains(w.Body.String(), "admin") {
		t.Fatalf("membro sem App = %d %s", w.Code, w.Body)
	}
	w := do("POST", "/api/apps/web/github/connect", `{"env":"qa"}`, admin)
	var man struct{ Mode, Action, Manifest string }
	json.Unmarshal(w.Body.Bytes(), &man)
	if w.Code != 200 || man.Mode != "manifest" || !strings.HasPrefix(man.Action, "https://gh.test/settings/apps/new?state=") {
		t.Fatalf("admin sem App = %d %s", w.Code, w.Body)
	}
	if l := loc(do("GET", "/github/callback?code=good&state="+strings.SplitN(man.Action, "state=", 2)[1], "", admin)); !strings.HasPrefix(l, "https://gh.test/apps/dokk-ops/installations/new?state=") {
		t.Fatalf("callback da app = %s", l)
	}
	if !g.configured() {
		t.Fatal("App não criada")
	}
	// O setup_url que o manifest pede vem do Host; X-Forwarded-Host só de proxy confiável.
	setup := func(fwd bool) string {
		r := httptest.NewRequest("POST", "/api/github/manifest", strings.NewReader(`{}`))
		r.Host = "panel.example.com"
		r.RemoteAddr = "198.51.100.7:4000"
		r.Header.Set("X-Dokk", "1")
		r.Header.Set("X-Forwarded-Host", "evil.example")
		r.AddCookie(admin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var out struct{ Manifest string }
		json.Unmarshal(w.Body.Bytes(), &out)
		var m map[string]any
		json.Unmarshal([]byte(out.Manifest), &m)
		s, _ := m["setup_url"].(string)
		return s
	}
	if got := setup(false); got != "http://panel.example.com/github/installed" {
		t.Errorf("proxy não confiável: setup_url = %s", got)
	}
	setTrustProxy(t)
	if got := setup(true); got != "http://evil.example/github/installed" {
		t.Errorf("proxy confiável: setup_url = %s", got)
	}
	setTrusted(t)

	// Permissões: quem só vê não conecta; app que não existe é 404.
	if w := do("POST", "/api/apps/web/github/connect", `{}`, viewer); w.Code != 403 {
		t.Errorf("viewer = %d", w.Code)
	}
	if w := do("POST", "/api/apps/nope/github/connect", `{}`, admin); w.Code != 404 {
		t.Errorf("app inexistente = %d", w.Code)
	}
	if w := do("POST", "/api/apps/web/github/connect", `{}`, nil); w.Code != 401 {
		t.Errorf("sem cookie = %d", w.Code)
	}

	// Um repo novo, com o state: vincula e volta para a app, no ambiente.
	logs := &bytes.Buffer{}
	log.SetOutput(logs)
	defer log.SetOutput(os.Stderr)
	state, w := start(operator, "web")
	if w.Code != 200 || state == "" {
		t.Fatalf("connect = %d %s", w.Code, w.Body)
	}
	setRepos("acme/old", "acme/web")
	if l := loc(do("GET", "/github/installed?installation_id=1&setup_action=install&state="+state, "", operator)); l != "/apps/web?env=qa&github=linked&repo=acme%2Fweb" || linked("web") != "acme/web" {
		t.Fatalf("com state = %s (vínculo %q)", l, linked("web"))
	}
	if n := strings.Count(logs.String(), "primeira chamada ao setup_url"); n != 1 || strings.Contains(logs.String(), state) {
		t.Errorf("log da primeira chamada (%d vezes) ou vazou o state: %s", n, logs)
	}
	// O mesmo state de novo, ou de outra sessão: recusado, nada muda.
	g.setLink("web", "", "", "")
	if l := loc(do("GET", "/github/installed?installation_id=1&state="+state, "", operator)); l != "/settings?github=state" || linked("web") != "" {
		t.Errorf("state reusado = %s", l)
	}
	state, _ = start(operator, "web")
	if l := loc(do("GET", "/github/installed?installation_id=1&state="+state, "", operator2)); l != "/settings?github=state" {
		t.Errorf("state de outra sessão = %s", l)
	}
	// O state de outra sessão foi gasto na tentativa; a dona precisa recomeçar.
	if l := loc(do("GET", "/github/installed?installation_id=1&state="+state, "", operator)); l != "/settings?github=state" {
		t.Errorf("state gasto = %s", l)
	}
	if strings.Count(logs.String(), "primeira chamada ao setup_url") != 1 {
		t.Error("a primeira chamada foi logada mais de uma vez")
	}

	// Sem state (o GitHub não o devolveu): vale o pendente da sessão, uma vez.
	setRepos("acme/old")
	start(operator, "web")
	setRepos("acme/old", "acme/web")
	if l := loc(do("GET", "/github/installed?installation_id=1&setup_action=install", "", operator)); l != "/apps/web?env=qa&github=linked&repo=acme%2Fweb" {
		t.Errorf("sem state = %s", l)
	}
	g.setLink("web", "", "", "")
	if l := loc(do("GET", "/github/installed?installation_id=1&setup_action=install", "", operator)); l != "/settings?github=installed" || linked("web") != "" {
		t.Errorf("pendente reusado = %s", l)
	}
	// O pendente é da sessão: outra pessoa sem fluxo próprio não o toma.
	start(operator, "web")
	if l := loc(do("GET", "/github/installed?installation_id=1", "", operator2)); l != "/settings?github=installed" || linked("web") != "" {
		t.Errorf("pendente de outra sessão = %s", l)
	}
	do("GET", "/github/installed", "", operator) // gasta o do operator

	// Cancelou (o GitHub não chama o setup_url) ou nada mudou: aviso, sem erro.
	start(operator, "web")
	if l := loc(do("GET", "/github/installed?installation_id=1&setup_action=install", "", operator)); l != "/apps/web?env=qa&github=none" {
		t.Errorf("nenhum repo novo = %s", l)
	}
	start(operator, "web")
	if l := loc(do("GET", "/github/installed?installation_id=1&setup_action=request", "", operator)); l != "/apps/web?env=qa&github=pending" {
		t.Errorf("pedido a um dono = %s", l)
	}
	// Quem perdeu o operar no meio do caminho não vincula.
	state, _ = start(operator, "web")
	if l := loc(do("GET", "/github/installed?state="+state, "", viewer)); l != "/settings?github=state" {
		t.Errorf("outro usuário = %s", l)
	}

	// Vários repos novos: lista para escolher; escolher vincula (operar basta).
	setRepos("acme/old")
	if _, w := start(operator, "blog"); w.Code != 404 {
		t.Errorf("app que o operador não enxerga = %d", w.Code)
	}
	setRepos("acme/old")
	start(admin, "blog")
	setRepos("acme/old", "acme/blog", "acme/web")
	if l := loc(do("GET", "/github/installed?installation_id=1", "", admin)); l != "/apps/blog?env=qa&github=choose" {
		t.Fatalf("vários = %s", l)
	}
	var st struct {
		Configured, CanSetup bool
		Choices              []ghRepo
	}
	json.Unmarshal(do("GET", "/api/apps/blog/github/connect", "", admin).Body.Bytes(), &st)
	if !st.Configured || !st.CanSetup || len(st.Choices) != 2 || st.Choices[0].FullName != "acme/blog" || linked("blog") != "" {
		t.Fatalf("connect = %+v", st)
	}
	json.Unmarshal(do("GET", "/api/apps/web/github/connect", "", operator).Body.Bytes(), &st)
	if st.CanSetup || len(st.Choices) != 0 {
		t.Errorf("operador: %+v", st)
	}
	if w := do("POST", "/api/apps/blog/github/link", `{"repo":"acme/blog"}`, admin); w.Code != 200 || linked("blog") != "acme/blog" {
		t.Fatalf("link = %d %s", w.Code, w.Body)
	}
	json.Unmarshal(do("GET", "/api/apps/blog/github/connect", "", admin).Body.Bytes(), &st)
	if len(st.Choices) != 0 {
		t.Errorf("a escolha não some depois de vincular: %+v", st)
	}

	// Vincular direto (CLI/MCP): só repo que a App enxerga, e o erro leva o link.
	if w := do("POST", "/api/apps/web/github/link", `{"repo":"acme/secret"}`, operator); w.Code != 400 || !strings.Contains(w.Body.String(), "/apps/dokk-ops/installations/new") {
		t.Errorf("repo fora da instalação = %d %s", w.Code, w.Body)
	}
	if w := do("POST", "/api/apps/web/github/link", `{"repo":"../x"}`, operator); w.Code != 400 {
		t.Errorf("repo inválido = %d", w.Code)
	}
	if w := do("POST", "/api/apps/web/github/link", `{"repo":"https://github.com/acme/web.git"}`, viewer); w.Code != 403 {
		t.Errorf("viewer vinculando = %d", w.Code)
	}
	if w := do("POST", "/api/apps/web/github/link", `{"repo":"https://github.com/acme/web.git"}`, operator); w.Code != 200 || linked("web") != "acme/web" {
		t.Errorf("operador vinculando = %d %s", w.Code, w.Body)
	}
	// 7b: um repo que já é de OUTRA app é recusado (409); quem não vê a outra
	// app não descobre o nome dela; force é só do admin.
	g.setLink("blog", "", "acme/web", "")
	g.setLink("web", "", "", "")
	w = do("POST", "/api/apps/web/github/link", `{"repo":"acme/web"}`, operator)
	if w.Code != 409 || strings.Contains(w.Body.String(), "blog") || linked("web") != "" {
		t.Errorf("repo de outra app (operador não vê blog) = %d %s", w.Code, w.Body)
	}
	if w := do("POST", "/api/apps/web/github/link", `{"repo":"acme/web","force":true}`, operator); w.Code != 403 || linked("web") != "" {
		t.Errorf("force de operador = %d", w.Code)
	}
	if w := do("POST", "/api/apps/web/github/link", `{"repo":"ACME/Web"}`, admin); w.Code != 409 || !strings.Contains(w.Body.String(), "blog") {
		t.Errorf("admin sem force = %d %s (vê o nome)", w.Code, w.Body)
	}
	if w := do("POST", "/api/apps/web/github/link", `{"repo":"acme/web","force":true}`, admin); w.Code != 200 || linked("web") != "acme/web" {
		t.Errorf("admin com force = %d %s", w.Code, w.Body)
	}
	// Reabrir o vínculo da própria app não é conflito (sem outra app no mesmo repo).
	g.setLink("blog", "", "", "")
	if w := do("POST", "/api/apps/web/github/link", `{"repo":"acme/web"}`, operator); w.Code != 200 {
		t.Errorf("a própria app = %d", w.Code)
	}
	// Na volta do GitHub, o repo novo que já é de outra app não é vinculado sozinho.
	g.setLink("web", "", "", "")
	g.setLink("blog", "", "acme/web", "")
	g.now = time.Now
	setRepos("acme/old")
	start(operator, "web")
	setRepos("acme/old", "acme/web")
	if l := loc(do("GET", "/github/installed?installation_id=1", "", operator)); l != "/apps/web?env=qa&github=taken" || linked("web") != "" {
		t.Errorf("repo novo já de outra app = %s", l)
	}
	// O state expira em 10 minutos.
	state, _ = start(operator, "web")
	now := time.Now()
	g.now = func() time.Time { return now.Add(11 * time.Minute) }
	if l := loc(do("GET", "/github/installed?state="+state, "", operator)); l != "/settings?github=state" {
		t.Errorf("state expirado = %s", l)
	}
}
