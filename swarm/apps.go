package swarm

import (
	"context"
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Status de saúde da app, derivado das tasks do serviço.
const (
	StatusHealthy   = "healthy"
	StatusDegraded  = "degraded"
	StatusUnhealthy = "unhealthy"
	StatusUnknown   = "unknown"
	// Estados de transição e de pausa intencional.
	StatusStarting   = "starting"
	StatusRestarting = "restarting"
	StatusRemoving   = "removing"
	StatusSuspended  = "suspended"
)

// Labels dos serviços: a fonte da verdade (o nome do serviço nunca é lido
// de volta para descobrir app ou ambiente).
const (
	LabelApp        = "dokk.app"
	LabelEnv        = "dokk.env"
	LabelDomains    = "dokk.domains" // separados por espaço
	LabelPort       = "dokk.port"    // porta do container para onde o Caddy manda
	LabelImage      = "dokk.image"   // imagem como o usuário pediu (sem digest)
	LabelDeployedAt = "dokk.deployed-at"
	LabelProbe      = "dokk.port-timeout" // prazo da porta abrir no deploy (ver ProbeWindow)
	LabelNetwork    = "dokk.network"      // redes criadas pelo usuário
)

// DefaultEnv é o ambiente criado junto com a app e o padrão das rotas.
const DefaultEnv = "prod"

// Ref aponta um ambiente de uma app. Os nomes derivados terminam sempre no
// ambiente, que não tem hífen: "web-qa"+"prod" e "web"+"qa-prod" não colidem.
type Ref struct{ App, Env string }

// Service é o nome do serviço Swarm (e o host dele nas redes).
func (r Ref) Service() string { return r.App + "-" + r.Env }

// Network é a rede overlay privada do ambiente.
func (r Ref) Network() string { return "dokk-" + r.Service() }

var envRe = regexp.MustCompile(`^[a-z0-9]{1,16}$`)

// ValidEnvName: minúsculas e dígitos, sem hífen, até 16.
func ValidEnvName(s string) bool { return envRe.MatchString(s) }

// Valid confere app, ambiente e o limite de 63 do nome do serviço.
func (r Ref) Valid() bool {
	return ValidAppName(r.App) && ValidEnvName(r.Env) && len(r.Service()) <= 63
}

// App reúne as informações de um ambiente exibidas na home. As tags JSON
// seguem o formato esperado pela UI.
type App struct {
	Name         string              `json:"name"`
	Env          string              `json:"env"`
	Deployed     bool                `json:"deployed"`
	Locked       bool                `json:"locked"`
	DeploySource string              `json:"deploy-source"`
	GitSHA       string              `json:"git-sha"`
	LastDeployAt *time.Time          `json:"last-deploy-at"`
	ProxyType    string              `json:"proxy-type"`
	Domains      []string            `json:"domains"`
	SSL          bool                `json:"ssl"`
	Processes    map[string]*Process `json:"processes"`
	Checks       Checks              `json:"checks"`
	// DomainConflicts são os domínios deste ambiente que outro serviço mais
	// antigo já usa: o Caddy os serve pelo outro e ignora aqui (ver domainOwners).
	DomainConflicts []string `json:"domain-conflicts,omitempty"`
	// ServiceID é o ID do serviço no Swarm: os caches conferem por ele, porque
	// o nome é reaproveitado por uma app recriada ou renomeada.
	ServiceID string `json:"-"`
}

func (a App) Ref() Ref { return Ref{a.Name, a.Env} }

type Process struct {
	Running int `json:"running"`
	Total   int `json:"total"`
}

type Checks struct {
	Status      string     `json:"status"`
	LastCheckAt *time.Time `json:"last-check-at"`
}

type Client struct {
	Runner Runner
	// DataDir é o diretório de dados do dokk: histórico de deploys,
	// configurações e a pasta do Caddy.
	DataDir string
	// DockerConfig é o diretório do config.json do docker (testes); vazio =
	// $DOCKER_CONFIG ou ~/.docker.
	DockerConfig string

	mu      sync.Mutex
	snap    *snapshot         // último service inspect (ListApps)
	details *DetailSource     // última coleta da página interna
	proxyMu sync.Mutex        // uma regeneração do Caddyfile por vez
	routes  map[string]string // serviço → candidato roteado na troca (ver route); exige proxyMu
	// recovering: serviço → fecha quando a volta da rota de uma troca
	// interrompida termina (ver recoverRoute); exige mu.
	recovering map[string]chan struct{}
	histMu     sync.Mutex

	// Logs persistidos (logstore.go, logcollect.go).
	logMu   sync.Mutex
	logRefs map[Ref]*logRef
	logW    *logWriter

	// Log de acesso do proxy (accesslog.go).
	accessMu    sync.Mutex
	accessStop  chan struct{} // nil = leitura parada
	accessIn    chan accessItem
	accessPoke  chan chan struct{}
	accessWG    sync.WaitGroup // as goroutines da leitura e do escritor
	accessCache atomic.Pointer[map[string]AccessLogConfig]
	// logFollow roda o `docker service logs -f` (testes trocam).
	logFollow func(ctx context.Context, args []string, line func(string)) error
}

func NewClient(r Runner, dataDir string) *Client {
	return &Client{Runner: r, DataDir: dataDir}
}

// ReportsMaxAge é por quanto tempo uma app removida pode ainda aparecer
// numa coleta que começou antes do remove (ver Monitor.RemovedTTL).
const ReportsMaxAge = 30 * time.Second

// Invalidate descarta o cache dos detalhes (depois de uma ação).
func (c *Client) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.details = nil
}

type snapshot struct {
	services []service
	running  map[string]int // serviço → tasks rodando
}

// service é o subconjunto do `docker service inspect` que o dokk usa.
type service struct {
	ID        string
	CreatedAt time.Time
	Spec      struct {
		Name   string
		Labels map[string]string
		Mode   struct {
			Replicated *struct{ Replicas *uint64 }
		}
		TaskTemplate struct {
			ContainerSpec struct {
				Image  string
				Env    []string
				Mounts []struct {
					Type, Source, Target string
					ReadOnly             bool
				}
			}
			Networks []struct{ Target string }
		}
		UpdateConfig *struct{ Order string }
		EndpointSpec *struct {
			Ports []struct {
				Protocol      string
				TargetPort    uint32
				PublishedPort uint32
				PublishMode   string
			}
		}
	}
	UpdateStatus *struct {
		State     string
		StartedAt *time.Time
		Message   string
	}
}

func (s service) ref() Ref { return Ref{s.Spec.Labels[LabelApp], s.Spec.Labels[LabelEnv]} }

func (s service) replicas() int {
	if r := s.Spec.Mode.Replicated; r != nil && r.Replicas != nil {
		return int(*r.Replicas)
	}
	return 0
}

func (s service) env() map[string]string {
	vars := map[string]string{}
	for _, kv := range s.Spec.TaskTemplate.ContainerSpec.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			vars[k] = v
		}
	}
	return vars
}

func (s service) domains() []string { return strings.Fields(s.Spec.Labels[LabelDomains]) }

// services lê todos os serviços do dokk (label dokk.app) e quantas tasks de
// cada um estão rodando.
func (c *Client) services(ctx context.Context) (*snapshot, error) {
	out, err := c.Runner.Run(ctx, "docker", "service", "ls", "--filter", "label="+LabelApp, "--format", "{{.Name}} {{.Replicas}}")
	if err != nil {
		return nil, err
	}
	snap := &snapshot{services: []service{}, running: map[string]int{}}
	var names []string
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		names = append(names, f[0])
		n, _, _ := strings.Cut(f[1], "/")
		snap.running[f[0]], _ = strconv.Atoi(n)
	}
	if len(names) > 0 {
		js, err := c.Runner.Run(ctx, "docker", append([]string{"service", "inspect"}, names...)...)
		switch {
		case err != nil && strings.Contains(strings.ToLower(err.Error()), "no such service"):
			// Um serviço sumiu entre o ls e o inspect (remoção em andamento):
			// relê um a um e pula os que já não existem.
			for _, n := range names {
				s, ok, err := c.inspect(ctx, n)
				if err != nil {
					return nil, err
				}
				if ok {
					snap.services = append(snap.services, s)
				}
			}
		case err != nil:
			return nil, err
		default:
			if err := json.Unmarshal([]byte(js), &snap.services); err != nil {
				return nil, err
			}
		}
	}
	c.mu.Lock()
	c.snap = snap
	c.mu.Unlock()
	return snap, nil
}

// inspect lê um serviço; ok=false se não existe.
func (c *Client) inspect(ctx context.Context, name string) (service, bool, error) {
	out, err := c.Runner.Run(ctx, "docker", "service", "inspect", name)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such service") {
			return service{}, false, nil
		}
		return service{}, false, err
	}
	var list []service
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list) == 0 {
		return service{}, false, err
	}
	return list[0], true, nil
}

// ListApps lista um App por ambiente (serviço), ordenado por app e ambiente.
func (c *Client) ListApps(ctx context.Context) ([]App, error) {
	snap, err := c.services(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	apps := []App{}
	owners := domainOwners(snap.services)
	for _, s := range snap.services {
		if r := s.ref(); r.Valid() {
			app := buildApp(s, snap.running[s.Spec.Name], now)
			for _, d := range s.domains() {
				if owners[d] != s.Spec.Name {
					app.DomainConflicts = append(app.DomainConflicts, d)
				}
			}
			apps = append(apps, app)
		}
	}
	sort.Slice(apps, func(i, j int) bool {
		if apps[i].Name != apps[j].Name {
			return apps[i].Name < apps[j].Name
		}
		return envLess(apps[i].Env, apps[j].Env)
	})
	return apps, nil
}

// envLess põe prod primeiro e o resto em ordem alfabética.
func envLess(a, b string) bool {
	if (a == DefaultEnv) != (b == DefaultEnv) {
		return a == DefaultEnv
	}
	return a < b
}

func buildApp(s service, running int, now time.Time) App {
	l := s.Spec.Labels
	r := s.ref()
	app := App{
		ServiceID:    s.ID,
		Name:         r.App,
		Env:          r.Env,
		Deployed:     l[LabelImage] != "",
		DeploySource: "docker-image",
		GitSHA:       l[LabelImage],
		ProxyType:    "caddy",
		Domains:      s.domains(),
		Processes:    map[string]*Process{},
	}
	if t, err := time.Parse(time.RFC3339, l[LabelDeployedAt]); err == nil {
		app.LastDeployAt = &t
	}
	if app.Domains == nil {
		app.Domains = []string{}
	}
	app.SSL = len(app.Domains) > 0
	desired := s.replicas()
	if app.Deployed && (desired > 0 || running > 0) {
		app.Processes["web"] = &Process{Running: running, Total: max(desired, running)}
	}
	state := ""
	if s.UpdateStatus != nil {
		state = s.UpdateStatus.State
	}
	app.Locked = state == "updating" || state == "rollback_started"
	app.Checks = Checks{Status: status(app, desired, running, state)}
	if app.Deployed {
		app.Checks.LastCheckAt = &now
	}
	return app
}

func status(app App, desired, running int, updateState string) string {
	switch {
	case !app.Deployed:
		return StatusUnknown
	case updateState == "updating" || updateState == "rollback_started":
		if running > 0 {
			return StatusRestarting
		}
		return StatusStarting
	case desired == 0 && running == 0:
		return StatusSuspended
	case running == 0:
		return StatusUnhealthy
	case running < desired:
		return StatusDegraded
	}
	return StatusHealthy
}
