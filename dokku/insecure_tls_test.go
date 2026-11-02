package dokku

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestInsecureTLSOnlyForConfiguredHost(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	t.Cleanup(func() { SetInsecureTLSHost(nil) })
	hc := &http.Client{Transport: TLSTransport}

	// Padrão: certificado autoassinado é recusado.
	if _, err := hc.Get(srv.URL); err == nil {
		t.Fatal("sem opt-in o certificado inválido devia falhar")
	}
	// Outro host liberado: continua recusando.
	SetInsecureTLSHost(func() string { return "gitlab.example.com" })
	if _, err := hc.Get(srv.URL); err == nil {
		t.Fatal("bypass vale só para o host configurado")
	}
	SetInsecureTLSHost(func() string { return "127.0.0.1" })
	res, err := hc.Get(srv.URL)
	if err != nil {
		t.Fatalf("host liberado devia passar: %v", err)
	}
	res.Body.Close()
}

func TestInsecureTLSFor(t *testing.T) {
	t.Cleanup(func() { SetInsecureTLSHost(nil) })
	if InsecureTLSFor("gitlab.fiema.org.br") {
		t.Fatal("desligado por padrão")
	}
	SetInsecureTLSHost(func() string { return "gitlab.fiema.org.br" })
	for h, want := range map[string]bool{
		"gitlab.fiema.org.br": true, "GITLAB.fiema.org.br": true, "registry.gitlab.fiema.org.br": true,
		"evilgitlab.fiema.org.br": false, "fiema.org.br": false, "gitlab.com": false,
	} {
		if InsecureTLSFor(h) != want {
			t.Errorf("InsecureTLSFor(%q) != %v", h, want)
		}
	}
	SetInsecureTLSHost(func() string { return "" })
	if InsecureTLSFor("") {
		t.Fatal("host vazio não libera nada")
	}
}
