package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"dokk/swarm"
)

// signFirst assina um cookie do primeiro usuário (o admin do setup).
func (a *auth) signFirst(exp time.Time) string {
	return a.sign(&a.snapshot().Users[0], exp)
}

// addUser cria um usuário direto no arquivo (sem passar pelo convite).
func addUser(t *testing.T, a *auth, email, role string, grants map[string]string) *user {
	t.Helper()
	u := newUser("", email, "0123456789", role, grants, time.Now())
	if err := a.update(func(db *usersFile) error { db.Users = append(db.Users, u); return nil }); err != nil {
		t.Fatal(err)
	}
	return &u
}

// panel é o painel de verdade (rotas das apps sobre o runner falso, usuários
// e tokens) atrás do middleware de acesso, com um admin, um membro sem nada
// (nobody), um que só vê a app web (viewer) e um que opera (operator).
type panel struct {
	t       *testing.T
	h       http.Handler
	a       *auth
	run     *scriptRunner
	cookies map[string]*http.Cookie
}

func newPanel(t *testing.T) *panel {
	t.Helper()
	mux, run, _, client := apiFixture(t)
	a, err := newAuth(filepath.Join(client.DataDir, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	a.prefs = loadPrefs(filepath.Join(client.DataDir, "prefs.json"))
	a.tokens, _ = loadTokens(filepath.Join(client.DataDir, "tokens.json"))
	userRoutes(mux, a)
	twoFactorRoutes(mux, a)
	tokenRoutes(mux, a, a.tokens)
	// As rotas de app que o apiFixture não registra (exec e repositório).
	monitor := swarm.NewMonitor(client, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go monitor.Run(ctx)
	execRoutes(ctx, mux, a, lookupApp(monitor), client.Exec)
	gh, _ := newGitHub(client.DataDir, "")
	gl, _ := newGitLab(client.DataDir)
	repoRoutes(mux, providers{links: gh, gh: gh, gl: gl}, func(ctx context.Context, name string) (bool, error) { return appExists(ctx, monitor, name) })
	proxyRoutes(mux, &proxyConfig{path: filepath.Join(client.DataDir, "proxy.json")}) // não zera a lista global
	mux.HandleFunc("GET /api/session", a.session)
	mux.HandleFunc("POST /api/login", a.login)
	p := &panel{t: t, h: sameOrigin(a.middleware(mux)), a: a, run: run, cookies: map[string]*http.Cookie{}}
	if _, err := a.createSuperuser("Admin", "admin@x.co", "0123456789"); err != nil {
		t.Fatal(err)
	}
	addUser(t, a, "nobody@x.co", roleMember, nil)
	addUser(t, a, "viewer@x.co", roleMember, map[string]string{"web": levelView})
	addUser(t, a, "operator@x.co", roleMember, map[string]string{"web": levelOperate})
	for _, who := range []string{"admin", "nobody", "viewer", "operator"} {
		p.cookies[who] = &http.Cookie{Name: sessionCookie, Value: a.sign(a.byEmail(who+"@x.co"), time.Now().Add(sessionTTL))}
	}
	return p
}

// do faz a requisição como who: nome de um usuário do painel (cookie),
// "dokk_…" (token de API) ou "" (anônimo).
func (p *panel) do(who, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("X-Dokk", "1")
	switch {
	case strings.HasPrefix(who, tokenPrefix):
		r.Header.Set("Authorization", "Bearer "+who)
	case who != "":
		r.AddCookie(p.cookies[who])
	}
	w := httptest.NewRecorder()
	p.h.ServeHTTP(w, r)
	return w
}

// token cria um token de API do usuário.
func (p *panel) token(who string) string {
	p.t.Helper()
	var out struct{ Token string }
	w := p.do(who, "POST", "/api/tokens", `{"name":"ci"}`)
	json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != 200 || out.Token == "" {
		p.t.Fatalf("token de %s = %d %s", who, w.Code, w.Body)
	}
	return out.Token
}

// routePatterns lê do código toda rota registrada (HandleFunc/Handle com
// "MÉTODO /caminho"); as de repo.go são montadas com "+base".
func routePatterns(t *testing.T) map[string]bool {
	t.Helper()
	files, _ := filepath.Glob("*.go")
	literal := regexp.MustCompile(`mux\.Handle(?:Func)?\("([A-Z]+ [^"]+)"`)
	based := regexp.MustCompile(`mux\.HandleFunc\("([A-Z]+ )"\+base(?:\+"([^"]+)")?,`)
	any := regexp.MustCompile(`mux\.Handle(?:Func)?\(`)
	out, calls, parsed := map[string]bool{}, 0, 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		calls += len(any.FindAll(b, -1))
		for _, m := range literal.FindAllSubmatch(b, -1) {
			out[string(m[1])] = true
			parsed++
		}
		for _, m := range based.FindAllSubmatch(b, -1) {
			for _, base := range []string{"/api/apps/{name}/repo", "/api/apps/{name}/github"} {
				out[string(m[1])+base+string(m[2])] = true
			}
			parsed++
		}
	}
	if calls != parsed || len(out) < 80 {
		t.Fatalf("%d registros de rota no código, %d entendidos (%d rotas): ensine o formato novo a este teste", calls, parsed, len(out))
	}
	return out
}

// Toda rota registrada tem a política escrita em routePolicy (rota esquecida
// seria só de admin, mas aqui ela nem passa), e o mapa não cita rota que não
// existe.
func TestEveryRouteHasPolicy(t *testing.T) {
	routes := routePatterns(t)
	for r := range routes {
		if _, ok := routePolicy[r]; !ok {
			t.Errorf("rota %q sem política em routePolicy (access.go)", r)
		}
	}
	for r := range routePolicy {
		if !routes[r] {
			t.Errorf("routePolicy cita %q, que não é uma rota registrada", r)
		}
	}
}

// Cada rota do mapa, como anônimo, membro sem a app, com ver, com operar e
// admin (cookie e token dão no mesmo). Os handlers aqui são de mentira: o
// que se testa é a decisão, que é toda do middleware.
func TestRoutePolicyTable(t *testing.T) {
	dir := t.TempDir()
	a, _ := newAuth(filepath.Join(dir, "auth.json"))
	a.tokens, _ = loadTokens(filepath.Join(dir, "tokens.json"))
	mux := http.NewServeMux()
	for pattern := range routePolicy {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	}
	// Rota registrada sem entrada no mapa: só admin.
	mux.HandleFunc("GET /api/new-thing", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	h := a.middleware(mux)
	a.createSuperuser("", "admin@x.co", "0123456789")
	users := map[string]*user{
		"admin":    a.byEmail("admin@x.co"),
		"nobody":   addUser(t, a, "nobody@x.co", roleMember, map[string]string{"other": levelOperate}),
		"viewer":   addUser(t, a, "viewer@x.co", roleMember, map[string]string{"web": levelView}),
		"operator": addUser(t, a, "operator@x.co", roleMember, map[string]string{"web": levelOperate}),
	}
	tokens := map[string]string{}
	for who, u := range users {
		_, raw, err := a.tokens.create("t", u)
		if err != nil {
			t.Fatal(err)
		}
		tokens[who] = raw
	}
	// status esperado por nível da rota: anônimo, nobody, viewer, operator, admin.
	order := []string{"", "nobody", "viewer", "operator", "admin"}
	want := map[access][5]int{
		accPublic:     {204, 204, 204, 204, 204},
		accEnroll:     {401, 204, 204, 204, 204},
		accAuth:       {401, 204, 204, 204, 204},
		accAppView:    {401, 404, 204, 204, 204},
		accAppOperate: {401, 404, 403, 204, 204},
		accAdmin:      {401, 403, 403, 403, 204},
	}
	table := map[string]access{"GET /api/new-thing": accAdmin}
	for pattern, need := range routePolicy {
		table[pattern] = need
	}
	missing := httptest.NewRecorder()
	writeError(missing, httptest.NewRequest("GET", "/", nil), http.StatusNotFound, "err.appNotFound")
	for pattern, need := range table {
		method, path, _ := strings.Cut(pattern, " ")
		path = strings.NewReplacer("{name}", "web", "{key}", "K", "{id}", "x", "{env}", "qa", "{action}", "restart").Replace(path)
		for i, who := range order {
			for _, viaToken := range []bool{false, true} {
				r := httptest.NewRequest(method, path, nil)
				switch {
				case who == "" && viaToken:
					r.Header.Set("Authorization", "Bearer dokk_nope")
				case who == "":
				case viaToken:
					r.Header.Set("Authorization", "Bearer "+tokens[who])
				default:
					r.AddCookie(&http.Cookie{Name: sessionCookie, Value: a.sign(users[who], time.Now().Add(time.Hour))})
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				code := want[need][i]
				// Fora de /api, GET sem sessão vai para o login.
				if code == 401 && method == "GET" && !strings.HasPrefix(path, "/api/") {
					code = 302
				}
				if w.Code != code {
					t.Errorf("%s como %q (token=%v) = %d, quer %d", pattern, who, viaToken, w.Code, code)
				}
				if w.Code == 404 && w.Body.String() != missing.Body.String() {
					t.Errorf("%s como %q: 404 diferente do de app inexistente: %s", pattern, who, w.Body)
				}
			}
		}
	}
}

// C24: o membro só enxerga as apps liberadas; a que não é some da lista, do
// SSE, dos vínculos de outra app, das redes e das mensagens de erro, e
// responde byte a byte como uma app que não existe.
func TestMemberSeesOnlyGrantedApps(t *testing.T) {
	p := newPanel(t)
	// "db" existe e usa a mesma rede de web-qa; web referencia db nas variáveis.
	p.run.mu.Lock()
	db := strings.NewReplacer("web", "db", `"WHO=qa"`, `"X=1"`, `"dokk.image"`, `"dokk.domains":"db.example.com","dokk.image"`).Replace(svc("qa", "n1"))
	webQA := strings.Replace(svc("qa", "n1"), `"WHO=qa"`, `"WHO=qa","DB_HOST=db-qa"`, 1)
	p.run.rules["docker service ls"] = "web-prod 1/1\nweb-qa 1/1\ndb-qa 1/1\n"
	p.run.rules["docker service inspect web-prod web-qa db-qa"] = "[" + svc("prod", "") + "," + webQA + "," + db + "]"
	p.run.rules["docker service inspect web-qa"] = "[" + webQA + "]"
	p.run.rules["docker service inspect db-qa"] = "[" + db + "]"
	p.run.mu.Unlock()
	// Salvar domínios recoleta; os detalhes (vínculos) vêm logo depois.
	if w := p.do("admin", "PUT", "/api/apps/web/domains?env=qa", `{"domains":[]}`); w.Code != 200 {
		t.Fatalf("domains = %d %s", w.Code, w.Body)
	}
	// Domínio de uma app que o membro não enxerga: 409 sem o nome dela; o
	// admin vê de quem é.
	if w := p.do("operator", "PUT", "/api/apps/web/domains?env=qa", `{"domains":["db.example.com"]}`); w.Code != 409 || strings.Contains(w.Body.String(), "db/") || !strings.Contains(w.Body.String(), "db.example.com") {
		t.Errorf("domínio alheio para o membro = %d %s", w.Code, w.Body)
	}
	if w := p.do("admin", "PUT", "/api/apps/web/domains?env=qa", `{"domains":["db.example.com"]}`); w.Code != 409 || !strings.Contains(w.Body.String(), "db/qa") {
		t.Errorf("domínio alheio para o admin = %d %s", w.Code, w.Body)
	}
	for i := 0; i < 500 && !strings.Contains(p.do("admin", "GET", "/api/apps/web?env=qa", "").Body.String(), `"services":[{"app":"db"`); i++ {
		time.Sleep(10 * time.Millisecond)
	}

	// O admin vê tudo, inclusive o vínculo web → db.
	if w := p.do("admin", "GET", "/api/apps", ""); !strings.Contains(w.Body.String(), `"name":"db"`) || !strings.Contains(w.Body.String(), `"name":"web"`) {
		t.Fatalf("lista do admin = %s", w.Body)
	}
	if w := p.do("admin", "GET", "/api/apps/web?env=qa", ""); !strings.Contains(w.Body.String(), `"services":[{"app":"db"`) {
		t.Fatalf("detalhe do admin sem o vínculo com db: %s", w.Body)
	}
	if w := p.do("admin", "GET", "/api/apps/db?env=qa", ""); !strings.Contains(w.Body.String(), `"used-by":[{"app":"web"`) {
		t.Fatalf("detalhe de db sem used-by: %s", w.Body)
	}

	for _, who := range []string{"viewer", "operator"} {
		// Lista, detalhe (services/used-by), redes: nada de "db".
		for _, path := range []string{"/api/apps", "/api/apps/web?env=qa", "/api/apps/web/config?env=qa", "/api/networks", "/api/session"} {
			w := p.do(who, "GET", path, "")
			if w.Code != 200 || strings.Contains(w.Body.String(), `"db"`) {
				t.Errorf("%s vê db em %s: %d %s", who, path, w.Code, w.Body)
			}
		}
		if w := p.do(who, "GET", "/api/networks", ""); strings.TrimSpace(w.Body.String()) != `[{"name":"shared","apps":[{"app":"web","env":"qa"}]}]` {
			t.Errorf("redes de %s = %s", who, w.Body)
		}
		// Toda rota de app: db (existe, não liberada) responde igual a ghost
		// (não existe), para o membro e igual ao que o admin recebe de ghost.
		for pattern, need := range routePolicy {
			if need != accAppView && need != accAppOperate {
				continue
			}
			method, path, _ := strings.Cut(pattern, " ")
			path = strings.NewReplacer("{key}", "K", "{id}", "x", "{action}", "restart").Replace(path)
			hidden := p.do(who, method, strings.Replace(path, "{name}", "db", 1)+"?env=qa", `{}`)
			ghost := p.do(who, method, strings.Replace(path, "{name}", "ghost", 1)+"?env=qa", `{}`)
			admin := p.do("admin", method, strings.Replace(path, "{name}", "ghost", 1)+"?env=qa", `{}`)
			if hidden.Code != 404 || !bytes.Equal(hidden.Body.Bytes(), ghost.Body.Bytes()) || !bytes.Equal(hidden.Body.Bytes(), admin.Body.Bytes()) {
				t.Errorf("%s como %s: db = %d %q, ghost = %d %q, ghost do admin = %d %q", pattern, who, hidden.Code, hidden.Body, ghost.Code, ghost.Body, admin.Code, admin.Body)
			}
			if strings.Contains(hidden.Body.String(), "db") {
				t.Errorf("%s: o erro cita a app escondida: %s", pattern, hidden.Body)
			}
		}
	}
	// Quem não tem app nenhuma: lista e redes vazias.
	for path, want := range map[string]string{"/api/apps": "[]", "/api/networks": "[]"} {
		if w := p.do("nobody", "GET", path, ""); w.Code != 200 || strings.TrimSpace(w.Body.String()) != want {
			t.Errorf("nobody em %s = %d %s", path, w.Code, w.Body)
		}
	}
	// A sessão diz o papel e o nível por app, para a UI decidir o que mostra.
	if w := p.do("viewer", "GET", "/api/session", ""); !strings.Contains(w.Body.String(), `"role":"member"`) || !strings.Contains(w.Body.String(), `"apps":{"web":"view"}`) {
		t.Errorf("sessão do viewer = %s", w.Body)
	}
}

// C24 no SSE: o recorte é por conexão e relido a cada evento.
func TestEventsFilteredPerUser(t *testing.T) {
	p := newPanel(t)
	// O /api/events de main.go, com o mesmo recorte.
	events := func(who string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		r := httptest.NewRequest("GET", "/api/events", nil).WithContext(ctx)
		r.AddCookie(p.cookies[who])
		w := httptest.NewRecorder()
		p.h.ServeHTTP(w, r)
		b, _ := io.ReadAll(w.Body)
		return string(b)
	}
	if got := events("viewer"); !strings.Contains(got, `"name":"web"`) {
		t.Fatalf("eventos do viewer = %q", got)
	}
	if got := events("nobody"); !strings.Contains(got, "data: []") || strings.Contains(got, "web") {
		t.Fatalf("eventos de nobody = %q", got)
	}
}

// C25: com ver, nada de valores de variáveis nem de mudar estado; com
// operar, tudo dentro da app e nada fora dela.
func TestViewAndOperateLimits(t *testing.T) {
	p := newPanel(t)
	if w := p.do("viewer", "GET", "/api/apps/web/config?env=qa", ""); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"WHO":null}` {
		t.Errorf("config do viewer = %d %s", w.Code, w.Body)
	}
	if w := p.do("operator", "GET", "/api/apps/web/config?env=qa", ""); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"WHO":"qa"}` {
		t.Errorf("config do operator = %d %s", w.Code, w.Body)
	}
	// Leitura liberada para quem vê.
	for _, path := range []string{"/api/apps/web", "/api/apps/web/versions?env=qa", "/api/apps/web/releases", "/api/apps/web/logs?lines=5"} {
		if w := p.do("viewer", "GET", path, ""); w.Code != 200 {
			t.Errorf("viewer GET %s = %d %s", path, w.Code, w.Body)
		}
	}
	// Toda rota que muda estado: 403 para quem só vê (de app ou de admin).
	for pattern, need := range routePolicy {
		method, path, _ := strings.Cut(pattern, " ")
		if method == "GET" || need == accPublic || need == accAuth || need == accEnroll {
			continue
		}
		path = strings.NewReplacer("{name}", "web", "{key}", "K", "{id}", "x", "{env}", "qa", "{action}", "restart").Replace(path)
		if w := p.do("viewer", method, path, `{}`); w.Code != 403 || !strings.Contains(w.Body.String(), "permission") {
			t.Errorf("viewer %s = %d %s, quer 403", pattern, w.Code, w.Body)
		}
		// Operar não sai da app: rota de admin é 403 mesmo na app liberada.
		if need == accAdmin {
			if w := p.do("operator", method, path, `{}`); w.Code != 403 {
				t.Errorf("operator %s = %d %s, quer 403", pattern, w.Code, w.Body)
			}
		}
	}
	if hit := p.run.called("service update"); len(hit) > 0 {
		t.Errorf("alguém sem permissão mexeu no swarm: %v", hit)
	}
	if hit := p.run.called("service create"); len(hit) > 0 {
		t.Errorf("alguém sem permissão criou serviço: %v", hit)
	}
	// O operator opera a app dele...
	if w := p.do("operator", "PUT", "/api/apps/web/port?env=qa", `{"port":8080}`); w.Code != 200 {
		t.Errorf("operator port = %d %s", w.Code, w.Body)
	}
	// ...e o deploy fica no nome dele (sem nome, o e-mail).
	if w := p.do("operator", "POST", "/api/apps/web/rollback?env=qa", `{"version":"v1"}`); w.Code != 202 {
		t.Fatalf("operator rollback = %d %s", w.Code, w.Body)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, _ := os.ReadFile(filepath.Join(filepath.Dir(p.a.path), "deploys.json"))
		if strings.Contains(string(b), `"by": "operator@x.co"`) || strings.Contains(string(b), `"by":"operator@x.co"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("deploy sem o autor: %s", b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// C26: o token tem as permissões que o dono tem agora, e cai junto com o
// cookie quando o dono troca a senha ou é removido.
func TestTokensFollowTheOwner(t *testing.T) {
	p := newPanel(t)
	tok := p.token("viewer")
	if w := p.do(tok, "GET", "/api/apps/web", ""); w.Code != 200 {
		t.Fatalf("token do viewer = %d %s", w.Code, w.Body)
	}
	if w := p.do(tok, "POST", "/api/apps/web/restart", ""); w.Code != 403 {
		t.Fatalf("token do viewer operando = %d", w.Code)
	}
	if w := p.do(tok, "GET", "/api/users", ""); w.Code != 403 {
		t.Fatalf("token do viewer em rota de admin = %d", w.Code)
	}
	// Cada um só vê os próprios tokens; o admin não apaga pelo id o de outro.
	if w := p.do("admin", "GET", "/api/tokens", ""); strings.TrimSpace(w.Body.String()) != "[]" {
		t.Errorf("admin vê tokens de outro: %s", w.Body)
	}
	viewer := p.a.byEmail("viewer@x.co")
	// O admin muda o acesso: o mesmo token passa a operar, depois perde a app.
	put := func(body string) {
		t.Helper()
		if w := p.do("admin", "PUT", "/api/users/"+viewer.ID, body); w.Code != 200 {
			t.Fatalf("PUT user %s = %d %s", body, w.Code, w.Body)
		}
	}
	put(`{"role":"member","grants":{"web":"operate"}}`)
	if w := p.do(tok, "PUT", "/api/apps/web/port", `{"port":81}`); w.Code != 200 {
		t.Errorf("token depois de ganhar operar = %d %s", w.Code, w.Body)
	}
	put(`{"role":"member","grants":{}}`)
	if w := p.do(tok, "GET", "/api/apps/web", ""); w.Code != 404 {
		t.Errorf("token depois de perder a app = %d", w.Code)
	}
	if w := p.do("viewer", "GET", "/api/apps/web", ""); w.Code != 404 {
		t.Errorf("cookie depois de perder a app = %d", w.Code)
	}
	put(`{"role":"member","grants":{"web":"view"}}`)

	// Troca de senha: pede a atual; cookie antigo e token caem na hora, a
	// resposta traz um cookie novo que vale.
	if w := p.do("viewer", "PUT", "/api/password", `{"current":"errada","password":"nova-senha-1"}`); w.Code != 403 {
		t.Fatalf("senha atual errada = %d", w.Code)
	}
	if w := p.do(tok, "PUT", "/api/password", `{"current":"0123456789","password":"nova-senha-1"}`); w.Code != 403 {
		t.Fatalf("troca de senha por token = %d", w.Code)
	}
	w := p.do("viewer", "PUT", "/api/password", `{"current":"0123456789","password":"nova-senha-1"}`)
	if w.Code != 200 || len(w.Result().Cookies()) != 1 {
		t.Fatalf("troca de senha = %d %s", w.Code, w.Body)
	}
	if c := p.do("viewer", "GET", "/api/apps", "").Code; c != 401 {
		t.Errorf("cookie antigo depois da troca de senha = %d", c)
	}
	if c := p.do(tok, "GET", "/api/apps", "").Code; c != 401 {
		t.Errorf("token depois da troca de senha = %d", c)
	}
	p.cookies["viewer"] = w.Result().Cookies()[0]
	if c := p.do("viewer", "GET", "/api/apps", "").Code; c != 200 {
		t.Errorf("cookie novo = %d", c)
	}
	if w := p.do("", "POST", "/api/login", `{"email":"viewer@x.co","password":"nova-senha-1"}`); w.Code != 200 {
		t.Errorf("login com a senha nova = %d", w.Code)
	}

	// Remoção do usuário: cookie e token novo caem na hora.
	tok = p.token("viewer")
	if w := p.do("admin", "DELETE", "/api/users/"+viewer.ID, ""); w.Code != 200 {
		t.Fatalf("remover = %d %s", w.Code, w.Body)
	}
	for _, who := range []string{"viewer", tok} {
		if c := p.do(who, "GET", "/api/apps", "").Code; c != 401 {
			t.Errorf("%.8s depois de removido = %d", who, c)
		}
	}
	if b, _ := os.ReadFile(p.a.tokens.path); strings.Contains(string(b), viewer.ID) {
		t.Errorf("tokens do removido ficaram no arquivo: %s", b)
	}
}

// C27: auth.json e tokens.json do formato de um superusuário só viram
// users.json; sessão e tokens antigos continuam valendo, do admin.
func TestMigrationFromSingleSuperuser(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"auth.json", "tokens.json"} {
		b, err := os.ReadFile(filepath.Join("testdata", "single-user", f))
		if err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(dir, f), b, 0o600)
	}
	// Cookie e token como a versão antiga emitia: cookie = base64(expiração)
	// + "." + base64(hmac com a session-key); do token o arquivo só tem o sha256.
	const oldToken = "dokk_fixture-token-of-the-single-superuser-000"
	oldKey := bytes.Repeat([]byte{7}, 32)
	payload := []byte("4102444800") // 2100-01-01
	b64 := base64.RawURLEncoding.EncodeToString
	oldCookie := &http.Cookie{Name: sessionCookie, Value: b64(payload) + "." + b64(sessionMAC(oldKey, payload))}

	open := func() (*auth, http.Handler) {
		a, err := newAuth(filepath.Join(dir, "auth.json"))
		if err != nil {
			t.Fatal(err)
		}
		a.tokens, err = loadTokens(filepath.Join(dir, "tokens.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := a.adoptTokens(); err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api/session", a.session)
		mux.HandleFunc("POST /api/login", a.login)
		mux.HandleFunc("GET /api/users", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
		return a, sameOrigin(a.middleware(mux))
	}
	a, h := open()
	first, _ := os.ReadFile(filepath.Join(dir, "users.json"))
	st, _ := os.Stat(filepath.Join(dir, "users.json"))
	if st == nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("users.json: %v", st)
	}
	db := a.snapshot()
	if len(db.Users) != 1 || db.Users[0].Role != roleAdmin || db.Users[0].Email != "admin@dokk.dev" || db.Users[0].Name != "Edu" || db.Users[0].ID == "" || !bytes.Equal(db.Users[0].SessionKey, oldKey) {
		t.Fatalf("usuário migrado = %+v", db.Users)
	}
	// O arquivo antigo não se perde: fica de backup.
	if _, err := os.Stat(filepath.Join(dir, "auth.json.migrated")); err != nil {
		t.Errorf("backup do auth.json: %v", err)
	}
	check := func(h http.Handler) {
		t.Helper()
		for name, set := range map[string]func(*http.Request){
			"cookie antigo": func(r *http.Request) { r.AddCookie(oldCookie) },
			"token antigo":  func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+oldToken) },
		} {
			r := httptest.NewRequest("GET", "/api/users", nil)
			set(r)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 204 {
				t.Errorf("%s depois da migração = %d %s", name, w.Code, w.Body)
			}
		}
		r := httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"email":"admin@dokk.dev","password":"s3nha-longa!"}`))
		r.Header.Set("X-Dokk", "1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"role":"admin"`) {
			t.Errorf("login com a senha antiga = %d %s", w.Code, w.Body)
		}
	}
	check(h)
	if toks := a.tokens.all(&db.Users[0]); len(toks) != 1 || toks[0].Name != "ci" {
		t.Errorf("tokens do admin = %+v", toks)
	}

	// Idempotente: subir de novo não muda nada, mesmo se o auth.json antigo
	// reaparecer (rename que falhou): com users.json ele não é mais lido.
	os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{"email":"outro@x.co"}`), 0o600)
	a2, h2 := open()
	second, _ := os.ReadFile(filepath.Join(dir, "users.json"))
	if !bytes.Equal(first, second) || len(a2.snapshot().Users) != 1 {
		t.Errorf("segunda carga mudou o users.json:\n%s\n%s", first, second)
	}
	check(h2)

	// Migração que não consegue gravar não perde o auth.json.
	bad := t.TempDir()
	src, _ := os.ReadFile(filepath.Join("testdata", "single-user", "auth.json"))
	os.WriteFile(filepath.Join(bad, "auth.json"), src, 0o600)
	os.Mkdir(filepath.Join(bad, "users.json.tmp"), 0o700) // o temporário não pode ser escrito
	if _, err := newAuth(filepath.Join(bad, "auth.json")); err == nil {
		t.Error("migração sem conseguir gravar não deu erro")
	}
	if b, _ := os.ReadFile(filepath.Join(bad, "auth.json")); !bytes.Equal(b, src) {
		t.Error("auth.json perdido numa migração que falhou")
	}
}

// C28: o convite vale uma vez, por 7 dias, e no disco só fica o hash.
func TestInvites(t *testing.T) {
	p := newPanel(t)
	now := time.Now()
	p.a.now = func() time.Time { return now }
	invite := func(body string) (id, token string) {
		t.Helper()
		w := p.do("admin", "POST", "/api/invites", body)
		var out struct{ ID, URL string }
		json.Unmarshal(w.Body.Bytes(), &out)
		_, token, ok := strings.Cut(out.URL, "/invite#")
		if w.Code != 200 || !ok || !strings.HasPrefix(token, invitePrefix) {
			t.Fatalf("convite %s = %d %s", body, w.Code, w.Body)
		}
		return out.ID, token
	}
	for who, code := range map[string]int{"viewer": 403, "operator": 403, "": 401} {
		if w := p.do(who, "POST", "/api/invites", `{"role":"admin"}`); w.Code != code {
			t.Errorf("convite criado por %q = %d", who, w.Code)
		}
	}
	// Token de admin não convida: só a sessão do navegador.
	if w := p.do(p.token("admin"), "POST", "/api/invites", `{"role":"admin"}`); w.Code != 403 {
		t.Errorf("convite por token = %d", w.Code)
	}
	for _, body := range []string{`{"role":"root"}`, `{"role":"member","grants":{"web":"own"}}`, `{"role":"member","grants":{"Bad Name":"view"}}`} {
		if w := p.do("admin", "POST", "/api/invites", body); w.Code != 400 {
			t.Errorf("convite %s = %d", body, w.Code)
		}
	}

	_, token := invite(`{"role":"member","grants":{"web":"view"}}`)
	if b, _ := os.ReadFile(p.a.path); strings.Contains(string(b), token) || !strings.Contains(string(b), hashToken(token)) {
		t.Fatalf("users.json guarda o convite em claro (ou sem o hash): %s", b)
	}
	if w := p.do("admin", "GET", "/api/users", ""); strings.Contains(w.Body.String(), token) || strings.Contains(w.Body.String(), hashToken(token)) || !strings.Contains(w.Body.String(), `"invites":[{`) {
		t.Errorf("GET /api/users = %s", w.Body)
	}
	if w := p.do("", "POST", "/api/invite/check", `{"token":"`+token+`"}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"role":"member"`) {
		t.Fatalf("check = %d %s", w.Code, w.Body)
	}
	invalid := p.do("", "POST", "/api/invite/accept", `{"token":"dokkinv_nope","email":"n@x.co","password":"0123456789"}`)
	if invalid.Code != 404 {
		t.Fatalf("convite inexistente = %d", invalid.Code)
	}
	// Dados ruins não gastam o convite.
	for body, code := range map[string]int{
		`{"token":"` + token + `","email":"nao-email","password":"0123456789"}`:  400,
		`{"token":"` + token + `","email":"n@x.co","password":"curta"}`:          400,
		`{"token":"` + token + `","email":"admin@x.co","password":"0123456789"}`: 409,
	} {
		if w := p.do("", "POST", "/api/invite/accept", body); w.Code != code {
			t.Errorf("accept %s = %d %s", body, w.Code, w.Body)
		}
	}
	w := p.do("", "POST", "/api/invite/accept", `{"token":"`+token+`","name":"Nova","email":" Nova@x.co ","password":"0123456789"}`)
	if w.Code != 200 || len(w.Result().Cookies()) != 1 || !strings.Contains(w.Body.String(), `"apps":{"web":"view"}`) {
		t.Fatalf("accept = %d %s", w.Code, w.Body)
	}
	p.cookies["nova"] = w.Result().Cookies()[0]
	if c := p.do("nova", "GET", "/api/apps/web", "").Code; c != 200 {
		t.Errorf("convidada na app liberada = %d", c)
	}
	// Segundo uso: recusado com o mesmo erro genérico do inexistente.
	for _, path := range []string{"/api/invite/accept", "/api/invite/check"} {
		again := p.do("", "POST", path, `{"token":"`+token+`","email":"z@x.co","password":"0123456789"}`)
		if again.Code != 404 || again.Body.String() != invalid.Body.String() {
			t.Errorf("segundo uso em %s = %d %s", path, again.Code, again.Body)
		}
	}
	if p.a.byEmail("z@x.co") != nil {
		t.Error("segundo uso criou usuário")
	}

	// Vencido (7 dias): mesmo erro; um dia antes ainda vale.
	_, token = invite(`{"role":"admin"}`)
	now = now.Add(inviteTTL - time.Hour)
	if w := p.do("", "POST", "/api/invite/check", `{"token":"`+token+`"}`); w.Code != 200 {
		t.Errorf("convite dentro do prazo = %d", w.Code)
	}
	now = now.Add(2 * time.Hour)
	expired := p.do("", "POST", "/api/invite/accept", `{"token":"`+token+`","email":"late@x.co","password":"0123456789"}`)
	if expired.Code != 404 || expired.Body.String() != invalid.Body.String() || p.a.byEmail("late@x.co") != nil {
		t.Errorf("convite vencido = %d %s", expired.Code, expired.Body)
	}
	// Revogado pelo admin antes do uso.
	id, token := invite(`{"role":"member"}`)
	if w := p.do("admin", "DELETE", "/api/invites/"+id, ""); w.Code != 200 {
		t.Fatalf("revogar = %d", w.Code)
	}
	if w := p.do("", "POST", "/api/invite/check", `{"token":"`+token+`"}`); w.Code != 404 {
		t.Errorf("convite revogado = %d", w.Code)
	}
}

// C28: o último admin não pode ser removido nem rebaixado, por rota nenhuma.
func TestLastAdminProtected(t *testing.T) {
	p := newPanel(t)
	admin := p.a.byEmail("admin@x.co")
	if w := p.do("admin", "DELETE", "/api/users/"+admin.ID, ""); w.Code != 409 || !strings.Contains(w.Body.String(), "last admin") {
		t.Errorf("remover o último admin = %d %s", w.Code, w.Body)
	}
	if w := p.do("admin", "PUT", "/api/users/"+admin.ID, `{"role":"member","grants":{"web":"operate"}}`); w.Code != 409 {
		t.Errorf("rebaixar o último admin = %d %s", w.Code, w.Body)
	}
	if u := p.a.byEmail("admin@x.co"); u == nil || !u.admin() {
		t.Fatalf("admin depois das tentativas = %+v", u)
	}
	// Com um segundo admin, o primeiro pode sair; aí o segundo vira o último.
	op := p.a.byEmail("operator@x.co")
	if w := p.do("admin", "PUT", "/api/users/"+op.ID, `{"role":"admin"}`); w.Code != 200 {
		t.Fatalf("promover = %d %s", w.Code, w.Body)
	}
	if w := p.do("operator", "DELETE", "/api/users/"+admin.ID, ""); w.Code != 200 {
		t.Fatalf("remover o primeiro admin = %d %s", w.Code, w.Body)
	}
	if w := p.do("operator", "PUT", "/api/users/"+op.ID, `{"role":"member"}`); w.Code != 409 {
		t.Errorf("rebaixar a si mesmo sendo o último = %d", w.Code)
	}
	if w := p.do("operator", "DELETE", "/api/users/"+op.ID, ""); w.Code != 409 {
		t.Errorf("remover a si mesmo sendo o último = %d", w.Code)
	}
	if w := p.do("operator", "DELETE", "/api/users/nope", ""); w.Code != 404 {
		t.Errorf("remover quem não existe = %d", w.Code)
	}
}

// O rename leva os acessos para o nome novo; a remoção apaga (uma app nova
// com o mesmo nome não herda acesso).
func TestGrantsFollowRenameAndRemoval(t *testing.T) {
	mux, _, actions, client := apiFixture(t)
	a, _ := newAuth(filepath.Join(client.DataDir, "auth.json"))
	a.createSuperuser("", "admin@x.co", "0123456789")
	m := addUser(t, a, "m@x.co", roleMember, map[string]string{"web": levelOperate, "other": levelView})
	// O auth das rotas é outro, sobre o mesmo users.json: cada um relê do disco.
	if w := call(mux, "POST", "/api/apps/web/rename", `{"to":"site"}`); w.Code != 202 {
		t.Fatalf("rename = %d %s", w.Code, w.Body)
	}
	waitAction(t, actions, swarm.Ref{App: "site", Env: "prod"})
	if g := a.byID(m.ID).Grants; g["site"] != levelOperate || g["web"] != "" || g["other"] != levelView {
		t.Fatalf("grants depois do rename = %v", g)
	}
	a.appRemoved("site")
	if g := a.byID(m.ID).Grants; len(g) != 1 || g["other"] != levelView {
		t.Fatalf("grants depois da remoção = %v", g)
	}
}
