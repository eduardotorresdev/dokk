package swarm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testCA gera um certificado: de CA (isCA) ou folha, assinado por parent.
func testCA(t *testing.T, cn string, isCA bool, notBefore, notAfter time.Time) (der []byte, pemOut string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn}, NotBefore: notBefore, NotAfter: notAfter, BasicConstraintsValid: true, IsCA: isCA}
	if isCA {
		tpl.KeyUsage = x509.KeyUsageCertSign
	}
	der, err = x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	must(t, err)
	return der, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestParseClientCA(t *testing.T) {
	now := time.Now()
	_, root := testCA(t, "Root", true, now.Add(-time.Hour), now.Add(time.Hour))
	_, inter := testCA(t, "Inter", true, now.Add(-time.Hour), now.Add(time.Hour))
	_, leaf := testCA(t, "api.webhook.bb.com.br", false, now.Add(-time.Hour), now.Add(time.Hour))
	_, old := testCA(t, "Old", true, now.Add(-2*time.Hour), now.Add(-time.Hour))
	_, future := testCA(t, "Future", true, now.Add(time.Hour), now.Add(2*time.Hour))
	_, key := selfSigned(t, []string{"x.example.com"}, now.Add(time.Hour))

	got, certs, err := ParseClientCA([]byte("# bb.cer\n"+inter+"\ntexto solto\n"+root+inter), now)
	if err != nil || len(certs) != 2 || strings.Count(got, "BEGIN CERTIFICATE") != 2 || strings.Contains(got, "texto") || !certs[0].Root && !certs[1].Root {
		t.Fatalf("cadeia: %v %v\n%s", err, certs, got)
	}
	for name, tc := range map[string]struct{ in, reason string }{
		"vazio":      {"", "empty"},
		"lixo":       {"isto não é PEM", "parse"},
		"folha":      {leaf, "not-ca"},
		"vencida":    {old, "expired"},
		"futura":     {future, "not-yet-valid"},
		"chave":      {root + string(key), "key"},
		"quebrado":   {root + "-----BEGIN CERTIFICATE-----\nAAAA\n", "parse"},
		"bloco ruim": {"-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n", "parse"},
		"outro tipo": {"-----BEGIN PUBLIC KEY-----\nAAAA\n-----END PUBLIC KEY-----\n", "parse"},
		"grande":     {strings.Repeat("a", MaxMTLSCA+1), "too-big"},
	} {
		var me *MTLSError
		if _, _, err := ParseClientCA([]byte(tc.in), now); !errors.As(err, &me) || me.Reason != tc.reason {
			t.Errorf("%s: %v", name, err)
		} else if strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("%s: o erro cita a chave: %v", name, err)
		}
	}
	var many strings.Builder
	for i := 0; i <= MaxMTLSCerts; i++ {
		_, p := testCA(t, "CA", true, now.Add(-time.Hour), now.Add(time.Hour))
		many.WriteString(p)
	}
	if _, _, err := ParseClientCA([]byte(many.String()), now); err == nil || !strings.Contains(err.Error(), "too-many") {
		t.Errorf("muitos certificados: %v", err)
	}
}

func TestBuildMTLSValidation(t *testing.T) {
	now := time.Now()
	_, ca := testCA(t, "Root", true, now.Add(-time.Hour), now.Add(time.Hour))
	ok, _, err := buildMTLS([]byte(ca), []string{"/b/", "/a", "/b/"}, "api.webhook.bb.com.br", "", now)
	if err != nil || strings.Join(ok.Paths, " ") != "/a /b/" || ok.CN != "api.webhook.bb.com.br" {
		t.Fatalf("ok: %+v %v", ok, err)
	}
	long := make([]string, MaxMTLSPaths+1)
	for i := range long {
		long[i] = "/p" + string(rune('a'+i%26)) + strings.Repeat("x", i)
	}
	for name, tc := range map[string]struct {
		paths       []string
		cn, subject string
		reason      string
	}{
		"sem barra":     {[]string{"api"}, "", "", "path"},
		"curinga":       {[]string{"/api/*"}, "", "", "path"},
		"escape":        {[]string{"/api/%2e%2e/"}, "", "", "path"},
		"dois pontos":   {[]string{"/api/../x"}, "", "", "path"},
		"ponto":         {[]string{"/api/./x"}, "", "", "path"},
		"barras":        {[]string{"/api//x"}, "", "", "path"},
		"espaço":        {[]string{"/a b"}, "", "", "path"},
		"chave":         {[]string{"/a{b}"}, "", "", "path"},
		"quebra":        {[]string{"/a\nrespond 200"}, "", "", "path"},
		"muitos":        {long, "", "", "paths-count"},
		"cn e subject":  {[]string{"/a"}, "x", "CN=x", "filter-both"},
		"cn ruim":       {[]string{"/a"}, "a`b", "", "cn"},
		"cn curinga":    {[]string{"/a"}, "*.bb.com.br", "", "cn"},
		"cn regex":      {[]string{"/a"}, "a|b", "", "cn"},
		"subject ruim":  {[]string{"/a"}, "", "sem igual", "subject"},
		"subject crase": {[]string{"/a"}, "", "CN=a`b", "subject"},
		"subject chave": {[]string{"/a"}, "", "CN=x} {", "subject"},
		"cn sem path":   {nil, "api.webhook.bb.com.br", "", "filter"},
	} {
		var me *MTLSError
		if _, _, err := buildMTLS([]byte(ca), tc.paths, tc.cn, tc.subject, now); !errors.As(err, &me) || me.Reason != tc.reason {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestGenerateCaddyfileMTLS(t *testing.T) {
	m := &MTLS{CA: "x", Paths: []string{"/api/pagamentos/", "/hook"}, CN: "api.webhook.bb.com.br"}
	got := GenerateCaddyfile([]site{
		{Service: "seletivos-prod", Domains: []string{"s.example.com"}, Port: "80", MTLS: m},
		{Service: "custom-prod", Domains: []string{"c.example.com"}, Cert: "/certs/custom-prod.crt", Key: "/certs/custom-prod.key", MTLS: &MTLS{CA: "x", Subject: "CN=a,O=b c", Paths: []string{"/p"}}},
		{Service: "livre-prod", Domains: []string{"l.example.com"}, MTLS: &MTLS{CA: "x"}},
		{Service: "outro-prod", Domains: []string{"o.example.com"}},
	}, "")
	for _, want := range []string{
		"s.example.com {\n\ttls {\n\t\tclient_auth {\n\t\t\tmode verify_if_given\n\t\t\ttrust_pool file /certs/seletivos-prod.ca.pem\n\t\t}\n\t}\n\troute {\n" + stripHeaders,
		"\t\tmap {http.request.tls.client.certificate_der_base64} {dokk_verify} {\n\t\t\t~^$ NONE\n\t\t\tdefault SUCCESS\n\t\t}\n\t\trequest_header X-Client-Verify {dokk_verify}\n",
		"\t\trequest_header @dokk_cert X-Client-S-DN {http.request.tls.client.subject}\n",
		"`~(?:^|[^\\\\],)CN=api\\.webhook\\.bb\\.com\\.br(?:,|$)` yes",
		"\t\t@dokk_deny {\n\t\t\tpath /api/pagamentos/* /hook*\n\t\t\tnot vars {dokk_filter} yes\n\t\t}\n\t\trespond @dokk_deny \"client certificate required\" 403\n",
		// contornos de caminho cru (;, \\, segmentos . e ..) sem certificado bom
		"\t\t@dokk_raw {\n\t\t\tnot vars {dokk_filter} yes\n\t\t\texpression `{http.request.uri}.matches('" + rawPathRe + "')`\n\t\t}\n\t\trespond @dokk_raw \"client certificate required\" 403\n" + routeGuard("seletivos-prod") + "\t\treverse_proxy {file./etc/caddy/routes/seletivos-prod}:80",
		"c.example.com {\n\ttls /certs/custom-prod.crt /certs/custom-prod.key {\n\t\tclient_auth {",
		"`~^CN=a,O=b c$` yes",
		// sem caminhos: só os cabeçalhos, nada a negar
		"trust_pool file /certs/livre-prod.ca.pem",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("faltou %q em:\n%s", want, got)
		}
	}
	// livre-prod não tem caminho: nenhuma regra de negar. O outro domínio nunca
	// ganha client_auth nem as regras.
	block := func(host string) string {
		i := strings.Index(got, host+" {")
		return got[i : i+strings.Index(got[i:], "\n}\n")]
	}
	if b := block("o.example.com"); strings.Contains(b, "client_auth") || strings.Contains(b, "dokk_verify") || strings.Contains(b, "dokk_deny") || strings.Contains(b, "dokk_raw") {
		t.Errorf("mTLS vazou para o outro site:\n%s", b)
	}
	if b := block("l.example.com"); strings.Contains(b, "dokk_deny") {
		t.Errorf("site sem caminhos tem regra de negar:\n%s", b)
	}
	if strings.Count(got, "client_auth") != 3 {
		t.Errorf("client_auth fora dos 3 sites:\n%s", got)
	}
}

func mtlsFixture(t *testing.T) (*Client, *script, Ref, string) {
	t.Helper()
	r := Ref{"web", "prod"}
	s := &script{rules: map[string]string{
		"docker service ls":      "web-prod 1/1\n",
		"docker service inspect": svcJSON(t, r, map[string]string{LabelDomains: "web.example.com"}, ""),
		"docker inspect":         "ERR:no such container", // Caddy ainda não subiu: só grava
	}}
	c := NewClient(s, t.TempDir())
	_, ca := testCA(t, "Root", true, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	return c, s, r, ca
}

func TestSetMTLSStoresAndWritesFile(t *testing.T) {
	c, _, r, ca := mtlsFixture(t)
	ctx := context.Background()
	info, err := c.SetMTLS(ctx, r, []byte("# bb\n"+ca), []string{"/api/pagamentos/"}, "api.webhook.bb.com.br", "")
	if err != nil || !info.Enabled || len(info.CAs) != 1 || strings.Join(info.Verify, ",") != "SUCCESS,NONE" {
		t.Fatalf("set: %+v %v", info, err)
	}
	file := filepath.Join(c.DataDir, "caddy", "certs", "web-prod.ca.pem")
	st, err := os.Stat(file)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("arquivo da CA: %v %v", st, err)
	}
	if b, _ := os.ReadFile(file); string(b) != ca || strings.Contains(string(b), "# bb") {
		t.Fatalf("CA normalizada: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(c.DataDir, "caddy", "etc", "Caddyfile")); !strings.Contains(string(b), "trust_pool file /certs/web-prod.ca.pem") || !strings.Contains(string(b), "path /api/pagamentos/*") {
		t.Fatalf("Caddyfile:\n%s", b)
	}
	got, err := c.ShowMTLS(ctx, r)
	if err != nil || !got.Enabled || got.CN != "api.webhook.bb.com.br" || len(got.Paths) != 1 {
		t.Fatalf("show: %+v %v", got, err)
	}
	// Remover apaga o doc, o arquivo e as regras.
	if info, err = c.RemoveMTLS(ctx, r); err != nil || info.Enabled {
		t.Fatalf("remove: %+v %v", info, err)
	}
	if fileExists(file) {
		t.Fatal("arquivo da CA ficou")
	}
	if b, _ := os.ReadFile(filepath.Join(c.DataDir, "caddy", "etc", "Caddyfile")); strings.Contains(string(b), "client_auth") {
		t.Fatalf("Caddyfile ainda com mTLS:\n%s", b)
	}
	if info, err = c.RemoveMTLS(ctx, r); err != nil || info.Enabled {
		t.Fatalf("remover de novo: %+v %v", info, err)
	}
	var nf *EnvNotFoundError
	s2 := &script{rules: map[string]string{"docker service inspect": "ERR:no such service", "docker service ls": ""}}
	if _, err := NewClient(s2, t.TempDir()).SetMTLS(ctx, Ref{"nope", "prod"}, []byte(ca), nil, "", ""); !errors.As(err, &nf) {
		t.Fatalf("app inexistente: %v", err)
	}
}

// O Caddy recusa a config: o doc e o arquivo voltam ao que eram.
func TestSetMTLSRollsBackOnCaddyRefusal(t *testing.T) {
	c, s, r, ca := mtlsFixture(t)
	ctx := context.Background()
	_, err := c.SetMTLS(ctx, r, []byte(ca), []string{"/a/"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(c.DataDir, "caddy", "certs", "web-prod.ca.pem")
	// agora com o Caddy "no ar" e recusando o validate
	s.rules["docker inspect -f {{json .NetworkSettings.Networks}}"] = `{"bridge":{}}`
	s.rules["docker exec dokk-caddy caddy validate"] = "ERR:Error: adapting config: nope"
	_, ca2 := testCA(t, "Root2", true, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	var ce *CaddyConfigError
	if _, err := c.SetMTLS(ctx, r, []byte(ca2), []string{"/b/"}, "", ""); !errors.As(err, &ce) {
		t.Fatalf("erro: %v", err)
	}
	info, _ := c.ShowMTLS(ctx, r)
	if b, _ := os.ReadFile(file); string(b) != ca || len(info.Paths) != 1 || info.Paths[0] != "/a/" {
		t.Fatalf("config anterior não voltou: %+v\n%s", info, b)
	}
	// Sem config anterior: recusa não deixa nada.
	c2, s2, r2, ca3 := mtlsFixture(t)
	s2.rules["docker inspect -f {{json .NetworkSettings.Networks}}"] = `{"bridge":{}}`
	s2.rules["docker exec dokk-caddy caddy validate"] = "ERR:Error: adapting config: nope"
	if _, err := c2.SetMTLS(ctx, r2, []byte(ca3), []string{"/a/"}, "", ""); !errors.As(err, &ce) {
		t.Fatalf("erro: %v", err)
	}
	if info, _ := c2.ShowMTLS(ctx, r2); info.Enabled || fileExists(filepath.Join(c2.DataDir, "caddy", "certs", "web-prod.ca.pem")) {
		t.Fatalf("sobrou config de uma recusa: %+v", info)
	}
}

// Doc ilegível: o Caddyfile não é gerado (fail closed), em vez de seguir sem as regras.
func TestUnreadableMTLSDocBlocksSync(t *testing.T) {
	c, _, r, _ := mtlsFixture(t)
	db, err := c.data()
	must(t, err)
	must(t, db.Put("mtls", "isto não é um mapa"))
	if err := c.SyncProxy(context.Background()); err == nil {
		t.Fatal("sync seguiu com o doc de mTLS ilegível")
	}
	if _, err := c.ShowMTLS(context.Background(), r); err == nil {
		t.Fatal("show leu um doc ilegível")
	}
}

func TestMTLSFollowsEnvLifecycle(t *testing.T) {
	c, _, r, ca := mtlsFixture(t)
	ctx := context.Background()
	if _, err := c.SetMTLS(ctx, r, []byte(ca), []string{"/a/"}, "", ""); err != nil {
		t.Fatal(err)
	}
	to := Ref{"web2", "prod"}
	c.copyProxyConf(r, to)
	if all, _ := c.mtlsAll(); len(all) != 2 {
		t.Fatalf("copia: %v", all)
	}
	c.dropProxyConf(r)
	all, _ := c.mtlsAll()
	if _, ok := all["web/prod"]; ok || len(all) != 1 || fileExists(c.mtlsCAPath(r)) {
		t.Fatalf("drop: %v", all)
	}
	// Arquivo de uma app que deixou de ter mTLS é varrido na próxima sincronização.
	must(t, writeFile(filepath.Join(c.DataDir, "caddy", "certs", "gone-prod.ca.pem"), []byte(ca)))
	must(t, c.writeMTLSFiles(nil))
	if fileExists(filepath.Join(c.DataDir, "caddy", "certs", "gone-prod.ca.pem")) {
		t.Fatal("arquivo órfão ficou")
	}
}

// Rename: o mTLS e o cert do nome novo existem ANTES de o serviço novo ser
// criado (uma sincronização do proxy no meio já o serve com as regras, nunca
// sem client_auth nem com ACME); o antigo só perde os dele depois do rm. Se o
// serviço novo nem chega a existir, a cópia sai.
func TestRenameCarriesMTLSBeforeCreate(t *testing.T) {
	stopPoll = time.Millisecond
	for _, withVolume := range []bool{true, false} {
		r := Ref{"db", "prod"}
		svc := mkService(r, nil)
		svc.Spec.Labels[LabelImage] = "postgres:16"
		svc.Spec.Labels[LabelDomains] = "db.example.com"
		if withVolume {
			svc.Spec.TaskTemplate.ContainerSpec.Mounts = append(svc.Spec.TaskTemplate.ContainerSpec.Mounts, struct {
				Type, Source, Target string
				ReadOnly             bool
			}{"volume", "pgdata", "/data", false})
		}
		s := &script{rules: map[string]string{
			"docker service ls":      "db-prod 1/1\n",
			"docker service inspect": "[" + mustJSON(t, svc) + "]",
			"docker inspect":         "ERR:no such container",
			"docker ps --quiet":      "",
		}}
		c := NewClient(s, t.TempDir())
		_, ca := testCA(t, "Root", true, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
		if _, err := c.SetMTLS(context.Background(), r, []byte(ca), []string{"/a/"}, "", ""); err != nil {
			t.Fatal(err)
		}
		must(t, writeFile(filepath.Join(c.DataDir, "caddy", "certs", "db-prod.crt"), []byte("c")))
		must(t, writeFile(filepath.Join(c.DataDir, "caddy", "certs", "db-prod.key"), []byte("k")))
		to := Ref{"pg", "prod"}
		atCreate := false
		c.Runner = hook{s, func(cmd string) {
			if !strings.HasPrefix(cmd, "docker service create") {
				return
			}
			all, _ := c.mtlsAll()
			_, hasMTLS := all[mtlsKey(to)]
			atCreate = hasMTLS && fileExists(filepath.Join(c.DataDir, "caddy", "certs", "pg-prod.crt")) && fileExists(filepath.Join(c.DataDir, "caddy", "certs", "pg-prod.key"))
			// uma sincronização aqui já gera o site do serviço novo com as regras
			newSvc := mkService(to, nil)
			newSvc.Spec.Labels[LabelDomains] = "db.example.com"
			sites, _, err := c.sites([]service{newSvc})
			if err != nil || len(sites) != 1 || sites[0].MTLS == nil || sites[0].Cert == "" {
				t.Errorf("site do serviço novo sem mTLS/cert no meio do rename (stop-first=%v): %+v %v", withVolume, sites, err)
			}
		}}
		must(t, c.Rename(context.Background(), "db", "pg"))
		if !atCreate {
			t.Errorf("stop-first=%v: o mTLS ou o cert do nome novo não existia na criação do serviço", withVolume)
		}
		all, _ := c.mtlsAll()
		if _, ok := all[mtlsKey(r)]; ok || len(all) != 1 || fileExists(filepath.Join(c.DataDir, "caddy", "certs", "db-prod.crt")) || fileExists(filepath.Join(c.DataDir, "caddy", "certs", "db-prod.key")) {
			t.Errorf("stop-first=%v: o antigo ficou com a config: %v", withVolume, all)
		}
	}
	// O serviço novo não chegou a existir: nada fica para trás.
	r := Ref{"db", "prod"}
	svc := mkService(r, nil)
	svc.Spec.Labels[LabelDomains] = "db.example.com"
	s := &script{rules: map[string]string{
		"docker service ls":      "db-prod 1/1\n",
		"docker service inspect": "[" + mustJSON(t, svc) + "]",
		"docker inspect":         "ERR:no such container",
		"docker service create":  "ERR:boom",
	}}
	c := NewClient(s, t.TempDir())
	_, ca := testCA(t, "Root", true, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if _, err := c.SetMTLS(context.Background(), r, []byte(ca), []string{"/a/"}, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := c.Rename(context.Background(), "db", "pg"); err == nil {
		t.Fatal("rename passou com o create falhando")
	}
	all, _ := c.mtlsAll()
	if _, ok := all[mtlsKey(r)]; !ok || len(all) != 1 {
		t.Errorf("a cópia do rename que falhou ficou: %v", all)
	}
}
