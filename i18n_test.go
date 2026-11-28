package main

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"dokk/swarm"
)

func TestNormalizeLang(t *testing.T) {
	for in, want := range map[string]string{
		"pt": "pt-BR", "pt-PT": "pt-BR", "PT_br": "pt-BR",
		"es-419": "es", " es ": "es",
		"en-GB": "en", "EN": "en",
		"fr": "", "": "",
	} {
		if got := normalizeLang(in); got != want {
			t.Errorf("normalizeLang(%q) = %q, quer %q", in, got, want)
		}
	}
}

func TestRequestLang(t *testing.T) {
	cases := []struct{ dokk, accept, want string }{
		{"es", "pt", "es"},
		{"xx", "pt-PT", "pt-BR"},
		{"", "fr-FR,fr;q=0.9,es;q=0.8", "es"},
		{"", "en;q=0.5, es;q=0.9", "es"},
		{"", "de", "en"},
		{"", "*", "en"},
		{"", "", "en"},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		if c.dokk != "" {
			r.Header.Set("X-Dokk-Lang", c.dokk)
		}
		if c.accept != "" {
			r.Header.Set("Accept-Language", c.accept)
		}
		if got := requestLang(r); got != c.want {
			t.Errorf("X-Dokk-Lang %q, Accept-Language %q = %q, quer %q", c.dokk, c.accept, got, c.want)
		}
	}
}

var verbRe = regexp.MustCompile(`%[-+# 0-9.]*[a-zA-Z%]`)

// O catálogo tem as mesmas chaves nos três idiomas, sem valor vazio e com os
// mesmos verbos de formatação, na mesma ordem.
func TestCatalogComplete(t *testing.T) {
	if len(catalog) != len(langs) {
		t.Fatalf("catálogo com %d idiomas, quer %d", len(catalog), len(langs))
	}
	for _, l := range langs {
		if catalog[l] == nil {
			t.Fatalf("idioma %s ausente do catálogo", l)
		}
	}
	for key, en := range catalog[langEN] {
		want := verbRe.FindAllString(en, -1)
		for _, l := range langs {
			v, ok := catalog[l][key]
			switch {
			case !ok:
				t.Errorf("%s: falta %q", l, key)
			case v == "":
				t.Errorf("%s: %q vazio", l, key)
			case !slices.Equal(verbRe.FindAllString(v, -1), want):
				t.Errorf("%s: %q com verbos %v, en tem %v", l, key, verbRe.FindAllString(v, -1), want)
			}
		}
	}
	for _, l := range langs {
		for key := range catalog[l] {
			if _, ok := catalog[langEN][key]; !ok {
				t.Errorf("%s: %q não existe em en", l, key)
			}
		}
	}
}

func TestMsgFallback(t *testing.T) {
	if got := msgLang("xx", "err.appNotFound"); got != "app not found" {
		t.Errorf("idioma desconhecido = %q", got)
	}
	if got := msgLang(langPT, "nao.existe"); got != "nao.existe" {
		t.Errorf("chave desconhecida = %q", got)
	}
	if got := msgLang(langES, "err.invalidEnvKey", "X"); got != "variable inválida: X" {
		t.Errorf("com argumento = %q", got)
	}
}

// Todo erro tipado do swarm sai traduzido nos três idiomas (nunca o texto
// técnico em inglês) e com um status que não é o 502 genérico.
func TestSwarmErrorsTranslated(t *testing.T) {
	cases := []struct {
		err    error
		status int
		pt     string
	}{
		{&swarm.EnvNotFoundError{App: "web", Env: "stg", Available: []string{"prod", "qa"}}, 404, "ambiente stg não encontrado (disponíveis: prod, qa)"},
		{&swarm.EnvNotFoundError{App: "ghost", Env: "prod"}, 404, "app não encontrada"},
		{&swarm.EnvExistsError{App: "web", Env: "qa"}, 409, "o ambiente qa já existe"},
		{&swarm.DeployRolledBackError{Service: "web-prod", Message: "task caiu"}, 422, "a versão anterior continua no ar (task caiu)"},
		{&swarm.DeployFailedError{Service: "web-prod", Message: "no such image"}, 422, "a app não subiu (no such image); nada estava no ar antes"},
		{&swarm.CaddyConfigError{Output: "linha 3"}, 422, "o Caddy recusou a configuração; a anterior continua valendo (linha 3)"},
		{&swarm.NetworkInUseError{Network: "shared", Apps: []string{"web/qa"}}, 409, "a rede shared está em uso por web/qa"},
		{&swarm.NetworkNotFoundError{Network: "x"}, 404, "rede x não encontrada"},
		{&swarm.InvalidNameError{Kind: "network", Name: "dokk-x"}, 400, "nome de rede inválido"},
		{&swarm.InvalidNameError{Kind: "outro", Name: "x y"}, 400, "nome inválido: x y"},
		{&swarm.CertError{Reason: "mismatch"}, 400, "o certificado e a chave não combinam"},
		{&swarm.CertError{Reason: "expired", Detail: "2020-01-01"}, 400, "o certificado expirou: 2020-01-01"},
		{&swarm.VersionNotFoundError{App: "web", Env: "prod", ID: "v9"}, 404, "versão v9 não encontrada"},
		{errors.New("stderr do docker"), 502, "stderr do docker"},
	}
	for _, c := range cases {
		err := fmt.Errorf("contexto: %w", c.err)
		if got := errStatus(err); got != c.status {
			t.Errorf("errStatus(%v) = %d, quer %d", c.err, got, c.status)
		}
		if got := errMsg(langPT, err); !strings.Contains(got, c.pt) {
			t.Errorf("errMsg(pt, %v) = %q, quer %q", c.err, got, c.pt)
		}
		if c.status == 502 {
			continue
		}
		seen := map[string]bool{}
		for _, l := range langs {
			got := errMsg(l, c.err)
			if seen[got] {
				t.Errorf("errMsg(%s, %v) = %q: sem tradução própria", l, c.err, got)
			}
			seen[got] = true
		}
	}
}

func TestErrMsg(t *testing.T) {
	cases := []struct {
		lang string
		err  error
		want string
	}{
		{langPT, &swarm.ConfigSetError{Keys: []string{"A", "B"}}, "não foi possível salvar as variáveis A B"},
		{langEN, fmt.Errorf("x: %w", &swarm.RegistryStatusError{Status: "401 Unauthorized"}), "the registry answered 401 Unauthorized"},
		{langES, &swarm.RegistryLoginError{Server: "ghcr.io", Stderr: "denied"}, "falló el inicio de sesión en ghcr.io: denied"},
		{langEN, swarm.ErrNoVersion, "Docker is installed but did not respond"},
		{langEN, errors.New("stderr do docker"), "stderr do docker"},
	}
	for _, c := range cases {
		if got := errMsg(c.lang, c.err); got != c.want {
			t.Errorf("errMsg(%s, %v) = %q, want %q", c.lang, c.err, got, c.want)
		}
	}
}
