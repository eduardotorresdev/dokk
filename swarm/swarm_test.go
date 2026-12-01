package swarm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dokk/store"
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
	if updateOrder(0, 0) != "start-first" || updateOrder(1, 0) != "stop-first" || updateOrder(0, 1) != "stop-first" {
		t.Fatal("ordem errada")
	}
	// Porta publicada no host: dois serviços não a dividem; start-first deixava a
	// troca pendurada ("no suitable node"), então é stop-first.
	if got := strings.Join(createArgs(Spec{Ref: Ref{"web", "prod"}, Image: "nginx:1", Ports: []string{"8080:80"}}), " "); !strings.Contains(got, "--update-order stop-first") || !strings.Contains(got, "--rollback-order stop-first") {
		t.Errorf("porta no host: %s", got)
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
	if !s.called("docker service update --with-registry-auth --update-monitor 30s --update-failure-action rollback --update-order stop-first --rollback-order stop-first --mount-add type=bind,source=/srv/web,target=/data") {
		t.Fatalf("calls: %v", s.calls)
	}
}

// stripHeaders: M1, o que todo site apaga antes do reverse_proxy.
const stripHeaders = "\t\trequest_header -X-Client-Verify\n\t\trequest_header -X-Client-S-DN\n\t\trequest_header -X_Client_Verify\n\t\trequest_header -X_Client_S_DN\n"

// routeGuard: sem arquivo de rota o proxy responde 503 em vez de chamar a si mesmo.
func routeGuard(svc string) string {
	return "\t\tmap {file./etc/caddy/routes/" + svc + "} {dokk_route} {\n\t\t\t~^$ no\n\t\t\tdefault yes\n\t\t}\n\t\t@dokk_noroute vars {dokk_route} no\n\t\trespond @dokk_noroute \"service unavailable\" 503\n"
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
	route {
` + stripHeaders + routeGuard("api-qa") + `		reverse_proxy {file./etc/caddy/routes/api-qa}:80 {
			lb_try_duration 5s
			lb_try_interval 250ms
		}
	}
}

web.example.com, www.example.com {
	route {
` + stripHeaders + routeGuard("web-prod") + `		reverse_proxy {file./etc/caddy/routes/web-prod}:8080 {
			lb_try_duration 5s
			lb_try_interval 250ms
		}
	}
}

:443 {
	respond "no app serves this host" 503
}
`
	if got != want {
		t.Fatalf("caddyfile:\n%s", got)
	}
	// Admin só em socket unix: nenhum listener TCP, nem vindo de um label.
	if strings.Contains(got, "2019") || strings.Contains(got, "admin localhost") || strings.Contains(got, "admin :") {
		t.Fatalf("admin em TCP:\n%s", got)
	}
	if strings.Contains(GenerateCaddyfile(nil, ""), ":443") {
		t.Fatal("sem sites o Caddyfile inicial devia ter só o bloco global")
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
	if b, _ := os.ReadFile(cf); !strings.Contains(string(b), "reverse_proxy {file./etc/caddy/routes/web-prod}:80") {
		t.Fatalf("Caddyfile: %s", b)
	}
}

func TestCaddyRunHasNoSocketNorAdmin(t *testing.T) {
	// Lista exata: sem socket do Docker, sem porta de admin, sem montar /run
	// (onde fica o socket de admin) e sem rede do host. Qualquer flag a mais
	// tem que passar por aqui.
	got := strings.Join(caddyRunArgs("/var/lib/dokk/caddy"), " ")
	if got != caddyRunWant {
		t.Fatalf("docker run mudou:\n%s", got)
	}
}

const caddyRunWant = "run -d --name dokk-caddy --restart unless-stopped --label dokk.proxy=caddy" +
	" -p 80:80 -p 443:443 -p 443:443/udp" +
	" -v /var/lib/dokk/caddy/etc:/etc/caddy -v /var/lib/dokk/caddy/certs:/certs:ro" +
	" -v /var/lib/dokk/caddy/data:/data -v /var/lib/dokk/caddy/config:/config caddy:2-alpine"

// Primeira subida: o Caddy nasce com um Caddyfile só com o bloco global,
// mesmo que exista um arquivo gravado sem validate antes do onboarding.
func TestEnsureProxyFirstRun(t *testing.T) {
	dir := t.TempDir()
	cf := filepath.Join(dir, "caddy", "etc", "Caddyfile")
	must(t, writeFile(cf, []byte("lixo {{{")))
	s := &script{rules: map[string]string{"docker inspect": "ERR:no such container"}}
	c := NewClient(s, dir)
	atRun := ""
	c.Runner = hook{s, func(cmd string) {
		if strings.HasPrefix(cmd, "docker run") {
			b, _ := os.ReadFile(cf)
			atRun = string(b)
		}
	}}
	must(t, c.EnsureProxy(context.Background()))
	if want := "docker " + strings.ReplaceAll(caddyRunWant, "/var/lib/dokk/caddy", dir+"/caddy"); !contains(s.calls, want) {
		t.Fatalf("faltou %q: %v", want, s.calls)
	}
	if atRun != GenerateCaddyfile(nil, "") {
		t.Fatalf("Caddyfile na subida: %s", atRun)
	}
	for _, d := range []string{"etc", "certs", "data", "config"} {
		if st, err := os.Stat(filepath.Join(dir, "caddy", d)); err != nil || st.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v", d, err)
		}
	}

	// Parado: mesmo arquivo seguro, docker start (e não outro run).
	s.calls = nil
	s.rules["docker inspect -f {{.State.Running}}"] = "false\n"
	s.rules["docker inspect -f {{json"] = "{}"
	must(t, writeFile(cf, []byte("lixo {{{")))
	must(t, c.EnsureProxy(context.Background()))
	if !contains(s.calls, "docker start dokk-caddy") || s.called("docker run") || !s.called("docker exec dokk-caddy caddy validate") {
		t.Fatalf("calls: %v", s.calls)
	}
}

func proxyScript(t *testing.T) *script {
	return &script{rules: map[string]string{
		"docker service ls":                    "web-prod 1/1\n",
		"docker service inspect":               svcJSON(t, Ref{"web", "prod"}, map[string]string{LabelDomains: "web.example.com", LabelPort: "3000"}, ""),
		"docker inspect -f {{.State.Running}}": "true\n",
		"docker inspect -f {{json":             "{}",
	}}
}

// Reload recusado depois do validate: o arquivo anterior volta para o disco.
func TestSyncProxyRestoresOnReloadFailure(t *testing.T) {
	dir := t.TempDir()
	s := proxyScript(t)
	s.rules["docker exec dokk-caddy caddy reload"] = "ERR:Error: sending configuration to instance: caddy responded with error: HTTP 400: loading new config: tls: no certificate"
	c := NewClient(s, dir)
	cf := filepath.Join(dir, "caddy", "etc", "Caddyfile")
	must(t, writeFile(cf, []byte("anterior")))
	var ce *CaddyConfigError
	if err := c.SyncProxy(context.Background()); !errors.As(err, &ce) || !strings.Contains(ce.Output, "no certificate") {
		t.Fatalf("erro: %v", err)
	}
	if b, _ := os.ReadFile(cf); string(b) != "anterior" || fileExists(cf+".new") {
		t.Fatalf("Caddyfile não voltou: %s", b)
	}
	if s.called("docker restart") || s.called("docker network disconnect") {
		t.Fatalf("calls: %v", s.calls)
	}
}

// Container de versão antiga (admin em TCP): o reload pelo socket não
// conecta; o EnsureProxy reinicia o Caddy uma vez com o arquivo validado.
func TestEnsureProxyRestartsOldAdmin(t *testing.T) {
	dir := t.TempDir()
	s := proxyScript(t)
	s.rules["docker exec dokk-caddy caddy reload"] = `ERR:Error: sending configuration to instance: performing request: Post "http://caddy-admin.sock/load": dial unix /run/caddy-admin.sock: connect: no such file or directory`
	c := NewClient(s, dir)
	cf := filepath.Join(dir, "caddy", "etc", "Caddyfile")
	must(t, writeFile(cf, []byte("{\n\tadmin localhost:2019\n}\n")))
	must(t, c.EnsureProxy(context.Background()))
	n := 0
	for _, call := range s.calls {
		if call == "docker restart dokk-caddy" {
			n++
		}
	}
	if n != 1 || s.called("docker run") || s.called("docker start") {
		t.Fatalf("calls: %v", s.calls)
	}
	if b, _ := os.ReadFile(cf); !strings.Contains(string(b), "admin "+caddyAdmin) || !strings.Contains(string(b), "reverse_proxy {file./etc/caddy/routes/web-prod}:3000") {
		t.Fatalf("Caddyfile: %s", b)
	}
	// O restart também falhou: o arquivo anterior volta.
	s.rules["docker restart"] = "ERR:cannot restart"
	must(t, writeFile(cf, []byte("anterior")))
	if err := c.SyncProxy(context.Background()); err == nil {
		t.Fatal("esperava erro")
	}
	if b, _ := os.ReadFile(cf); string(b) != "anterior" {
		t.Fatalf("Caddyfile: %s", b)
	}
}

// created faz o serviço criado aparecer no ls/inspect com os labels do
// `service create`, para o SyncProxy seguinte ver o que foi criado de fato.
type created struct {
	*script
	t *testing.T
}

func (f *created) Run(ctx context.Context, name string, args ...string) (string, error) {
	out, err := f.script.Run(ctx, name, args...)
	if len(args) > 1 && args[0] == "service" && args[1] == "create" {
		labels := map[string]string{}
		for i, a := range args[:len(args)-1] {
			if k, v, ok := strings.Cut(args[i+1], "="); a == "--label" && ok {
				labels[k] = v
			}
		}
		r := Ref{labels[LabelApp], labels[LabelEnv]}
		f.mu.Lock()
		f.rules["docker service ls"] = r.Service() + " 0/0\n"
		f.rules["docker service inspect"] = svcJSON(f.t, r, labels, "")
		f.mu.Unlock()
	}
	return out, err
}

// App e ambiente nascem sem domínio, mesmo com domínio global: sem label, sem
// site no Caddyfile e o Caddy fora da rede. O domínio definido depois cria a
// rota e conecta o Caddy; tirado, a rota some.
func TestCreateEnvHasNoDomain(t *testing.T) {
	for _, r := range []Ref{{"pg", "prod"}, {"pg", "qa"}} {
		s := &script{rules: map[string]string{
			"docker service inspect":               "ERR:no such service",
			"docker inspect -f {{.State.Running}}": "true\n",
			"docker inspect -f {{json":             "{}",
		}}
		dir := t.TempDir()
		c := NewClient(&created{s, t}, dir)
		ctx := context.Background()
		must(t, c.SaveSettings(ctx, Settings{Domain: "example.com"}))
		must(t, c.CreateEnv(ctx, r))
		caddyfile := func() string {
			must(t, c.SyncProxy(ctx))
			cf, err := os.ReadFile(filepath.Join(dir, "caddy", "etc", "Caddyfile"))
			must(t, err)
			return string(cf)
		}
		if cf := caddyfile(); !s.called("docker service create") || strings.Contains(strings.Join(s.calls, "\n"), LabelDomains) || strings.Contains(cf, "example.com") || strings.Contains(cf, r.Service()) || s.called("docker network connect") {
			t.Fatalf("%s nasceu com domínio:\nCaddyfile:\n%s\ncalls: %v", r.Service(), cf, s.calls)
		}
		must(t, c.SetDomains(ctx, r, []string{"db.example.com"}))
		s.mu.Lock()
		s.rules["docker service inspect"] = svcJSON(t, r, map[string]string{LabelDomains: "db.example.com"}, "")
		s.mu.Unlock()
		if cf := caddyfile(); !strings.Contains(cf, "db.example.com") || !strings.Contains(cf, r.Service()) || !s.called("docker network connect "+r.Network()+" "+CaddyContainer) {
			t.Fatalf("%s: domínio não virou rota:\nCaddyfile:\n%s\ncalls: %v", r.Service(), cf, s.calls)
		}
		s.mu.Lock()
		s.rules["docker service inspect"] = svcJSON(t, r, nil, "")
		s.mu.Unlock()
		if cf := caddyfile(); strings.Contains(cf, "db.example.com") {
			t.Fatalf("%s: rota ficou sem o domínio:\n%s", r.Service(), cf)
		}
	}
}

// Swarm inativo: o SyncProxy falha e as configurações anteriores voltam.
func TestSaveSettingsRestoresOnProxyFailure(t *testing.T) {
	dir := t.TempDir()
	s := &script{rules: map[string]string{"docker inspect": "ERR:no such container"}}
	c := NewClient(s, dir)
	must(t, c.SaveSettings(context.Background(), Settings{Domain: "old.example.com"}))
	s.rules["docker service ls"] = "ERR:This node is not a swarm manager"
	if err := c.SaveSettings(context.Background(), Settings{Domain: "new.example.com"}); err == nil {
		t.Fatal("esperava erro")
	}
	if d := c.Settings().Domain; d != "old.example.com" {
		t.Fatalf("ficou pela metade: %q", d)
	}
	// Sem configuração anterior: nada fica gravado.
	c = NewClient(s, t.TempDir())
	if err := c.SaveSettings(context.Background(), Settings{Domain: "new.example.com"}); err == nil || c.Settings() != (Settings{}) {
		t.Fatalf("a configuração ficou: %v %+v", err, c.Settings())
	}
}

func TestValidAppNameHyphens(t *testing.T) {
	for _, bad := range []string{"web-", "-web", "-", "", "Web", strings.Repeat("a", 64)} {
		if ValidAppName(bad) {
			t.Errorf("%q não deveria valer", bad)
		}
	}
	for _, ok := range []string{"a", "web", "web-api", "a--b", "9", strings.Repeat("a", 63)} {
		if !ValidAppName(ok) {
			t.Errorf("%q deveria valer", ok)
		}
	}
}

// Todo update leva a ação de falha e a ordem (do volume que o serviço tem),
// e os caminhos sem espera também leem o UpdateStatus.
func TestUpdateAlwaysRollsBackOnFailure(t *testing.T) {
	r := Ref{"db", "prod"}
	svc := mkService(r, nil, "n-db")
	svc.Spec.Labels[LabelImage] = "postgres:16"
	svc.Spec.TaskTemplate.ContainerSpec.Mounts = append(svc.Spec.TaskTemplate.ContainerSpec.Mounts, struct {
		Type, Source, Target string
		ReadOnly             bool
	}{"volume", "pgdata", "/data", false})
	before := "[" + mustJSON(t, svc) + "]"
	s := &script{rules: map[string]string{
		"docker service inspect":                before,
		"docker service ls":                     "db-prod 1/1\n",
		"docker network ls --no-trunc --filter": "n-shared backend\n",
		"docker service ps":                     "t1 Running 1 minute ago\n",
		"docker inspect":                        "ERR:no such container",
	}}
	c := NewClient(s, t.TempDir())
	ctx := context.Background()
	const head = "docker service update --with-registry-auth --update-monitor 30s --update-failure-action rollback --update-order stop-first --rollback-order stop-first "
	must(t, c.SetConfig(ctx, r, "A", "1"))
	must(t, c.SetPort(ctx, r, 5432))
	must(t, c.SetDomains(ctx, r, []string{"db.example.com"}))
	for _, want := range []string{head + "--env-add A=1 --detach=false --quiet db-prod", head + "--label-add dokk.port=5432 --detach db-prod", head + "--label-add dokk.domains=db.example.com --detach db-prod"} {
		if !contains(s.calls, want) {
			t.Errorf("faltou %q: %v", want, s.calls)
		}
	}

	// Revertido: nenhum caminho devolve sucesso.
	rolled := strings.TrimSuffix(before, "}]") + `,"UpdateStatus":{"State":"rollback_completed","StartedAt":"2026-01-02T00:00:00Z","Message":"rollback completed"}}]`
	c.Runner = hook{s, func(cmd string) {
		if strings.HasPrefix(cmd, "docker service update") {
			s.rules["docker service inspect"] = rolled
		}
	}}
	var rb *DeployRolledBackError
	for name, fn := range map[string]func() error{
		"SetConfig":   func() error { return c.SetConfig(WithActor(ctx, "edu"), r, "A", "s3cret") },
		"UnsetConfig": func() error { return c.UnsetConfig(ctx, r, "A") },
		"SetPort":     func() error { return c.SetPort(ctx, r, 5433) },
		"SetDomains":  func() error { return c.SetDomains(ctx, r, []string{"x.example.com"}) },
		"Connect":     func() error { return c.Connect(ctx, "backend", r) },
	} {
		s.rules["docker service inspect"] = before
		if err := fn(); !errors.As(err, &rb) {
			t.Errorf("%s: esperava rollback: %v", name, err)
		}
	}
	// A variável recusada fica no histórico: falha, quem pediu, só o nome.
	var failed []Deploy
	for _, d := range c.deploys(r) {
		if d.Kind != "config" || d.Status != "failed" || strings.Contains(d.Log, "s3cret") {
			t.Errorf("registro de config = %+v", d)
		}
		if d.By == "edu" && strings.HasPrefix(d.Log, "A: ") && d.Image == "postgres:16" {
			failed = append(failed, d)
		}
	}
	if len(failed) != 1 || len(c.deploys(r)) != 2 {
		t.Errorf("histórico de config = %+v", c.deploys(r))
	}
	if !contains(s.calls, head+"--network-add backend --detach=false --quiet db-prod") {
		t.Errorf("connect sem registry auth/rollback: %v", s.calls)
	}
}

func TestRollbackToVersion(t *testing.T) {
	r := Ref{"web", "prod"}
	s := &script{rules: map[string]string{
		"docker service inspect": svcJSON(t, r, map[string]string{LabelImage: "app:2"}, ""),
		"docker service ps":      "t1|Running|Running 1 second ago|\n",
	}}
	dir := t.TempDir()
	c := NewClient(s, dir)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.record(r, Deploy{Image: "app:1", Kind: "install", Status: "succeeded", StartedAt: t0, FinishedAt: t0, By: "ana"})
	c.record(r, Deploy{Image: "app:2", Kind: "install", Status: "succeeded", StartedAt: t0.Add(time.Hour), FinishedAt: t0.Add(time.Hour)})
	c.record(Ref{"web", "qa"}, Deploy{Image: "app:7", Kind: "install", Status: "succeeded", StartedAt: t0.Add(2 * time.Hour)})
	v, err := c.VersionsErr(r, "app:2")
	if err != nil || len(v) != 2 || v[1].SHA != "app:1" || v[1].ID == "" || v[1].Author != "ana" || v[0].Author != "dokk" {
		t.Fatalf("%+v %v", v, err)
	}
	svc := mkService(r, nil)
	svc.Spec.Labels[LabelImage] = "app:2"
	one := uint64(1)
	svc.Spec.Mode.Replicated = &struct{ Replicas *uint64 }{&one}
	s.rules["docker service inspect"] = "[" + mustJSON(t, svc) + "]"

	must(t, c.Rollback(WithActor(context.Background(), "bia"), r, v[1].ID))
	if !s.called("docker service update --with-registry-auth --update-monitor 30s --update-failure-action rollback --update-order start-first --rollback-order start-first --image app:1 --replicas 1 --label-add dokk.image=app:1") {
		t.Fatalf("calls: %v", s.calls)
	}
	h := c.deploys(r)
	if last := h[len(h)-1]; len(h) != 3 || last.Kind != "rollback" || last.Image != "app:1" || last.Status != "succeeded" || last.By != "bia" {
		t.Fatalf("histórico: %+v", h)
	}
	// Id desconhecido, ou de outro ambiente: erro tipado, nada instalado.
	n := len(s.calls)
	var nf *VersionNotFoundError
	qa, _ := c.history(Ref{"web", "qa"})
	for _, id := range []string{"nope", qa[0].ID} {
		if err := c.Rollback(context.Background(), r, id); !errors.As(err, &nf) || nf.ID != id {
			t.Fatalf("%s: %v", id, err)
		}
	}
	if len(s.calls) != n {
		t.Fatalf("rodou comando: %v", s.calls[n:])
	}

	// Histórico corrompido: VersionsErr e Rollback avisam; Versions segue
	// vazio e um deploy novo não grava por cima.
	db, err := c.data()
	must(t, err)
	must(t, db.Tx(func(tx *sql.Tx) error { return store.PutDoc(tx, "deploys", []byte("{quebrado")) }))
	if _, err := c.VersionsErr(r, ""); err == nil {
		t.Fatal("VersionsErr escondeu o erro")
	}
	if err := c.Rollback(context.Background(), r, v[1].ID); err == nil || errors.As(err, &nf) {
		t.Fatalf("rollback com histórico ilegível: %v", err)
	}
	if len(c.Versions(r, "")) != 0 {
		t.Fatal("Versions")
	}
	c.record(r, Deploy{Image: "app:3", Status: "succeeded", StartedAt: t0})
	if b, _, _ := db.Doc("deploys"); string(b) != "{quebrado" {
		t.Fatalf("gravou por cima: %s", b)
	}
}

func TestDetailPortAndLogsArgs(t *testing.T) {
	web := mkService(Ref{"web", "prod"}, nil)
	web.Spec.Labels[LabelPort] = "3000"
	src := &DetailSource{services: []service{web, mkService(Ref{"api", "prod"}, nil)}}
	c := &Client{DataDir: t.TempDir()}
	if d := c.BuildDetail(src, Ref{"web", "prod"}); d.Port != 3000 || !strings.Contains(mustJSON(t, d), `"port":3000`) {
		t.Fatalf("port: %d", d.Port)
	}
	if js := mustJSON(t, c.BuildDetail(src, Ref{"api", "prod"})); strings.Contains(js, `"port"`) {
		t.Fatalf("port sem label: %s", js)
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
	s := &script{rules: map[string]string{"docker service inspect": before, "docker service ps": "t1 Running 1 minute ago\n"}}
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
	if st, _ := os.Stat(filepath.Join(dir, "dokk.db")); st.Mode().Perm() != 0o600 {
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

// Uma coleta de detalhes que começou antes de um RefreshConfig não pode
// trazer as variáveis antigas de volta.
func TestStaleCollectKeepsRefreshedConfig(t *testing.T) {
	svc := func(env string) service {
		var s service
		s.Spec.Labels = map[string]string{LabelApp: "web", LabelEnv: "prod"}
		s.Spec.TaskTemplate.ContainerSpec.Env = []string{env}
		return s
	}
	m := NewMonitor(nil, time.Second)
	stale := &DetailSource{services: []service{svc("K=old")}, at: time.Now().Add(-time.Second)}
	m.patches = []servicePatch{{svc("K=new"), time.Now()}}
	m.storeDetailsLocked(stale)
	if s, _ := m.details.find(Ref{"web", "prod"}); s.env()["K"] != "new" {
		t.Fatalf("coleta velha sobrescreveu a variável: %v", s.env())
	}
	// A coleta seguinte já começou depois: vale o que ela leu.
	m.storeDetailsLocked(&DetailSource{services: []service{svc("K=newer")}, at: time.Now().Add(time.Second)})
	if s, _ := m.details.find(Ref{"web", "prod"}); s.env()["K"] != "newer" || len(m.patches) != 0 {
		t.Fatalf("patch velho ficou: %v %d", s.env(), len(m.patches))
	}
}

// Trocar o cert não muda o Caddyfile (mesmo caminho): sem --force o Caddy
// ignora o reload e segue servindo o par antigo.
func TestSetCertForcesReload(t *testing.T) {
	r := Ref{"web", "prod"}
	s := &script{rules: map[string]string{
		"docker service ls":      "web-prod 1/1\n",
		"docker service inspect": svcJSON(t, r, map[string]string{LabelDomains: "web.example.com"}, ""),
		"docker inspect":         `{"dokk-web-prod":{}}`,
	}}
	c := NewClient(s, t.TempDir())
	crt, key := selfSigned(t, []string{"web.example.com"}, time.Now().Add(time.Hour))
	must(t, c.SetCert(context.Background(), r, crt, key))
	forced := false
	for _, call := range s.calls {
		if strings.Contains(call, "caddy reload") {
			forced = strings.HasSuffix(call, "--force")
		}
	}
	if !forced {
		t.Fatalf("reload sem --force: %v", s.calls)
	}
}

func TestCreateNetworkDuplicate(t *testing.T) {
	c := NewClient(&script{rules: map[string]string{"docker network create": "ERR:network with name shared already exists"}}, t.TempDir())
	var dup *NetworkExistsError
	if err := c.CreateNetwork(context.Background(), "shared"); !errors.As(err, &dup) {
		t.Fatalf("err = %v", err)
	}
}

// Depois do Refresh o ambiente recém-criado já está no snapshot.
func TestMonitorRefreshIsSynchronous(t *testing.T) {
	r := Ref{"web", "qa"}
	s := &script{rules: map[string]string{}}
	m := NewMonitor(NewClient(s, t.TempDir()), time.Hour)
	m.refresh(context.Background())
	close(m.refreshed)
	s.mu.Lock()
	s.rules["docker service ls"] = "web-qa 0/0\n"
	s.rules["docker service inspect"] = svcJSON(t, r, nil, "")
	s.mu.Unlock()
	m.Refresh(context.Background())
	if _, ok, err := m.App(context.Background(), "web", "qa"); err != nil || !ok {
		t.Fatalf("ambiente novo não apareceu: %v %v", ok, err)
	}
}

func TestCaddyErrorJSONLine(t *testing.T) {
	in := "docker exec: exit status 1: {\"level\":\"info\",\"msg\":\"x\"}\n{\"level\":\"error\",\"ts\":1.5,\"msg\":\"adapting config using caddyfile: ambiguous site definition: a.b\"}"
	if got := caddyError(in); got != "adapting config using caddyfile: ambiguous site definition: a.b" {
		t.Fatalf("got %q", got)
	}
}

// Primeiro deploy (0 réplicas → 1): não há rolling update para o
// --detach=false acompanhar; tasks que saem sozinhas viram DeployFailedError
// e as falhas de um deploy anterior não contam.
func TestFirstDeployFailsOnExitingTasks(t *testing.T) {
	r := Ref{"job", "prod"}
	one := uint64(1)
	svc := mkService(r, nil)
	svc.Spec.Mode.Replicated = &struct{ Replicas *uint64 }{&one}
	const ps = "docker service ps job-prod --no-trunc --format {{.ID}}|"
	s := &script{rules: map[string]string{
		"docker service inspect":                                  "[" + mustJSON(t, svc) + "]",
		"docker service ps job-prod --no-trunc --format {{.ID}} ": "old1 Failed 1 minute ago\nold2 Failed 1 minute ago\nold3 Failed 1 minute ago\n",
	}}
	c := NewClient(nil, t.TempDir())
	c.Runner = hook{s, func(cmd string) {
		if strings.HasPrefix(cmd, "docker service update") {
			s.rules[ps] = "old1|Shutdown|Failed 1 minute ago|x\nold2|Shutdown|Failed 1 minute ago|x\nold3|Shutdown|Failed 1 minute ago|x\n" +
				"n1|Shutdown|Complete 1 second ago|\nn2|Shutdown|Complete 1 second ago|\nn3|Shutdown|Complete 1 second ago|\n"
		}
	}}
	err := c.Install(context.Background(), r, "busybox:1")
	var df *DeployFailedError
	if !errors.As(err, &df) || df.Message != "task exited" {
		t.Fatalf("esperava DeployFailedError: %v", err)
	}
	for _, call := range s.calls {
		if strings.Contains(call, "--detach=false") {
			t.Fatalf("primeiro deploy com --detach=false: %s", call)
		}
	}
}

// Cert próprio instalado: domínios que ele não cobre são recusados antes de
// qualquer update. O rename não inventa domínio: o escolhido fica como está.
func TestDomainsMustFitCustomCert(t *testing.T) {
	r := Ref{"web", "prod"}
	s := &script{rules: map[string]string{
		"docker service ls":      "web-prod 1/1\n",
		"docker service inspect": svcJSON(t, r, map[string]string{LabelDomains: "web.example.com"}, ""),
		"docker inspect":         "ERR:no such container",
	}}
	c := NewClient(s, t.TempDir())
	ctx := context.Background()
	must(t, c.SaveSettings(ctx, Settings{Domain: "example.com"}))
	crt, key := selfSigned(t, []string{"web.example.com"}, time.Now().Add(time.Hour))
	must(t, c.SetCert(ctx, r, crt, key))
	var ce *CertError
	if err := c.SetDomains(ctx, r, []string{"web.example.com", "qa.example.org"}); !errors.As(err, &ce) || ce.Reason != "domains-not-covered" || ce.Detail != "qa.example.org" {
		t.Fatalf("set domains: %v", err)
	}
	if s.called("docker service update") {
		t.Fatalf("mexeu no serviço: %v", s.calls)
	}
	must(t, c.Rename(ctx, "web", "site"))
	if creates := strings.Join(s.calls, "\n"); !strings.Contains(creates, LabelDomains+"=web.example.com") || strings.Contains(creates, "site.example.com") {
		t.Fatalf("rename mexeu no domínio: %v", s.calls)
	}
	must(t, c.SetDomains(ctx, r, []string{"web.example.com"}))
	must(t, c.SetDomains(ctx, r, nil))
	must(t, c.RemoveCert(ctx, r))
	must(t, c.SetDomains(ctx, r, []string{"qa.example.org"}))
}

// O lock do proxy vale entre processos: outro Client na mesma pasta de dados
// (o `dokk certs` ao lado do painel) espera.
func TestProxyLockAcrossClients(t *testing.T) {
	dir := t.TempDir()
	a, b := NewClient(&script{}, dir), NewClient(&script{}, dir)
	unlock, err := a.lockProxy()
	must(t, err)
	got := make(chan struct{})
	go func() {
		u, err := b.lockProxy()
		if err == nil {
			u()
		}
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("o segundo Client passou com o lock tomado")
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	select {
	case <-got:
	case <-time.After(60 * time.Second):
		t.Fatal("o lock não foi solto")
	}
}

// flaky falha as n primeiras chamadas que começam com prefix.
type flaky struct {
	*script
	prefix, err string
	n           int
}

func (f *flaky) Run(ctx context.Context, name string, args ...string) (string, error) {
	out, err := f.script.Run(ctx, name, args...)
	if cmd := name + " " + strings.Join(args, " "); strings.HasPrefix(cmd, f.prefix) && f.n > 0 {
		f.n--
		return "", errors.New(f.err)
	}
	return out, err
}

// Update logo depois do create: o Swarm recusa com "update out of sequence"
// e o update é repetido.
func TestUpdateRetriesOutOfSequence(t *testing.T) {
	r := Ref{"web", "prod"}
	s := &script{rules: map[string]string{"docker service inspect": svcJSON(t, r, nil, ""), "docker inspect": "ERR:no such container"}}
	c := NewClient(&flaky{script: s, prefix: "docker service update", err: "rpc error: code = Unknown desc = update out of sequence", n: 2}, t.TempDir())
	must(t, c.SetPort(context.Background(), r, 8080))
}

// Nome recém-liberado: o Swarm ainda remove a rede antiga e o primeiro
// create falha; a rede é recriada e o create repetido.
func TestCreateEnvRetriesWhenOldNetworkIsVanishing(t *testing.T) {
	createRetry = time.Millisecond
	s := &script{rules: map[string]string{"docker service inspect": "ERR:no such service", "docker inspect": "ERR:no such container"}}
	c := NewClient(&flaky{script: s, prefix: "docker service create", err: "Error response from daemon: network zn7vpac not found", n: 1}, t.TempDir())
	must(t, c.CreateEnv(context.Background(), Ref{"b", "prod"}))
	creates, nets := 0, 0
	for _, call := range s.calls {
		if strings.HasPrefix(call, "docker service create") {
			creates++
		}
		if strings.HasPrefix(call, "docker network create") {
			nets++
		}
	}
	if creates != 2 || nets != 2 {
		t.Fatalf("service create = %d, network create = %d", creates, nets)
	}
}
