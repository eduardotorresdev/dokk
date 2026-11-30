package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// setTrusted troca a lista global de proxies confiáveis durante o teste.
func setTrusted(t *testing.T, list ...string) {
	t.Helper()
	pfx, _, ok := parseTrusted(list)
	if !ok {
		t.Fatalf("lista inválida: %v", list)
	}
	old := trusted.Load()
	trusted.Store(&pfx)
	t.Cleanup(func() { trusted.Store(old) })
}

// setTrustProxy confia no endereço de onde forged() e o httptest chegam.
func setTrustProxy(t *testing.T) { setTrusted(t, "198.51.100.0/24", "192.0.2.1") }

// forged é uma requisição para panel.example.com com cabeçalhos de proxy
// que qualquer cliente pode mandar.
func forged(method, path, body string, https bool) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "panel.example.com"
	r.RemoteAddr = "198.51.100.7:4000"
	r.Header.Set("X-Dokk", "1")
	r.Header.Set("X-Forwarded-Host", "evil.example")
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("X-Real-IP", "203.0.113.9")
	if https {
		r.TLS = &tls.ConnectionState{}
	}
	return r
}

// loginCookie faz o login do admin e devolve o cookie de sessão emitido.
func loginCookie(t *testing.T, p *panel, https bool) *http.Cookie {
	t.Helper()
	w := httptest.NewRecorder()
	p.h.ServeHTTP(w, forged("POST", "/api/login", `{"email":"admin@x.co","password":"0123456789"}`, https))
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookie {
			return c
		}
	}
	t.Fatalf("login = %d %s", w.Code, w.Body)
	return nil
}

func inviteURL(t *testing.T, p *panel) string {
	t.Helper()
	r := forged("POST", "/api/invites", `{"role":"member"}`, false)
	r.AddCookie(p.cookies["admin"])
	w := httptest.NewRecorder()
	p.h.ServeHTTP(w, r)
	var out struct{ URL string }
	json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != 200 {
		t.Fatalf("convite = %d %s", w.Code, w.Body)
	}
	return out.URL
}

func TestForwardedHeadersIgnoredWithoutTrustProxy(t *testing.T) {
	setTrusted(t)
	if got := publicOrigin(forged("GET", "/", "", false)); got != "http://panel.example.com" {
		t.Errorf("origem = %q", got)
	}
	if got := clientIP(forged("GET", "/", "", false)); got != "198.51.100.7" {
		t.Errorf("IP = %q", got)
	}
	// Sem TLS o X-Forwarded-Proto forjado não liga o WebAuthn; com TLS o RP
	// ID é o Host, não o X-Forwarded-Host.
	if _, _, ok := relyingParty(forged("GET", "/", "", false)); ok {
		t.Error("WebAuthn por http com X-Forwarded-Proto forjado")
	}
	if _, rpid, ok := relyingParty(forged("GET", "/", "", true)); !ok || rpid != "panel.example.com" {
		t.Errorf("RP ID = %q %v", rpid, ok)
	}

	p := newPanel(t)
	if u := inviteURL(t, p); !strings.HasPrefix(u, "http://panel.example.com/invite#") {
		t.Errorf("convite = %q", u)
	}
	if c := loginCookie(t, p, false); c.Secure {
		t.Error("cookie Secure por X-Forwarded-Proto forjado")
	}
	if c := loginCookie(t, p, true); !c.Secure {
		t.Error("cookie sem Secure em TLS")
	}
}

func TestForwardedHeadersHonoredWithTrustProxy(t *testing.T) {
	setTrustProxy(t)
	if got := publicOrigin(forged("GET", "/", "", false)); got != "https://evil.example" {
		t.Errorf("origem = %q", got)
	}
	if got := clientIP(forged("GET", "/", "", false)); got != "203.0.113.9" {
		t.Errorf("IP = %q", got)
	}
	if _, rpid, ok := relyingParty(forged("GET", "/", "", false)); !ok || rpid != "evil.example" {
		t.Errorf("RP ID = %q %v", rpid, ok)
	}
	p := newPanel(t)
	if u := inviteURL(t, p); !strings.HasPrefix(u, "https://evil.example/invite#") {
		t.Errorf("convite = %q", u)
	}
	if c := loginCookie(t, p, false); !c.Secure {
		t.Error("cookie sem Secure atrás do proxy em https")
	}
}

// Com a lista configurada, mas a conexão vindo de outro endereço, os
// cabeçalhos continuam ignorados.
func TestForwardedHeadersIgnoredFromUntrustedAddress(t *testing.T) {
	setTrusted(t, "10.0.0.0/8", "192.0.2.1")
	if got := publicOrigin(forged("GET", "/", "", false)); got != "http://panel.example.com" {
		t.Errorf("origem = %q", got)
	}
	if got := clientIP(forged("GET", "/", "", false)); got != "198.51.100.7" {
		t.Errorf("IP = %q", got)
	}
	if _, rpid, ok := relyingParty(forged("GET", "/", "", true)); !ok || rpid != "panel.example.com" {
		t.Errorf("RP ID = %q %v", rpid, ok)
	}
}

// X-Forwarded-For é lido da direita: o primeiro endereço que não é proxy
// confiável é o cliente; o que o cliente pôs à esquerda não conta.
func TestClientIPFromForwardedFor(t *testing.T) {
	setTrusted(t, "198.51.100.7", "10.0.0.0/8")
	for xff, want := range map[string]string{
		"203.0.113.9":                    "203.0.113.9",
		"6.6.6.6, 203.0.113.9":           "203.0.113.9",
		"6.6.6.6, 203.0.113.9, 10.1.2.3": "203.0.113.9",
		"lixo, 10.1.2.3":                 "10.1.2.3",
		"10.9.9.9, 10.1.2.3":             "10.9.9.9",
	} {
		r := forged("GET", "/", "", false)
		r.Header.Set("X-Forwarded-For", xff)
		if got := clientIP(r); got != want {
			t.Errorf("XFF %q: IP = %q, quero %q", xff, got, want)
		}
	}
}

// Sem proxy confiável, trocar X-Forwarded-For/X-Real-IP a cada tentativa
// não escapa do limite de logins por IP.
func TestForgedForwardedForDoesNotBypassLimiter(t *testing.T) {
	setTrusted(t)
	p := newPanel(t)
	code := 0
	for i := 0; i <= maxLoginFails; i++ {
		r := forged("POST", "/api/login", `{"email":"admin@x.co","password":"errada-errada"}`, false)
		r.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", i))
		r.Header.Set("X-Real-IP", fmt.Sprintf("192.0.2.%d", i))
		w := httptest.NewRecorder()
		p.h.ServeHTTP(w, r)
		code = w.Code
	}
	if code != http.StatusTooManyRequests {
		t.Errorf("tentativa %d = %d, quero 429", maxLoginFails+1, code)
	}
}

// A lista é só do admin, valida cada item e vale na hora.
func TestProxyConfigAPI(t *testing.T) {
	setTrusted(t)
	p := newPanel(t)
	for _, who := range []string{"operator", "viewer", "nobody"} {
		if w := p.do(who, "PUT", "/api/proxy", `{"trusted":["0.0.0.0/0"]}`); w.Code == 200 {
			t.Errorf("%s gravou a lista de proxies", who)
		}
		if w := p.do(who, "GET", "/api/proxy", ``); w.Code == 200 {
			t.Errorf("%s leu a lista de proxies", who)
		}
	}
	for _, bad := range []string{`{}`, `{"trusted":["x"]}`, `{"trusted":["10.0.0.1/33"]}`, `{"trusted":["fe80::1%eth0"]}`} {
		if w := p.do("admin", "PUT", "/api/proxy", bad); w.Code != 400 {
			t.Errorf("%s = %d %s", bad, w.Code, w.Body)
		}
	}
	if clientIP(forged("GET", "/", "", false)) != "198.51.100.7" {
		t.Fatal("lista inválida mudou algo")
	}
	w := p.do("admin", "PUT", "/api/proxy", `{"trusted":["198.51.100.7","10.1.2.3/8"]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `["198.51.100.7/32","10.0.0.0/8"]`) {
		t.Fatalf("PUT = %d %s", w.Code, w.Body)
	}
	if got := clientIP(forged("GET", "/", "", false)); got != "203.0.113.9" {
		t.Errorf("depois do PUT, IP = %q", got)
	}
	if w := p.do("admin", "GET", "/api/proxy", ``); !strings.Contains(w.Body.String(), "10.0.0.0/8") {
		t.Errorf("GET = %s", w.Body)
	}
	// Gravado no disco: o próximo start lê a mesma lista.
	if _, err := loadProxyConfig(p.a.dir); err != nil || !isTrustedProxy("10.200.0.1") {
		t.Errorf("recarga: %v", err)
	}
	if w := p.do("admin", "PUT", "/api/proxy", `{"trusted":[]}`); w.Code != 200 || isTrustedProxy("198.51.100.7") {
		t.Errorf("limpar = %d %s", w.Code, w.Body)
	}
}

// 4b/5b: X-Forwarded-* de um endereço fora da lista: um aviso no log a cada
// 10 min e, com a lista vazia e o par numa rede local ou privada, o endereço
// no /api/session do admin (banner), que some quando a lista é configurada ou
// os cabeçalhos param de chegar. De um par público, só o log.
func TestUntrustedForwardedWarns(t *testing.T) {
	setTrusted(t)
	proxyWarn.Lock()
	proxyWarn.seen, proxyWarn.logged, proxyWarn.from = time.Time{}, time.Time{}, ""
	proxyWarn.Unlock()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	p := newPanel(t)
	warning := func(who string) string {
		var s struct{ ProxyWarning string }
		json.Unmarshal(p.do(who, "GET", "/api/session", "").Body.Bytes(), &s)
		return s.ProxyWarning
	}
	if warning("admin") != "" {
		t.Fatal("aviso sem nenhum cabeçalho")
	}
	for range 3 {
		w := httptest.NewRecorder()
		p.h.ServeHTTP(w, forged("GET", "/api/session", "", false))
	}
	if n := strings.Count(buf.String(), "fora da lista de proxies confiáveis"); n != 1 || !strings.Contains(buf.String(), "dokk proxy set 198.51.100.7") {
		t.Errorf("log = %d linhas:\n%s", n, buf.String())
	}
	// Par público: qualquer cliente mandaria esses cabeçalhos; sem banner.
	if got := warning("admin"); got != "" {
		t.Errorf("banner para par público: %q", got)
	}
	for _, peer := range []string{"172.17.0.1", "10.0.3.4", "192.168.1.2", "127.0.0.1", "fd00::5", "::1"} {
		r := forged("GET", "/api/session", "", false)
		r.RemoteAddr = net.JoinHostPort(peer, "4000")
		p.h.ServeHTTP(httptest.NewRecorder(), r)
		if got := warning("admin"); got != peer {
			t.Errorf("par %s: aviso = %q", peer, got)
		}
	}
	r := forged("GET", "/api/session", "", false)
	r.RemoteAddr = "172.17.0.1:4000"
	p.h.ServeHTTP(httptest.NewRecorder(), r)
	if got := warning("operator"); got != "" {
		t.Errorf("membro vê o aviso: %q", got)
	}
	// Configurar a lista apaga o banner.
	setTrusted(t, "10.0.0.1")
	if got := warning("admin"); got != "" {
		t.Errorf("com a lista configurada: %q", got)
	}
	// Lista vazia de novo e os cabeçalhos pararam há mais de 10 min.
	setTrusted(t)
	proxyWarn.Lock()
	proxyWarn.seen = time.Now().Add(-proxyWarnEvery)
	proxyWarn.Unlock()
	if got := warning("admin"); got != "" {
		t.Errorf("tráfego sem cabeçalhos: %q", got)
	}
	// De um proxy confiável não há aviso.
	setTrusted(t, "198.51.100.7")
	buf.Reset()
	p.h.ServeHTTP(httptest.NewRecorder(), forged("GET", "/api/session", "", false))
	if buf.Len() != 0 {
		t.Errorf("aviso para proxy confiável: %s", buf.String())
	}
}
