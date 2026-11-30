package swarm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// candidateFixture: web-prod no ar (nginx:1, porta 8080, domínio servido,
// Caddy na rede, variável SECRET) e o candidato respondendo com state.
func candidateFixture(t *testing.T, state string) (*Client, *script, Ref) {
	t.Helper()
	candidates, candidateHold, waitPoll = true, 20*time.Millisecond, time.Millisecond
	probeTimeout, probeEvery = 20*time.Millisecond, time.Millisecond
	t.Cleanup(func() {
		candidates, candidateHold, waitPoll = false, 30*time.Second, 2*time.Second
		probeTimeout, probeEvery = 30*time.Second, time.Second
	})
	r := Ref{"web", "prod"}
	svc := replicated(mkService(r, map[string]string{"SECRET": "s3cr3t"}), 1)
	svc.Spec.TaskTemplate.ContainerSpec.Image = "nginx:1@sha256:old"
	for k, v := range map[string]string{LabelImage: "nginx:1", LabelDomains: "web.example.com", LabelPort: "8080"} {
		svc.Spec.Labels[k] = v
	}
	cand := mkService(Ref{}, nil)
	cand.Spec.TaskTemplate.ContainerSpec.Image = "nginx:2@sha256:new"
	s := &script{rules: map[string]string{
		"docker service inspect":                                  "[" + mustJSON(t, svc) + "]",
		"docker service inspect web-prod_candidate":               "[" + mustJSON(t, cand) + "]",
		"docker service ps":                                       "t1 Running 1 minute ago\n",
		"docker service ps web-prod --no-trunc --format {{.ID}}|": "t2|Running|Running 1 second ago|\n",
		"docker service ps web-prod_candidate":                    state,
		"docker service ls -q --filter label=dokk.candidate":      "c1\n",
		"docker inspect -f {{json":                                `{"dokk-web-prod":{}}`,
		"docker network ls":                                       "",
	}}
	c := NewClient(s, t.TempDir())
	// O painel abre os bancos ao subir; aqui também, fora dos prazos medidos.
	if _, err := c.logsDB(); err != nil {
		t.Fatal(err)
	}
	c.logFollow = func(_ context.Context, args []string, line func(string)) error {
		if strings.Contains(strings.Join(args, " "), "web-prod_candidate") {
			line("2026-11-29T10:00:00.000000001Z web-prod_candidate.1.cand1@node    | booting v2")
		}
		return nil
	}
	return c, s, r
}

// Aprovado: o candidato sobe com a spec nova (sem os labels do dokk, sem
// portas), passa na porta e na janela, e o serviço real troca com a imagem
// que o candidato rodou e a janela curta; o candidato só sai depois.
func TestCandidateProvesThenSwaps(t *testing.T) {
	c, s, r := candidateFixture(t, "Running|Running 1 second ago|\n")
	var steps []string
	ctx := WithProgress(context.Background(), func(step string) { steps = append(steps, step) })
	must(t, c.Install(ctx, r, "nginx:2"))
	create := s.calls[index(s.calls, "docker service create")]
	for _, want := range []string{"--name web-prod_candidate", "--label dokk.candidate=web-prod", "--network dokk-web-prod", "--restart-condition none", "--env SECRET=s3cr3t", " nginx:2"} {
		if !strings.Contains(create, want) {
			t.Fatalf("candidato sem %q: %s", want, create)
		}
	}
	if strings.Contains(create, LabelApp) || strings.Contains(create, "--publish") {
		t.Fatalf("candidato visível ou com porta publicada: %s", create)
	}
	if !s.called("docker exec dokk-caddy nc -z -w 2 web-prod_candidate 8080") {
		t.Fatalf("porta do candidato não conferida: %v", s.calls)
	}
	up := index(s.calls, "docker service update")
	if rm := lastIndex(s.calls, "docker service rm c1"); rm < up {
		t.Fatalf("o candidato tem de sair depois da troca: %v", s.calls)
	}
	if u := s.calls[up]; !strings.Contains(u, "--image nginx:2@sha256:new") || !strings.Contains(u, "--update-monitor 5s") || !strings.Contains(u, "--label-add dokk.image=nginx:2") {
		t.Fatalf("troca: %s", u)
	}
	if got := strings.Join(steps, ","); !strings.HasPrefix(got, StepCandidate+","+StepSwap) {
		t.Fatalf("etapas = %s", got)
	}
	// O que o candidato escreveu fica no log do ambiente, marcado.
	page, _, err := c.readLogs(r, "", 10)
	must(t, err)
	if len(page.Lines) != 1 || page.Lines[0].Slot != "candidate" || page.Lines[0].Text != "booting v2" || page.Lines[0].Image != "nginx:2" {
		t.Fatalf("log = %+v", page.Lines)
	}
}

// Reprovado (task morreu, imagem não existe, porta nunca abriu): o serviço
// real nem é tocado, o deploy falha com o motivo e vai para o histórico.
func TestCandidateRejectedLeavesServiceAlone(t *testing.T) {
	for name, tc := range map[string]struct{ state, want string }{
		"crash":    {"Shutdown|Failed 1 second ago|\"task: non-zero exit (1)\"\n", "non-zero exit (1)"},
		"exit 0":   {"Shutdown|Complete 1 second ago|\n", "exited"},
		"no image": {"Shutdown|Rejected 1 second ago|\"No such image: nginx:2\"\n", "No such image"},
		"no port":  {"Running|Running 1 second ago|\n", "port 8080 never opened"},
	} {
		t.Run(name, func(t *testing.T) {
			c, s, r := candidateFixture(t, tc.state)
			if name == "no port" {
				s.rules["docker exec dokk-caddy nc -z"] = "ERR:exit status 1"
			}
			err := c.Install(context.Background(), r, "nginx:2")
			var rb *DeployRolledBackError
			if !errors.As(err, &rb) || !strings.Contains(rb.Message, tc.want) {
				t.Fatalf("erro = %v", err)
			}
			// App servida: só a porta fechada vira o texto da porta; o resto
			// mostra o motivo real.
			if (rb.Port != 0) != (name == "no port") {
				t.Fatalf("Port = %d para %s", rb.Port, name)
			}
			if s.called("docker service update") || s.called("docker service rollback") {
				t.Fatalf("o serviço real foi tocado: %v", s.calls)
			}
			if !s.called("docker service rm c1") {
				t.Fatalf("candidato ficou: %v", s.calls)
			}
			if h := c.deploys(r); len(h) != 1 || h[0].Status != "failed" || !strings.Contains(h[0].Log, tc.want) {
				t.Fatalf("histórico = %+v", h)
			}
		})
	}
}

// Variável que quebra o boot: recusada sem gravar (o serviço real não muda),
// e o histórico registra só o nome, nunca o valor.
func TestCandidateRejectsBreakingConfig(t *testing.T) {
	c, s, r := candidateFixture(t, "Shutdown|Failed 1 second ago|\"task: non-zero exit (1)\"\n")
	err := c.SetConfig(context.Background(), r, "BREAK", "valor-quebrado")
	var rb *DeployRolledBackError
	if !errors.As(err, &rb) || s.called("docker service update") {
		t.Fatalf("erro = %v, calls = %v", err, s.calls)
	}
	if !strings.Contains(s.calls[index(s.calls, "docker service create")], "--env BREAK=valor-quebrado") {
		t.Fatal("candidato sem a variável nova")
	}
	if h := c.deploys(r); len(h) != 1 || h[0].Kind != "config" || h[0].Status != "failed" || strings.Contains(h[0].Log, "valor-quebrado") {
		t.Fatalf("histórico = %+v", h)
	}
}

// Painel desligando no meio da prova: o candidato sai, o serviço real não é
// tocado e o erro diz que nada mudou.
func TestCandidateInterrupted(t *testing.T) {
	c, s, r := candidateFixture(t, "Running|Starting 1 second ago|\n")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(30*time.Millisecond, cancel)
	err := c.Install(ctx, r, "nginx:2")
	var ie *InterruptedError
	if !errors.As(err, &ie) || ie.Swapping || s.called("docker service update") || !s.called("docker service rm c1") {
		t.Fatalf("erro = %v, calls = %v", err, s.calls)
	}
}

// Com volume não há candidato (dois processos no mesmo diretório de dados):
// a troca é direta, stop-first.
func TestNoCandidateWithVolume(t *testing.T) {
	c, s, r := candidateFixture(t, "")
	svc := replicated(mkService(r, nil), 1)
	svc.Spec.Labels[LabelImage] = "postgres:16"
	svc.Spec.TaskTemplate.ContainerSpec.Mounts = append(svc.Spec.TaskTemplate.ContainerSpec.Mounts, struct {
		Type, Source, Target string
		ReadOnly             bool
	}{"volume", "pgdata", "/data", false})
	s.rules["docker service inspect"] = "[" + mustJSON(t, svc) + "]"
	must(t, c.Install(context.Background(), r, "postgres:17"))
	if s.called("docker service create") || !strings.Contains(s.calls[index(s.calls, "docker service update")], "--update-order stop-first") {
		t.Fatalf("calls = %v", s.calls)
	}
}

func TestCandidateSpec(t *testing.T) {
	svc := replicated(mkService(Ref{"web", "prod"}, map[string]string{"A": "1", "B": "2"}, "n1"), 1)
	svc.Spec.TaskTemplate.ContainerSpec.Image = "nginx:1@sha256:x"
	sp, ok := candidateSpec(svc, map[string]string{"n1": "shared"}, []string{"--env-add", "C=3", "--env-rm", "A", "--network-rm", "shared", "--network-add", "other", "--force"})
	if !ok || sp.Image != "nginx:1@sha256:x" || sp.Env["C"] != "3" || sp.Env["A"] != "" || sp.Env["B"] != "2" || strings.Join(sp.Networks, ",") != "other" {
		t.Fatalf("spec = %+v ok=%v", sp, ok)
	}
	if _, ok := candidateSpec(svc, nil, []string{"--replicas", "0"}); ok {
		t.Fatal("parar não tem candidato")
	}
	hostPort := svc
	hostPort.Spec.EndpointSpec = &struct {
		Ports []struct {
			Protocol      string
			TargetPort    uint32
			PublishedPort uint32
			PublishMode   string
		}
	}{Ports: []struct {
		Protocol      string
		TargetPort    uint32
		PublishedPort uint32
		PublishMode   string
	}{{"tcp", 80, 8080, "host"}}}
	if _, ok := candidateSpec(hostPort, nil, []string{"--force"}); ok {
		t.Fatal("porta publicada no host não tem candidato (a troca é stop-first)")
	}
	if _, ok := candidateSpec(svc, nil, []string{"--mount-add", "type=volume,source=v,target=/d"}); ok {
		t.Fatal("volume não tem candidato")
	}
}

// Na subida, os candidatos que sobraram são achados pelo label, não pelo nome.
func TestCleanCandidates(t *testing.T) {
	s := &script{rules: map[string]string{"docker service ls --filter label=dokk.candidate": "c1 a-prod_candidate\nc2 b-prod_candidate\n"}}
	must(t, NewClient(s, t.TempDir()).CleanCandidates(context.Background()))
	if !s.called("docker service ls --filter label=dokk.candidate") || !s.called("docker service rm c1 c2") {
		t.Fatalf("calls = %v", s.calls)
	}
}

// Painel desligado no meio da troca: na subida o histórico fica com o que o
// Swarm fez de verdade.
func TestReconcileHistory(t *testing.T) {
	waitPoll = time.Millisecond
	t.Cleanup(func() { waitPoll = 2 * time.Second })
	t0 := time.Now().UTC().Add(-time.Minute)
	later := t0.Add(10 * time.Second)
	svc := func(r Ref, state string) string {
		s := mkService(r, nil)
		s.UpdateStatus = &struct {
			State     string
			StartedAt *time.Time
			Message   string
		}{state, &later, "update rolled back due to failure"}
		return "[" + mustJSON(t, s) + "]"
	}
	a, b, cfg := Ref{"a", "prod"}, Ref{"b", "prod"}, Ref{"c", "prod"}
	s := &script{rules: map[string]string{
		"docker service inspect a-prod": svc(a, "completed"),
		"docker service inspect b-prod": svc(b, "rollback_completed"),
		"docker service inspect c-prod": svc(cfg, "completed"),
	}}
	c := NewClient(s, t.TempDir())
	for _, r := range []Ref{a, b} {
		c.record(r, Deploy{Image: "x:2", Kind: "install", Status: "failed", Log: "interrupted", StartedAt: t0, Pending: true})
	}
	c.record(cfg, Deploy{Image: "x:1", Kind: "config", Status: "failed", Log: "K: interrupted", StartedAt: t0, Pending: true})
	c.ReconcileHistory(context.Background())
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && (len(c.deploys(a)) == 0 || c.deploys(a)[0].Pending || c.deploys(b)[0].Pending || len(c.deploys(cfg)) != 0) {
		time.Sleep(5 * time.Millisecond)
	}
	if d := c.deploys(a); len(d) != 1 || d[0].Status != "succeeded" || d[0].Pending {
		t.Fatalf("a = %+v", d)
	}
	if d := c.deploys(b); len(d) != 1 || d[0].Status != "failed" || d[0].Pending || !strings.Contains(d[0].Log, "rolled back") {
		t.Fatalf("b = %+v", d)
	}
	if d := c.deploys(cfg); len(d) != 0 {
		t.Fatalf("config que deu certo continua no histórico: %+v", d)
	}
}

// Porta nova que a app no ar não escuta: recusada antes de o Caddy mandar o
// tráfego para ela; nada muda.
func TestSetPortRefusesClosedPort(t *testing.T) {
	c, s, r := candidateFixture(t, "")
	s.rules["docker exec dokk-caddy nc -z"] = "ERR:exit status 1"
	err := c.SetPort(context.Background(), r, 9000)
	var pc *PortClosedError
	if !errors.As(err, &pc) || pc.Port != 9000 || s.called("docker service update") {
		t.Fatalf("erro = %v, calls = %v", err, s.calls)
	}
	delete(s.rules, "docker exec dokk-caddy nc -z")
	must(t, c.SetPort(context.Background(), r, 9000))
	if !s.called("docker service update --with-registry-auth --update-monitor 30s") {
		t.Fatalf("calls = %v", s.calls)
	}
}

// A troca grava antes um registro pendente (um painel morto no meio não a
// deixa fora do histórico); o fim o substitui, ou o esquece numa ação que só
// registra falha.
func TestDraftBeforeSwap(t *testing.T) {
	c, s, r := candidateFixture(t, "Running|Running 1 second ago|\n")
	var pending []Deploy
	s.rules["docker service update"] = ""
	c.Runner = runFunc(func(ctx context.Context, name string, args ...string) (string, error) {
		if len(args) > 1 && args[0] == "service" && args[1] == "update" {
			pending = c.deploys(r)
		}
		return s.Run(ctx, name, args...)
	})
	must(t, c.Install(context.Background(), r, "nginx:2"))
	if len(pending) != 1 || !pending[0].Pending || pending[0].Image != "nginx:2" {
		t.Fatalf("na troca = %+v", pending)
	}
	if h := c.deploys(r); len(h) != 1 || h[0].Pending || h[0].Status != "succeeded" {
		t.Fatalf("depois = %+v", h)
	}
	must(t, c.SetConfig(context.Background(), r, "A", "1"))
	if h := c.deploys(r); len(h) != 1 {
		t.Fatalf("config que deu certo ficou no histórico: %+v", h)
	}
}

type runFunc func(ctx context.Context, name string, args ...string) (string, error)

func (f runFunc) Run(ctx context.Context, name string, args ...string) (string, error) {
	return f(ctx, name, args...)
}

// Painel morto ainda no candidato: o rascunho já está no histórico (pendente)
// e a subida seguinte diz que nada mudou.
func TestDraftBeforeCandidate(t *testing.T) {
	c, s, r := candidateFixture(t, "Running|Starting 1 second ago|\n")
	var during []Deploy
	c.Runner = runFunc(func(ctx context.Context, name string, args ...string) (string, error) {
		if len(args) > 1 && args[0] == "service" && args[1] == "create" {
			during = c.deploys(r)
		}
		return s.Run(ctx, name, args...)
	})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	c.Install(ctx, r, "nginx:2")
	if len(during) != 1 || !during[0].Pending {
		t.Fatalf("no candidato = %+v", during)
	}
}

func TestParseProbeWindow(t *testing.T) {
	for v, ok := range map[string]bool{"5s": true, "90s": true, "2m": true, "300s": true, "4s": false, "301s": false, "1.5s": false, "abc": false, "": false, "-10s": false} {
		if _, err := ParseProbeWindow(v); (err == nil) != ok {
			t.Errorf("%q: err = %v", v, err)
		}
	}
	if probeWindow(map[string]string{LabelProbe: "120s"}) != 120*time.Second || probeWindow(map[string]string{LabelProbe: "9999s"}) != probeTimeout {
		t.Fatal("probeWindow")
	}
}

func lastIndex(calls []string, prefix string) int {
	for i := len(calls) - 1; i >= 0; i-- {
		if strings.HasPrefix(calls[i], prefix) {
			return i
		}
	}
	return -1
}

// Com domínio servido, o candidato aprovado recebe o tráfego durante a troca
// (pelo arquivo de rota, sem reload do Caddy); a rota volta ao serviço depois
// que a porta dele abre, e só então o candidato sai.
func TestCandidateRoutedDuringSwap(t *testing.T) {
	c, s, r := candidateFixture(t, "Running|Running 1 second ago|\n")
	route := func() string { b, _ := os.ReadFile(filepath.Join(c.routesDir(), r.Service())); return string(b) }
	var during string
	var order []string
	c.Runner = runFunc(func(ctx context.Context, name string, args ...string) (string, error) {
		cmd := strings.Join(args, " ")
		switch {
		case strings.HasPrefix(cmd, "service update"):
			during = route()
		case strings.HasPrefix(cmd, "service rm"):
			order = append(order, "rm:"+route())
		case strings.HasPrefix(cmd, "exec dokk-caddy caddy reload"):
			order = append(order, "reload")
		}
		return s.Run(ctx, name, args...)
	})
	must(t, c.Install(context.Background(), r, "nginx:2"))
	if during != "web-prod_candidate" {
		t.Fatalf("rota na troca = %q", during)
	}
	if route() != "web-prod" {
		t.Fatalf("rota depois = %q", route())
	}
	// A primeira remoção é a sobra de antes do candidato; a última, depois da rota voltar.
	if len(order) == 0 || order[len(order)-1] != "rm:web-prod" || slices.Contains(order, "reload") {
		t.Fatalf("ordem = %v", order)
	}
}

// Um dokk que caiu (ou foi desligado) com o candidato roteado: na subida o
// candidato roteado fica servindo; a rota só volta depois que o Swarm acaba a
// atualização e a porta do serviço abre, e só então ele sai. Os outros saem
// na hora, e uma ação no ambiente espera essa volta.
func TestCleanCandidatesRecoversRoute(t *testing.T) {
	for _, port := range []string{"8080", ""} {
		t.Run("porta "+port, func(t *testing.T) { recoversRoute(t, port) })
	}
}

// recoversRoute: port "" = sem porta configurada (o Caddy usa a 80).
func recoversRoute(t *testing.T, port string) {
	c, s, r := candidateFixture(t, "")
	must(t, c.route(r, candidateName(r)))
	c.routes = nil // processo novo
	s.rules["docker service ls --filter label=dokk.candidate"] = "c1 web-prod_candidate\nc2 old-prod_candidate\n"
	s.rules["docker service ls -q --filter label=dokk.candidate=web-prod"] = "c1\n"
	updating := mkService(r, nil)
	if port != "" {
		updating.Spec.Labels[LabelPort] = port
	}
	done := replicated(mkService(r, nil), 1)
	if port != "" {
		done.Spec.Labels[LabelPort] = port
	}
	updating.UpdateStatus = &struct {
		State     string
		StartedAt *time.Time
		Message   string
	}{State: "updating"}
	var mu sync.Mutex
	var order []string
	inspects := 0
	route := func() string { b, _ := os.ReadFile(filepath.Join(c.routesDir(), r.Service())); return string(b) }
	c.Runner = runFunc(func(ctx context.Context, name string, args ...string) (string, error) {
		cmd := strings.Join(args, " ")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case cmd == "service inspect web-prod":
			if inspects++; inspects < 3 {
				order = append(order, "updating:"+route())
				return "[" + mustJSON(t, updating) + "]", nil
			}
			return "[" + mustJSON(t, done) + "]", nil
		case strings.HasPrefix(cmd, "exec dokk-caddy nc"):
			order = append(order, "probe "+args[len(args)-1]+":"+route())
		case strings.HasPrefix(cmd, "service rm"):
			order = append(order, "rm "+strings.Join(args[2:], " ")+":"+route())
		}
		return s.Run(ctx, name, args...)
	})
	must(t, c.CleanCandidates(context.Background()))
	must(t, c.waitRecovery(context.Background(), r))
	want := []string{"rm c2:web-prod_candidate", "updating:web-prod_candidate", "updating:web-prod_candidate", "probe " + cmpOr(port, "80") + ":web-prod_candidate", "rm c1:web-prod"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("ordem = %v", order)
	}
}

// Sem domínio não há rota: o candidato sai antes da troca, como antes.
func TestCandidateNotRoutedWithoutDomain(t *testing.T) {
	c, s, r := candidateFixture(t, "Running|Running 1 second ago|\n")
	svc := replicated(mkService(r, nil), 1)
	svc.Spec.TaskTemplate.ContainerSpec.Image = "nginx:1@sha256:old"
	s.rules["docker service inspect"] = "[" + mustJSON(t, svc) + "]"
	must(t, c.Install(context.Background(), r, "nginx:2"))
	if rm, up := lastIndex(s.calls, "docker service rm c1"), index(s.calls, "docker service update"); rm > up {
		t.Fatalf("sem domínio o candidato sai antes da troca: %v", s.calls)
	}
	if _, err := os.Stat(filepath.Join(c.routesDir(), r.Service())); err == nil {
		t.Fatal("rota criada sem domínio")
	}
}

// Um teste mais longo que o prazo da limpeza (prazo da porta alto) ainda
// remove o candidato: o prazo conta de quando a limpeza começa.
func TestCandidateRemovedAfterLongProbe(t *testing.T) {
	c, s, r := candidateFixture(t, "Running|Running 1 second ago|\n")
	s.rules["docker exec dokk-caddy nc"] = "ERR:refused"
	// Folga larga: sob carga, 30 ms de limpeza venciam antes do primeiro rm.
	// O teste só precisa do prazo da porta maior que o da limpeza.
	oldCleanup, oldProbe := candidateCleanup, probeTimeout
	candidateCleanup, probeTimeout = 500*time.Millisecond, 1200*time.Millisecond
	t.Cleanup(func() { candidateCleanup, probeTimeout = oldCleanup, oldProbe })
	var live []bool
	c.Runner = runFunc(func(ctx context.Context, name string, args ...string) (string, error) {
		if len(args) > 1 && args[0] == "service" && args[1] == "rm" {
			live = append(live, ctx.Err() == nil)
		}
		return s.Run(ctx, name, args...)
	})
	if err := c.Install(context.Background(), r, "nginx:2"); err == nil {
		t.Fatal("porta fechada passou")
	}
	if len(live) < 2 || !live[len(live)-1] {
		t.Fatalf("remoção final com o prazo vencido: %v", live)
	}
}

// Painel desligando no meio da troca roteada: nada é mexido, o candidato
// segue servindo e a próxima subida faz a volta.
func TestUnrouteLeavesRouteWhenStopping(t *testing.T) {
	c, s, r := candidateFixture(t, "Running|Running 1 second ago|\n")
	ctx, cancel := context.WithCancel(context.Background())
	c.Runner = runFunc(func(cctx context.Context, name string, args ...string) (string, error) {
		if len(args) > 1 && args[0] == "service" && args[1] == "update" {
			cancel()
		}
		return s.Run(cctx, name, args...)
	})
	c.Install(ctx, r, "nginx:2")
	if b, _ := os.ReadFile(filepath.Join(c.routesDir(), r.Service())); string(b) != "web-prod_candidate" {
		t.Fatalf("rota = %q", b)
	}
	if lastIndex(s.calls, "docker service rm") > index(s.calls, "docker service update") {
		t.Fatalf("candidato removido desligando: %v", s.calls)
	}
}

// A rota de um serviço que saiu (removido, renomeado) é apagada; a de um
// servido ou roteado fica.
func TestSyncProxyPrunesRoutes(t *testing.T) {
	c, s, r := candidateFixture(t, "")
	s.rules["docker service ls --filter label=dokk.app"] = "web-prod 1/1\n"
	must(t, writeFile(filepath.Join(c.routesDir(), "gone-prod"), []byte("gone-prod")))
	must(t, c.route(Ref{"moving", "prod"}, "moving-prod_candidate"))
	must(t, c.SyncProxy(context.Background()))
	for name, want := range map[string]bool{"gone-prod": false, "moving-prod": true, r.Service(): true} {
		if _, err := os.Stat(filepath.Join(c.routesDir(), name)); (err == nil) != want {
			t.Errorf("%s: existe=%v, queria %v", name, err == nil, want)
		}
	}
}

// Domínio sem porta configurada: vale a padrão (80). O candidato que escuta
// nela recebe a rota na troca; o que não escuta é reprovado (a versão no ar
// fica), com o erro dizendo que a porta era a padrão.
func TestCandidateDefaultPort(t *testing.T) {
	for name, listens := range map[string]bool{"escuta": true, "não escuta": false} {
		t.Run(name, func(t *testing.T) {
			c, s, r := candidateFixture(t, "Running|Running 1 second ago|\n")
			svc := replicated(mkService(r, map[string]string{"SECRET": "s3cr3t"}), 1)
			svc.Spec.TaskTemplate.ContainerSpec.Image = "nginx:1@sha256:old"
			svc.Spec.Labels[LabelImage], svc.Spec.Labels[LabelDomains] = "nginx:1", "web.example.com"
			s.rules["docker service inspect"] = "[" + mustJSON(t, svc) + "]"
			if !listens {
				s.rules["docker exec dokk-caddy nc -z -w 2 web-prod_candidate 80"] = "ERR:refused"
			}
			var during string
			c.Runner = runFunc(func(ctx context.Context, name string, args ...string) (string, error) {
				if len(args) > 1 && args[0] == "service" && args[1] == "update" {
					b, _ := os.ReadFile(filepath.Join(c.routesDir(), r.Service()))
					during = string(b)
				}
				return s.Run(ctx, name, args...)
			})
			err := c.Install(context.Background(), r, "nginx:2")
			if listens {
				must(t, err)
				if during != "web-prod_candidate" {
					t.Fatalf("rota na troca = %q", during)
				}
				return
			}
			var rb *DeployRolledBackError
			if !errors.As(err, &rb) || rb.Port != 80 || !rb.DefaultPort {
				t.Fatalf("err = %#v", err)
			}
			if s.called("docker service update") {
				t.Fatalf("serviço tocado: %v", s.calls)
			}
		})
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
