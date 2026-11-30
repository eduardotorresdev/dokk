package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dokk/client"
	"dokk/swarm"
)

// testClientCA gera um certificado de CA (o PEM de uma CA de cliente).
func testClientCA(t *testing.T, cn string, notAfter time.Time) string {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn}, NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter, BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func mtlsBody(t *testing.T, m map[string]any) string {
	t.Helper()
	b, _ := json.Marshal(m)
	return string(b)
}

// API: valida, grava, mostra sem o PEM, recusa a CA na URL e a chave privada.
func TestMTLSRoutes(t *testing.T) {
	mux, _, _, client := apiFixture(t)
	ca := testClientCA(t, "BB Root", time.Now().Add(time.Hour))
	_, key := selfSigned(t, "x.example.com", time.Now().Add(time.Hour))

	w := call(mux, "GET", "/api/apps/web/mtls", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":false`) {
		t.Fatalf("GET sem config = %d %s", w.Code, w.Body)
	}
	ok := mtlsBody(t, map[string]any{"ca": ca, "paths": []string{"/api/pagamentos/"}, "cn": "api.webhook.bb.com.br"})
	w = call(mux, "PUT", "/api/apps/web/mtls", ok)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":true`) || strings.Contains(w.Body.String(), "BEGIN CERTIFICATE") || !strings.Contains(w.Body.String(), `"SUCCESS","NONE"`) {
		t.Fatalf("PUT = %d %s", w.Code, w.Body)
	}
	if info, _ := client.ShowMTLS(t.Context(), swarm.Ref{App: "web", Env: "prod"}); !info.Enabled || info.CN != "api.webhook.bb.com.br" {
		t.Fatalf("não gravou: %+v", info)
	}
	// A CA na URL é recusada antes de qualquer coisa.
	if w = call(mux, "PUT", "/api/apps/web/mtls?ca=x", ok); w.Code != 400 || !strings.Contains(w.Body.String(), "URL") {
		t.Fatalf("CA na URL = %d %s", w.Code, w.Body)
	}
	for name, tc := range map[string]struct {
		body string
		code int
		want string
	}{
		"sem corpo":        {``, 400, ""},
		"campo estranho":   {mtlsBody(t, map[string]any{"ca": ca, "verify_depth": 3}), 400, "unknown field"},
		"sem ca":           {mtlsBody(t, map[string]any{"paths": []string{"/a/"}}), 400, ""},
		"chave privada":    {mtlsBody(t, map[string]any{"ca": ca + string(key)}), 400, "private key"},
		"não é CA":         {mtlsBody(t, map[string]any{"ca": string(mustSelfSignedPEM(t))}), 400, "not a CA"},
		"PEM inválido":     {mtlsBody(t, map[string]any{"ca": "olá"}), 400, "could not read"},
		"vencida":          {mtlsBody(t, map[string]any{"ca": testClientCA(t, "Old", time.Now().Add(-time.Minute))}), 400, "expired"},
		"caminho ruim":     {mtlsBody(t, map[string]any{"ca": ca, "paths": []string{"/a/*"}}), 400, "invalid path"},
		"cn e subject":     {mtlsBody(t, map[string]any{"ca": ca, "paths": []string{"/a/"}, "cn": "x", "subject": "CN=x"}), 400, "not both"},
		"cn sem caminho":   {mtlsBody(t, map[string]any{"ca": ca, "cn": "x"}), 400, "at least one path"},
		"corpo gigante":    {mtlsBody(t, map[string]any{"ca": strings.Repeat("a", 400<<10)}), 413, ""},
		"app inexistente?": {ok, 200, ""},
	} {
		w := call(mux, "PUT", "/api/apps/web/mtls", tc.body)
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("%s = %d %s", name, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), "BEGIN ") || strings.Contains(w.Body.String(), "PRIVATE KEY") {
			t.Errorf("%s: a resposta traz PEM: %s", name, w.Body)
		}
	}
	// Os erros não desfazem a config válida que já estava lá.
	if info, _ := client.ShowMTLS(t.Context(), swarm.Ref{App: "web", Env: "prod"}); !info.Enabled {
		t.Fatal("um pedido recusado apagou a config")
	}
	w = call(mux, "DELETE", "/api/apps/web/mtls", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":false`) {
		t.Fatalf("DELETE = %d %s", w.Code, w.Body)
	}
}

func mustSelfSignedPEM(t *testing.T) []byte {
	crt, _ := selfSigned(t, "leaf.example.com", time.Now().Add(time.Hour))
	return crt
}

// Só admin: o membro (mesmo com a app liberada para operar) não toca no mTLS.
func TestMTLSRoutesAreAdminOnly(t *testing.T) {
	for _, m := range []string{"GET", "PUT", "DELETE"} {
		if got := routePolicy[m+" /api/apps/{name}/mtls"]; got != accAdmin {
			t.Errorf("%s /mtls = %v, quer admin", m, got)
		}
	}
}

func writeFileT(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// `dokk mtls` roda no servidor, direto no swarm local (sem cliente HTTP).
func TestMTLSCLIIsLocal(t *testing.T) {
	t.Setenv("DOKK_URL", "")
	t.Setenv("DOKK_TOKEN", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	service := fmt.Sprintf(`[{"ID":"id","Spec":{"Name":"web-qa","Labels":{"dokk.app":"web","dokk.env":"qa",%q:"web.example.com"},"TaskTemplate":{"ContainerSpec":{}}}}]`, swarm.LabelDomains)
	docker := &scriptRunner{rules: map[string]string{
		"docker service ls":      "web-qa 1/1\n",
		"docker service inspect": service,
		"docker inspect":         "ERR:no such container",
	}}
	data, files := t.TempDir(), t.TempDir()
	run := func(args ...string) cliRun {
		var out, errb bytes.Buffer
		c := &cli{
			stdout: &out, stderr: &errb, stdin: strings.NewReader(""), out: term{now: fixedNow}, err: term{now: fixedNow},
			swarmRunner: docker,
			newClient: func() (*client.Client, error) {
				t.Errorf("mtls %v pediu o cliente HTTP", args)
				return nil, client.ErrNotLoggedIn
			},
		}
		code := c.main(context.Background(), append(append([]string{"mtls"}, args...), "--env", "qa", "--data", data))
		return cliRun{out.String(), errb.String(), code}
	}
	root := testClientCA(t, "BB Root", time.Now().Add(time.Hour))
	inter := testClientCA(t, "BB Inter", time.Now().Add(time.Hour))
	caFile := writeFileT(t, files, "bb.cer", "# cadeia\n"+inter+root)
	_, key := selfSigned(t, "web.example.com", time.Now().Add(time.Hour))
	keyFile := writeFileT(t, files, "with-key.pem", root+string(key))
	leafFile := writeFileT(t, files, "leaf.pem", string(mustSelfSignedPEM(t)))
	oldFile := writeFileT(t, files, "old.pem", testClientCA(t, "Old", time.Now().Add(-time.Minute)))
	installed := filepath.Join(data, "caddy", "certs", "web-qa.ca.pem")

	for name, args := range map[string][]string{
		"sem --ca":       {"set", "web", "--path", "/a/"},
		"app inválida":   {"set", "Web!", "--ca", caFile},
		"sem subcomando": {"web"},
		"desconhecido":   {"upload", "web"},
	} {
		if r := run(args...); r.code != 2 {
			t.Errorf("%s: %+v", name, r)
		}
	}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"arquivo inexistente": {[]string{"set", "web", "--ca", filepath.Join(files, "nope.pem")}, "Não consegui ler a CA"},
		"chave privada":       {[]string{"set", "web", "--ca", keyFile}, "chave privada"},
		"não é CA":            {[]string{"set", "web", "--ca", leafFile}, "não é de uma CA"},
		"vencida":             {[]string{"set", "web", "--ca", oldFile}, "expirou"},
		"caminho ruim":        {[]string{"set", "web", "--ca", caFile, "--path", "/a/*"}, "caminho inválido"},
		"cn e subject":        {[]string{"set", "web", "--ca", caFile, "--path", "/a/", "--cn", "x", "--subject", "CN=x"}, "não os dois"},
	} {
		if r := run(tc.args...); r.code != 1 || !strings.Contains(r.stderr, tc.want) || strings.Contains(r.stderr+r.stdout, "PRIVATE") {
			t.Errorf("%s: %+v", name, r)
		}
	}
	if _, err := os.Stat(installed); err == nil {
		t.Fatal("CA recusada foi instalada")
	}
	if r := run("set", "web", "--ca", caFile, "--path", "/api/pagamentos/", "--path", "/hook", "--cn", "api.webhook.bb.com.br"); r.code != 0 {
		t.Fatalf("set: %+v", r)
	}
	if st, err := os.Stat(installed); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("%s: %v %v", installed, st, err)
	}
	if b, _ := os.ReadFile(filepath.Join(data, "caddy", "etc", "Caddyfile")); !strings.Contains(string(b), "path /api/pagamentos/* /hook*") || !strings.Contains(string(b), "CN=api\\.webhook\\.bb\\.com\\.br") {
		t.Errorf("Caddyfile:\n%s", b)
	}
	r := run("show", "web", "--json")
	var info swarm.MTLSInfo
	if json.Unmarshal([]byte(r.stdout), &info) != nil || r.code != 0 || !info.Enabled || len(info.CAs) != 2 || strings.Join(info.Paths, " ") != "/api/pagamentos/ /hook" || info.CN != "api.webhook.bb.com.br" || strings.Contains(r.stdout, "BEGIN") {
		t.Errorf("show --json: %+v", r)
	}
	if r := run("show", "web"); r.code != 0 || !strings.Contains(r.stdout, "CN=api.webhook.bb.com.br") || !strings.Contains(r.stdout, "SUCCESS | NONE") {
		t.Errorf("show: %+v", r)
	}
	if r := run("remove", "web"); r.code != 0 {
		t.Errorf("remove: %+v", r)
	}
	if _, err := os.Stat(installed); err == nil {
		t.Error("remove deixou o arquivo")
	}
	if r := run("show", "web"); r.code != 0 || !strings.Contains(r.stdout, "desligado") {
		t.Errorf("show depois de remover: %+v", r)
	}
}

// MCP: as mesmas regras da API (fala com ela), a CA por arquivo ou conteúdo, e
// uma chave privada no arquivo é recusada sem aparecer na resposta.
func TestMTLSMCP(t *testing.T) {
	mux, run, _, sc := apiFixture(t)
	run.mu.Lock()
	run.rules["docker service inspect web-qa"] = strings.Replace("["+svc("qa", "n1")+"]", `"dokk.app"`, `"dokk.domains":"web.example.com","dokk.app"`, 1)
	run.rules["docker inspect"] = "ERR:no such container"
	run.mu.Unlock()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	dir := t.TempDir()
	root := testClientCA(t, "BB Root", time.Now().Add(time.Hour))
	_, key := selfSigned(t, "web.example.com", time.Now().Add(time.Hour))
	caFile := writeFileT(t, dir, "bb.cer", root)
	keyFile := writeFileT(t, dir, "k.pem", root+string(key))
	tool := func(id int, name string, args map[string]any) string {
		args["app"], args["env"] = "web", "qa"
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
		return string(b)
	}
	call1 := func(id int, name string, args map[string]any) (string, bool) {
		r := byID(mcpRun(t, &mcpServer{client: &client.Client{URL: srv.URL, Token: "t"}}, tool(id, name, args)), float64(id))["result"].(map[string]any)
		txt := r["content"].([]any)[0].(map[string]any)["text"].(string)
		if strings.Contains(txt, "PRIVATE KEY") || strings.Contains(txt, "BEGIN ") {
			t.Errorf("%s devolveu PEM: %s", name, txt)
		}
		return txt, r["isError"] == true
	}
	for id, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"ca_file": keyFile}, "private key"},
		{map[string]any{"ca_file": filepath.Join(dir, "nope")}, "nope"},
		{map[string]any{}, "ca_file"},
		{map[string]any{"ca_file": caFile, "paths": []string{"/a/*"}}, "invalid path"},
	} {
		if txt, isErr := call1(id, "set_mtls", tc.args); !isErr || !strings.Contains(txt, tc.want) {
			t.Errorf("set_mtls %v = %q, quer erro com %q", tc.args, txt, tc.want)
		}
	}
	if txt, isErr := call1(10, "set_mtls", map[string]any{"ca_file": caFile, "paths": []string{"/api/pagamentos/"}, "cn": "api.webhook.bb.com.br"}); isErr || !strings.Contains(txt, "mtls: ligado") || !strings.Contains(txt, "CN=api.webhook.bb.com.br") {
		t.Errorf("set_mtls = %q", txt)
	}
	if txt, isErr := call1(11, "show_mtls", map[string]any{}); isErr || !strings.Contains(txt, "/api/pagamentos/") || !strings.Contains(txt, "SUCCESS | NONE") {
		t.Errorf("show_mtls = %q", txt)
	}
	if txt, isErr := call1(12, "set_mtls", map[string]any{"ca": root}); isErr || !strings.Contains(txt, "mtls: ligado") {
		t.Errorf("set_mtls ca inline = %q", txt)
	}
	if txt, isErr := call1(13, "remove_mtls", map[string]any{}); isErr || !strings.Contains(txt, "desligado") {
		t.Errorf("remove_mtls = %q", txt)
	}
	if info, _ := sc.ShowMTLS(t.Context(), swarm.Ref{App: "web", Env: "qa"}); info.Enabled {
		t.Error("remove_mtls não removeu")
	}
}
