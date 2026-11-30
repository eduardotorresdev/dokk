package swarm

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Nome de variável aceito (evita injetar flags ou "=").
var configKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func ValidConfigKey(k string) bool { return configKey.MatchString(k) }

// Sem hífen nas pontas: "web-" viraria o serviço "web--prod".
var appName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func ValidAppName(n string) bool { return appName.MatchString(n) }

// placeholderImage segura o serviço de uma app criada sem imagem: com zero
// réplicas e --no-resolve-image nada é baixado nem roda.
const placeholderImage = "busybox:latest"

// deployTimeout é quanto um deploy espera as tasks subirem.
var deployTimeout = 5 * time.Minute

// updateMonitor é por quanto tempo o Swarm vigia as tasks novas depois de
// subirem: uma imagem que morre nesse intervalo é revertida por ele.
const updateMonitor = "30s"

// stableFor é por quanto tempo uma task precisa ser vista rodando para contar
// quando não há rollout do Swarm vigiando (app que estava caída ou parada):
// uma task em laço de queda passa por "Running" a cada tentativa.
var stableFor = 5 * time.Second

// waitPoll é o intervalo entre as leituras das tasks no waitRunning.
var waitPoll = 2 * time.Second

// A sondagem da porta (ProbePort) depois de um rollout: prazo padrão e
// intervalo. O prazo é por ambiente (label LabelProbe, ver ProbeWindow).
var (
	probeTimeout = 30 * time.Second
	probeEvery   = time.Second
)

// Faixa aceita para o prazo da porta de um ambiente.
const (
	MinProbeWindow = 5 * time.Second
	MaxProbeWindow = 300 * time.Second
)

// ParseProbeWindow lê o prazo ("90s", "2m"): fora da faixa é
// InvalidProbeWindowError.
func ParseProbeWindow(v string) (time.Duration, error) {
	d, err := time.ParseDuration(v)
	if err != nil || d < MinProbeWindow || d > MaxProbeWindow || d%time.Second != 0 {
		return 0, &InvalidProbeWindowError{Value: v}
	}
	return d, nil
}

// probeWindow: o prazo do ambiente, ou o padrão se o label falta ou é inválido.
func probeWindow(labels map[string]string) time.Duration {
	if d, err := ParseProbeWindow(labels[LabelProbe]); err == nil {
		return d
	}
	return probeTimeout
}

// SetProbeWindow grava o prazo que a porta do ambiente tem para abrir num
// deploy (só o label: nada é reiniciado).
func (c *Client) SetProbeWindow(ctx context.Context, r Ref, d time.Duration) error {
	if _, err := ParseProbeWindow(d.String()); err != nil {
		return err
	}
	if _, err := c.get(ctx, r); err != nil {
		return err
	}
	return c.update(ctx, r, false, "--label-add", LabelProbe+"="+strconv.Itoa(int(d/time.Second))+"s")
}

// StepPort é a etapa "conferindo a porta" de uma ação (ver WithProgress).
const StepPort = "port"

type progressKey struct{}

// WithProgress registra quem quer saber em que etapa a operação está (a
// ação da API guarda e mostra). As etapas são nomes curtos, como StepPort.
func WithProgress(ctx context.Context, fn func(step string)) context.Context {
	return context.WithValue(ctx, progressKey{}, fn)
}

func progress(ctx context.Context, step string) {
	if fn, ok := ctx.Value(progressKey{}).(func(string)); ok {
		fn(step)
	}
}

// Spec é o que o dokk define num serviço. Criar, renomear e criar ambiente
// passam todos por createArgs.
type Spec struct {
	Ref      Ref
	Image    string
	Env      map[string]string
	Labels   map[string]string
	Mounts   []Mount
	Networks []string // redes do usuário, além da privada
	Ports    []string // "8080:80[/udp]" publicadas no host (mode=host)
	Replicas int
}

// updateOrder: com volume o container antigo para antes (dois processos no
// mesmo diretório de dados corrompem um banco), e com porta publicada no host
// também (a task nova não acha nó: a porta do host está com a antiga e a troca
// ficava pendurada); sem nenhum dos dois, start-first.
func updateOrder(mounts, ports int) string {
	if mounts > 0 || ports > 0 {
		return "stop-first"
	}
	return "start-first"
}

func mountArg(m Mount) string {
	typ := "volume"
	if strings.HasPrefix(m.Host, "/") {
		typ = "bind"
	}
	s := "type=" + typ + ",source=" + m.Host + ",target=" + m.Container
	if m.Readonly {
		s += ",readonly"
	}
	return s
}

func createArgs(s Spec) []string {
	args := []string{"service", "create", "--detach", "--with-registry-auth",
		"--name", s.Ref.Service(),
		"--label", LabelApp + "=" + s.Ref.App, "--label", LabelEnv + "=" + s.Ref.Env,
		"--network", s.Ref.Network(),
		"--replicas", strconv.Itoa(s.Replicas),
		"--update-order", updateOrder(len(s.Mounts), len(s.Ports)), "--update-failure-action", "rollback", "--update-monitor", updateMonitor,
		"--rollback-order", updateOrder(len(s.Mounts), len(s.Ports)),
	}
	for _, k := range sortedKeys(s.Labels) {
		args = append(args, "--label", k+"="+s.Labels[k])
	}
	for _, n := range s.Networks {
		args = append(args, "--network", n)
	}
	for _, k := range sortedKeys(s.Env) {
		args = append(args, "--env", k+"="+s.Env[k])
	}
	for _, m := range s.Mounts {
		args = append(args, "--mount", mountArg(m))
	}
	for _, p := range s.Ports {
		args = append(args, "--publish", publishArg(p))
	}
	image := s.Image
	if image == "" {
		image = placeholderImage
		args = append(args, "--no-resolve-image")
	}
	return append(args, image)
}

// publishArg: "8080:80/tcp" → mode=host (sem a malha de ingress).
func publishArg(p string) string {
	ports, proto, _ := strings.Cut(p, "/")
	pub, target, _ := strings.Cut(ports, ":")
	s := "published=" + pub + ",target=" + target + ",mode=host"
	if proto != "" {
		s += ",protocol=" + proto
	}
	return s
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// specOf reconstrói a Spec de um serviço existente (rename recria o
// serviço com o mesmo spec). nets mapeia ID → nome das redes.
func specOf(s service, nets map[string]string) Spec {
	sp := Spec{Ref: s.ref(), Env: s.env(), Labels: map[string]string{}, Replicas: s.replicas(), Mounts: mountsOf(s), Ports: portsOf(s)}
	for k, v := range s.Spec.Labels {
		if k != LabelApp && k != LabelEnv && strings.HasPrefix(k, "dokk.") {
			sp.Labels[k] = v
		}
	}
	// A imagem como o usuário pediu (a do spec vem presa em tag@sha256:…).
	sp.Image = sp.Labels[LabelImage]
	for _, n := range s.Spec.TaskTemplate.Networks {
		if name := nets[n.Target]; name != "" && name != sp.Ref.Network() {
			sp.Networks = append(sp.Networks, name)
		}
	}
	return sp
}

func mountsOf(s service) []Mount {
	out := []Mount{}
	for _, m := range s.Spec.TaskTemplate.ContainerSpec.Mounts {
		out = append(out, Mount{Host: m.Source, Container: m.Target, Readonly: m.ReadOnly})
	}
	return out
}

func portsOf(s service) []string {
	out := []string{}
	if s.Spec.EndpointSpec == nil {
		return out
	}
	for _, p := range s.Spec.EndpointSpec.Ports {
		v := fmt.Sprintf("%d:%d", p.PublishedPort, p.TargetPort)
		if p.Protocol != "" && p.Protocol != "tcp" {
			v += "/" + p.Protocol
		}
		out = append(out, v)
	}
	return out
}

// get devolve o serviço do ambiente ou EnvNotFoundError com os ambientes
// que a app tem.
func (c *Client) get(ctx context.Context, r Ref) (service, error) {
	s, ok, err := c.inspect(ctx, r.Service())
	if err != nil {
		return s, err
	}
	if !ok || s.ref() != r {
		envs, _ := c.Envs(ctx, r.App)
		return s, &EnvNotFoundError{App: r.App, Env: r.Env, Available: envs}
	}
	return s, nil
}

// Envs lista os ambientes de uma app (prod primeiro).
func (c *Client) Envs(ctx context.Context, app string) ([]string, error) {
	snap, err := c.services(ctx)
	if err != nil {
		return nil, err
	}
	envs := []string{}
	for _, s := range snap.services {
		if r := s.ref(); r.App == app && r.Valid() {
			envs = append(envs, r.Env)
		}
	}
	sort.Slice(envs, func(i, j int) bool { return envLess(envs[i], envs[j]) })
	return envs, nil
}

// Config devolve as variáveis do ambiente com os valores.
func (c *Client) Config(ctx context.Context, r Ref) (map[string]string, error) {
	s, err := c.get(ctx, r)
	if err != nil {
		return nil, err
	}
	return s.env(), nil
}

// update roda `docker service update` e espera o rollout. Um rollout que o
// Swarm reverteu (task caiu, HEALTHCHECK falhou) vira DeployRolledBackError.
// wait=false volta logo depois de agendar. A ação de falha e a ordem vão em
// todo update: um serviço editado fora do dokk não fica sem rollback.
// Se o Swarm dá o update por concluído e as tasks caem depois (ou o prazo do
// deploy acaba), o dokk volta a spec anterior ele mesmo (revert).
//
// Com o ambiente no ar e sem volume, a spec nova prova antes num candidato
// (proveCandidate): reprovado, o serviço real não é tocado. Aprovado, a troca
// usa a mesma imagem (pelo digest) e uma janela curta do Swarm.
func (c *Client) update(ctx context.Context, r Ref, wait bool, args ...string) (err error) {
	if err := c.waitRecovery(ctx, r); err != nil {
		return err
	}
	before, err := c.settled(ctx, r)
	if err != nil {
		return err
	}
	parent, swapping := ctx, false
	defer func() {
		// Painel desligando (ver InterruptedError): antes da troca nada mudou.
		var ie *InterruptedError
		if err != nil && parent.Err() != nil && !errors.As(err, &ie) {
			err = &InterruptedError{Swapping: swapping}
		}
	}()
	monitor := updateMonitor
	old, running := c.tasks(ctx, r)
	served := 0
	if wait {
		// Antes de qualquer etapa: um painel morto no meio (candidato ou
		// troca) não some com a tentativa do histórico.
		c.recordDraft(ctx, r)
	}
	if wait && running > 0 && candidates {
		if sp, ok := c.candidateFor(ctx, before, args); ok {
			served = c.servedPort(ctx, r, sp)
			image, err := c.proveCandidate(ctx, r, sp, served, served > 0)
			if err != nil {
				return err
			}
			if served > 0 {
				// Aprovado, o candidato recebe o tráfego durante a troca: a task
				// velha sai e a nova abre a porta sem ninguém esperando por ela.
				defer c.unroute(parent, r, sp, served)
				if err := c.route(r, candidateName(r)); err != nil {
					return err
				}
			}
			if contains(args, "--image") {
				args = withImage(args, image)
			}
			monitor = swapMonitor
			if parent.Err() != nil {
				return &InterruptedError{}
			}
			progress(ctx, StepSwap)
		}
	}
	swapping = true
	argv := []string{"service", "update", "--with-registry-auth", "--update-monitor", monitor}
	if !contains(args, "--update-failure-action") {
		argv = append(argv, "--update-failure-action", "rollback")
	}
	if !contains(args, "--update-order") {
		order := updateOrder(len(before.Spec.TaskTemplate.ContainerSpec.Mounts), len(portsOf(before)))
		argv = append(argv, "--update-order", order, "--rollback-order", order)
	}
	argv = append(argv, args...)
	if !wait {
		if err := c.runUpdate(ctx, append(argv, "--detach", r.Service())); err != nil {
			return err
		}
		// shortcut: só pega o rollback que já aconteceu; o que vier depois
		// aparece no status da app. Esperar aqui é trocar wait para true.
		return c.rolledBack(ctx, r, before)
	}
	ctx, cancel := context.WithTimeout(ctx, deployTimeout)
	defer cancel()
	if running == 0 {
		// Sem task rodando (primeiro deploy, app parada ou caindo em laço)
		// não há versão boa para o Swarm manter: se a task nova morre, o
		// --detach=false espera para sempre. Agenda e acompanha as tasks novas.
		if err := c.runUpdate(ctx, append(argv, "--detach", r.Service())); err != nil {
			return err
		}
		if err := c.waitRunning(ctx, r, old, &before); err != nil {
			return err
		}
		// Sem versão anterior no ar não há para onde voltar: só o erro.
		return c.probe(ctx, r)
	}
	// --detach=false espera o Swarm convergir (ou reverter) e sai 0 nos dois.
	if err := c.runUpdate(ctx, append(argv, "--detach=false", "--quiet", r.Service())); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && parent.Err() == nil {
			// O Swarm aceitou a spec e não convergiu no prazo.
			return c.revert(parent, r, &DeployFailedError{Message: "timeout"})
		}
		return err
	}
	if err := c.rolledBack(ctx, r, before); err != nil {
		return err
	}
	if err = c.waitRunning(ctx, r, old, nil); err == nil {
		err = c.probe(ctx, r)
	}
	var df *DeployFailedError
	if errors.As(err, &df) && parent.Err() == nil {
		return c.revert(parent, r, df)
	}
	return err
}

// candidateFor: a spec do candidato, se a mudança tem um (ver candidateSpec).
func (c *Client) candidateFor(ctx context.Context, before service, args []string) (Spec, bool) {
	nets, err := c.networkNames(ctx)
	if err != nil {
		return Spec{}, false
	}
	return candidateSpec(before, nets, args)
}

// servedPort: a porta para onde o Caddy manda o tráfego do ambiente (a
// configurada ou, sem ela, a padrão), se ele tem um domínio servido (é do
// Caddy que a sondagem sai); 0 = não servido, nada a sondar.
func (c *Client) servedPort(ctx context.Context, r Ref, sp Spec) int {
	if len(strings.Fields(sp.Labels[LabelDomains])) == 0 {
		return 0
	}
	if nets, err := c.caddyNetworks(ctx); err != nil || !nets[r.Network()] {
		return 0
	}
	port, _ := proxyPort(sp.Labels)
	return port
}

// portMessage: o motivo de uma porta que não abriu; sem porta configurada,
// diz que foi a padrão e como configurar outra.
func portMessage(r Ref, port int, explicit bool) string {
	if explicit {
		return fmt.Sprintf("port %d never opened", port)
	}
	app, env := PortSetArgs(r)
	return fmt.Sprintf("port %d never opened (no port configured: the domain's traffic goes to %d; set the app's port with `dokk port set %s <port>%s`)", port, port, app, env)
}

// PortSetArgs: a app e o --env (só fora de prod) do `dokk port set` que
// conserta uma app sem porta.
func PortSetArgs(r Ref) (app, env string) {
	if r.Env != "" && r.Env != DefaultEnv {
		env = " --env " + r.Env
	}
	return r.App, env
}

// proxyPort: a porta para onde o Caddyfile manda o tráfego (a configurada,
// ou a padrão); explicit = configurada.
func proxyPort(labels map[string]string) (port int, explicit bool) {
	if port, _ = strconv.Atoi(labels[LabelPort]); port > 0 {
		return port, true
	}
	port, _ = strconv.Atoi(defaultPort)
	return port, false
}

// withImage troca o valor de --image em args pela imagem que o candidato rodou.
func withImage(args []string, image string) []string {
	out := slices.Clone(args)
	for i := 0; i+1 < len(out); i++ {
		if out[i] == "--image" {
			out[i+1] = image
		}
	}
	return out
}

// settled lê o serviço depois que um rollback em curso no Swarm termina: um
// update feito no meio dele é engolido (o rollback volta para a spec de antes
// dele) e o docker ainda sai 0. Espera no máximo deployTimeout.
func (c *Client) settled(ctx context.Context, r Ref) (service, error) {
	deadline := time.Now().Add(deployTimeout)
	for {
		s, err := c.get(ctx, r)
		if err != nil || s.UpdateStatus == nil || s.UpdateStatus.State != "rollback_started" || time.Now().After(deadline) {
			return s, err
		}
		select {
		case <-ctx.Done():
			return s, ctx.Err()
		case <-time.After(waitPoll):
		}
	}
}

// probe confere, depois de um rollout que o Swarm deu por bom, que a porta
// configurada abre de verdade: um processo que fica de pé sem escutar passa
// pelo Swarm e deixaria o domínio respondendo 502. Só vale para quem tem
// porta configurada e o Caddy na rede (ou seja, um domínio servido); app sem
// domínio, sem porta ou parada nunca falha por aqui.
func (c *Client) probe(ctx context.Context, r Ref) error {
	s, err := c.get(ctx, r)
	if err != nil {
		return err
	}
	if s.replicas() == 0 || len(s.domains()) == 0 {
		return nil
	}
	if nets, err := c.caddyNetworks(ctx); err != nil || !nets[r.Network()] {
		return nil
	}
	port, explicit := proxyPort(s.Spec.Labels)
	progress(ctx, StepPort)
	if c.ProbePort(ctx, r.Service(), port, probeWindow(s.Spec.Labels)) {
		return nil
	}
	return &DeployFailedError{Service: r.Service(), Message: portMessage(r, port, explicit), Port: port, DefaultPort: !explicit, Ref: r}
}

// ProbePort tenta abrir uma conexão TCP em host:port de dentro do container
// do Caddy (é dele que o tráfego sai), repetindo até timeout. host é o nome
// de um serviço numa rede em que o Caddy está. Basta conectar: não exige HTTP.
func (c *Client) ProbePort(ctx context.Context, host string, port int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		// nc do busybox, que a imagem caddy:2-alpine traz.
		if _, err := c.Runner.Run(ctx, "docker", "exec", CaddyContainer, "nc", "-z", "-w", "2", host, strconv.Itoa(port)); err == nil {
			return true
		}
		if !time.Now().Add(probeEvery).Before(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(probeEvery):
		}
	}
}

// revert volta a spec anterior de um serviço que estava no ar quando o Swarm
// não reverteu sozinho. Vira o mesmo DeployRolledBackError do rollback do Swarm.
// Espera o rollback convergir: quando a ação termina, a versão anterior já
// responde (com start-first a task antiga já tinha saído).
func (c *Client) revert(ctx context.Context, r Ref, why *DeployFailedError) error {
	if _, err := c.Runner.Run(ctx, "docker", "service", "rollback", "--detach=false", "--quiet", r.Service()); err != nil {
		return &DeployFailedError{Service: r.Service(), Message: why.Message, Port: why.Port, DefaultPort: why.DefaultPort, Ref: r}
	}
	return &DeployRolledBackError{Service: r.Service(), Message: why.Message, Port: why.Port, DefaultPort: why.DefaultPort, Ref: r}
}

// runUpdate repete o update que o Swarm recusa com "update out of sequence":
// logo depois do create ele ainda grava no serviço e a versão lida já mudou.
func (c *Client) runUpdate(ctx context.Context, argv []string) error {
	for i := 0; ; i++ {
		_, err := c.Runner.Run(ctx, "docker", argv...)
		if err == nil || i == 5 || !strings.Contains(err.Error(), "update out of sequence") {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// tasks: as tasks que o serviço já tem (falhas antigas não contam no deploy
// seguinte) e quantas estão rodando.
func (c *Client) tasks(ctx context.Context, r Ref) (ids map[string]bool, running int) {
	out, _ := c.Runner.Run(ctx, "docker", "service", "ps", r.Service(), "--no-trunc", "--format", "{{.ID}} {{.CurrentState}}")
	ids = map[string]bool{}
	for _, l := range strings.Split(out, "\n") {
		if id, state, ok := strings.Cut(strings.TrimSpace(l), " "); ok {
			ids[id] = true
			if strings.HasPrefix(state, "Running") {
				running++
			}
		}
	}
	return ids, running
}

// rolledBack lê o UpdateStatus: o CLI sai 0 mesmo quando o Swarm reverte.
func (c *Client) rolledBack(ctx context.Context, r Ref, before service) error {
	after, err := c.get(ctx, r)
	if err != nil {
		return err
	}
	if u := after.UpdateStatus; u != nil && strings.HasPrefix(u.State, "rollback") && startedAfter(after, before) {
		return &DeployRolledBackError{Service: r.Service(), Message: u.Message}
	}
	return nil
}

func startedAfter(after, before service) bool {
	a := after.UpdateStatus
	if a == nil || a.StartedAt == nil {
		return false
	}
	b := before.UpdateStatus
	return b == nil || b.StartedAt == nil || a.StartedAt.After(*b.StartedAt)
}

// waitRunning espera as réplicas pedidas rodarem. Tasks morrendo em
// sequência (imagem quebrada ou que sai sozinha no primeiro deploy, sem
// versão anterior para voltar) viram DeployFailedError com o erro da task.
// As tasks em ignore (anteriores ao update) não contam como falha.
// before != nil: o serviço não tinha task rodando antes do update (caído,
// parado ou novo), então ninguém esperou o Swarm. Só vale como "no ar" a task
// vista rodando por stableFor, e, se o update abriu um rollout, só depois de
// o Swarm dar o rollout por concluído (ele vigia as tasks novas); um rollout
// que o Swarm reverteu ou pausou é falha.
func (c *Client) waitRunning(ctx context.Context, r Ref, ignore map[string]bool, before *service) error {
	seen := map[string]time.Time{}
	for {
		s, err := c.get(ctx, r)
		if err != nil {
			return err
		}
		want := s.replicas()
		out, err := c.Runner.Run(ctx, "docker", "service", "ps", r.Service(), "--no-trunc", "--format", "{{.ID}}|{{.DesiredState}}|{{.CurrentState}}|{{.Error}}")
		if err != nil {
			return err
		}
		running, failed, lastErr := 0, 0, ""
		for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
			f := strings.SplitN(l, "|", 4)
			if len(f) < 4 {
				continue
			}
			id, f := f[0], f[1:]
			switch {
			case f[0] == "Running" && strings.HasPrefix(f[1], "Running"):
				if seen[id].IsZero() {
					seen[id] = time.Now()
				}
				if before == nil || time.Since(seen[id]) >= stableFor {
					running++
				}
			case ignore[id]:
			case strings.HasPrefix(f[1], "Failed") || strings.HasPrefix(f[1], "Rejected") || strings.HasPrefix(f[1], "Complete"):
				failed++
				if lastErr == "" {
					lastErr = strings.Trim(f[2], `"`)
				}
				if lastErr == "" {
					lastErr = "task exited"
				}
			}
		}
		rollout := ""
		if u := s.UpdateStatus; before != nil && u != nil && startedAfter(s, *before) {
			rollout = u.State
		}
		if strings.HasPrefix(rollout, "rollback") || rollout == "paused" {
			return &DeployFailedError{Service: r.Service(), Message: cmp.Or(lastErr, s.UpdateStatus.Message)}
		}
		if running >= want && (rollout == "" || rollout == "completed") {
			return nil
		}
		if failed >= 3 {
			return &DeployFailedError{Service: r.Service(), Message: lastErr}
		}
		select {
		case <-ctx.Done():
			return &DeployFailedError{Service: r.Service(), Message: "timeout: " + lastErr}
		case <-time.After(waitPoll):
		}
	}
}

// Install põe a imagem no ar (start-first, ou stop-first com volume) e
// registra no histórico. Rollback é instalar uma imagem do histórico.
func (c *Client) Install(ctx context.Context, r Ref, image string) error {
	return c.install(ctx, r, image, "install")
}

// Rollback reinstala a imagem de um registro do histórico (Deploy.ID) e
// grava um registro novo, do tipo "rollback".
func (c *Client) Rollback(ctx context.Context, r Ref, versionID string) error {
	image, err := c.RollbackImage(r, versionID)
	if err != nil {
		return err
	}
	return c.install(ctx, r, image, "rollback")
}

// RollbackImage: a imagem do deploy bem sucedido versionID (qualquer um do
// histórico, não só o mais novo de cada imagem), ou VersionNotFoundError.
func (c *Client) RollbackImage(r Ref, versionID string) (string, error) {
	list, err := c.history(r)
	if err != nil {
		return "", err
	}
	for _, d := range list {
		// Só deploy que subiu: a imagem de um que falhou nunca esteve no ar.
		if d.ID == versionID && d.Image != "" && d.Status == "succeeded" {
			return d.Image, nil
		}
	}
	return "", &VersionNotFoundError{App: r.App, Env: r.Env, ID: versionID}
}

func (c *Client) install(ctx context.Context, r Ref, image, kind string) error {
	if _, ok := ParseImage(image); !ok {
		return fmt.Errorf("imagem inválida: %q", image)
	}
	started := time.Now().UTC()
	ctx = withDraft(ctx, Deploy{Image: image, Kind: kind, By: actor(ctx), StartedAt: started})
	err := c.update(ctx, r, true, "--image", image, "--replicas", "1",
		"--label-add", LabelImage+"="+image,
		"--label-add", LabelDeployedAt+"="+started.Format(time.RFC3339))
	c.record(r, Deploy{Image: image, Kind: kind, By: actor(ctx), StartedAt: started, FinishedAt: time.Now().UTC(), Status: deployStatus(err), Log: errText(err), Pending: interrupted(err)})
	// Num rollback o label volta junto com a imagem (mesmo update do spec).
	return err
}

func deployStatus(err error) string {
	if err != nil {
		return "failed"
	}
	return "succeeded"
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// Rebuild reinicia as tasks com a mesma imagem (novo pull do digest).
func (c *Client) Rebuild(ctx context.Context, r Ref) error {
	s, err := c.get(ctx, r)
	if err != nil {
		return err
	}
	started := time.Now().UTC()
	ctx = withDraft(ctx, Deploy{Image: s.Spec.Labels[LabelImage], Kind: "rebuild", By: actor(ctx), StartedAt: started})
	err = c.update(ctx, r, true, "--force", "--replicas", "1")
	c.record(r, Deploy{Image: s.Spec.Labels[LabelImage], Kind: "rebuild", By: actor(ctx), StartedAt: started, FinishedAt: time.Now().UTC(), Status: deployStatus(err), Log: errText(err), Pending: interrupted(err)})
	return err
}

// SetConfig grava uma variável e espera o rollout: no Swarm toda mudança de
// variável recria as tasks.
func (c *Client) SetConfig(ctx context.Context, r Ref, key, value string) error {
	return c.SetConfigs(ctx, r, map[string]string{key: value})
}

// SetConfigs grava várias variáveis de uma vez. O erro nunca traz valores.
func (c *Client) SetConfigs(ctx context.Context, r Ref, vars map[string]string) error {
	keys := sortedKeys(vars)
	args := []string{}
	for _, k := range keys {
		if !ValidConfigKey(k) {
			return fmt.Errorf("nome de variável inválido: %q", k)
		}
		args = append(args, "--env-add", k+"="+vars[k])
	}
	return c.config(ctx, r, keys, args...)
}

func (c *Client) UnsetConfig(ctx context.Context, r Ref, key string) error {
	if !ValidConfigKey(key) {
		return fmt.Errorf("nome de variável inválido: %q", key)
	}
	return c.config(ctx, r, []string{key}, "--env-rm", key)
}

// config aplica a mudança de variáveis e espera o rollout. São três casos:
//   - a app estava no ar: se não sobe com o valor novo, a spec anterior volta
//     (pelo Swarm ou pelo revert do update), o valor recusado some junto e a
//     tentativa fica no histórico só com os nomes;
//   - a app já estava caída (réplicas pedidas, nenhuma task rodando): não há
//     versão boa para voltar, então o Swarm não reverte (failure-action
//     continue) e o valor fica gravado, senão uma app que precisa de duas
//     variáveis nunca seria consertada uma por vez. Continuou caída:
//     ConfigStoredError, e a tentativa vai para o histórico;
//   - a app está parada (zero réplicas): o valor fica gravado sem ser testado.
func (c *Client) config(ctx context.Context, r Ref, keys []string, args ...string) error {
	s, err := c.get(ctx, r)
	if err != nil {
		return err
	}
	_, up := c.tasks(ctx, r)
	down := up == 0 && s.replicas() > 0
	if down {
		args = append(args, "--update-failure-action", "continue")
	}
	started := time.Now().UTC()
	ctx = withDraft(ctx, Deploy{Image: s.Spec.Labels[LabelImage], Kind: "config", By: actor(ctx), StartedAt: started, Log: strings.Join(keys, " ")})
	err = c.update(ctx, r, true, args...)
	if err == nil {
		// Serviço que estava num rollback (em curso ou pausado): sucesso só com
		// o valor na spec, porque o Swarm pode ter engolido o update e o docker
		// ainda sai 0.
		if u := s.UpdateStatus; u == nil || u.State != "rollback_started" && u.State != "rollback_paused" {
			c.forget(r, started)
			return nil
		}
		now, e := c.get(ctx, r)
		if e == nil && applied(now.env(), args) {
			c.forget(r, started)
			return nil
		}
		err = &ConfigSetError{Keys: keys}
	}
	var rb *DeployRolledBackError
	var df *DeployFailedError
	var ie *InterruptedError
	switch {
	case errors.As(err, &ie):
	case errors.As(err, &df) && down:
		// "Gravado" só se o Swarm não desfez: com failure-action continue ele
		// não reverte, mas um rollback que já vinha em curso pode.
		if now, e := c.get(ctx, r); e != nil || now.UpdateStatus != nil && strings.HasPrefix(now.UpdateStatus.State, "rollback") {
			err = &ConfigSetError{Keys: keys}
		} else {
			err = &ConfigStoredError{Keys: keys, Message: df.Message}
		}
	case errors.As(err, &rb), errors.As(err, &df):
	default:
		// O stderr do docker repete os argumentos (o valor).
		err = &ConfigSetError{Keys: keys}
	}
	c.record(r, Deploy{Image: s.Spec.Labels[LabelImage], Kind: "config", By: actor(ctx), StartedAt: started, FinishedAt: time.Now().UTC(), Status: deployStatus(err), Log: strings.Join(keys, " ") + ": " + err.Error(), Pending: interrupted(err)})
	return err
}

// applied diz se env (a spec) tem as mudanças --env-add/--env-rm de args.
func applied(env map[string]string, args []string) bool {
	for i := 0; i+1 < len(args); i++ {
		k, v, _ := strings.Cut(args[i+1], "=")
		got, ok := env[k]
		if args[i] == "--env-add" && (!ok || got != v) || args[i] == "--env-rm" && ok {
			return false
		}
	}
	return true
}

// PsAction: start/stop escalam para 1/0; restart força novas tasks.
func (c *Client) PsAction(ctx context.Context, r Ref, action string) error {
	switch action {
	case "start", "restart":
		s, err := c.get(ctx, r)
		if err != nil {
			return err
		}
		started := time.Now().UTC()
		ctx = withDraft(ctx, Deploy{Image: s.Spec.Labels[LabelImage], Kind: action, By: actor(ctx), StartedAt: started})
		if action == "start" {
			err = c.update(ctx, r, true, "--replicas", "1")
		} else {
			err = c.update(ctx, r, true, "--force")
		}
		// A app que não subiu fica no histórico com o motivo (o que deu certo
		// não: não é uma versão nova).
		var rb *DeployRolledBackError
		var df *DeployFailedError
		var ie *InterruptedError
		if errors.As(err, &rb) || errors.As(err, &df) || errors.As(err, &ie) {
			c.record(r, Deploy{Image: s.Spec.Labels[LabelImage], Kind: action, By: actor(ctx), StartedAt: started, FinishedAt: time.Now().UTC(), Status: "failed", Log: err.Error(), Pending: interrupted(err)})
		} else {
			c.forget(r, started)
		}
		return err
	case "stop":
		return c.update(ctx, r, true, "--replicas", "0")
	}
	return fmt.Errorf("ação desconhecida: %q", action)
}

// SetPort troca a porta do container para onde o Caddy manda.
func (c *Client) SetPort(ctx context.Context, r Ref, port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("porta inválida: %d", port)
	}
	s, err := c.get(ctx, r)
	if err != nil {
		return err
	}
	// Ambiente no ar com domínio servido: a porta nova precisa estar aberta
	// antes de o Caddy mandar o tráfego para ela (senão o domínio dá 502).
	if len(s.domains()) > 0 && s.replicas() > 0 {
		if nets, err := c.caddyNetworks(ctx); err == nil && nets[r.Network()] {
			if _, up := c.tasks(ctx, r); up > 0 && !c.ProbePort(ctx, r.Service(), port, min(probeTimeout, 5*time.Second)) {
				return &PortClosedError{Service: r.Service(), Port: port}
			}
		}
	}
	old := s.Spec.Labels[LabelPort]
	set := func(v string) error {
		if v == "" {
			return c.update(ctx, r, false, "--label-rm", LabelPort)
		}
		return c.update(ctx, r, false, "--label-add", LabelPort+"="+v)
	}
	if err := set(strconv.Itoa(port)); err != nil {
		return err
	}
	if err := c.SyncProxy(ctx); err != nil {
		set(old)
		return err
	}
	return nil
}

// SetDomains troca os domínios do ambiente e regenera o Caddyfile. Se o
// Caddy recusar a config, os domínios antigos voltam. Domínio que outro
// ambiente já usa é recusado (DomainInUseError).
func (c *Client) SetDomains(ctx context.Context, r Ref, domains []string) error {
	for _, d := range domains {
		if !ValidDomain(d) {
			return fmt.Errorf("domínio inválido: %q", d)
		}
	}
	s, err := c.get(ctx, r)
	if err != nil {
		return err
	}
	if err := c.certCovers(r, domains); err != nil {
		return err
	}
	snap, err := c.services(ctx)
	if err != nil {
		return err
	}
	for _, o := range snap.services {
		if or := o.ref(); or != r && or.Valid() {
			for _, d := range o.domains() {
				if contains(domains, d) {
					return &DomainInUseError{Domain: d, App: or.App, Env: or.Env}
				}
			}
		}
	}
	old := s.Spec.Labels[LabelDomains]
	set := func(v string) error {
		if v == "" {
			return c.update(ctx, r, false, "--label-rm", LabelDomains)
		}
		return c.update(ctx, r, false, "--label-add", LabelDomains+"="+v)
	}
	if err := set(strings.Join(domains, " ")); err != nil {
		return err
	}
	if err := c.SyncProxy(ctx); err != nil {
		set(old)
		return err
	}
	return nil
}

// SetMounts troca os volumes. A ordem de update acompanha (stop-first com
// volume, start-first sem).
func (c *Client) SetMounts(ctx context.Context, r Ref, mounts []Mount) error {
	s, err := c.get(ctx, r)
	if err != nil {
		return err
	}
	args := []string{"--update-order", updateOrder(len(mounts), len(portsOf(s))), "--rollback-order", updateOrder(len(mounts), len(portsOf(s)))}
	// O docker aplica os --mount-add antes dos --mount-rm: tirar o destino que
	// está sendo trocado deixaria o serviço SEM o volume (um banco subiria
	// vazio). O --mount-add no mesmo destino já substitui o antigo.
	keep := map[string]bool{}
	for _, m := range mounts {
		keep[m.Container] = true
	}
	for _, m := range s.Spec.TaskTemplate.ContainerSpec.Mounts {
		if !keep[m.Target] {
			args = append(args, "--mount-rm", m.Target)
		}
	}
	for _, m := range mounts {
		if !validMount(m) {
			return fmt.Errorf("volume inválido: %q:%q", m.Host, m.Container)
		}
		// Bind dentro de <data>/storage: o dokk cria a pasta (o Swarm recusa
		// bind com origem que não existe). Fora dali quem cria é o usuário.
		if c.DataDir != "" && strings.HasPrefix(filepath.Clean(m.Host), filepath.Join(c.DataDir, "storage")+"/") {
			if err := os.MkdirAll(filepath.Clean(m.Host), 0o755); err != nil {
				return err
			}
		}
		args = append(args, "--mount-add", mountArg(m))
	}
	return c.update(ctx, r, s.Spec.Labels[LabelImage] != "", args...)
}

var volumeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
var absPath = regexp.MustCompile(`^/[A-Za-z0-9_./-]*$`)

// validMount: origem é volume nomeado ou caminho absoluto, destino absoluto,
// sem vírgula ou "=" (que quebrariam o --mount).
func validMount(m Mount) bool {
	return (volumeName.MatchString(m.Host) || absPath.MatchString(m.Host)) && absPath.MatchString(m.Container) && m.Container != "/"
}

// Destroy remove todos os ambientes da app. Um ambiente que falha não
// impede a remoção dos outros.
func (c *Client) Destroy(ctx context.Context, app string) error {
	envs, err := c.Envs(ctx, app)
	if err != nil {
		return err
	}
	var errs []error
	for _, env := range envs {
		errs = append(errs, c.removeEnv(ctx, Ref{app, env}))
	}
	return errors.Join(append(errs, c.SyncProxy(ctx))...)
}

// RemoveEnv remove um ambiente (o último leva a app junto).
func (c *Client) RemoveEnv(ctx context.Context, r Ref) error {
	if _, err := c.get(ctx, r); err != nil {
		return err
	}
	if err := c.removeEnv(ctx, r); err != nil {
		return err
	}
	return c.SyncProxy(ctx)
}

// removeEnv tira o serviço e tudo que é dele (rede, histórico, cert). Só a
// falha do `service rm` interrompe: com o serviço fora, a limpeza vai até o
// fim mesmo que o proxy não sincronize (senão sobraria a rede de um ambiente
// que já não existe), e quem chama sincroniza de novo no final.
func (c *Client) removeEnv(ctx context.Context, r Ref) error {
	if _, err := c.Runner.Run(ctx, "docker", "service", "rm", r.Service()); err != nil && !strings.Contains(err.Error(), "not found") {
		return err
	}
	// O Caddy sai da rede antes de ela ser removida.
	if err := c.SyncProxy(ctx); err != nil {
		c.Runner.Run(ctx, "docker", "network", "disconnect", "--force", r.Network(), CaddyContainer)
	}
	c.removeNetwork(ctx, r.Network())
	c.dropHistory(r)
	c.removeCertFiles(r)
	c.dropProxyConf(r)
	c.dropLogs(r)
	return nil
}

// removeNetwork tenta por alguns segundos: as tasks do serviço removido
// ainda estão saindo da rede. Só volta quando o nome sumiu também do nó: o
// `network rm` sai 0 e a cópia local fica ~15s, e um create com o mesmo nome
// nesse meio acha a rede velha ("network … not found").
func (c *Client) removeNetwork(ctx context.Context, name string) {
	for i := 0; i < 30; i++ {
		c.Runner.Run(ctx, "docker", "network", "rm", name)
		// inspect sem ID: saiu do manager e do nó.
		if id, _ := c.Runner.Run(ctx, "docker", "network", "inspect", "--format", "{{.Id}}", name); strings.TrimSpace(id) == "" {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (c *Client) createNetwork(ctx context.Context, r Ref) error {
	_, err := c.Runner.Run(ctx, "docker", "network", "create", "--driver", "overlay", "--attachable",
		"--label", LabelApp+"="+r.App, "--label", LabelEnv+"="+r.Env, r.Network())
	if err != nil && strings.Contains(err.Error(), "already exists") {
		return nil
	}
	return err
}

// createService: num nome recém-liberado (rename de volta, ambiente
// recriado) o Swarm ainda está tirando a rede antiga e o create responde
// "network … not found"; recria a rede e tenta de novo.
func (c *Client) createService(ctx context.Context, sp Spec) error {
	for i := 0; ; i++ {
		_, err := c.Runner.Run(ctx, "docker", createArgs(sp)...)
		if err == nil || i == 15 || !strings.Contains(err.Error(), "network") || !strings.Contains(err.Error(), "not found") {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(createRetry):
		}
		if err := c.createNetwork(ctx, sp.Ref); err != nil {
			return err
		}
	}
}

var createRetry = 2 * time.Second

// CreateEnv cria o serviço do ambiente (sem imagem: zero réplicas) com a
// rede privada. Nasce sem domínio: fica fora do Caddyfile e o Caddy não entra
// na rede dele até alguém definir um domínio (SetDomains).
func (c *Client) CreateEnv(ctx context.Context, r Ref) error {
	if !r.Valid() {
		return fmt.Errorf("nome inválido: %q", r.Service())
	}
	if _, ok, err := c.inspect(ctx, r.Service()); err != nil || ok {
		if ok {
			return &EnvExistsError{App: r.App, Env: r.Env}
		}
		return err
	}
	// Sobras de um ambiente de mesmo nome removido por fora do dokk não
	// passam para o novo (o cert valeria para os domínios dele).
	c.dropHistory(r)
	c.removeCertFiles(r)
	c.dropProxyConf(r)
	if err := c.createNetwork(ctx, r); err != nil {
		return err
	}
	return c.createService(ctx, Spec{Ref: r, Labels: map[string]string{}})
}

// CreateApp cria a app com o ambiente prod.
func (c *Client) CreateApp(ctx context.Context, name string) error {
	return c.CreateEnv(ctx, Ref{name, DefaultEnv})
}

// Rename recria cada ambiente com o mesmo spec sob o nome novo (o Swarm
// não renomeia serviços). Volumes nomeados são reaproveitados: com volume o
// serviço antigo sai, e os containers dele param, ANTES de o novo subir (dois
// processos no mesmo diretório de dados corrompem um banco); sem volume o
// novo sobe primeiro.
func (c *Client) Rename(ctx context.Context, app, to string) error {
	if !ValidAppName(to) {
		return fmt.Errorf("nome inválido: %q", to)
	}
	envs, err := c.Envs(ctx, app)
	if err != nil {
		return err
	}
	nets, err := c.networkNames(ctx)
	if err != nil {
		return err
	}
	specs := []Spec{}
	for _, env := range envs {
		from, next := Ref{app, env}, Ref{to, env}
		if !next.Valid() {
			return fmt.Errorf("nome inválido: %q", next.Service())
		}
		s, err := c.get(ctx, from)
		if err != nil {
			return err
		}
		sp := specOf(s, nets)
		sp.Ref = next
		specs = append(specs, sp)
	}
	for i, env := range envs {
		from, next, sp := Ref{app, env}, Ref{to, env}, specs[i]
		stopFirst := len(sp.Mounts) > 0 || len(sp.Ports) > 0 // porta do host: dois serviços não a dividem
		// O cert e o mTLS do nome novo antes de o serviço existir (ver
		// copyCertFiles); se ele nem chega a existir, a cópia sai.
		c.copyCertFiles(from, next)
		c.copyProxyConf(from, next)
		undo := func() { c.removeCertFiles(next); c.dropProxyConf(next) }
		if stopFirst {
			if err := c.stopService(ctx, from); err != nil {
				undo()
				return err
			}
		}
		if err := c.createNetwork(ctx, next); err != nil {
			undo()
			return err
		}
		if err := c.createService(ctx, sp); err != nil {
			if stopFirst {
				// O antigo já saiu: volta com o nome e o spec de antes.
				sp.Ref = from
				c.createService(ctx, sp)
			}
			undo()
			return err
		}
		if sp.Image != "" && sp.Replicas > 0 {
			wctx, cancel := context.WithTimeout(ctx, deployTimeout)
			err := c.waitRunning(wctx, next, nil, nil)
			cancel()
			if err != nil {
				return err
			}
		}
		c.renameHistory(from, next)
		if !stopFirst {
			if _, err := c.Runner.Run(ctx, "docker", "service", "rm", from.Service()); err != nil {
				return err
			}
		}
		c.removeCertFiles(from) // o serviço antigo já saiu
		c.dropProxyConf(from)
		// Só depois do rm: o serviço antigo já não escreve mais.
		c.renameLogs(from, next)
		if err := c.SyncProxy(ctx); err != nil {
			return err
		}
		c.removeNetwork(ctx, from.Network())
	}
	return nil
}

// stopService remove o serviço e só volta quando os containers dele pararam
// (o `service rm` volta antes). shortcut: olha os containers deste nó, que é
// o único; com mais nós, trocar por `docker service ps` antes do rm.
func (c *Client) stopService(ctx context.Context, r Ref) error {
	if _, err := c.Runner.Run(ctx, "docker", "service", "rm", r.Service()); err != nil {
		return err
	}
	for i := 0; ; i++ {
		out, err := c.Runner.Run(ctx, "docker", "ps", "--quiet", "--filter", "label=com.docker.swarm.service.name="+r.Service())
		if err != nil {
			return err
		}
		if strings.TrimSpace(out) == "" {
			return nil
		}
		if i == 60 {
			return fmt.Errorf("os containers de %s não pararam", r.Service())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(stopPoll):
		}
	}
}

var stopPoll = time.Second
