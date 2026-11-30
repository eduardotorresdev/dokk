package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dokk/swarm"
)

// T1: toda rota × escopo × dono. O efetivo é escopo ∩ permissões do dono:
// app fora do escopo é 404 (como app não liberada), nível que falta é 403.
func TestScopeMatrix(t *testing.T) {
	dir := t.TempDir()
	a, _ := newAuth(dir)
	a.tokens, _ = loadTokens(dir)
	mux := http.NewServeMux()
	for pattern := range routePolicy {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	}
	h := a.middleware(mux)
	a.createSuperuser("", "admin@x.co", "0123456789")
	users := map[string]*user{
		"admin":    a.byEmail("admin@x.co"),
		"viewer":   addUser(t, a, "viewer@x.co", roleMember, map[string]string{"web": levelView}),
		"operator": addUser(t, a, "operator@x.co", roleMember, map[string]string{"web": levelOperate}),
	}
	scopes := map[string]tokenScope{
		"read":        {Read: true},
		"operate":     {Read: true, Operate: true},
		"admin":       {Admin: true},
		"all":         fullScope,
		"read@other":  {Read: true, Apps: []string{"other"}},
		"operate@web": {Read: true, Operate: true, Apps: []string{"web"}},
	}
	// Esperado por (dono, escopo): auth, app view, app operate, admin.
	want := map[string]map[string][4]int{
		"admin": {
			"read":        {204, 204, 403, 403},
			"operate":     {204, 204, 204, 403},
			"admin":       {204, 403, 403, 204},
			"all":         {204, 204, 204, 204},
			"read@other":  {204, 404, 404, 403},
			"operate@web": {204, 204, 204, 403},
		},
		"operator": {
			"read":        {204, 204, 403, 403},
			"operate":     {204, 204, 204, 403},
			"admin":       {204, 403, 403, 403}, // escopo admin não faz de um membro um admin
			"all":         {204, 204, 204, 403},
			"read@other":  {204, 404, 404, 403},
			"operate@web": {204, 204, 204, 403},
		},
		"viewer": {
			"read":        {204, 204, 403, 403},
			"operate":     {204, 204, 403, 403}, // o escopo não passa do que o dono tem
			"admin":       {204, 403, 403, 403},
			"all":         {204, 204, 403, 403},
			"read@other":  {204, 404, 404, 403},
			"operate@web": {204, 204, 403, 403},
		},
	}
	col := map[access]int{accAuth: 0, accEnroll: 0, accAppView: 1, accAppOperate: 2, accAdmin: 3}
	for who, u := range users {
		for name, sc := range scopes {
			_, raw, err := a.tokens.create("t", u, sc, 7)
			if err != nil {
				t.Fatal(err)
			}
			for pattern, need := range routePolicy {
				c, ok := col[need]
				if !ok {
					continue // pública
				}
				method, path, _ := strings.Cut(pattern, " ")
				path = strings.NewReplacer("{name}", "web", "{key}", "K", "{id}", "x", "{env}", "qa", "{action}", "restart").Replace(path)
				r := httptest.NewRequest(method, path, nil)
				r.Header.Set("Authorization", "Bearer "+raw)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if exp := want[who][name][c]; w.Code != exp {
					t.Errorf("%s com escopo %s: %s = %d, quer %d", who, name, pattern, w.Code, exp)
				}
			}
		}
	}
}

// A lista de apps (e o que se recorta por app) também segue o escopo.
func TestScopeFiltersVisibleApps(t *testing.T) {
	u := &user{Role: roleAdmin, scope: &tokenScope{Read: true, Apps: []string{"web"}}}
	apps := []swarm.AppWithHistory{{App: swarm.App{Name: "web"}}, {App: swarm.App{Name: "db"}}}
	if got := visibleApps(u, apps); len(got) != 1 || got[0].Name != "web" {
		t.Fatalf("visibleApps = %+v", got)
	}
	if u.level("web") != levelView || u.admin() {
		t.Fatalf("level = %q admin = %v", u.level("web"), u.admin())
	}
}

// O token perde o que o dono perder, na requisição seguinte.
func TestScopeFollowsOwner(t *testing.T) {
	p := newPanel(t)
	op := p.a.byEmail("operator@x.co")
	_, raw, err := p.a.tokens.create("ci", op, tokenScope{Read: true, Operate: true}, 7)
	if err != nil {
		t.Fatal(err)
	}
	if w := p.do(raw, "PUT", "/api/apps/web/port-timeout", `{"timeout":"60s"}`); w.Code == 403 || w.Code == 404 {
		t.Fatalf("antes = %d %s", w.Code, w.Body)
	}
	if w := p.do("admin", "PUT", "/api/users/"+op.ID, `{"role":"member","grants":{"web":"view"}}`); w.Code != 200 {
		t.Fatalf("rebaixar = %d %s", w.Code, w.Body)
	}
	if w := p.do(raw, "PUT", "/api/apps/web/port-timeout", `{"timeout":"60s"}`); w.Code != 403 {
		t.Fatalf("sem operar = %d", w.Code)
	}
	if w := p.do("admin", "PUT", "/api/users/"+op.ID, `{"role":"member","grants":{}}`); w.Code != 200 {
		t.Fatalf("tirar = %d %s", w.Code, w.Body)
	}
	if w := p.do(raw, "GET", "/api/apps/web", ""); w.Code != 404 {
		t.Fatalf("sem a app = %d", w.Code)
	}
}

// T6: o escopo de um token novo não passa de quem cria; admin só para admin.
func TestTokenScopeGrantable(t *testing.T) {
	p := newPanel(t)
	cases := []struct {
		who, body string
		code      int
	}{
		{"operator", `{"name":"x","scope":{"levels":["admin"]},"days":7}`, 403},
		{"operator", `{"name":"x","scope":{"levels":["read"],"apps":["db"]},"days":7}`, 403}, // app que ele não vê
		{"operator", `{"name":"x","scope":{"levels":["operate"],"apps":["web"]},"days":90}`, 200},
		{"admin", `{"name":"x","scope":{"levels":["admin"]},"days":7}`, 200},
	}
	for _, c := range cases {
		if w := p.do(c.who, "POST", "/api/tokens", c.body); w.Code != c.code {
			t.Errorf("%s %s = %d %s", c.who, c.body, w.Code, w.Body)
		}
	}
	// Criar token é só do navegador: nem a sessão do `dokk login` (um access de
	// 1 h vazado viraria 90 dias) nem um token manual (DOKK_TOKEN) criam.
	pair, err := p.a.tokens.newSession(p.a.byEmail("admin@x.co"), "dokk-cli", tokenScope{Read: true, Operate: true, Admin: true})
	if err != nil {
		t.Fatal(err)
	}
	for who, cred := range map[string]string{"sessão do OAuth": pair.Access, "token manual": p.token("admin")} {
		w := p.do(cred, "POST", "/api/tokens", `{"name":"x","scope":{"levels":["read"],"apps":["web"]},"days":7}`)
		if w.Code != 403 || !strings.Contains(w.Body.String(), "Settings") {
			t.Errorf("%s criando token = %d %s", who, w.Code, w.Body)
		}
	}
	// Listar e revogar continuam valendo pela sessão do OAuth.
	if w := p.do(pair.Access, "GET", "/api/tokens", ""); w.Code != 200 {
		t.Errorf("sessão do OAuth listando = %d", w.Code)
	}
}

// Escopo só admin não enxerga app nenhuma: o conteúdo de visibleApps (lista,
// SSE e redes usam o mesmo level) tem de ser vazio, não só o status das rotas.
func TestAdminOnlyScopeSeesNoApps(t *testing.T) {
	apps := []swarm.AppWithHistory{{}, {}}
	apps[0].Name, apps[1].Name = "a", "b"
	adm := &user{Role: roleAdmin, scope: &tokenScope{Admin: true}}
	if n := len(visibleApps(adm, apps)); n != 0 {
		t.Fatalf("admin-only vê %d apps", n)
	}
	if l := adm.level("a"); l != "" {
		t.Fatalf("level = %q", l)
	}
	rd := &user{Role: roleAdmin, scope: &tokenScope{Read: true}}
	if n := len(visibleApps(rd, apps)); n != 2 {
		t.Fatalf("read vê %d apps", n)
	}
}

// 7b: GET /api/session com token ou sessão do OAuth mostra o escopo e o papel e
// os níveis já cortados por ele: o agente decide pelo que vê ali.
func TestSessionShowsEffectiveScope(t *testing.T) {
	p := newPanel(t)
	seen := func(owner string, sc tokenScope) map[string]any {
		t.Helper()
		_, raw, err := p.a.tokens.create("t", p.a.byEmail(owner+"@x.co"), sc, 7)
		if err != nil {
			t.Fatal(err)
		}
		w := p.do(raw, "GET", "/api/session", "")
		var out map[string]any
		json.Unmarshal(w.Body.Bytes(), &out)
		if w.Code != 200 {
			t.Fatalf("session = %d %s", w.Code, w.Body)
		}
		return out
	}
	appsOf := func(m map[string]any) string {
		b, _ := json.Marshal(m["apps"])
		return string(b)
	}
	// Admin com read só na app web: vira membro com web em view.
	m := seen("admin", tokenScope{Read: true, Apps: []string{"web"}})
	if m["role"] != "member" || appsOf(m) != `{"web":"view"}` || m["scope"] == nil {
		t.Errorf("admin read@web = %v", m)
	}
	// Admin com read de todas as apps: "*" em view, não admin.
	if m := seen("admin", tokenScope{Read: true}); m["role"] != "member" || appsOf(m) != `{"*":"view"}` {
		t.Errorf("admin read = %v", m)
	}
	// Escopo admin de um admin: continua admin, com o escopo à vista.
	if m := seen("admin", tokenScope{Read: true, Operate: true, Admin: true}); m["role"] != "admin" || appsOf(m) != `{}` || m["scope"] == nil {
		t.Errorf("admin completo = %v", m)
	}
	// Membro que opera web, token só read: view; operate: operate; app fora do escopo some.
	if m := seen("operator", tokenScope{Read: true}); appsOf(m) != `{"web":"view"}` {
		t.Errorf("operator read = %v", m)
	}
	if m := seen("operator", tokenScope{Read: true, Operate: true}); appsOf(m) != `{"web":"operate"}` {
		t.Errorf("operator operate = %v", m)
	}
	if m := seen("operator", tokenScope{Read: true, Apps: []string{"db"}}); appsOf(m) != `{}` {
		t.Errorf("operator read@db = %v", m)
	}
	// O navegador não muda: sem scope.
	var cookie map[string]any
	json.Unmarshal(p.do("operator", "GET", "/api/session", "").Body.Bytes(), &cookie)
	if _, has := cookie["scope"]; has || appsOf(cookie) != `{"web":"operate"}` {
		t.Errorf("cookie = %v", cookie)
	}
}
