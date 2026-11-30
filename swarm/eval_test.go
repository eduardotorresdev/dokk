package swarm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func index(calls []string, prefix string) int {
	for i, c := range calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

func replicated(s service, n uint64) service {
	s.Spec.Mode.Replicated = &struct{ Replicas *uint64 }{&n}
	return s
}

// Um serviço que some entre o `service ls` e o `service inspect` (remoção em
// andamento) não derruba a listagem: os outros continuam.
func TestServicesTolerateVanishing(t *testing.T) {
	s := &script{rules: map[string]string{
		"docker service ls":                     "a-prod 1/1\nb-prod 1/1\n",
		"docker service inspect a-prod b-prod":  "ERR:Error response from daemon: no such service: b-prod",
		"docker service inspect a-prod":         "[" + mustJSON(t, mkService(Ref{"a", "prod"}, nil)) + "]",
		"docker service inspect b-prod":         "ERR:no such service: b-prod",
		"docker network ls --no-trunc --filter": "n1 shared\n",
	}}
	c := NewClient(s, t.TempDir())
	apps, err := c.ListApps(context.Background())
	if err != nil || len(apps) != 1 || apps[0].Name != "a" {
		t.Fatalf("ListApps = %+v %v", apps, err)
	}
	if _, err := c.Networks(context.Background()); err != nil {
		t.Fatalf("Networks: %v", err)
	}
}

// Proxy que não sincroniza não deixa sobra: rede, histórico e cert do
// ambiente saem do mesmo jeito, os outros ambientes também são removidos, e
// repetir a remoção não falha.
func TestRemoveFinishesCleanupWhenProxyFails(t *testing.T) {
	dir := t.TempDir()
	s := proxyScript(t)
	s.rules["docker service ls"] = "web-prod 1/1\nweb-qa 1/1\n"
	s.rules["docker service inspect"] = "[" + mustJSON(t, mkService(Ref{"web", "prod"}, nil)) + "," + mustJSON(t, mkService(Ref{"web", "qa"}, nil)) + "]"
	s.rules["docker exec dokk-caddy caddy validate"] = "ERR:Error: boom"
	c := NewClient(s, dir)
	for _, env := range []string{"prod", "qa"} {
		r := Ref{"web", env}
		c.record(r, Deploy{Image: "nginx:1", Status: "succeeded", StartedAt: time.Now()})
		crt, key := c.certPaths(r)
		must(t, writeFile(crt, []byte("c")))
		must(t, writeFile(key, []byte("k")))
	}
	var ce *CaddyConfigError
	if err := c.Destroy(context.Background(), "web"); !errors.As(err, &ce) {
		t.Fatalf("erro = %v", err)
	}
	for _, env := range []string{"prod", "qa"} {
		r := Ref{"web", env}
		crt, key := c.certPaths(r)
		if !s.called("docker service rm "+r.Service()) || !s.called("docker network disconnect --force "+r.Network()) || !s.called("docker network rm "+r.Network()) || len(c.deploys(r)) != 0 || fileExists(crt) || fileExists(key) {
			t.Errorf("%s ficou pela metade: %v", r.Service(), s.calls)
		}
	}
	s.rules["docker service rm"] = "ERR:service web-prod not found"
	delete(s.rules, "docker exec dokk-caddy caddy validate")
	if err := c.Destroy(context.Background(), "web"); err != nil {
		t.Fatalf("repetir a remoção: %v", err)
	}
}

// Rename com volume: o serviço antigo sai e os containers dele param antes
// de o novo existir. Sem volume o novo sobe primeiro. A imagem do novo é a
// tag pedida, não o digest em que o Swarm prendeu a antiga.
func TestRenameStopsFirstWithVolume(t *testing.T) {
	stopPoll = time.Millisecond
	for _, withVolume := range []bool{true, false} {
		svc := mkService(Ref{"db", "prod"}, nil)
		svc.Spec.Labels[LabelImage] = "postgres:16"
		svc.Spec.TaskTemplate.ContainerSpec.Image = "postgres:16@sha256:abc"
		if withVolume {
			svc.Spec.TaskTemplate.ContainerSpec.Mounts = append(svc.Spec.TaskTemplate.ContainerSpec.Mounts, struct {
				Type, Source, Target string
				ReadOnly             bool
			}{"volume", "pgdata", "/data", false})
		}
		s := &script{rules: map[string]string{
			"docker service ls":      "db-prod 0/0\n",
			"docker service inspect": "[" + mustJSON(t, svc) + "]",
			"docker inspect":         "ERR:no such container",
			"docker ps --quiet":      "c1\n",
		}}
		c := NewClient(nil, t.TempDir())
		polls := 0
		c.Runner = hook{s, func(cmd string) {
			if strings.HasPrefix(cmd, "docker ps --quiet") {
				if polls++; polls == 3 {
					s.rules["docker ps --quiet"] = ""
				}
			}
		}}
		must(t, c.Rename(context.Background(), "db", "pg"))
		rm, ps, create := index(s.calls, "docker service rm db-prod"), index(s.calls, "docker ps --quiet --filter label=com.docker.swarm.service.name=db-prod"), index(s.calls, "docker service create")
		if rm < 0 || create < 0 {
			t.Fatalf("calls: %v", s.calls)
		}
		if withVolume && !(rm < ps && ps < create && polls == 3) {
			t.Errorf("com volume o novo subiu antes de o antigo parar (rm %d, ps %d, create %d, polls %d)", rm, ps, create, polls)
		}
		if !withVolume && !(create < rm && ps < 0) {
			t.Errorf("sem volume devia ser start-first (rm %d, create %d)", rm, create)
		}
		if got := s.calls[create]; !strings.HasSuffix(got, " postgres:16") {
			t.Errorf("imagem do serviço novo: %s", got)
		}
	}
}

// blocking segura o `service update --detach=false` até o contexto acabar.
type blocking struct{ *script }

func (b blocking) Run(ctx context.Context, name string, args ...string) (string, error) {
	out, err := b.script.Run(ctx, name, args...)
	if len(args) > 1 && args[1] == "update" && strings.Contains(strings.Join(args, " "), "--detach=false") {
		<-ctx.Done()
		return "", ctx.Err()
	}
	return out, err
}

// Variável numa app que estava no ar e não sobe com o valor novo SEM o Swarm
// reverter (as tasks caem depois da janela; ou o prazo do deploy acaba): o
// dokk volta a spec anterior ele mesmo e o erro é o mesmo do rollback.
func TestConfigRevertsWhenSwarmDoesNot(t *testing.T) {
	r := Ref{"web", "prod"}
	svc := replicated(mkService(r, map[string]string{"A": "old"}), 1)
	svc.Spec.Labels[LabelImage] = "nginx:1"
	base := func() *script {
		return &script{rules: map[string]string{
			"docker service inspect": "[" + mustJSON(t, svc) + "]",
			"docker service ps":      "t1 Running 1 minute ago\n",
		}}
	}
	check := func(name string, c *Client, s *script) {
		t.Helper()
		err := c.SetConfig(context.Background(), r, "A", "s3cret")
		var rb *DeployRolledBackError
		if !errors.As(err, &rb) || strings.Contains(err.Error(), "s3cret") {
			t.Fatalf("%s: erro = %v", name, err)
		}
		if !s.called("docker service rollback --detach=false --quiet web-prod") {
			t.Fatalf("%s: a spec anterior não voltou: %v", name, s.calls)
		}
		if h := c.deploys(r); len(h) != 1 || h[0].Kind != "config" || h[0].Status != "failed" || strings.Contains(h[0].Log, "s3cret") {
			t.Fatalf("%s: histórico = %+v", name, h)
		}
	}

	s := base()
	c := NewClient(nil, t.TempDir())
	c.Runner = hook{s, func(cmd string) {
		if strings.HasPrefix(cmd, "docker service update") {
			s.rules["docker service ps web-prod --no-trunc --format {{.ID}}|"] = "t1|Shutdown|Shutdown 1 second ago|\nn1|Shutdown|Failed 1 second ago|boom\nn2|Shutdown|Failed 1 second ago|boom\nn3|Shutdown|Failed 1 second ago|boom\n"
		}
	}}
	check("tasks caem depois do update", c, s)

	old := deployTimeout
	deployTimeout = 30 * time.Millisecond
	defer func() { deployTimeout = old }()
	s = base()
	c = NewClient(blocking{s}, t.TempDir())
	check("prazo do deploy", c, s)
}

// App que já estava caída (réplicas pedidas, nenhuma task rodando): o valor
// fica gravado (o Swarm não reverte), o erro diz isso e a tentativa vai para
// o histórico. App parada: grava sem tentar, sem erro e sem histórico.
func TestConfigOnDownAndStoppedApp(t *testing.T) {
	r := Ref{"web", "prod"}
	down := replicated(mkService(r, nil), 1)
	down.Spec.Labels[LabelImage] = "nginx:1"
	s := &script{rules: map[string]string{
		"docker service inspect":                                  "[" + mustJSON(t, down) + "]",
		"docker service ps web-prod --no-trunc --format {{.ID}} ": "o1 Failed 1 minute ago\n",
	}}
	c := NewClient(nil, t.TempDir())
	c.Runner = hook{s, func(cmd string) {
		if strings.HasPrefix(cmd, "docker service update") {
			s.rules["docker service ps web-prod --no-trunc --format {{.ID}}|"] = "o1|Shutdown|Failed 1 minute ago|x\nn1|Shutdown|Failed 1 second ago|missing B\nn2|Shutdown|Failed 1 second ago|missing B\nn3|Shutdown|Failed 1 second ago|missing B\n"
		}
	}}
	err := c.SetConfig(context.Background(), r, "A", "1")
	var st *ConfigStoredError
	if !errors.As(err, &st) || st.Message != "missing B" {
		t.Fatalf("erro = %v", err)
	}
	up := s.calls[index(s.calls, "docker service update")]
	if !strings.Contains(up, "--update-failure-action continue") || strings.Contains(up, "--update-failure-action rollback") || s.called("docker service rollback") {
		t.Fatalf("o valor não ficaria gravado: %v", s.calls)
	}
	if h := c.deploys(r); len(h) != 1 || h[0].Status != "failed" || !strings.HasPrefix(h[0].Log, "A: ") {
		t.Fatalf("histórico = %+v", h)
	}
	// Com a segunda variável ela sobe: sucesso.
	c.Runner = hook{s, func(cmd string) {
		if strings.HasPrefix(cmd, "docker service update") {
			s.rules["docker service ps web-prod --no-trunc --format {{.ID}}|"] = "n9|Running|Running 1 second ago|\n"
		}
	}}
	must(t, c.SetConfig(context.Background(), r, "B", "2"))

	stopped := mkService(r, nil)
	stopped.Spec.Labels[LabelImage] = "nginx:1"
	s2 := &script{rules: map[string]string{"docker service inspect": "[" + mustJSON(t, stopped) + "]"}}
	c2 := NewClient(s2, t.TempDir())
	must(t, c2.SetConfig(context.Background(), r, "A", "1"))
	if up := s2.calls[index(s2.calls, "docker service update")]; !strings.Contains(up, "--update-failure-action rollback") || !strings.Contains(up, "--env-add A=1") || len(c2.deploys(r)) != 0 {
		t.Fatalf("app parada: %v %+v", s2.calls, c2.deploys(r))
	}
}

// Domínio repetido em dois serviços (label posto por fora): o mais antigo
// fica com ele, o outro é ignorado no Caddyfile e avisado na listagem; os
// demais domínios continuam. Pela API do dokk o repetido é recusado.
func TestDuplicateDomainDoesNotBreakProxy(t *testing.T) {
	old := mkService(Ref{"a", "prod"}, nil)
	old.CreatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	old.Spec.Labels[LabelDomains] = "x.example.com"
	dup := mkService(Ref{"0new", "prod"}, nil) // nome menor: quem decide é a data
	dup.CreatedAt = old.CreatedAt.Add(time.Hour)
	dup.Spec.Labels[LabelDomains] = "x.example.com own.example.com"
	only := mkService(Ref{"z", "prod"}, nil)
	only.CreatedAt = old.CreatedAt.Add(2 * time.Hour)
	only.Spec.Labels[LabelDomains] = "x.example.com"
	c := NewClient(nil, t.TempDir())
	sites, nets, _ := c.sites([]service{only, dup, old})
	text := GenerateCaddyfile(sites, "")
	if strings.Count(text, "x.example.com") != 1 || !strings.Contains(text, "x.example.com {\n\troute {\n"+stripHeaders+routeGuard("a-prod")+"\t\treverse_proxy {file./etc/caddy/routes/a-prod}:80 {") || !strings.Contains(text, "own.example.com {\n\troute {\n"+stripHeaders+routeGuard("0new-prod")+"\t\treverse_proxy {file./etc/caddy/routes/0new-prod}:80 {") || strings.Contains(text, "z-prod") {
		t.Fatalf("Caddyfile:\n%s", text)
	}
	if len(nets) != 2 {
		t.Fatalf("redes do Caddy = %v", nets)
	}
	s := &script{rules: map[string]string{
		"docker service ls":      "a-prod 1/1\n0new-prod 1/1\nz-prod 1/1\n",
		"docker service inspect": "[" + mustJSON(t, old) + "," + mustJSON(t, dup) + "," + mustJSON(t, only) + "]",
	}}
	c.Runner = s
	apps, err := c.ListApps(context.Background())
	must(t, err)
	for _, a := range apps {
		want := map[string]int{"a": 0, "0new": 1, "z": 1}[a.Name]
		if len(a.DomainConflicts) != want {
			t.Errorf("%s: conflitos = %v", a.Name, a.DomainConflicts)
		}
	}
	s.rules["docker service inspect z-prod"] = "[" + mustJSON(t, only) + "]"
	var inUse *DomainInUseError
	if err := c.SetDomains(context.Background(), Ref{"z", "prod"}, []string{"own.example.com"}); !errors.As(err, &inUse) || inUse.App != "0new" || s.called("docker service update") {
		t.Fatalf("domínio de outra app aceito: %v %v", err, s.calls)
	}
}

func TestCertNotYetValidAndNoEcho(t *testing.T) {
	now := time.Now()
	crt, key := selfSigned(t, []string{"web.example.com"}, now.Add(72*time.Hour)) // NotBefore = agora+24h
	var ce *CertError
	if err := ValidateCertPair(crt, key, []string{"web.example.com"}, now); !errors.As(err, &ce) || ce.Reason != "not-yet-valid" {
		t.Fatalf("cert que ainda não vale: %v", err)
	}
	evil := []byte("-----BEGIN TEXTO-DE-QUEM-MANDOU-----\nAAAA\n-----END TEXTO-DE-QUEM-MANDOU-----\n")
	if err := ValidateCertPair(crt, evil, []string{"web.example.com"}, now); !errors.As(err, &ce) || ce.Reason != "parse" || strings.Contains(err.Error(), "TEXTO-DE-QUEM-MANDOU") {
		t.Fatalf("erro repete o texto de quem mandou: %v", err)
	}
}

// A chave foi gravada e o cert não: a chave nova não fica para trás.
func TestSwapCertRestoresWhenCertWriteFails(t *testing.T) {
	r := Ref{"web", "prod"}
	c := NewClient(&script{}, t.TempDir())
	crt, key := c.certPaths(r)
	must(t, os.MkdirAll(filepath.Join(crt, "ocupado"), 0o700)) // o rename por cima falha
	if err := c.swapCert(context.Background(), r, []byte("cert"), []byte("key")); err == nil {
		t.Fatal("esperava erro na gravação do cert")
	}
	if fileExists(key) {
		t.Fatal("a chave nova ficou sem o cert")
	}
}

// Porta: se o Caddy recusa a config, o label volta ao valor anterior.
func TestSetPortRevertsOnProxyFailure(t *testing.T) {
	s := proxyScript(t)
	s.rules["docker exec dokk-caddy caddy validate"] = "ERR:Error: boom"
	c := NewClient(s, t.TempDir())
	var ce *CaddyConfigError
	if err := c.SetPort(context.Background(), Ref{"web", "prod"}, 8080); !errors.As(err, &ce) {
		t.Fatalf("erro = %v", err)
	}
	set, back := index(s.calls, "docker service update --with-registry-auth --update-monitor 30s --update-failure-action rollback --update-order start-first --rollback-order start-first --label-add dokk.port=8080"), -1
	for i, call := range s.calls {
		if strings.Contains(call, "--label-add dokk.port=3000") {
			back = i
		}
	}
	if set < 0 || back < set {
		t.Fatalf("label não voltou: %v", s.calls)
	}
}

// Ligar quem já está ligado (e desligar quem não está) é sucesso sem update.
func TestConnectIsIdempotent(t *testing.T) {
	r := Ref{"web", "prod"}
	s := &script{rules: map[string]string{
		"docker service ls":                     "web-prod 1/1\n",
		"docker service inspect":                "[" + mustJSON(t, mkService(r, nil, "n1")) + "]",
		"docker network ls --no-trunc --filter": "n1 shared\nn2 free\n",
	}}
	c := NewClient(s, t.TempDir())
	must(t, c.Connect(context.Background(), "shared", r))
	must(t, c.Disconnect(context.Background(), "free", r))
	if s.called("docker service update") {
		t.Fatalf("update desnecessário: %v", s.calls)
	}
	must(t, c.Disconnect(context.Background(), "shared", r))
	if !s.called("docker service update") {
		t.Fatal("desligar de verdade não chamou o update")
	}
}

// A causa é a linha de erro, mesmo com uma linha de info depois dela.
func TestCaddyErrorSkipsInfoLines(t *testing.T) {
	in := "docker exec: exit status 1: Error: adapting config using caddyfile: ambiguous site definition: a.b\n{\"level\":\"info\",\"msg\":\"adapted config to JSON\",\"adapter\":\"caddyfile\"}"
	if got := caddyError(in); got != "adapting config using caddyfile: ambiguous site definition: a.b" {
		t.Fatal(got)
	}
}

// Reload recusado: além do arquivo, a config anterior é recarregada no Caddy.
func TestReloadFailureReloadsPrevious(t *testing.T) {
	dir := t.TempDir()
	s := proxyScript(t)
	s.rules["docker exec dokk-caddy caddy reload"] = "ERR:Error: caddy responded with error: HTTP 400"
	c := NewClient(s, dir)
	must(t, writeFile(filepath.Join(dir, "caddy", "etc", "Caddyfile"), []byte("anterior")))
	if err := c.SyncProxy(context.Background()); err == nil {
		t.Fatal("esperava erro")
	}
	n := 0
	for _, call := range s.calls {
		if strings.HasPrefix(call, "docker exec dokk-caddy caddy reload") {
			n++
		}
	}
	if last := s.calls[len(s.calls)-1]; n != 2 || !strings.HasSuffix(last, "--force") {
		t.Fatalf("a config anterior não foi recarregada: %v", s.calls)
	}
}

// Bind dentro de <data>/storage: o dokk cria a pasta; fora dali, não.
func TestSetMountsCreatesStorageDir(t *testing.T) {
	dir := t.TempDir()
	r := Ref{"db", "prod"}
	s := &script{rules: map[string]string{"docker service inspect": "[" + mustJSON(t, mkService(r, nil)) + "]"}}
	c := NewClient(s, dir)
	in, out := filepath.Join(dir, "storage", "db", "data"), filepath.Join(dir, "storage", "..", "fora")
	must(t, c.SetMounts(context.Background(), r, []Mount{{Host: in, Container: "/data"}, {Host: out, Container: "/x"}}))
	if st, err := os.Stat(in); err != nil || !st.IsDir() {
		t.Fatalf("pasta não criada: %v", err)
	}
	if fileExists(filepath.Join(dir, "fora")) {
		t.Fatal("criou pasta fora de storage")
	}
}

// O cache dos detalhes guarda um serviço com o mesmo nome e outro ID (a app
// foi removida e recriada antes de a coleta seguinte rodar): a leitura das
// variáveis relê o serviço atual, nunca devolve as da app que já não existe.
func TestConfigCacheIsKeyedByServiceID(t *testing.T) {
	r := Ref{"web", "prod"}
	old := mkService(r, map[string]string{"SECRET": "da-app-removida"})
	old.ID = "old"
	cur := mkService(r, map[string]string{"FRESH": "1"})
	cur.ID = "new"
	s := &script{rules: map[string]string{"docker service inspect": "[" + mustJSON(t, cur) + "]"}}
	m := NewMonitor(NewClient(s, t.TempDir()), time.Hour)
	m.apps = []App{{Name: "web", Env: "prod", ServiceID: "new"}}
	m.details = &DetailSource{services: []service{old}}
	close(m.detailsReady)
	vars, err := m.Config(context.Background(), r)
	if err != nil || vars["SECRET"] != "" || vars["FRESH"] != "1" {
		t.Fatalf("config = %v %v", vars, err)
	}
	if d, _ := m.Detail(context.Background(), r); strings.Join(d.ConfigKeys, ",") != "FRESH" {
		t.Fatalf("detalhe = %+v", d.ConfigKeys)
	}
	// O serviço sumiu de vez: nada, em vez do antigo.
	m.details = &DetailSource{services: []service{old}}
	s.rules["docker service inspect"] = "ERR:no such service"
	if vars, _ := m.Config(context.Background(), r); len(vars) != 0 {
		t.Fatalf("config de serviço que não existe = %v", vars)
	}
	// Removido pelo dokk: sai do cache na hora.
	m.details = &DetailSource{services: []service{cur}}
	m.Remove("web", "new")
	if _, ok := m.details.find(r); ok {
		t.Fatal("o cache guardou as variáveis de uma app removida")
	}
}

// A remoção que termina depois de a app ter sido recriada com o mesmo nome só
// tira o serviço que removeu: a app nova continua na lista, sem marca que a
// esconda nas coletas seguintes.
func TestRemoveSparesRecreatedService(t *testing.T) {
	m := NewMonitor(NewClient(&script{}, t.TempDir()), time.Hour)
	fresh := []App{{Name: "web", Env: "prod", ServiceID: "new"}, {Name: "web", Env: "qa", ServiceID: "qa2"}}
	m.apps = slices.Clone(fresh)
	m.Remove("web", "old")
	m.RemoveEnv(Ref{"web", "qa"}, "qa1")
	if len(m.apps) != 2 || len(m.removed) != 0 {
		t.Fatalf("a remoção atrasada escondeu a app nova: %+v %+v", m.apps, m.removed)
	}
	if got := m.dropRemovedLocked(fresh); len(got) != 2 {
		t.Fatalf("coleta seguinte = %+v", got)
	}
	m.Remove("web", "new")
	if len(m.apps) != 1 || m.apps[0].Env != "qa" {
		t.Fatalf("remover o serviço certo = %+v", m.apps)
	}
}

// Trocar a origem de um volume no mesmo destino não pode tirar o destino: o
// docker aplica o --mount-rm depois do --mount-add e o serviço ficaria sem
// volume nenhum.
func TestSetMountsSameTargetKeepsTheVolume(t *testing.T) {
	r := Ref{"db", "prod"}
	svc := mkService(r, nil)
	for _, target := range []string{"/data", "/old"} {
		svc.Spec.TaskTemplate.ContainerSpec.Mounts = append(svc.Spec.TaskTemplate.ContainerSpec.Mounts, struct {
			Type, Source, Target string
			ReadOnly             bool
		}{"volume", "v1", target, false})
	}
	s := &script{rules: map[string]string{"docker service inspect": "[" + mustJSON(t, svc) + "]"}}
	c := NewClient(s, t.TempDir())
	must(t, c.SetMounts(context.Background(), r, []Mount{{Host: "v2", Container: "/data"}}))
	up := s.calls[index(s.calls, "docker service update")]
	if strings.Contains(up, "--mount-rm /data") || !strings.Contains(up, "--mount-rm /old") || !strings.Contains(up, "--mount-add type=volume,source=v2,target=/data") {
		t.Fatalf("update = %s", up)
	}
}
