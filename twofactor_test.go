package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ---------- apoio ----------

// clock é o relógio do painel nos testes de 2FA: cada código TOTP só vale
// uma vez, então os testes andam 30 s para pedir o próximo.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }
func (c *clock) tick()          { c.t = c.t.Add(totpPeriod * time.Second) }

func twoFactorPanel(t *testing.T) (*panel, *clock) {
	t.Helper()
	old := failDelay
	failDelay = 0
	t.Cleanup(func() { failDelay = old })
	p := newPanel(t)
	c := &clock{time.Now()}
	p.a.now = c.now
	return p, c
}

func code(secret []byte, c *clock) string {
	return hotp(secret, uint64(c.t.Unix()/totpPeriod), totpDigits)
}

func decode(t *testing.T, w *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), v); err != nil {
		t.Fatalf("resposta %d %q: %v", w.Code, w.Body, err)
	}
}

// enroll liga o 2FA de who pela API e devolve o segredo e os códigos de
// recuperação (o relógio fica um passo adiante do código usado).
func (p *panel) enroll(c *clock, who string) ([]byte, []string) {
	p.t.Helper()
	var start struct{ Secret string }
	w := p.do(who, "POST", "/api/2fa/totp", "")
	decode(p.t, w, &start)
	secret, err := b32.DecodeString(start.Secret)
	if w.Code != 200 || err != nil || len(secret) != 20 {
		p.t.Fatalf("início da inscrição = %d %s", w.Code, w.Body)
	}
	var done struct{ Recovery []string }
	w = p.do(who, "POST", "/api/2fa/totp/confirm", `{"code":"`+code(secret, c)+`"}`)
	decode(p.t, w, &done)
	if w.Code != 200 || len(done.Recovery) != recoveryCodes {
		p.t.Fatalf("confirmação = %d %s", w.Code, w.Body)
	}
	c.tick()
	return secret, done.Recovery
}

// from faz a requisição anônima vinda de um IP (o da conexão: sem
// -trust-proxy o X-Real-IP não vale).
func (p *panel) from(ip, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("X-Dokk", "1")
	r.RemoteAddr = net.JoinHostPort(ip, "1")
	w := httptest.NewRecorder()
	p.h.ServeHTTP(w, r)
	return w
}

// password faz o passo da senha e devolve o desafio do segundo passo.
func (p *panel) password(ip, who string) (string, *httptest.ResponseRecorder) {
	p.t.Helper()
	w := p.from(ip, "/api/login", `{"email":"`+who+`@x.co","password":"0123456789"}`)
	var out struct {
		TwoFactor bool
		Challenge string
	}
	json.Unmarshal(w.Body.Bytes(), &out)
	return out.Challenge, w
}

func sessionOf(w *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			return c
		}
	}
	return nil
}

// ---------- C29: TOTP ----------

// Vetores do RFC 6238 (apêndice B, SHA1, segredo "12345678901234567890").
func TestC29TOTPRFC6238Vectors(t *testing.T) {
	secret := []byte("12345678901234567890")
	for unix, want := range map[int64]string{
		59: "94287082", 1111111109: "07081804", 1111111111: "14050471",
		1234567890: "89005924", 2000000000: "69279037", 20000000000: "65353130",
	} {
		if got := hotp(secret, uint64(unix/totpPeriod), 8); got != want {
			t.Errorf("T=%d: %s, quer %s", unix, got, want)
		}
		// Os 6 dígitos que o painel usa são os 6 últimos do vetor.
		step, ok := totpVerify(secret, want[2:], time.Unix(unix, 0), 0)
		if !ok || step != unix/totpPeriod {
			t.Errorf("T=%d: %s não aceito (passo %d)", unix, want[2:], step)
		}
	}
}

func TestC29TOTPWindowAndReplay(t *testing.T) {
	secret := []byte("12345678901234567890")
	now := time.Unix(1111111109, 0)
	cur := now.Unix() / totpPeriod
	at := func(step int64) string { return hotp(secret, uint64(step), totpDigits) }
	for delta, want := range map[int64]bool{-3: false, -2: false, -1: true, 0: true, 1: true, 2: false, 3: false} {
		if _, ok := totpVerify(secret, at(cur+delta), now, 0); ok != want {
			t.Errorf("passo %+d aceito = %v, quer %v", delta, ok, want)
		}
	}
	for _, bad := range []string{"", "000000", "12345", at(cur) + "0", "abcdef"} {
		if _, ok := totpVerify(secret, bad, now, 0); ok && bad != at(cur) {
			t.Errorf("%q aceito", bad)
		}
	}
	if _, ok := totpVerify(nil, hotp(nil, uint64(cur), totpDigits), now, 0); ok {
		t.Error("segredo vazio aceito")
	}
	// Replay: o passo já aceito e os anteriores não valem de novo.
	step, _ := totpVerify(secret, at(cur), now, 0)
	if _, ok := totpVerify(secret, at(cur), now, step); ok {
		t.Error("o mesmo código valeu duas vezes")
	}
	if _, ok := totpVerify(secret, at(cur-1), now, step); ok {
		t.Error("código de um passo anterior ao já aceito valeu")
	}
	if _, ok := totpVerify(secret, at(cur+1), now, step); !ok {
		t.Error("o código do passo seguinte deveria valer")
	}
}

// O replay pela API: o código que abriu uma sessão não abre outra.
func TestC29TOTPReplayOnLogin(t *testing.T) {
	p, c := twoFactorPanel(t)
	secret, _ := p.enroll(c, "operator")
	used := code(secret, c)
	ch, _ := p.password("10.0.0.1", "operator")
	if w := p.from("10.0.0.1", "/api/login/2fa", `{"challenge":"`+ch+`","code":"`+used+`"}`); w.Code != 200 || sessionOf(w) == nil {
		t.Fatalf("segundo passo = %d %s", w.Code, w.Body)
	}
	ch, _ = p.password("10.0.0.1", "operator")
	if w := p.from("10.0.0.1", "/api/login/2fa", `{"challenge":"`+ch+`","code":"`+used+`"}`); w.Code != 401 || sessionOf(w) != nil {
		t.Errorf("replay = %d %s", w.Code, w.Body)
	}
	// Fora da janela (dois passos atrás) também não.
	c.tick()
	c.tick()
	c.tick()
	old := hotp(secret, uint64(c.t.Unix()/totpPeriod)-2, totpDigits)
	if w := p.from("10.0.0.1", "/api/login/2fa", `{"challenge":"`+ch+`","code":"`+old+`"}`); w.Code != 401 {
		t.Errorf("fora da janela = %d", w.Code)
	}
	if w := p.from("10.0.0.1", "/api/login/2fa", `{"challenge":"`+ch+`","code":"`+code(secret, c)+`"}`); w.Code != 200 {
		t.Errorf("código novo = %d %s", w.Code, w.Body)
	}
}

// ---------- C30: WebAuthn só em HTTPS com domínio ou localhost ----------

func TestC30WebAuthnRefusedByIP(t *testing.T) {
	for _, c := range []struct {
		host, proto string
		want        bool
		rpid        string
	}{
		{"203.0.113.5", "https", false, ""},
		{"203.0.113.5:7070", "http", false, ""},
		{"127.0.0.1:7070", "http", false, ""},
		{"[::1]:7070", "http", false, ""},
		{"[2001:db8::1]", "https", false, ""},
		{"panel.example.com", "http", false, ""},
		{"panel.example.com", "https", true, "panel.example.com"},
		{"Panel.Example.com:8443", "https", true, "panel.example.com"},
		{"localhost:7070", "http", true, "localhost"},
		{"dokk.localhost:7070", "http", true, "dokk.localhost"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = c.host
		if c.proto == "https" {
			r.TLS = &tls.ConnectionState{}
		}
		_, rpid, ok := relyingParty(r)
		if ok != c.want || rpid != c.rpid {
			t.Errorf("%s://%s: ok=%v rpid=%q, quer %v %q", c.proto, c.host, ok, rpid, c.want, c.rpid)
		}
	}

	// Pelas rotas: por IP, registro e asserção são recusados e a UI é avisada;
	// o RP ID vem do host, nunca do corpo.
	p, c := twoFactorPanel(t)
	secret, _ := p.enroll(c, "operator")
	at := func(host, who, method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Host = host
		r.Header.Set("X-Dokk", "1")
		if who != "" {
			r.AddCookie(p.cookies[who])
		}
		w := httptest.NewRecorder()
		p.h.ServeHTTP(w, r)
		return w
	}
	stepUp := func() string {
		defer c.tick()
		return `{"password":"0123456789","code":"` + code(secret, c) + `","rpId":"evil.example","origin":"https://evil.example"}`
	}
	var status struct{ Webauthn bool }
	decode(t, at("203.0.113.5:7070", "operator", "GET", "/api/2fa", ""), &status)
	if status.Webauthn {
		t.Error("GET /api/2fa por IP diz que o WebAuthn está disponível")
	}
	if w := at("203.0.113.5:7070", "operator", "POST", "/api/2fa/webauthn/begin", stepUp()); w.Code != 400 {
		t.Errorf("registro por IP = %d %s", w.Code, w.Body)
	}
	if w := at("203.0.113.5:7070", "operator", "POST", "/api/2fa/webauthn/finish", `{"credential":{}}`); w.Code != 400 {
		t.Errorf("fim do registro por IP = %d %s", w.Code, w.Body)
	}
	ch, _ := p.password("10.0.0.9", "operator")
	for _, path := range []string{"/api/login/webauthn/begin", "/api/login/webauthn/finish"} {
		if w := at("203.0.113.5:7070", "", "POST", path, `{"challenge":"`+ch+`","credential":{}}`); w.Code != 400 {
			t.Errorf("%s por IP = %d %s", path, w.Code, w.Body)
		}
	}
	decode(t, at("localhost:7070", "operator", "GET", "/api/2fa", ""), &status)
	if !status.Webauthn {
		t.Error("GET /api/2fa em localhost diz que o WebAuthn não está disponível")
	}
	w := at("localhost:7070", "operator", "POST", "/api/2fa/webauthn/begin", stepUp())
	var opts struct {
		PublicKey struct {
			RP struct{ ID string }
		}
	}
	decode(t, w, &opts)
	if w.Code != 200 || opts.PublicKey.RP.ID != "localhost" {
		t.Errorf("registro em localhost = %d, rp.id %q (o corpo pedia evil.example): %s", w.Code, opts.PublicKey.RP.ID, w.Body)
	}
	// Sem a senha e o código, nem começa.
	if w := at("localhost:7070", "operator", "POST", "/api/2fa/webauthn/begin", `{"password":"0123456789"}`); w.Code != 403 {
		t.Errorf("registro sem código = %d", w.Code)
	}
}

// ---------- C31: o fluxo do login ----------

func TestC31PasswordAloneOpensNoSession(t *testing.T) {
	p, c := twoFactorPanel(t)
	secret, _ := p.enroll(c, "operator")
	ch, w := p.password("10.0.0.1", "operator")
	if w.Code != 200 || ch == "" || !strings.Contains(w.Body.String(), `"twoFactor":true`) {
		t.Fatalf("passo da senha = %d %s", w.Code, w.Body)
	}
	if len(w.Result().Cookies()) != 0 || w.Header().Get("Set-Cookie") != "" {
		t.Fatalf("o passo da senha mandou cookie: %v", w.Header())
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q", w.Header().Get("Cache-Control"))
	}
	// Sem cookie nada abre; e o desafio não é sessão nem token.
	get := func(cookie, bearerTok string) int {
		r := httptest.NewRequest("GET", "/api/apps", nil)
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
		}
		if bearerTok != "" {
			r.Header.Set("Authorization", "Bearer "+bearerTok)
		}
		rec := httptest.NewRecorder()
		p.h.ServeHTTP(rec, r)
		return rec.Code
	}
	for name, code := range map[string]int{"anônimo": get("", ""), "desafio como cookie": get(ch, ""), "desafio como token": get("", ch), "desafio como token dokk_": get("", tokenPrefix+ch)} {
		if code != 401 {
			t.Errorf("%s = %d, quer 401", name, code)
		}
	}
	if p.a.cookieUser(ch) != nil {
		t.Error("o desafio passou por cookie de sessão")
	}
	// Código errado: continua sem sessão.
	if w := p.from("10.0.0.1", "/api/login/2fa", `{"challenge":"`+ch+`","code":"000000"}`); w.Code != 401 || sessionOf(w) != nil {
		t.Errorf("código errado = %d %s", w.Code, w.Body)
	}
	w = p.from("10.0.0.1", "/api/login/2fa", `{"challenge":"`+ch+`","code":"`+code(secret, c)+`"}`)
	s := sessionOf(w)
	if w.Code != 200 || s == nil {
		t.Fatalf("segundo passo = %d %s", w.Code, w.Body)
	}
	if got := get(s.Value, ""); got != 200 {
		t.Errorf("com a sessão do segundo passo = %d", got)
	}
	// A sessão diz que há 2FA e com quais fatores.
	r := httptest.NewRequest("GET", "/api/session", nil)
	r.AddCookie(s)
	rec := httptest.NewRecorder()
	p.h.ServeHTTP(rec, r)
	var sess struct {
		TwoFactor, MustEnroll bool
		Factors               []string
	}
	decode(t, rec, &sess)
	if !sess.TwoFactor || sess.MustEnroll || len(sess.Factors) != 1 || sess.Factors[0] != "totp" {
		t.Errorf("sessão = %s", rec.Body)
	}
}

func TestChallengeCannotBeUsedAsSession(t *testing.T) {
	p, c := twoFactorPanel(t)
	secret, _ := p.enroll(c, "operator")
	u := p.a.byEmail("operator@x.co")
	ch := p.a.signChallenge(u)
	if p.a.cookieUser(ch) != nil {
		t.Error("desafio aceito como cookie")
	}
	// E o contrário: um cookie de sessão não serve de desafio.
	if p.a.challengeUser(p.cookies["operator"].Value) != nil {
		t.Error("cookie de sessão aceito como desafio")
	}
	if p.a.challengeUser(ch) == nil {
		t.Fatal("desafio recém-assinado recusado")
	}
	// Adulterado, de outro usuário, vencido ou depois de a chave mudar: não vale.
	other := p.a.signChallenge(p.a.byEmail("admin@x.co")) // admin não tem 2FA
	if p.a.challengeUser(other) != nil || p.a.challengeUser(ch[:len(ch)-2]+"AA") != nil || p.a.challengeUser("") != nil {
		t.Error("desafio inválido aceito")
	}
	c.t = c.t.Add(challengeTTL + time.Second)
	if p.a.challengeUser(ch) != nil {
		t.Error("desafio vencido aceito")
	}
	if w := p.from("10.0.0.1", "/api/login/2fa", `{"challenge":"`+ch+`","code":"`+code(secret, c)+`"}`); w.Code != 401 || sessionOf(w) != nil {
		t.Errorf("segundo passo com desafio vencido = %d", w.Code)
	}
	fresh := p.a.signChallenge(u)
	if _, err := p.a.setPassword(u.ID, "another-password"); err != nil {
		t.Fatal(err)
	}
	if p.a.challengeUser(fresh) != nil {
		t.Error("o desafio sobreviveu à troca da chave do usuário")
	}
}

func TestC31LimiterCoversSecondStep(t *testing.T) {
	// Por usuário: as falhas vêm de IPs diferentes e mesmo assim bloqueiam; um
	// IP novo com o código certo não entra, nem refazendo o passo da senha.
	p, c := twoFactorPanel(t)
	secret, recovery := p.enroll(c, "operator")
	for i := range maxLoginFails {
		ip := "10.1.0." + string(rune('1'+i))
		ch, _ := p.password(ip, "operator")
		if w := p.from(ip, "/api/login/2fa", `{"challenge":"`+ch+`","code":"000000"}`); w.Code != 401 {
			t.Fatalf("falha %d = %d %s", i, w.Code, w.Body)
		}
	}
	ch, w := p.password("10.2.0.1", "operator")
	if w.Code != 200 || ch == "" {
		t.Fatalf("passo da senha de um IP novo = %d %s", w.Code, w.Body)
	}
	for _, body := range []string{`"code":"` + code(secret, c) + `"`, `"code":"` + recovery[0] + `"`} {
		if w := p.from("10.2.0.1", "/api/login/2fa", `{"challenge":"`+ch+`",`+body+`}`); w.Code != 429 || sessionOf(w) != nil {
			t.Errorf("usuário bloqueado, %s = %d %s", body, w.Code, w.Body)
		}
	}
	if w := p.from("10.2.0.1", "/api/login/webauthn/begin", `{"challenge":"`+ch+`"}`); w.Code != 429 {
		t.Errorf("usuário bloqueado, chave de segurança = %d", w.Code)
	}
	// O bloqueio não gastou o código de recuperação nem atinge outro usuário.
	if n := len(p.a.byEmail("operator@x.co").Recovery); n != recoveryCodes {
		t.Errorf("códigos de recuperação = %d", n)
	}
	if _, w := p.password("10.2.0.1", "viewer"); w.Code != 200 || sessionOf(w) == nil {
		t.Errorf("outro usuário, de um IP limpo = %d", w.Code)
	}

	// Por IP: oito códigos errados de um IP bloqueiam o IP para o segundo
	// passo de qualquer usuário, e a senha certa não zera a contagem.
	p, c = twoFactorPanel(t)
	secret, _ = p.enroll(c, "operator")
	secret2, _ := p.enroll(c, "viewer")
	ch2, _ := p.password("10.3.0.1", "viewer")
	for i := range maxLoginFails {
		ch, w := p.password("10.3.0.1", "operator") // senha certa a cada volta
		if w.Code != 200 {
			t.Fatalf("senha %d = %d", i, w.Code)
		}
		// A última falha é com um desafio inválido: também conta.
		if i == maxLoginFails-1 {
			ch = "lixo"
		}
		if w := p.from("10.3.0.1", "/api/login/2fa", `{"challenge":"`+ch+`","code":"000000"}`); w.Code != 401 {
			t.Fatalf("falha %d = %d %s", i, w.Code, w.Body)
		}
	}
	if w := p.from("10.3.0.1", "/api/login/2fa", `{"challenge":"`+ch2+`","code":"`+code(secret2, c)+`"}`); w.Code != 429 {
		t.Errorf("IP bloqueado, outro usuário = %d %s", w.Code, w.Body)
	}
	if _, w := p.password("10.3.0.1", "operator"); w.Code != 429 {
		t.Errorf("IP bloqueado, passo da senha = %d", w.Code)
	}
	// De outro IP, o viewer (que não errou nada) entra.
	if w := p.from("10.4.0.1", "/api/login/2fa", `{"challenge":"`+ch2+`","code":"`+code(secret2, c)+`"}`); w.Code != 200 {
		t.Errorf("outro IP, outro usuário = %d %s", w.Code, w.Body)
	}
	_ = secret
}

// ---------- C32: sem reset por HTTP, MCP ou UI; a CLI local reseta ----------

func TestC32NoResetOverHTTPOrMCPOrUI(t *testing.T) {
	// Nenhuma rota muda a senha ou o 2FA de OUTRO usuário: as de /api/users só
	// trocam papel/acesso e removem; senha e 2FA só têm rota para o próprio.
	allowed := map[string]bool{"PUT /api/users/{id}": true, "DELETE /api/users/{id}": true, "GET /api/users": true}
	suspicious := regexp.MustCompile(`(?i)reset|recover-user|/users/.*(password|2fa|totp|webauthn|recovery)|/(password|2fa|totp)/\{`)
	for r := range routePatterns(t) {
		if strings.HasPrefix(strings.SplitN(r, " ", 2)[1], "/api/users") && !allowed[r] {
			t.Errorf("rota de usuários fora da lista conferida: %q", r)
		}
		if suspicious.MatchString(r) {
			t.Errorf("rota com cara de reset de outro usuário: %q", r)
		}
	}
	// PUT /api/users/{id} não aceita senha nem campos de 2FA.
	p, c := twoFactorPanel(t)
	p.enroll(c, "operator")
	before := *p.a.byEmail("operator@x.co")
	w := p.do("admin", "PUT", "/api/users/"+before.ID, `{"role":"member","grants":{"web":"operate"},"password":"hacked-hacked","totp-secret":"","security-keys":[],"recovery":[],"twoFactor":false}`)
	after := p.a.byEmail("operator@x.co")
	if w.Code != 200 || !bytes.Equal(before.Hash, after.Hash) || !after.has2FA() || len(after.Recovery) != recoveryCodes || !bytes.Equal(before.SessionKey, after.SessionKey) {
		t.Errorf("PUT /api/users mexeu em senha ou 2FA: %d", w.Code)
	}
	// As rotas de 2FA só agem em quem está logado: o admin não desliga o do operator.
	for _, path := range []string{"/api/2fa", "/api/2fa/webauthn/x"} {
		p.do("admin", "DELETE", path, `{"password":"0123456789","id":"`+before.ID+`","user":"`+before.ID+`","email":"operator@x.co"}`)
	}
	if !p.a.byEmail("operator@x.co").has2FA() {
		t.Error("o admin desligou o 2FA de outro usuário")
	}

	// MCP: nenhuma tool de usuário, senha ou 2FA.
	tool := regexp.MustCompile(`(?i)reset|password|2fa|totp|webauthn|two.?factor|recovery|user`)
	for _, tl := range mcpTools {
		// logs_policy_reset volta a retenção de logs ao padrão: nada de usuário.
		if name := tl["name"].(string); tool.MatchString(name) && name != "logs_policy_reset" {
			t.Errorf("tool do MCP com cara de gestão de usuário/2FA: %s", name)
		}
	}
	// UI: nenhuma chamada de API de reset, e nada de 2FA/senha em /api/users.
	call := regexp.MustCompile("(?i)/api/[^\"'` ]*(reset|users/[^\"'` ]*(password|2fa|totp))")
	files, _ := filepath.Glob("ui/src/pages/*.js")
	more, _ := filepath.Glob("ui/src/*.js")
	if len(files) < 8 {
		t.Fatalf("não achei as páginas da UI: %v", files)
	}
	for _, f := range append(files, more...) {
		b, _ := os.ReadFile(f)
		if m := call.Find(b); m != nil {
			t.Errorf("%s chama %s", f, m)
		}
	}
}

func TestC32CLIReset2FA(t *testing.T) {
	p, c := twoFactorPanel(t)
	secret, _ := p.enroll(c, "operator")
	tok := p.token("operator")
	data := filepath.Dir(p.a.path)
	var out, errOut bytes.Buffer
	cmd := &cli{stdout: &out, stderr: &errOut}
	if code := cmd.main(context.Background(), []string{"user", "reset-2fa", "nobody-here@x.co", "--data", data}); code != 1 {
		t.Fatalf("e-mail desconhecido = %d", code)
	}
	if code := cmd.main(context.Background(), []string{"user", "reset-2fa", "Operator@x.co", "--data", data}); code != 0 {
		t.Fatalf("reset-2fa = %d %s", code, errOut.String())
	}
	// O painel em execução vê na hora: sessão e token caem, o 2FA sumiu.
	for _, who := range []string{"operator", tok} {
		if code := p.do(who, "GET", "/api/apps", "").Code; code != 401 {
			t.Errorf("%.8s depois do reset-2fa = %d", who, code)
		}
	}
	u := p.a.byEmail("operator@x.co")
	if u.has2FA() || len(u.Recovery) != 0 || len(u.Keys) != 0 || len(u.TOTPPending) != 0 {
		t.Errorf("sobrou 2FA: %+v", u)
	}
	b, _ := os.ReadFile(p.a.path)
	if strings.Contains(string(b), "totp-secret") {
		t.Error("o segredo do TOTP continua no users.json")
	}
	// A senha é a mesma e agora basta ela; o código antigo não serve para nada.
	ch, w := p.password("10.0.0.1", "operator")
	if w.Code != 200 || ch != "" || sessionOf(w) == nil {
		t.Errorf("login depois do reset-2fa = %d %s", w.Code, w.Body)
	}
	_ = secret
	// Os outros usuários não são tocados; o token morto sai do arquivo na listagem.
	if code := p.do("admin", "GET", "/api/apps", "").Code; code != 200 {
		t.Errorf("admin depois do reset de outro = %d", code)
	}
}

// ---------- códigos de recuperação ----------

func TestRecoveryCodesSingleUseAndHashed(t *testing.T) {
	p, c := twoFactorPanel(t)
	secret, recovery := p.enroll(c, "operator")
	// No disco só o hash; nem os códigos nem o formato sem hífen.
	b, _ := os.ReadFile(p.a.path)
	for _, code := range recovery {
		if strings.Contains(string(b), code) || strings.Contains(string(b), normalizeRecovery(code)) {
			t.Fatalf("código de recuperação em claro no users.json")
		}
	}
	if u := p.a.byEmail("operator@x.co"); len(u.Recovery) != recoveryCodes || u.Recovery[0] != hashToken(normalizeRecovery(recovery[0])) {
		t.Errorf("hashes = %v", u.Recovery)
	}
	login := func(code string) int {
		ch, _ := p.password("10.0.0.1", "operator")
		return p.from("10.0.0.1", "/api/login/2fa", `{"challenge":"`+ch+`","code":"`+code+`"}`).Code
	}
	// Vale uma vez (com ou sem hífen, minúsculas); usado, some.
	if got := login(strings.ToLower(strings.ReplaceAll(recovery[0], "-", ""))); got != 200 {
		t.Fatalf("código de recuperação = %d", got)
	}
	if got := login(recovery[0]); got != 401 {
		t.Errorf("código de recuperação repetido = %d", got)
	}
	if n := len(p.a.byEmail("operator@x.co").Recovery); n != recoveryCodes-1 {
		t.Errorf("sobraram %d códigos", n)
	}
	// Gerar de novo (senha + código) troca todos: os antigos morrem.
	if w := p.do("operator", "POST", "/api/2fa/recovery", `{"password":"0123456789"}`); w.Code != 403 {
		t.Errorf("gerar sem código = %d", w.Code)
	}
	if w := p.do("operator", "POST", "/api/2fa/recovery", `{"password":"errada-errada","code":"`+code(secret, c)+`"}`); w.Code != 403 {
		t.Errorf("gerar com a senha errada = %d", w.Code)
	}
	var out struct{ Recovery []string }
	w := p.do("operator", "POST", "/api/2fa/recovery", `{"password":"0123456789","code":"`+code(secret, c)+`"}`)
	decode(t, w, &out)
	c.tick()
	if w.Code != 200 || len(out.Recovery) != recoveryCodes || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("gerar = %d %s", w.Code, w.Body)
	}
	if got := login(recovery[1]); got != 401 {
		t.Errorf("código antigo depois de gerar novos = %d", got)
	}
	if got := login(out.Recovery[9]); got != 200 {
		t.Errorf("código novo = %d", got)
	}
	// Token de API não mexe no 2FA (só a sessão do navegador).
	tok := p.token("operator")
	if w := p.do(tok, "POST", "/api/2fa/recovery", `{"password":"0123456789","code":"`+code(secret, c)+`"}`); w.Code != 403 {
		t.Errorf("gerar códigos por token = %d", w.Code)
	}
}

// ---------- QR e segredo ----------

func TestTOTPQROnlyForSelfNoStoreSecretNowhere(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	p, c := twoFactorPanel(t)

	// Sem inscrição pendente não há QR; anônimo e token não chegam nele.
	if w := p.do("operator", "GET", "/api/2fa/totp/qr", ""); w.Code != 404 {
		t.Errorf("QR sem inscrição = %d", w.Code)
	}
	w := p.do("operator", "POST", "/api/2fa/totp", "")
	var start struct{ Secret, Account string }
	decode(t, w, &start)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || start.Account != "operator@x.co" {
		t.Fatalf("início = %d %v %s", w.Code, w.Header(), w.Body)
	}
	secret, _ := b32.DecodeString(start.Secret)
	w = p.do("operator", "GET", "/api/2fa/totp/qr", "")
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || w.Header().Get("Cache-Control") != "no-store" || !bytes.HasPrefix(w.Body.Bytes(), []byte("\x89PNG")) {
		t.Errorf("QR = %d %v", w.Code, w.Header())
	}
	// O QR é de quem está logado: outro usuário (admin inclusive) não vê o do
	// operator, e não existe forma de pedir o de alguém.
	for _, who := range []string{"admin", "viewer"} {
		if w := p.do(who, "GET", "/api/2fa/totp/qr?user="+p.a.byEmail("operator@x.co").ID, ""); w.Code != 404 {
			t.Errorf("QR do operator pedido por %s = %d", who, w.Code)
		}
	}
	if w := p.do("", "GET", "/api/2fa/totp/qr", ""); w.Code != 401 {
		t.Errorf("QR anônimo = %d", w.Code)
	}
	if w := p.do(p.token("operator"), "GET", "/api/2fa/totp/qr", ""); w.Code != 403 {
		t.Errorf("QR por token = %d", w.Code)
	}
	// Só o primeiro código certo liga; errado não.
	if w := p.do("operator", "POST", "/api/2fa/totp/confirm", `{"code":"000000"}`); w.Code != 403 || p.a.byEmail("operator@x.co").has2FA() {
		t.Errorf("confirmação com código errado = %d", w.Code)
	}
	if w := p.do("operator", "POST", "/api/2fa/totp/confirm", `{"code":"`+code(secret, c)+`"}`); w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("confirmação = %d %s", w.Code, w.Body)
	}
	c.tick()
	// Ligado: o QR some e uma nova inscrição é recusada.
	if w := p.do("operator", "GET", "/api/2fa/totp/qr", ""); w.Code != 404 {
		t.Errorf("QR depois de ligado = %d", w.Code)
	}
	if w := p.do("operator", "POST", "/api/2fa/totp", ""); w.Code != 409 {
		t.Errorf("nova inscrição com 2FA ligado = %d", w.Code)
	}
	// Um login completo, para o log ter o que mostrar.
	ch, _ := p.password("10.0.0.1", "operator")
	p.from("10.0.0.1", "/api/login/2fa", `{"challenge":"`+ch+`","code":"000000"}`)
	p.from("10.0.0.1", "/api/login/2fa", `{"challenge":"`+ch+`","code":"`+code(secret, c)+`"}`)

	// O segredo não aparece em log nenhum, e nenhuma rota leva segredo no
	// caminho ou na query (só corpo de resposta e o QR).
	for _, s := range []string{start.Secret, string(secret), ch} {
		if strings.Contains(logs.String(), s) {
			t.Errorf("segredo no log: %s", logs.String())
		}
	}
	inURL := regexp.MustCompile(`(?i)secret|\{code\}|\{totp\}|\{otp\}|\?`)
	for r := range routePatterns(t) {
		if strings.Contains(r, "/2fa") && inURL.MatchString(r) {
			t.Errorf("rota de 2FA com segredo/código no caminho: %q", r)
		}
	}
	// A UI também não monta URL com o segredo: o QR é sempre o mesmo caminho.
	files, _ := filepath.Glob("ui/src/pages/*.js")
	qrURL := regexp.MustCompile("/api/2fa/totp/qr[^\"'`]")
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if m := qrURL.Find(b); m != nil {
			t.Errorf("%s monta a URL do QR com parâmetros: %s", f, m)
		}
	}
}

// ---------- mexer no 2FA pede senha + código ----------

func TestDisable2FANeedsPasswordAndCode(t *testing.T) {
	p, c := twoFactorPanel(t)
	secret, _ := p.enroll(c, "operator")
	on := func() bool { return p.a.byEmail("operator@x.co").has2FA() }
	for name, body := range map[string]string{
		"sem nada":     `{}`,
		"só a senha":   `{"password":"0123456789"}`,
		"só o código":  `{"code":"` + code(secret, c) + `"}`,
		"senha errada": `{"password":"errada-errada","code":"` + code(secret, c) + `"}`,
		"código ruim":  `{"password":"0123456789","code":"000000"}`,
	} {
		if w := p.do("operator", "DELETE", "/api/2fa", body); w.Code != 403 || !on() {
			t.Errorf("desligar %s = %d", name, w.Code)
		}
	}
	if w := p.do("operator", "DELETE", "/api/2fa", `{"password":"0123456789","code":"`+code(secret, c)+`"}`); w.Code != 200 || on() {
		t.Fatalf("desligar = %d %s", w.Code, w.Body)
	}
	if u := p.a.byEmail("operator@x.co"); len(u.Recovery) != 0 || len(u.Keys) != 0 {
		t.Errorf("sobrou fator: %+v", u)
	}
	// Sem 2FA, o login volta a ser só a senha.
	if _, w := p.password("10.0.0.1", "operator"); sessionOf(w) == nil {
		t.Errorf("login sem 2FA = %d %s", w.Code, w.Body)
	}
}

// ---------- 2FA exigido pelo admin ----------

func TestRequire2FA(t *testing.T) {
	p, c := twoFactorPanel(t)
	required := func() bool { return p.a.snapshot().Require2FA }
	// Só admin, e só quem já tem o próprio 2FA liga (não se tranca do lado de fora).
	if w := p.do("operator", "PUT", "/api/2fa/required", `{"required":true}`); w.Code != 403 || required() {
		t.Errorf("membro exigindo 2FA = %d", w.Code)
	}
	if w := p.do("admin", "PUT", "/api/2fa/required", `{"required":true}`); w.Code != 409 || required() {
		t.Errorf("admin sem 2FA exigindo = %d %s", w.Code, w.Body)
	}
	adminSecret, _ := p.enroll(c, "admin")
	tok := p.token("operator")
	if w := p.do(p.token("admin"), "PUT", "/api/2fa/required", `{"required":true}`); w.Code != 403 || required() {
		t.Errorf("exigir 2FA por token = %d", w.Code)
	}
	if w := p.do("admin", "PUT", "/api/2fa/required", `{"required":true}`); w.Code != 200 || !required() {
		t.Fatalf("admin com 2FA exigindo = %d %s", w.Code, w.Body)
	}
	var list struct {
		Require2FA bool `json:"require2fa"`
		Users      []struct {
			Email     string
			TwoFactor bool
		}
	}
	decode(t, p.do("admin", "GET", "/api/users", ""), &list)
	for _, u := range list.Users {
		if u.TwoFactor != (u.Email == "admin@x.co") {
			t.Errorf("indicador de 2FA de %s = %v", u.Email, u.TwoFactor)
		}
	}
	if !list.Require2FA {
		t.Error("GET /api/users não diz que o 2FA é exigido")
	}

	// Quem não tem 2FA entra com a senha, mas a sessão só serve para se
	// inscrever: toda outra rota é recusada no ponto único de acesso.
	_, w := p.password("10.0.0.1", "operator")
	s := sessionOf(w)
	if w.Code != 200 || s == nil {
		t.Fatalf("login de quem precisa se inscrever = %d %s", w.Code, w.Body)
	}
	p.cookies["restricted"] = s
	var sess struct{ TwoFactor, MustEnroll bool }
	decode(t, p.do("restricted", "GET", "/api/session", ""), &sess)
	if sess.TwoFactor || !sess.MustEnroll {
		t.Errorf("sessão restrita = %+v", sess)
	}
	// Todas as rotas do mapa (handlers de mentira: a decisão é do middleware).
	mux := http.NewServeMux()
	for pattern := range routePolicy {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	}
	all := p.a.middleware(mux)
	open := 0
	for pattern, need := range routePolicy {
		method, path, _ := strings.Cut(pattern, " ")
		path = strings.NewReplacer("{name}", "web", "{key}", "K", "{id}", "x", "{env}", "qa", "{action}", "restart").Replace(path)
		r := httptest.NewRequest(method, path, nil)
		r.AddCookie(s)
		w := httptest.NewRecorder()
		all.ServeHTTP(w, r)
		if need == accPublic || need == accEnroll {
			open++
			if w.Code != http.StatusNoContent {
				t.Errorf("%s com a sessão restrita = %d, deveria passar", pattern, w.Code)
			}
			continue
		}
		if w.Code != 403 || !strings.Contains(w.Body.String(), msgLang(langEN, "err.enrollRequired")) {
			t.Errorf("%s com a sessão restrita = %d %s", pattern, w.Code, w.Body)
		}
	}
	if open > 20 {
		t.Errorf("%d rotas abertas para a sessão restrita: confira routePolicy", open)
	}
	// No painel de verdade: a lista de apps é recusada.
	if w := p.do("restricted", "GET", "/api/apps", ""); w.Code != 403 {
		t.Errorf("GET /api/apps com a sessão restrita = %d", w.Code)
	}
	// O token do usuário que ainda não se inscreveu é recusado (e o do admin, que tem 2FA, não).
	if code := p.do(tok, "GET", "/api/apps", "").Code; code != 401 {
		t.Errorf("token de quem precisa se inscrever = %d", code)
	}
	if code := p.do(p.token("admin"), "GET", "/api/apps", "").Code; code != 200 {
		t.Errorf("token do admin com 2FA = %d", code)
	}
	// As rotas de inscrição passam; inscrito, tudo volta (sessão e token).
	if code := p.do("restricted", "GET", "/api/2fa", "").Code; code != 200 {
		t.Errorf("GET /api/2fa com a sessão restrita = %d", code)
	}
	p.enroll(c, "restricted")
	if code := p.do("restricted", "GET", "/api/apps", "").Code; code != 200 {
		t.Errorf("depois de se inscrever = %d", code)
	}
	if code := p.do(tok, "GET", "/api/apps", "").Code; code != 200 {
		t.Errorf("token depois de se inscrever = %d", code)
	}
	// Convite aceito com o 2FA exigido: a conta nasce com a sessão restrita.
	var inv struct{ URL string }
	decode(t, p.do("admin", "POST", "/api/invites", `{"role":"member","grants":{}}`), &inv)
	_, raw, _ := strings.Cut(inv.URL, "#")
	w = p.do("", "POST", "/api/invite/accept", `{"token":"`+raw+`","email":"new@x.co","password":"0123456789"}`)
	if p.cookies["new"] = sessionOf(w); p.cookies["new"] == nil {
		t.Fatalf("aceite do convite = %d %s", w.Code, w.Body)
	}
	if code := p.do("new", "GET", "/api/apps", "").Code; code != 403 {
		t.Errorf("conta nova sem 2FA = %d", code)
	}
	// O admin desliga a exigência (não precisa de 2FA para afrouxar).
	if w := p.do("admin", "PUT", "/api/2fa/required", `{"required":false}`); w.Code != 200 || required() {
		t.Errorf("desligar a exigência = %d", w.Code)
	}
	if code := p.do("new", "GET", "/api/apps", "").Code; code != 200 {
		t.Errorf("conta nova depois de a exigência cair = %d", code)
	}
	_ = adminSecret
}

// 4b: com 2FA ligado, trocar a senha pede a senha atual E um segundo fator
// (código do app, código de recuperação ou chave); sem 2FA, só a senha.
func TestPasswordChangeNeedsSecondFactor(t *testing.T) {
	p, c := twoFactorPanel(t)
	secret, recovery := p.enroll(c, "operator")
	hash := func() []byte { return p.a.byEmail("operator@x.co").Hash }
	before := hash()
	for name, tc := range map[string]struct {
		body string
		want int
	}{
		"sem fator":            {`{"current":"0123456789","password":"nova-senha-123"}`, 400},
		"código errado":        {`{"current":"0123456789","password":"nova-senha-123","code":"000000"}`, 403},
		"senha atual errada":   {`{"current":"errada-errada","password":"nova-senha-123","code":"` + code(secret, c) + `"}`, 403},
		"chave por http":       {`{"current":"0123456789","password":"nova-senha-123","credential":{}}`, 400},
		"recuperação inválida": {`{"current":"0123456789","password":"nova-senha-123","code":"xxxx-xxxx"}`, 403},
	} {
		if w := p.do("operator", "PUT", "/api/password", tc.body); w.Code != tc.want || !bytes.Equal(hash(), before) {
			t.Errorf("%s = %d %s", name, w.Code, w.Body)
		}
	}
	// A senha atual errada não gastou o código: ele ainda vale agora.
	if w := p.do("operator", "PUT", "/api/password", `{"current":"0123456789","password":"nova-senha-123","code":"`+code(secret, c)+`"}`); w.Code != 200 || bytes.Equal(hash(), before) {
		t.Fatalf("com TOTP = %d %s", w.Code, w.Body)
	}
	p.cookies["operator"] = &http.Cookie{Name: sessionCookie, Value: p.a.sign(p.a.byEmail("operator@x.co"), time.Now().Add(sessionTTL))}
	if w := p.do("operator", "PUT", "/api/password", `{"current":"nova-senha-123","password":"outra-senha-123","code":"`+recovery[0]+`"}`); w.Code != 200 {
		t.Fatalf("com código de recuperação = %d %s", w.Code, w.Body)
	}
	if n := len(p.a.byEmail("operator@x.co").Recovery); n != recoveryCodes-1 {
		t.Errorf("códigos de recuperação = %d", n)
	}
	// Sem 2FA: só a senha, como antes.
	if w := p.do("viewer", "PUT", "/api/password", `{"current":"0123456789","password":"nova-senha-123"}`); w.Code != 200 {
		t.Errorf("sem 2FA = %d %s", w.Code, w.Body)
	}
	// A cerimônia da chave existe só com sessão de navegador.
	if w := p.do("", "POST", "/api/password/webauthn/begin", ``); w.Code != 401 {
		t.Errorf("begin anônimo = %d", w.Code)
	}
}

// 4b: o limite por usuário do segundo fator, ao disparar, vira uma linha no
// log do painel com a conta e o IP (uma vez por janela).
func TestPerUserLimitIsLogged(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	p, c := twoFactorPanel(t)
	p.enroll(c, "operator")
	for i := range maxLoginFails + 2 {
		ip := "10.9.0." + strconv.Itoa(i+1)
		ch, _ := p.password(ip, "operator")
		p.from(ip, "/api/login/2fa", `{"challenge":"`+ch+`","code":"000000"}`)
	}
	lines := strings.Count(buf.String(), "limite de tentativas da conta operator@x.co")
	if lines != 1 || !strings.Contains(buf.String(), "IP 10.9.0.8") {
		t.Errorf("log = %d linhas:\n%s", lines, buf.String())
	}
}
