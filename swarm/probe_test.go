package swarm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// probeFixture: web-prod no ar, com domínio, porta 8080 e o Caddy na rede.
func probeFixture(t *testing.T, labels map[string]string, caddyNets string) (*Client, *script, Ref) {
	t.Helper()
	probeTimeout, probeEvery = 20*time.Millisecond, time.Millisecond
	t.Cleanup(func() { probeTimeout, probeEvery = 30*time.Second, time.Second })
	r := Ref{"web", "prod"}
	svc := replicated(mkService(r, nil), 1)
	svc.Spec.Labels[LabelImage] = "nginx:1"
	for k, v := range labels {
		svc.Spec.Labels[k] = v
	}
	s := &script{rules: map[string]string{
		"docker service inspect": "[" + mustJSON(t, svc) + "]",
		"docker service ps":      "t1 Running 1 minute ago\n",
		"docker service ps web-prod --no-trunc --format {{.ID}}|": "t2|Running|Running 1 second ago|\n",
		"docker inspect -f {{json":                                caddyNets,
		"docker exec dokk-caddy nc -z":                            "ERR:exit status 1",
	}}
	return NewClient(s, t.TempDir()), s, r
}

var served = map[string]string{LabelDomains: "web.example.com", LabelPort: "8080"}

// O Swarm deu o rollout por bom mas a porta nunca abriu (processo de pé sem
// escutar): o deploy falha, a versão anterior volta e o histórico registra.
func TestInstallRollsBackWhenPortNeverOpens(t *testing.T) {
	c, s, r := probeFixture(t, served, `{"dokk-web-prod":{}}`)
	var steps []string
	ctx := WithProgress(context.Background(), func(step string) { steps = append(steps, step) })
	err := c.Install(ctx, r, "nginx:2")
	var rb *DeployRolledBackError
	if !errors.As(err, &rb) || rb.Port != 8080 || !strings.Contains(rb.Message, "port 8080 never opened") {
		t.Fatalf("erro = %v", err)
	}
	if !s.called("docker exec dokk-caddy nc -z -w 2 web-prod 8080") || !s.called("docker service rollback --detach=false --quiet web-prod") {
		t.Fatalf("calls: %v", s.calls)
	}
	if h := c.deploys(r); len(h) != 1 || h[0].Status != "failed" || h[0].Image != "nginx:2" {
		t.Fatalf("histórico = %+v", h)
	}
	if strings.Join(steps, ",") != StepPort {
		t.Fatalf("etapas = %v", steps)
	}
	if up := s.calls[index(s.calls, "docker service update")]; !strings.Contains(up, "--update-monitor 30s") {
		t.Fatalf("janela de monitor: %s", up)
	}
	if !strings.Contains(strings.Join(createArgs(Spec{Ref: r}), " "), "--update-monitor 30s") {
		t.Fatal("serviço novo sem a janela de 30s")
	}
}

// A porta abre: sucesso, sem rollback.
func TestInstallPassesWhenPortOpens(t *testing.T) {
	c, s, r := probeFixture(t, served, `{"dokk-web-prod":{}}`)
	s.rules["docker exec dokk-caddy nc -z"] = ""
	must(t, c.Install(context.Background(), r, "nginx:2"))
	if s.called("docker service rollback") {
		t.Fatalf("calls: %v", s.calls)
	}
}

// Sem domínio ou sem o Caddy na rede (domínio ignorado por conflito): não
// sonda e nunca falha por causa da porta. A troca
// de porta de uma app servida confere a porta nova antes (ver
// TestSetPortRefusesClosedPort).
func TestProbeOnlyWhenServed(t *testing.T) {
	for name, tc := range map[string]struct {
		labels map[string]string
		nets   string
	}{
		"sem domínio":        {map[string]string{LabelPort: "8080"}, `{"dokk-web-prod":{}}`},
		"caddy fora da rede": {served, `{"bridge":{}}`},
	} {
		c, s, r := probeFixture(t, tc.labels, tc.nets)
		if err := c.Install(context.Background(), r, "nginx:2"); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if s.called("docker exec dokk-caddy nc") || s.called("docker service rollback") {
			t.Errorf("%s: sondou: %v", name, s.calls)
		}
	}
	// Troca de porta sem domínio: nada para conferir.
	c, s, r := probeFixture(t, map[string]string{LabelPort: "8080"}, `{"dokk-web-prod":{}}`)
	s.rules["docker exec dokk-caddy caddy"] = ""
	must(t, c.SetPort(context.Background(), r, 9090))
	if s.called("docker exec dokk-caddy nc") {
		t.Fatalf("troca de porta sem domínio sondou: %v", s.calls)
	}
}

// Primeiro deploy (nada no ar antes): a porta que não abre é falha, sem
// fingir que existe versão anterior (nenhum rollback).
func TestFirstDeployPortNeverOpens(t *testing.T) {
	c, s, r := probeFixture(t, served, `{"dokk-web-prod":{}}`)
	s.rules["docker service ps"] = ""
	err := c.Install(context.Background(), r, "nginx:2")
	var df *DeployFailedError
	if !errors.As(err, &df) || df.Port != 8080 || s.called("docker service rollback") {
		t.Fatalf("erro = %v, calls %v", err, s.calls)
	}
}

// Os testes da troca rodam sem candidato (candidate_test.go cobre ele).
func init() { stableFor, candidates, candidateDrain = 0, false, 0 }

// Imagem boa instalada sobre um serviço em laço de queda: uma task passando
// por "Running" não basta, o sucesso só sai quando o Swarm dá o rollout por
// concluído. Rollout que o Swarm reverteu ou pausou é falha.
func TestInstallOverCrashLoopWaitsForSwarm(t *testing.T) {
	waitPoll = time.Millisecond
	t.Cleanup(func() { waitPoll = 2 * time.Second })
	r := Ref{"web", "prod"}
	down := replicated(mkService(r, nil), 1)
	down.Spec.Labels[LabelImage] = "app:bad"
	status := func(state, at string) string {
		return "[" + strings.TrimSuffix(mustJSON(t, down), "}") + `,"UpdateStatus":{"State":"` + state + `","StartedAt":"` + at + `","Message":"` + state + `"}}]`
	}
	const ps = "docker service ps web-prod --no-trunc --format {{.ID}}|"
	s := &script{rules: map[string]string{
		"docker service inspect":                                  "[" + mustJSON(t, down) + "]",
		"docker service ps web-prod --no-trunc --format {{.ID}} ": "o1 Failed 1 minute ago\n",
	}}
	c := NewClient(nil, t.TempDir())
	polls := 0
	c.Runner = hook{s, func(cmd string) {
		switch {
		case strings.HasPrefix(cmd, "docker service update"):
			s.rules["docker service inspect"] = status("updating", "2026-01-02T00:00:00Z")
			s.rules[ps] = "o2|Running|Running 1 second ago|\n"
		case strings.HasPrefix(cmd, ps):
			if polls++; polls == 5 {
				s.rules["docker service inspect"] = status("completed", "2026-01-02T00:00:00Z")
			}
		}
	}}
	must(t, c.Install(context.Background(), r, "app:good"))
	if polls < 5 {
		t.Fatalf("sucesso antes de o Swarm concluir o rollout (%d leituras)", polls)
	}
	c.Runner = hook{s, func(cmd string) {
		if strings.HasPrefix(cmd, "docker service update") {
			s.rules["docker service inspect"] = status("rollback_paused", "2026-01-03T00:00:00Z")
		}
	}}
	var df *DeployFailedError
	if err := c.Install(context.Background(), r, "app:worse"); !errors.As(err, &df) {
		t.Fatalf("rollback_paused = %v", err)
	}
	// Variável numa app caída: se o Swarm desfez, não diz que gravou.
	c.Runner = hook{s, func(cmd string) {
		if strings.HasPrefix(cmd, "docker service update") {
			s.rules["docker service inspect"] = status("rollback_paused", "2026-01-04T00:00:00Z")
		}
	}}
	var cs *ConfigSetError
	if err := c.SetConfig(context.Background(), r, "A", "1"); !errors.As(err, &cs) {
		t.Fatalf("config com rollback = %v", err)
	}
}

// Start de uma app que cai em laço: cada tentativa passa por "Running" mas
// nenhuma fica; a ação falha e a tentativa vai para o histórico com o motivo.
func TestStartOfCrashingAppFailsAndIsRecorded(t *testing.T) {
	stableFor, waitPoll = 30*time.Millisecond, time.Millisecond
	t.Cleanup(func() { stableFor, waitPoll = 0, 2*time.Second })
	r := Ref{"web", "prod"}
	svc := mkService(r, nil)
	svc.Spec.Labels[LabelImage] = "app:1"
	const ps = "docker service ps web-prod --no-trunc --format {{.ID}}|"
	s := &script{rules: map[string]string{"docker service inspect": "[" + mustJSON(t, svc) + "]"}}
	c := NewClient(nil, t.TempDir())
	n := 0
	c.Runner = hook{s, func(cmd string) {
		switch {
		case strings.HasPrefix(cmd, "docker service update"):
			s.rules["docker service inspect"] = "[" + mustJSON(t, replicated(svc, 1)) + "]"
		case strings.HasPrefix(cmd, ps):
			n++
			out := fmt.Sprintf("t%d|Running|Running 1 second ago|\n", n)
			for i := 1; i < n; i++ {
				out += fmt.Sprintf("t%d|Shutdown|Failed 1 second ago|boom\n", i)
			}
			s.rules[ps] = out
		}
	}}
	var df *DeployFailedError
	if err := c.PsAction(context.Background(), r, "start"); !errors.As(err, &df) || df.Message != "boom" {
		t.Fatalf("start = %v", err)
	}
	if h := c.deploys(r); len(h) != 1 || h[0].Kind != "start" || h[0].Status != "failed" || !strings.Contains(h[0].Log, "boom") {
		t.Fatalf("histórico = %+v", h)
	}
	// A task fica de pé: sucesso (depois de stableFor), sem registro novo.
	c.Runner = s
	s.rules[ps] = "t9|Running|Running 1 second ago|\n"
	at := time.Now()
	must(t, c.PsAction(context.Background(), r, "start"))
	if time.Since(at) < stableFor || len(c.deploys(r)) != 1 {
		t.Fatalf("start bom: %v, histórico %+v", time.Since(at), c.deploys(r))
	}
}

type staleFirst struct {
	*script
	started, release chan struct{}
	first            sync.Once
}

func (s *staleFirst) Run(ctx context.Context, name string, args ...string) (string, error) {
	stale := false
	if len(args) > 1 && args[1] == "ls" {
		s.first.Do(func() { stale = true })
	}
	if stale {
		close(s.started)
		<-s.release
		return "", nil // a lista de antes do create: nenhum serviço
	}
	return s.script.Run(ctx, name, args...)
}

// Uma coleta que começou antes do create e termina depois da coleta dele não
// apaga a app nova do snapshot (ela sumia até a coleta seguinte).
func TestStaleRefreshDoesNotHideNewApp(t *testing.T) {
	r := Ref{"web", "prod"}
	s := &staleFirst{script: &script{rules: map[string]string{
		"docker service ls":      "web-prod 0/0\n",
		"docker service inspect": "[" + mustJSON(t, mkService(r, nil)) + "]",
	}}, started: make(chan struct{}), release: make(chan struct{})}
	m := NewMonitor(NewClient(s, t.TempDir()), time.Hour)
	close(m.refreshed)
	ctx := context.Background()
	go m.refresh(ctx)
	<-s.started
	done := make(chan struct{})
	go func() { m.Refresh(ctx); close(done) }()
	time.Sleep(20 * time.Millisecond)
	close(s.release)
	<-done
	if _, ok, err := m.App(ctx, "web", "prod"); !ok || err != nil {
		t.Fatalf("a app criada sumiu do snapshot: %v %v", ok, err)
	}
}

// Variável numa app cujo serviço está num rollback do Swarm: com o rollback
// em curso o dokk espera ele terminar antes do update (o Swarm engoliria o
// update e o docker sairia 0); com o rollback pausado só responde sucesso se
// o valor está mesmo na spec.
func TestConfigDuringSwarmRollback(t *testing.T) {
	waitPoll = time.Millisecond
	t.Cleanup(func() { waitPoll = 2 * time.Second })
	r := Ref{"web", "prod"}
	inspect := func(state string, env map[string]string) string {
		svc := replicated(mkService(r, env), 1)
		svc.Spec.Labels[LabelImage] = "app:1"
		at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
		svc.UpdateStatus = &struct {
			State     string
			StartedAt *time.Time
			Message   string
		}{state, &at, state}
		return "[" + mustJSON(t, svc) + "]"
	}
	s := &script{rules: map[string]string{
		"docker service inspect": inspect("rollback_started", nil),
		"docker service ps":      "t1 Running 1 minute ago\n",
		"docker service ps web-prod --no-trunc --format {{.ID}}|": "t1|Running|Running 1 minute ago|\n",
	}}
	c := NewClient(nil, t.TempDir())
	reads, updatedAt := 0, -1
	c.Runner = hook{s, func(cmd string) {
		switch {
		case strings.HasPrefix(cmd, "docker service inspect"):
			if reads++; reads == 4 {
				s.rules["docker service inspect"] = inspect("rollback_completed", nil)
			}
		case strings.HasPrefix(cmd, "docker service update"):
			updatedAt = reads
			s.rules["docker service inspect"] = inspect("rollback_completed", map[string]string{"A": "1"})
		}
	}}
	must(t, c.SetConfig(context.Background(), r, "A", "1"))
	if updatedAt < 4 {
		t.Fatalf("update durante o rollback (leitura %d)", updatedAt)
	}
	// Rollback pausado e o valor não ficou: falha, e vai para o histórico.
	s.rules["docker service inspect"] = inspect("rollback_paused", nil)
	c.Runner = s
	var cs *ConfigSetError
	if err := c.SetConfig(context.Background(), r, "B", "2"); !errors.As(err, &cs) {
		t.Fatalf("rollback pausado = %v", err)
	}
	if h := c.deploys(r); len(h) == 0 || h[len(h)-1].Status != "failed" {
		t.Fatalf("histórico = %+v", h)
	}
	// Ficou: sucesso.
	s.rules["docker service inspect"] = inspect("rollback_paused", map[string]string{"B": "2"})
	must(t, c.SetConfig(context.Background(), r, "B", "2"))
}

// O `network rm` sai 0 e a rede fica no nó por alguns segundos: a remoção só
// termina quando o nome sumiu (um create logo depois acharia a rede velha).
func TestRemoveNetworkWaitsUntilGone(t *testing.T) {
	s := &script{rules: map[string]string{"docker network inspect": "abc\n"}}
	c := NewClient(nil, t.TempDir())
	n := 0
	c.Runner = hook{s, func(cmd string) {
		if strings.HasPrefix(cmd, "docker network inspect") {
			if n++; n == 2 {
				s.rules["docker network inspect"] = "ERR:network x not found"
			}
		}
	}}
	c.removeNetwork(context.Background(), "dokk-web-prod")
	if n != 2 {
		t.Fatalf("voltou com a rede ainda no nó (%d leituras)", n)
	}
}

// Domínio sem porta configurada: o Caddy manda o tráfego para a 80, então é
// ela que precisa abrir; o erro diz que foi a padrão e como configurar outra.
func TestProbeDefaultPortWhenServed(t *testing.T) {
	c, s, r := probeFixture(t, map[string]string{LabelDomains: "web.example.com"}, `{"dokk-web-prod":{}}`)
	err := c.Install(context.Background(), r, "nginx:2")
	var df *DeployRolledBackError
	if !errors.As(err, &df) || df.Port != 80 || !df.DefaultPort || df.Ref != r || !strings.Contains(df.Message, "`dokk port set web <port>`") {
		t.Fatalf("err = %#v", err)
	}
	if !s.called("docker exec dokk-caddy nc -z -w 2 web-prod 80") {
		t.Fatalf("não sondou a 80: %v", s.calls)
	}
}
