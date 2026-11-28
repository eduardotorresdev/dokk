package main

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func setTrustProxy(t *testing.T) {
	t.Helper()
	old := trustProxy
	trustProxy = true
	t.Cleanup(func() { trustProxy = old })
}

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
