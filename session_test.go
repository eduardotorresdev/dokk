package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dokk/store"
)

// testClock é um relógio de teste para o tokenStore.
type testClock struct{ t time.Time }

func (c *testClock) now() time.Time        { return c.t }
func (c *testClock) add(d time.Duration)   { c.t = c.t.Add(d) }
func valid(session) bool                   { return true }
func alive(s *tokenStore, raw string) bool { _, _, _, _, _, ok := s.lookup(raw); return ok }

func sessionStore(t *testing.T) (*tokenStore, *user, *testClock) {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() { store.Forget(dir) })
	s, err := loadTokens(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := &testClock{time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	s.now = c.now
	return s, &user{ID: "u1", SessionKey: []byte("0123456789abcdef0123")}, c
}

// T3: cada refresh devolve um par novo e mata o anterior; dentro de 30 s o
// mesmo refresh devolve o MESMO par; fora, o reuso revoga a família toda.
func TestRefreshRotationAndReuse(t *testing.T) {
	s, u, c := sessionStore(t)
	p0, err := s.newSession(u, "dokk-cli", tokenScope{Read: true})
	if err != nil {
		t.Fatal(err)
	}
	if !alive(s, p0.Access) || p0.ExpiresIn != 3600 || p0.Scope != "read" {
		t.Fatalf("par inicial = %+v", p0)
	}
	if _, err := s.refresh(p0.Refresh, "outro-cliente", valid); !errors.Is(err, errRefreshInvalid) {
		t.Fatalf("outro client_id: %v", err)
	}
	c.add(time.Minute)
	p1, err := s.refresh(p0.Refresh, "dokk-cli", valid)
	if err != nil || p1.Access == p0.Access || p1.Refresh == p0.Refresh {
		t.Fatalf("refresh = %+v %v", p1, err)
	}
	if alive(s, p0.Access) || !alive(s, p1.Access) {
		t.Fatal("o access anterior não morreu com a troca")
	}
	// Dois processos com o mesmo refresh, dentro da janela: o mesmo par.
	c.add(20 * time.Second)
	again, err := s.refresh(p0.Refresh, "dokk-cli", valid)
	if err != nil || again.Access != p1.Access || again.Refresh != p1.Refresh {
		t.Fatalf("na janela = %+v %v", again, err)
	}
	// O par seguinte continua de pé e roda normalmente.
	p2, err := s.refresh(p1.Refresh, "dokk-cli", valid)
	if err != nil {
		t.Fatal(err)
	}
	// Agora o p0 já não tem o filho sem uso: reuso, mesmo dentro de 30 s.
	if _, err := s.refresh(p0.Refresh, "dokk-cli", valid); !errors.Is(err, errRefreshReused) {
		t.Fatalf("reuso de um refresh de duas trocas atrás: %v", err)
	}
	if alive(s, p2.Access) {
		t.Fatal("reuso não revogou a família")
	}
	if _, err := s.refresh(p2.Refresh, "dokk-cli", valid); !errors.Is(err, errRefreshInvalid) {
		t.Fatalf("refresh depois da revogação: %v", err)
	}

	// Fora da janela: o reuso do refresh imediatamente anterior também revoga.
	q0, _ := s.newSession(u, "dokk-cli", tokenScope{Read: true})
	q1, err := s.refresh(q0.Refresh, "dokk-cli", valid)
	if err != nil {
		t.Fatal(err)
	}
	c.add(refreshGrace + time.Second)
	if _, err := s.refresh(q0.Refresh, "dokk-cli", valid); !errors.Is(err, errRefreshReused) {
		t.Fatalf("fora da janela: %v", err)
	}
	if alive(s, q1.Access) || len(s.sessions(nil)) != 0 {
		t.Fatal("a sessão sobreviveu ao reuso")
	}
}

// T4: 30 dias de teto absoluto desde o login (o refresh não estende) e 7
// dias sem uso derrubam a sessão; o access vale 1 h.
func TestSessionLifetime(t *testing.T) {
	s, u, c := sessionStore(t)
	p, _ := s.newSession(u, "dokk-cli", tokenScope{Read: true})
	c.add(accessTTL)
	if alive(s, p.Access) {
		t.Fatal("access de mais de 1 h aceito")
	}
	// Usada a cada 6 dias, não cai por ociosidade; mas cai aos 30 dias.
	for i := 0; i < 4; i++ {
		c.add(6 * 24 * time.Hour)
		var err error
		if p, err = s.refresh(p.Refresh, "dokk-cli", valid); err != nil {
			t.Fatalf("dia %d: %v", 6*(i+1), err)
		}
	}
	c.add(5*24*time.Hour + 22*time.Hour) // 29 dias e 23 h do login (com a 1 h do começo)
	p, err := s.refresh(p.Refresh, "dokk-cli", valid)
	if err != nil || p.ExpiresIn > 3600 || p.ExpiresIn <= 0 {
		t.Fatalf("perto do teto = %+v %v", p, err)
	}
	c.add(time.Hour + time.Second)
	if alive(s, p.Access) {
		t.Fatal("access depois do teto da sessão")
	}
	if _, err := s.refresh(p.Refresh, "dokk-cli", valid); !errors.Is(err, errRefreshInvalid) {
		t.Fatalf("depois de 30 dias: %v", err)
	}
	// Ociosa por 7 dias.
	p, _ = s.newSession(u, "dokk-cli", tokenScope{Read: true})
	c.add(sessionIdle)
	if _, err := s.refresh(p.Refresh, "dokk-cli", valid); !errors.Is(err, errRefreshInvalid) {
		t.Fatalf("depois de 7 dias sem uso: %v", err)
	}
}

// O dono que troca a senha (ou some) derruba a renovação.
func TestRefreshChecksOwner(t *testing.T) {
	s, u, _ := sessionStore(t)
	p, _ := s.newSession(u, "dokk-cli", tokenScope{Read: true})
	if _, err := s.refresh(p.Refresh, "dokk-cli", func(session) bool { return false }); !errors.Is(err, errRefreshInvalid) {
		t.Fatalf("dono inválido: %v", err)
	}
}

// T10: no banco só hashes; nenhum valor em claro.
func TestSessionStoresOnlyHashes(t *testing.T) {
	s, u, _ := sessionStore(t)
	p, _ := s.newSession(u, "dokk-cli", tokenScope{Read: true})
	p2, _ := s.refresh(p.Refresh, "dokk-cli", valid)
	b := diskBytes(filepath.Dir(s.st.Path))
	for _, raw := range []string{p.Access, p.Refresh, p2.Access, p2.Refresh} {
		if strings.Contains(string(b), raw) {
			t.Fatalf("token em claro no disco: %s…", raw[:12])
		}
	}
}

// T9: revogar a sessão, trocar a senha, resetar o 2FA ou remover o usuário
// derrubam na hora o access já emitido e os tokens manuais.
func TestRevocationIsImmediate(t *testing.T) {
	p := newPanel(t)
	op := p.a.byEmail("operator@x.co")
	login := func() tokenPair {
		pair, err := p.a.tokens.newSession(p.a.byEmail("operator@x.co"), "dokk-cli", tokenScope{Read: true, Operate: true})
		if err != nil {
			t.Fatal(err)
		}
		return pair
	}
	pair := login()
	if w := p.do(pair.Access, "GET", "/api/apps", ""); w.Code != 200 {
		t.Fatalf("access = %d", w.Code)
	}
	var list []sessionJSON
	json.Unmarshal(p.do("operator", "GET", "/api/sessions", "").Body.Bytes(), &list)
	if len(list) != 1 || list[0].Client != "dokk-cli" || list[0].ExpiresAt.IsZero() {
		t.Fatalf("sessões = %+v", list)
	}
	// Outro usuário não revoga; um token manual também não.
	if w := p.do("viewer", "DELETE", "/api/sessions/"+list[0].ID, ""); w.Code != 404 {
		t.Fatalf("revogar a de outro = %d", w.Code)
	}
	manual := p.token("operator")
	if w := p.do(manual, "DELETE", "/api/sessions/"+list[0].ID, ""); w.Code != 403 {
		t.Fatalf("token manual revogando sessão = %d", w.Code)
	}
	if w := p.do("operator", "DELETE", "/api/sessions/"+list[0].ID, ""); w.Code != 200 {
		t.Fatalf("revogar = %d %s", w.Code, w.Body)
	}
	if w := p.do(pair.Access, "GET", "/api/apps", ""); w.Code != 401 {
		t.Fatalf("access depois de revogar = %d", w.Code)
	}

	for name, kill := range map[string]func(){
		"troca de senha": func() { p.a.setPassword(op.ID, "outra-senha-123") },
		"reset do 2FA":   func() { p.a.reset2FA(op.ID) },
	} {
		pair, manual := login(), p.token("operator")
		kill()
		for _, tok := range []string{pair.Access, manual} {
			if w := p.do(tok, "GET", "/api/apps", ""); w.Code != 401 {
				t.Errorf("%s: %s… = %d", name, tok[:10], w.Code)
			}
		}
		if _, err := p.a.tokens.refresh(pair.Refresh, "dokk-cli", valid); !errors.Is(err, errRefreshInvalid) {
			t.Errorf("%s: refresh = %v", name, err)
		}
		// O cookie novo do operador (a chave mudou).
		p.cookies["operator"] = &http.Cookie{Name: sessionCookie, Value: p.a.sign(p.a.byEmail("operator@x.co"), time.Now().Add(sessionTTL))}
	}
	pair = login()
	if w := p.do("admin", "DELETE", "/api/users/"+op.ID, ""); w.Code != 200 {
		t.Fatalf("remover = %d", w.Code)
	}
	if w := p.do(pair.Access, "GET", "/api/apps", ""); w.Code != 401 || len(p.a.tokens.sessions(&op.ID)) != 0 {
		t.Fatalf("usuário removido = %d", w.Code)
	}
}

// T7: o token de antes dos escopos vale (com aviso) até 7 dias depois da
// atualização; depois, 401 com o que fazer.
func TestLegacyToken(t *testing.T) {
	p := newPanel(t)
	admin := p.a.byEmail("admin@x.co")
	raw := newSecret(tokenPrefix)
	exp := time.Now().Add(store.LegacyTokenGrace)
	err := p.a.tokens.st.Tx(func(tx *sql.Tx) error {
		return store.PutToken(tx, apiToken{ID: "old", Name: "antigo", Hash: hashToken(raw), Owner: admin.ID, Key: keyPrint(admin), CreatedAt: time.Now(), ExpiresAt: exp})
	})
	if err != nil {
		t.Fatal(err)
	}
	w := p.do(raw, "GET", "/api/apps", "")
	warn, _ := url.PathUnescape(w.Header().Get("Dokk-Warning"))
	if w.Code != 200 || !strings.Contains(warn, "dokk login") || !strings.Contains(warn, exp.UTC().Format("2006-01-02")) {
		t.Fatalf("antigo = %d aviso %q", w.Code, warn)
	}
	// Com o escopo do dono (admin): rota de admin passa.
	if w := p.do(raw, "GET", "/api/proxy", ""); w.Code != 200 {
		t.Fatalf("antigo em rota de admin = %d", w.Code)
	}
	var list []tokenJSON
	json.Unmarshal(p.do("admin", "GET", "/api/tokens", "").Body.Bytes(), &list)
	if len(list) != 1 || !list[0].Legacy || list[0].Scope != nil {
		t.Fatalf("lista = %+v", list)
	}
	p.a.tokens.now = func() time.Time { return exp.Add(time.Second) }
	w = p.do(raw, "GET", "/api/apps", "")
	if w.Code != 401 || !strings.Contains(w.Body.String(), "dokk token create") || !strings.Contains(w.Body.String(), "dokk login") {
		t.Fatalf("vencido = %d %s", w.Code, w.Body)
	}
	// Token manual vencido também explica.
	p.a.tokens.now = time.Now
	manual := p.token("admin")
	p.a.tokens.now = func() time.Time { return time.Now().Add(31 * 24 * time.Hour) }
	if w := p.do(manual, "GET", "/api/apps", ""); w.Code != 401 || !strings.Contains(w.Body.String(), "dokk token create") {
		t.Fatalf("manual vencido = %d %s", w.Code, w.Body)
	}
}

// A migração v2 dá aos tokens que já existiam 7 dias a partir dela.
func TestMigrationGivesLegacyTokensAWeek(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(func() { store.Forget(dir) })
	putDoc(t, dir, "users", `{"users":[]}`) // garante o dokk.db
	st, _ := store.Data(dir)
	st.W.Exec(`PRAGMA user_version = 1`)
	st.W.Exec(`DROP TABLE rate`)
	st.W.Exec(`DROP TABLE session_tokens`)
	st.W.Exec(`DROP TABLE sessions`)
	st.W.Exec(`DROP TABLE tokens`)
	st.W.Exec(`CREATE TABLE tokens (id TEXT PRIMARY KEY, name TEXT NOT NULL, hash TEXT NOT NULL UNIQUE, owner TEXT NOT NULL DEFAULT '', key TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, last_used_at TEXT)`)
	st.W.Exec(`INSERT INTO tokens VALUES ('t1', 'ci', 'abc', 'u1', 'k', '2026-01-01T00:00:00Z', NULL)`)
	store.Forget(dir)
	st, err := store.Data(dir)
	if err != nil {
		t.Fatal(err)
	}
	toks, err := st.Tokens(nil)
	if err != nil || len(toks) != 1 || toks[0].Scope != "" {
		t.Fatalf("tokens = %+v %v", toks, err)
	}
	if d := time.Until(toks[0].ExpiresAt); d < store.LegacyTokenGrace-time.Hour || d > store.LegacyTokenGrace+time.Hour {
		t.Fatalf("vence em %v", d)
	}
}

// T2: no consentimento dá para reduzir o pedido, nunca ampliar; membro que
// forja admin é recusado.
func TestConsentScope(t *testing.T) {
	p := newPanel(t)
	mux := http.NewServeMux()
	oauthRoutes(mux, p.a, http.NotFoundHandler())
	h := sameOrigin(p.a.middleware(mux))
	consent := func(who, scope string, levels, apps []string) (int, string) {
		body, _ := json.Marshal(map[string]any{"client_id": "dokk-cli", "redirect_uri": "http://127.0.0.1:5/cb", "code_challenge": strings.Repeat("a", 43),
			"code_challenge_method": "S256", "state": "s", "response_type": "code", "scope": scope, "approve": true, "levels": levels, "apps": apps})
		r := httptest.NewRequest("POST", "/oauth/authorize", strings.NewReader(string(body)))
		r.Header.Set("X-Dokk", "1")
		r.AddCookie(p.cookies[who])
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	cases := []struct {
		who, scope   string
		levels, apps []string
		code         int
		why          string
	}{
		{"admin", "read operate admin", []string{"read", "operate"}, nil, 200, "reduzir"},
		{"admin", "read operate admin", []string{"admin"}, nil, 200, "admin para admin"},
		{"admin", "read", []string{"operate"}, nil, 403, "ampliar o nível"},
		{"admin", "", []string{"admin"}, nil, 403, "admin sem pedido"},
		{"admin", "read app:web", []string{"read"}, nil, 403, "ampliar as apps"},
		{"admin", "read app:web app:db", []string{"read"}, []string{"web"}, 200, "reduzir as apps"},
		{"operator", "read operate admin", []string{"read", "operate", "admin"}, nil, 403, "membro forjando admin"},
		{"operator", "read operate", []string{"read"}, []string{"db"}, 403, "app que o membro não vê"},
		{"operator", "read operate", []string{"read", "operate"}, []string{"web"}, 200, "membro, a app dele"},
		{"operator", "read operate", []string{}, nil, 400, "nenhum nível"},
	}
	for _, c := range cases {
		if code, body := consent(c.who, c.scope, c.levels, c.apps); code != c.code {
			t.Errorf("%s: %d %s", c.why, code, body)
		}
	}
	if code, body := consent("operator", "read operate admin", []string{"admin"}, nil); code != 403 || !strings.Contains(body, "admin") {
		t.Errorf("mensagem do admin forjado: %d %s", code, body)
	}
}

// T8: 300 por minuto por token (aqui 10), 429 com Retry-After; o cookie fica
// fora; o contador sobrevive a um reinício.
func TestRateLimit(t *testing.T) {
	p := newPanel(t)
	l, err := newRateLimiter(p.a.tokens.st)
	if err != nil || l.get() != defaultRateLimit {
		t.Fatalf("padrão = %d %v", l.get(), err)
	}
	min0 := time.Date(2026, 12, 1, 12, 0, 5, 0, time.UTC)
	l.now = func() time.Time { return min0 }
	p.a.rate = l
	rateRoutes(http.NewServeMux(), l)
	if err := l.set(10); err != nil {
		t.Fatal(err)
	}
	tok := p.token("operator")
	for i := range 10 {
		if w := p.do(tok, "GET", "/api/apps", ""); w.Code != 200 {
			t.Fatalf("requisição %d = %d", i, w.Code)
		}
	}
	w := p.do(tok, "GET", "/api/apps", "")
	if w.Code != 429 || w.Header().Get("Retry-After") != "55" {
		t.Fatalf("acima do limite = %d Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	for range 20 {
		if w := p.do("operator", "GET", "/api/apps", ""); w.Code != 200 {
			t.Fatalf("cookie limitado = %d", w.Code)
		}
	}
	if w := p.do(p.token("viewer"), "GET", "/api/apps", ""); w.Code != 200 {
		t.Fatalf("outro token = %d", w.Code)
	}
	// Reinício no mesmo minuto: continua de onde parou.
	if err := l.flush(); err != nil {
		t.Fatal(err)
	}
	l2, err := newRateLimiter(p.a.tokens.st)
	if err != nil || l2.get() != 10 {
		t.Fatalf("limite gravado = %d %v", l2.get(), err)
	}
	l2.now = l.now
	l2.minute = min0.Unix() / 60
	l2.counts = map[string]int{}
	rows, _ := p.a.tokens.st.R.Query(`SELECT key, n FROM rate WHERE minute = ?`, l2.minute)
	for rows.Next() {
		var k string
		var n int
		rows.Scan(&k, &n)
		l2.counts[k] = n
	}
	rows.Close()
	p.a.rate = l2
	if w := p.do(tok, "GET", "/api/apps", ""); w.Code != 429 {
		t.Fatalf("depois do reinício = %d", w.Code)
	}
	// Minuto seguinte: zera.
	l2.now = func() time.Time { return min0.Add(time.Minute) }
	if w := p.do(tok, "GET", "/api/apps", ""); w.Code != 200 {
		t.Fatalf("minuto seguinte = %d", w.Code)
	}
}

// O limite é do admin, pela API (a CLI e o MCP usam a mesma rota).
func TestRateLimitRoute(t *testing.T) {
	p := newPanel(t)
	mux := http.NewServeMux()
	l, _ := newRateLimiter(p.a.tokens.st)
	rateRoutes(mux, l)
	h := sameOrigin(p.a.middleware(mux))
	do := func(who, method, body string) int {
		r := httptest.NewRequest(method, "/api/rate-limit", strings.NewReader(body))
		r.Header.Set("X-Dokk", "1")
		r.AddCookie(p.cookies[who])
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if c := do("operator", "PUT", `{"perMinute":50}`); c != 403 {
		t.Fatalf("membro = %d", c)
	}
	if c := do("admin", "PUT", `{"perMinute":5}`); c != 400 {
		t.Fatalf("abaixo do mínimo = %d", c)
	}
	if c := do("admin", "PUT", `{"perMinute":600}`); c != 200 || l.get() != 600 {
		t.Fatalf("admin = %d %d", c, l.get())
	}
}
