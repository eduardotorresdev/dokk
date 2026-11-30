package swarm

import (
	"cmp"
	"context"
	"errors"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Deploy sem downtime: antes de mexer no serviço de um ambiente que está no
// ar (sem volume), o dokk sobe um serviço "candidato" com a spec nova, na
// rede do ambiente, e só troca o serviço real se o candidato aguentar a
// janela do monitor e abrir a porta. Se não aguenta, o candidato sai e o
// serviço real nem é tocado: a versão anterior continua respondendo.
//
// O candidato não tem os labels dokk.app/dokk.env: toda listagem do dokk
// (services filtra por dokk.app) o ignora, então ele não aparece na lista,
// no status, nos eventos, no Caddyfile nem no histórico, e não ganha domínio.
// É achado pelo label LabelCandidate (valor: o serviço real), nunca pelo nome.
const LabelCandidate = "dokk.candidate"

// Etapas da ação (ver WithProgress): testando a versão nova ao lado da atual
// e trocando o serviço real por ela.
const (
	StepCandidate = "candidate"
	StepSwap      = "swap"
)

// candidates liga o candidato (os testes da troca em si desligam).
var candidates = true

// candidateHold é a janela que o candidato precisa ficar de pé (a mesma do
// monitor do Swarm, updateMonitor).
var candidateHold = 30 * time.Second

// swapMonitor é a janela do Swarm na troca do serviço real, depois que o
// candidato (a mesma imagem, pelo digest) já aguentou candidateHold.
const swapMonitor = "5s"

func candidateName(r Ref) string { return r.Service() + "_candidate" }

// InterruptedError: o painel foi desligado no meio da ação. Antes da troca
// nada mudou; durante a troca o Swarm termina sozinho e o histórico é
// acertado na próxima subida (ReconcileHistory).
type InterruptedError struct{ Swapping bool }

func (e *InterruptedError) Error() string {
	if e.Swapping {
		return "interrupted: the panel shut down during the switch; the result is checked when it comes back"
	}
	return "interrupted: the panel shut down before the switch; the running version was not touched"
}

// candidateSpec aplica a before os argumentos de um `service update`. ok =
// false quando não dá (ou não deve) haver candidato: volume (dois processos
// no mesmo diretório de dados), porta publicada no host (a do candidato e a do
// serviço colidiriam), zero réplicas ou um argumento desconhecido.
func candidateSpec(before service, nets map[string]string, args []string) (sp Spec, ok bool) {
	if len(before.Spec.TaskTemplate.ContainerSpec.Mounts) > 0 || len(portsOf(before)) > 0 {
		return sp, false // porta publicada no host: a troca é stop-first, sem candidato
	}
	sp = specOf(before, nets)
	sp.Image = before.Spec.TaskTemplate.ContainerSpec.Image
	for i := 0; i < len(args); i++ {
		flag, val := args[i], ""
		if flag != "--force" {
			if i+1 >= len(args) {
				return sp, false
			}
			i++
			val = args[i]
		}
		k, v, _ := strings.Cut(val, "=")
		switch flag {
		case "--force", "--update-failure-action", "--update-order", "--rollback-order":
		case "--image":
			sp.Image = val
		case "--replicas":
			sp.Replicas, _ = strconv.Atoi(val)
		case "--label-add":
			sp.Labels[k] = v
		case "--label-rm":
			delete(sp.Labels, k)
		case "--env-add":
			sp.Env[k] = v
		case "--env-rm":
			delete(sp.Env, k)
		case "--network-add":
			sp.Networks = append(sp.Networks, val)
		case "--network-rm":
			sp.Networks = slices.DeleteFunc(sp.Networks, func(n string) bool { return n == val })
		default:
			return sp, false
		}
	}
	return sp, sp.Replicas > 0 && sp.Image != ""
}

// candidateArgs: a spec nova sem o que é do serviço real (nome, labels do
// dokk, portas publicadas no host, que colidiriam). Sem reinício: uma task
// que morre fica morta, e é isso que reprova o candidato.
func candidateArgs(r Ref, sp Spec) []string {
	args := []string{"service", "create", "--detach", "--with-registry-auth",
		"--name", candidateName(r), "--label", LabelCandidate + "=" + r.Service(),
		"--network", r.Network(), "--replicas", "1", "--restart-condition", "none"}
	for _, n := range sp.Networks {
		args = append(args, "--network", n)
	}
	for _, k := range sortedKeys(sp.Env) {
		args = append(args, "--env", k+"="+sp.Env[k])
	}
	return append(args, sp.Image)
}

// CleanCandidates remove os candidatos que sobraram de um dokk que morreu no
// meio de um deploy (chamado na subida). Um candidato roteado (o painel caiu
// ou foi desligado na troca) recebe o tráfego até aqui: ele fica, e a volta é
// feita em segundo plano como no fim de uma troca (ver recoverRoute); os
// outros saem na hora.
func (c *Client) CleanCandidates(ctx context.Context) error {
	routed := c.routedFiles()
	unlock, err := c.lockProxy()
	if err != nil {
		return err
	}
	for svc, to := range routed {
		if c.routes == nil {
			c.routes = map[string]string{}
		}
		c.routes[svc] = to // o Caddyfile refeito na subida mantém a rota
	}
	unlock()
	out, err := c.Runner.Run(ctx, "docker", "service", "ls", "--filter", "label="+LabelCandidate, "--format", "{{.ID}} {{.Name}}")
	if err != nil {
		return err
	}
	var drop []string
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if id, name, ok := strings.Cut(l, " "); ok && routed[strings.TrimSuffix(name, "_candidate")] != name {
			drop = append(drop, id)
		}
	}
	if len(drop) > 0 {
		if _, err := c.Runner.Run(ctx, "docker", append([]string{"service", "rm"}, drop...)...); err != nil {
			return err
		}
	}
	for svc := range routed {
		done := make(chan struct{})
		c.mu.Lock()
		if c.recovering == nil {
			c.recovering = map[string]chan struct{}{}
		}
		c.recovering[svc] = done
		c.mu.Unlock()
		go func() {
			defer func() {
				c.mu.Lock()
				delete(c.recovering, svc)
				c.mu.Unlock()
				close(done)
			}()
			c.recoverRoute(ctx, svc)
		}()
	}
	return nil
}

// recoverRoute termina a troca de um painel que caiu com o candidato
// roteado: espera o Swarm acabar a atualização do serviço, a porta dele abrir
// (no prazo da porta) e só então devolve a rota e remove o candidato.
func (c *Client) recoverRoute(ctx context.Context, svc string) {
	deadline := time.Now().Add(deployTimeout)
	var s service
	for {
		var ok bool
		var err error
		s, ok, err = c.inspect(ctx, svc)
		if err == nil && !ok {
			break // o serviço sumiu: não há para onde voltar, a rota sai com ele
		}
		if err == nil && (s.UpdateStatus == nil || (s.UpdateStatus.State != "updating" && s.UpdateStatus.State != "rollback_started")) || time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return // desligando de novo: fica como está para a próxima subida
		case <-time.After(waitPoll):
		}
	}
	r := Ref{App: s.Spec.Labels[LabelApp], Env: s.Spec.Labels[LabelEnv]}
	if port, _ := proxyPort(s.Spec.Labels); s.replicas() > 0 {
		// A mesma porta com que a rota foi feita (a configurada ou a padrão).
		c.ProbePort(ctx, svc, port, probeWindow(s.Spec.Labels))
	}
	if ctx.Err() != nil {
		return
	}
	unlock, err := c.lockProxy()
	if err != nil {
		log.Printf("proxy: rota de %s: %v", svc, err)
		return
	}
	delete(c.routes, svc)
	err = c.writeRoute(svc, svc)
	unlock()
	if err != nil {
		log.Printf("proxy: rota de %s de volta ao serviço: %v", svc, err)
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(candidateDrain):
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), candidateCleanup)
	defer cancel()
	if r.Valid() {
		c.keepCandidateLogs(cctx, r, svc+"_candidate", "")
	}
	c.removeCandidates(cctx, svc)
}

// waitRecovery: uma ação no ambiente espera a volta da rota de uma troca
// interrompida (ver recoverRoute) antes de mexer no candidato.
func (c *Client) waitRecovery(ctx context.Context, r Ref) error {
	c.mu.Lock()
	done := c.recovering[r.Service()]
	c.mu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		return nil
	}
}

// dropCandidate guarda o log do candidato e o remove.
func (c *Client) dropCandidate(ctx context.Context, r Ref, image string) {
	c.keepCandidateLogs(ctx, r, candidateName(r), image)
	c.removeCandidates(ctx, r.Service())
}

// candidateCleanup: prazo de cada limpeza do candidato (log e remoção).
var candidateCleanup = time.Minute

// candidateDrain: quanto o candidato fica de pé depois que a rota volta ao
// serviço, para terminar as requisições que já estavam nele.
var candidateDrain = 5 * time.Second

// unroute devolve o tráfego ao serviço real e remove o candidato. Antes, a
// porta do serviço precisa abrir (dentro do prazo da porta): uma troca que
// falhou ou foi revertida pode ter deixado a task subindo. Com o painel
// desligando (parent cancelado) não mexe em nada: o candidato segue servindo
// e a próxima subida faz a volta (ver CleanCandidates).
func (c *Client) unroute(parent context.Context, r Ref, sp Spec, port int) {
	if parent.Err() != nil {
		return
	}
	c.ProbePort(parent, r.Service(), port, probeWindow(sp.Labels))
	if parent.Err() != nil {
		return
	}
	if err := c.route(r, ""); err != nil {
		log.Printf("proxy: rota de %s de volta ao serviço: %v", r.Service(), err)
	}
	select {
	case <-parent.Done():
	case <-time.After(candidateDrain):
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), candidateCleanup)
	defer cancel()
	c.dropCandidate(ctx, r, sp.Image)
}

// removeCandidates remove os candidatos do serviço real (todos, com "").
func (c *Client) removeCandidates(ctx context.Context, real string) error {
	filter := "label=" + LabelCandidate
	if real != "" {
		filter += "=" + real
	}
	out, err := c.Runner.Run(ctx, "docker", "service", "ls", "-q", "--filter", filter)
	if err != nil {
		return err
	}
	if ids := strings.Fields(out); len(ids) > 0 {
		_, err = c.Runner.Run(ctx, "docker", append([]string{"service", "rm"}, ids...)...)
	}
	return err
}

// proveCandidate sobe o candidato e espera ele aguentar candidateHold de pé
// e (com domínio servido) abrir a porta pelo Caddy. Devolve a imagem que ele
// rodou, presa no digest, para a troca usar a mesma. Reprovado, devolve
// DeployRolledBackError: a versão no ar não foi tocada. Aprovado com keep, o
// candidato fica de pé (quem chamou o remove, ver unroute).
func (c *Client) proveCandidate(ctx context.Context, r Ref, sp Spec, port int, keep bool) (image string, err error) {
	progress(ctx, StepCandidate)
	name := candidateName(r)
	// A limpeza tem o próprio prazo, contado de quando ela começa: o teste
	// pode durar mais que ele (prazo da porta de até 300 s).
	cleanup := func(f func(context.Context)) {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), candidateCleanup)
		defer cancel()
		f(cctx)
	}
	cleanup(func(cctx context.Context) { c.removeCandidates(cctx, r.Service()) }) // sobra de um deploy interrompido
	defer func() {
		if ctx.Err() != nil {
			err = &InterruptedError{}
		}
		if err == nil && keep {
			return
		}
		cleanup(func(cctx context.Context) { c.dropCandidate(cctx, r, sp.Image) })
	}()
	if _, err := c.Runner.Run(ctx, "docker", candidateArgs(r, sp)...); err != nil {
		return "", err
	}
	// Port só quando o motivo é a porta: com ela o texto vira "port N never
	// opened" e esconderia o motivo real (crash, imagem, HEALTHCHECK).
	fail := func(msg string) (string, error) {
		return "", &DeployRolledBackError{Service: r.Service(), Message: msg}
	}
	deadline := time.Now().Add(deployTimeout)
	var since time.Time
	probed := port == 0
	for {
		state, msg, err := c.candidateState(ctx, name)
		if err != nil {
			return "", err
		}
		switch {
		case state == "failed":
			return fail(msg)
		case state == "running" && since.IsZero():
			since = time.Now()
		}
		if !since.IsZero() && !probed {
			// A porta tem o prazo do ambiente para abrir, contado de quando a
			// task ficou de pé. Uma tentativa por volta: uma task que morre
			// enquanto isso é vista na próxima leitura do estado.
			probed = c.ProbePort(ctx, name, port, 0)
			if !probed && time.Since(since) >= probeWindow(sp.Labels) {
				_, explicit := proxyPort(sp.Labels)
				return "", &DeployRolledBackError{Service: r.Service(), Message: portMessage(r, port, explicit), Port: port, DefaultPort: !explicit, Ref: r}
			}
		}
		if probed && !since.IsZero() && time.Since(since) >= candidateHold {
			s, ok, err := c.inspect(ctx, name)
			if err != nil || !ok {
				return "", cmp.Or(err, errors.New("candidate vanished"))
			}
			return s.Spec.TaskTemplate.ContainerSpec.Image, nil
		}
		if time.Now().After(deadline) {
			return fail("timeout: " + cmp.Or(msg, "the new version never started"))
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(waitPoll):
		}
	}
}

// candidateState: "running", "failed" (com o motivo) ou "" (ainda subindo).
// Com HEALTHCHECK na imagem o Swarm só põe a task em Running quando ela fica
// saudável; uma que não fica morre (failed).
func (c *Client) candidateState(ctx context.Context, name string) (state, msg string, err error) {
	out, err := c.Runner.Run(ctx, "docker", "service", "ps", name, "--no-trunc", "--format", "{{.DesiredState}}|{{.CurrentState}}|{{.Error}}")
	if err != nil {
		return "", "", err
	}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.SplitN(l, "|", 3)
		if len(f) < 3 {
			continue
		}
		cur, e := f[1], strings.Trim(f[2], `"`)
		switch {
		case strings.HasPrefix(cur, "Failed"), strings.HasPrefix(cur, "Rejected"):
			return "failed", cmp.Or(e, "task failed"), nil
		case strings.HasPrefix(cur, "Complete"):
			return "failed", "the new version exited", nil
		case f[0] == "Running" && strings.HasPrefix(cur, "Running"):
			state = "running"
		default:
			msg = cmp.Or(e, msg)
		}
	}
	return state, msg, nil
}

// keepCandidateLogs grava no log persistido do ambiente o que o candidato
// escreveu, com o slot "candidate": quem lê vê por que uma versão foi
// reprovada (ou o que ela escreveu enquanto era testada).
func (c *Client) keepCandidateLogs(ctx context.Context, r Ref, name, image string) {
	follow := c.logFollow
	if follow == nil {
		follow = followCmd
	}
	lr := c.logRef(r)
	follow(ctx, []string{"service", "logs", "--timestamps", "--no-trunc", name}, func(raw string) {
		if l, ok := parseServiceLog(StripANSI(raw)); ok {
			l.Slot, l.Image = "candidate", image
			lr.append(l)
		}
	})
	lr.sync() // gravado antes de o candidato sair
}
