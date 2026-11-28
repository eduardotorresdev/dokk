package swarm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidEnvName(t *testing.T) {
	for _, ok := range []string{"prod", "qa", "staging2", "a", "0123456789abcdef"} {
		if !ValidEnvName(ok) {
			t.Errorf("%q deveria valer", ok)
		}
	}
	for _, bad := range []string{"", "qa-1", "-qa", "QA", "Prod", "0123456789abcdefg", "q a", "qa_1", "qá"} {
		if ValidEnvName(bad) {
			t.Errorf("%q não deveria valer", bad)
		}
	}
	long := strings.Repeat("a", 58)
	if !(Ref{long, "prod"}).Valid() || (Ref{long + "x", "prod"}).Valid() {
		t.Error("limite de 63 do nome do serviço")
	}
}

// Os nomes derivados terminam no ambiente (sem hífen), então pares
// diferentes nunca geram o mesmo serviço, rede ou arquivo de cert.
func TestDerivedNamesDoNotCollide(t *testing.T) {
	c := &Client{DataDir: "/d"}
	refs := []Ref{
		{"web", "qa"}, {"web-qa", "prod"}, {"web", "prod"}, {"web-qa-prod", "x"},
		{"a-b", "c"}, {"a", "bc"}, {"ab", "c"}, {"a-b-c", "d"}, {"a-b", "cd"},
		{"api", "prod"}, {"api-prod", "prod"}, {"dokk", "web"}, {"web", "dokk"},
	}
	seen := map[string]Ref{}
	for _, r := range refs {
		if !r.Valid() {
			t.Fatalf("%v inválido", r)
		}
		crt, key := c.certPaths(r)
		for _, n := range []string{"svc:" + r.Service(), "net:" + r.Network(), crt, key} {
			if o, dup := seen[n]; dup {
				t.Errorf("%v e %v geram %s", o, r, n)
			}
			seen[n] = r
		}
	}
	// A regra que garante: o que vem depois do último hífen é o ambiente.
	for _, r := range refs {
		s := r.Service()
		if s[strings.LastIndex(s, "-")+1:] != r.Env {
			t.Errorf("%v: ambiente não é o último segmento de %s", r, s)
		}
	}
}

func TestUpdateOrder(t *testing.T) {
	if updateOrder(0) != "start-first" || updateOrder(1) != "stop-first" {
		t.Fatal("ordem errada")
	}
	with := strings.Join(createArgs(Spec{Ref: Ref{"db", "prod"}, Image: "postgres:16", Mounts: []Mount{{Host: "pgdata", Container: "/var/lib/postgresql/data"}}}), " ")
	without := strings.Join(createArgs(Spec{Ref: Ref{"web", "prod"}, Image: "nginx:1"}), " ")
	for _, want := range []string{"--update-order stop-first", "--rollback-order stop-first", "--update-failure-action rollback", "--mount type=volume,source=pgdata,target=/var/lib/postgresql/data", "--network dokk-db-prod", "--label dokk.app=db", "--label dokk.env=prod"} {
		if !strings.Contains(with, want) {
			t.Errorf("com volume falta %q: %s", want, with)
		}
	}
	if !strings.Contains(without, "--update-order start-first") || strings.Contains(without, "--publish") {
		t.Errorf("sem volume: %s", without)
	}
	// Trocar volumes depois também ajusta a ordem.
	s := &script{rules: map[string]string{"docker service inspect": svcJSON(t, Ref{"web", "prod"}, nil, "")}}
	c := NewClient(s, t.TempDir())
	must(t, c.SetMounts(context.Background(), Ref{"web", "prod"}, []Mount{{Host: "/srv/web", Container: "/data"}}))
	if !s.called("docker service update --with-registry-auth --update-order stop-first --rollback-order stop-first --mount-add type=bind,source=/srv/web,target=/data") {
		t.Fatalf("calls: %v", s.calls)
	}
}

func TestGenerateCaddyfile(t *testing.T) {
	got := GenerateCaddyfile([]site{
		{Service: "web-prod", Domains: []string{"web.example.com", "www.example.com"}, Port: "8080"},
		{Service: "api-qa", Domains: []string{"api-qa.example.com"}, Cert: "/certs/api-qa.crt", Key: "/certs/api-qa.key"},
		{Service: "db-prod"}, // sem domínio: fica de fora
		{Service: "evil-prod", Domains: []string{"x.com {\n}\n:2019 {"}, Port: "80"},
	}, "ops@example.com")
	want := `# Gerado pelo dokk. Não edite: é reescrito a cada mudança.
{
	admin unix//run/caddy-admin.sock
	email ops@example.com
}

api-qa.example.com {
	tls /certs/api-qa.crt /certs/api-qa.key
	reverse_proxy api-qa:80
}

web.example.com, www.example.com {
	reverse_proxy web-prod:8080
}
`
	if got != want {
		t.Fatalf("caddyfile:\n%s", got)
	}
	// Admin só em socket unix: nenhum listener TCP, nem vindo de um label.
	if strings.Contains(got, "2019") || strings.Contains(got, "admin localhost") || strings.Contains(got, "admin :") {
		t.Fatalf("admin em TCP:\n%s", got)
	}
	if strings.Contains(GenerateCaddyfile(nil, "x} y"), "email") {
		t.Fatal("e-mail inválido entrou no bloco global")
	}
}

// Caddyfile recusado pelo validate: o anterior fica, nada é recarregado.
func TestSyncProxyKeepsPreviousOnInvalid(t *testing.T) {
	dir := t.TempDir()
	web := svcJSON(t, Ref{"web", "prod"}, map[string]string{LabelDomains: "web.example.com", LabelImage: "nginx:1"}, "")
	s := &script{rules: map[string]string{
		"docker service ls":      "web-prod 1/1\n",
		"docker service inspect": web,
		"docker inspect -f {{json .NetworkSettings.Networks}}": `{"bridge":{},"dokk-old-prod":{}}`,
		"docker exec dokk-caddy caddy validate":                "ERR:Error: adapting config using caddyfile: ambiguous site definition: web.example.com",
	}}
	c := NewClient(s, dir)
	cf := filepath.Join(dir, "caddy", "etc", "Caddyfile")
	must(t, writeFile(cf, []byte("anterior")))
	err := c.SyncProxy(context.Background())
	var ce *CaddyConfigError
	if !errors.As(err, &ce) || !strings.Contains(ce.Output, "ambiguous site") {
		t.Fatalf("erro: %v", err)
	}
	if b, _ := os.ReadFile(cf); string(b) != "anterior" {
		t.Fatalf("Caddyfile trocado: %s", b)
	}
	if fileExists(cf+".new") || s.called("docker exec dokk-caddy caddy reload") || s.called("docker network disconnect") {
		t.Fatalf("seguiu depois do validate: %v", s.calls)
	}

	// Válido: conecta a rede de quem tem domínio, troca, recarrega e
	// desconecta a que sobrou.
	delete(s.rules, "docker exec dokk-caddy caddy validate")
	must(t, c.SyncProxy(context.Background()))
	for _, want := range []string{"docker network connect dokk-web-prod dokk-caddy", "docker exec dokk-caddy caddy reload --address unix//run/caddy-admin.sock", "docker network disconnect dokk-old-prod dokk-caddy"} {
		if !s.called(want) {
			t.Errorf("faltou %q: %v", want, s.calls)
		}
	}
	if b, _ := os.ReadFile(cf); !strings.Contains(string(b), "reverse_proxy web-prod:80") {
		t.Fatalf("Caddyfile: %s", b)
	}
}

func TestCaddyRunHasNoSocketNorAdmin(t *testing.T) {
	args := strings.Join(caddyRunArgs("/var/lib/dokk/caddy"), " ")
	// Sem socket do Docker, sem porta de admin e sem montar /run (onde fica
	// o socket de admin) do host.
	if strings.Contains(args, "docker.sock") || strings.Contains(args, "2019") || strings.Contains(args, ":/run") {
		t.Fatal(args)
	}
	if !strings.Contains(args, "/var/lib/dokk/caddy/certs:/certs:ro") || !strings.Contains(args, "--restart unless-stopped") {
		t.Fatal(args)
	}
}

func TestValidateCertPair(t *testing.T) {
	now := time.Now()
	crt, key := selfSigned(t, []string{"web.example.com"}, now.Add(time.Hour))
	_, otherKey := selfSigned(t, []string{"web.example.com"}, now.Add(time.Hour))
	oldCrt, oldKey := selfSigned(t, []string{"web.example.com"}, now.Add(-time.Hour))
	must(t, ValidateCertPair(crt, key, []string{"web.example.com"}, now))
	for name, tc := range map[string]struct {
		crt, key []byte
		domains  []string
		reason   string
	}{
		"par trocado": {crt, otherKey, []string{"web.example.com"}, "mismatch"},
		"não cobre":   {crt, key, []string{"web.example.com", "api.example.com"}, "not-covering"},
		"sem domínio": {crt, key, nil, "not-covering"},
		"vencido":     {oldCrt, oldKey, []string{"web.example.com"}, "expired"},
		"lixo":        {[]byte("x"), key, []string{"web.example.com"}, "parse"},
	} {
		var ce *CertError
		if err := ValidateCertPair(tc.crt, tc.key, tc.domains, now); !errors.As(err, &ce) || ce.Reason != tc.reason {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Cert próprio: arquivos 0600 na pasta do Caddy, nunca num label.
func TestSetCertFiles(t *testing.T) {
	dir := t.TempDir()
	r := Ref{"web", "prod"}
	s := &script{rules: map[string]string{
		"docker service ls":      "web-prod 1/1\n",
		"docker service inspect": svcJSON(t, r, map[string]string{LabelDomains: "web.example.com"}, ""),
		"docker inspect":         "ERR:no such container", // Caddy ainda não subiu
	}}
	c := NewClient(s, dir)
	crt, key := selfSigned(t, []string{"web.example.com"}, time.Now().Add(time.Hour))
	must(t, c.SetCert(context.Background(), r, crt, key))
	cp, kp := c.certPaths(r)
	for _, p := range []string{cp, kp} {
		st, err := os.Stat(p)
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", p, st, err)
		}
	}
	for _, call := range s.calls {
		if strings.Contains(call, "PRIVATE KEY") || strings.Contains(call, "--label-add") {
			t.Fatalf("chave/label no comando: %s", call)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "caddy", "etc", "Caddyfile")); !strings.Contains(string(b), "tls /certs/web-prod.crt /certs/web-prod.key") {
		t.Fatalf("Caddyfile: %s", b)
	}
	ssl, err := c.ShowCert(context.Background(), r)
	if err != nil || ssl.Kind != "custom" || ssl.ExpiresAt == "" {
		t.Fatalf("show: %+v %v", ssl, err)
	}
	must(t, c.RemoveCert(context.Background(), r))
	if fileExists(cp) || fileExists(kp) {
		t.Fatal("arquivos ficaram")
	}
}

// Serviços/usado-por só entre apps numa rede em comum.
func TestLinksOnlyOnSharedNetwork(t *testing.T) {
	web := mkService(Ref{"web", "prod"}, map[string]string{"DATABASE_URL": "postgres://u@db-prod:5432/x", "CACHE": "redis://cache-prod:6379"}, "n-web", "n-shared")
	db := mkService(Ref{"db", "prod"}, nil, "n-db", "n-shared")
	cache := mkService(Ref{"cache", "prod"}, nil, "n-cache") // não está na rede em comum
	src := &DetailSource{services: []service{web, db, cache}, nets: map[string]string{"n-web": "dokk-web-prod", "n-db": "dokk-db-prod", "n-shared": "backend", "n-cache": "dokk-cache-prod"}}
	c := &Client{DataDir: t.TempDir()}
	d := c.BuildDetail(src, Ref{"web", "prod"})
	if len(d.Services) != 1 || d.Services[0].App != "db" || d.Services[0].Vars[0] != "DATABASE_URL" {
		t.Fatalf("services: %+v", d.Services)
	}
	if u := c.BuildDetail(src, Ref{"db", "prod"}).UsedBy; len(u) != 1 || u[0].App != "web" {
		t.Fatalf("used-by db: %+v", u)
	}
	if u := c.BuildDetail(src, Ref{"cache", "prod"}).UsedBy; len(u) != 0 {
		t.Fatalf("used-by cache sem rede em comum: %+v", u)
	}
	if strings.Join(d.Networks, ",") != "dokk-web-prod,backend" {
		t.Fatalf("networks: %v", d.Networks)
	}
}

func TestEnvNotFoundListsAvailable(t *testing.T) {
	s := &script{rules: map[string]string{
		"docker service inspect web-qa":           "ERR:no such service: web-qa",
		"docker service ls":                       "web-prod 1/1\nweb-stg 0/0\n",
		"docker service inspect web-prod web-stg": "[" + strings.Trim(svcJSON(t, Ref{"web", "prod"}, nil, ""), "[]") + "," + strings.Trim(svcJSON(t, Ref{"web", "stg"}, nil, ""), "[]") + "]",
	}}
	_, err := NewClient(s, "").Config(context.Background(), Ref{"web", "qa"})
	var nf *EnvNotFoundError
	if !errors.As(err, &nf) || strings.Join(nf.Available, ",") != "prod,stg" {
		t.Fatalf("%v", err)
	}
}

// update que o Swarm reverteu sai 0 no CLI; o dokk detecta pelo UpdateStatus.
func TestInstallDetectsRollback(t *testing.T) {
	r := Ref{"web", "prod"}
	before := svcJSON(t, r, map[string]string{LabelImage: "nginx:1"}, `{"State":"completed","StartedAt":"2026-01-01T00:00:00Z"}`)
	after := svcJSON(t, r, map[string]string{LabelImage: "nginx:1"}, `{"State":"rollback_completed","StartedAt":"2026-01-02T00:00:00Z","Message":"rollback completed"}`)
	s := &script{rules: map[string]string{"docker service inspect": before}}
	c := NewClient(s, t.TempDir())
	s.rules["docker service update"] = ""
	// Depois do update o inspect devolve o estado novo.
	c.Runner = hook{s, func(cmd string) {
		if strings.HasPrefix(cmd, "docker service update") {
			s.rules["docker service inspect"] = after
		}
	}}
	err := c.Install(context.Background(), r, "nginx:broken")
	var rb *DeployRolledBackError
	if !errors.As(err, &rb) {
		t.Fatalf("esperava rollback: %v", err)
	}
	if h := c.deploys(r); len(h) != 1 || h[0].Status != "failed" || h[0].Image != "nginx:broken" {
		t.Fatalf("histórico: %+v", h)
	}
	if v := c.Versions(r, "nginx:1"); len(v) != 0 {
		t.Fatalf("falha virou versão: %+v", v)
	}
}

func TestVersionsFromHistory(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	list := []Deploy{
		{Image: "app:1", Status: "succeeded", FinishedAt: t0},
		{Image: "app:2", Status: "succeeded", FinishedAt: t0.Add(time.Hour)},
		{Image: "app:3", Status: "failed", FinishedAt: t0.Add(2 * time.Hour)},
		{Image: "app:1", Status: "succeeded", FinishedAt: t0.Add(3 * time.Hour)},
	}
	v := versionsOf(list, "app:1")
	if len(v) != 2 || v[0].SHA != "app:1" || !v[0].Current || v[1].SHA != "app:2" || v[1].Current {
		t.Fatalf("%+v", v)
	}
	// Persistido: um client novo (dokk reiniciado) lê o mesmo histórico.
	dir := t.TempDir()
	r := Ref{"web", "qa"}
	(&Client{DataDir: dir}).record(r, Deploy{Image: "app:9", Status: "succeeded", StartedAt: t0})
	if v := (&Client{DataDir: dir}).Versions(r, ""); len(v) != 1 || v[0].SHA != "app:9" {
		t.Fatalf("depois de reiniciar: %+v", v)
	}
	if v := (&Client{DataDir: dir}).Versions(Ref{"web", "prod"}, ""); len(v) != 0 {
		t.Fatal("histórico vazou entre ambientes")
	}
	if st, _ := os.Stat(filepath.Join(dir, "deploys.json")); st.Mode().Perm() != 0o600 {
		t.Fatal(st.Mode())
	}
}

func TestValidNetworkName(t *testing.T) {
	for _, bad := range []string{"dokk", "dokk-web-prod", "ingress", "bridge", "Back", "-x", ""} {
		if ValidNetworkName(bad) {
			t.Errorf("%q", bad)
		}
	}
	if !ValidNetworkName("backend") {
		t.Error("backend")
	}
}

func TestRemoveNetworkInUse(t *testing.T) {
	s := &script{rules: map[string]string{
		"docker network ls --no-trunc --filter": "n-shared backend\n",
		"docker service ls":                     "web-prod 1/1\n",
		"docker service inspect":                "[" + mustJSON(t, mkService(Ref{"web", "prod"}, nil, "n-web", "n-shared")) + "]",
	}}
	err := NewClient(s, "").RemoveNetwork(context.Background(), "backend")
	var iu *NetworkInUseError
	if !errors.As(err, &iu) || iu.Apps[0] != "web/prod" || s.called("docker network rm") {
		t.Fatalf("%v %v", err, s.calls)
	}
}

// hook roda fn antes de cada comando.
type hook struct {
	*script
	fn func(string)
}

func (h hook) Run(ctx context.Context, name string, args ...string) (string, error) {
	h.fn(strings.Join(append([]string{name}, args...), " "))
	return h.script.Run(ctx, name, args...)
}

func mkService(r Ref, env map[string]string, nets ...string) service {
	var s service
	s.Spec.Name = r.Service()
	s.Spec.Labels = map[string]string{LabelApp: r.App, LabelEnv: r.Env}
	for k, v := range env {
		s.Spec.TaskTemplate.ContainerSpec.Env = append(s.Spec.TaskTemplate.ContainerSpec.Env, k+"="+v)
	}
	for _, n := range nets {
		s.Spec.TaskTemplate.Networks = append(s.Spec.TaskTemplate.Networks, struct{ Target string }{n})
	}
	return s
}

func mustJSON(t *testing.T, v any) string {
	b, err := json.Marshal(v)
	must(t, err)
	return string(b)
}

// svcJSON devolve a saída de `docker service inspect` de um serviço.
func svcJSON(t *testing.T, r Ref, labels map[string]string, updateStatus string) string {
	s := mkService(r, nil)
	for k, v := range labels {
		s.Spec.Labels[k] = v
	}
	js := mustJSON(t, s)
	if updateStatus != "" {
		js = strings.TrimSuffix(js, "}") + `,"UpdateStatus":` + updateStatus + "}"
	}
	return "[" + js + "]"
}

func selfSigned(t *testing.T, names []string, notAfter time.Time) (crt, key []byte) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names, NotBefore: notAfter.Add(-48 * time.Hour), NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	must(t, err)
	kb, err := x509.MarshalECPrivateKey(k)
	must(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
}
