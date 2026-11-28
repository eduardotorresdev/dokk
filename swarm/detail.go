package swarm

import (
	"bufio"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

// Detail reúne o que a página interna de um ambiente mostra além do resumo.
type Detail struct {
	Containers []Container `json:"containers"`
	Ports      []string    `json:"ports"`
	Port       int         `json:"port,omitempty"` // label dokk.port; ausente = 80
	Storage    []Mount     `json:"storage"`
	SSL        SSL         `json:"ssl"`
	ConfigKeys []string    `json:"config-keys"`
	Builds     []Build     `json:"builds"`
	// Services são as apps numa rede em comum que esta referencia nas
	// variáveis (host = nome do serviço); UsedBy é o caminho inverso.
	Services []Link   `json:"services"`
	UsedBy   []Link   `json:"used-by"`
	Networks []string `json:"networks"`
}

// Link liga dois ambientes pelas variáveis em que um referencia o outro. Só
// os nomes das variáveis saem do servidor, nunca os valores.
type Link struct {
	App  string   `json:"app"`
	Env  string   `json:"env"`
	Vars []string `json:"vars"`
}

type Container struct {
	Name     string `json:"name"`
	Process  string `json:"process"`
	State    string `json:"state"`
	Status   string `json:"status"`
	Image    string `json:"image"`
	Created  string `json:"created"`
	CPU      string `json:"cpu"`
	Memory   string `json:"memory"`
	MemPerc  string `json:"mem-perc"`
	Retiring bool   `json:"retiring"` // task antiga que o Swarm ainda não limpou
}

type Mount struct {
	Host      string `json:"host"`
	Container string `json:"container"`
	Readonly  bool   `json:"readonly"`
}

// SSL: Kind "auto" (ACME do Caddy) ou "custom" (dokk certs set).
type SSL struct {
	Enabled   bool     `json:"enabled"`
	ExpiresAt string   `json:"expires-at,omitempty"`
	Issuer    string   `json:"issuer"`
	Hostnames []string `json:"hostnames"`
	Kind      string   `json:"kind"`
}

// DetailSource guarda as saídas brutas, de todos os serviços de uma vez, de
// que a página interna precisa. O Monitor mantém uma cópia em segundo plano
// (o docker stats sozinho passa de 1s) e a rota só monta o Detail em memória.
type DetailSource struct {
	services []service
	nets     map[string]string // ID → nome
	ps       string
	stats    map[string]containerStats
	at       time.Time
}

// CollectDetails lê serviços, redes, containers e stats.
func (c *Client) CollectDetails(ctx context.Context) (*DetailSource, error) {
	src := &DetailSource{at: time.Now()}
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		snap, err := c.services(gctx)
		if err == nil {
			src.services = snap.services
		}
		return err
	})
	g.Go(func() error {
		nets, err := c.networkNames(gctx)
		src.nets = nets
		return err
	})
	g.Go(func() error {
		out, err := c.Runner.Run(gctx, "docker", "ps", "--all", "--filter", "label=com.docker.swarm.service.name", "--format", "{{json .}}")
		src.ps = out
		return err
	})
	g.Go(func() error {
		// Só os containers rodando têm stats; erro aqui não derruba a página.
		out, _ := c.Runner.Run(gctx, "docker", "stats", "--no-stream", "--format", "{{json .}}")
		src.stats = parseStats(out)
		return nil
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return src, nil
}

func (s *DetailSource) find(r Ref) (service, bool) {
	for _, sv := range s.services {
		if sv.ref() == r {
			return sv, true
		}
	}
	return service{}, false
}

// withService devolve uma cópia rasa com um serviço trocado (depois de
// mudar variáveis, sem esperar a próxima coleta).
func (s *DetailSource) withService(sv service) *DetailSource {
	cp := *s
	cp.services = make([]service, len(s.services))
	copy(cp.services, s.services)
	found := false
	for i := range cp.services {
		if cp.services[i].ref() == sv.ref() {
			cp.services[i], found = sv, true
		}
	}
	if !found {
		cp.services = append(cp.services, sv)
	}
	return &cp
}

// without devolve uma cópia rasa sem os serviços dos ambientes em gone.
func (s *DetailSource) without(gone map[Ref]bool) *DetailSource {
	cp := *s
	cp.services = nil
	for _, sv := range s.services {
		if !gone[sv.ref()] {
			cp.services = append(cp.services, sv)
		}
	}
	return &cp
}

// GetDetail coleta e monta os detalhes na hora (o Monitor usa o cache).
func (c *Client) GetDetail(ctx context.Context, r Ref) (Detail, error) {
	src, err := c.CollectDetails(ctx)
	if err != nil {
		return Detail{}, err
	}
	return c.BuildDetail(src, r), nil
}

// BuildDetail monta o Detail de um ambiente a partir da fonte coletada.
func (c *Client) BuildDetail(src *DetailSource, r Ref) Detail {
	d := Detail{Containers: []Container{}, Ports: []string{}, Storage: []Mount{}, ConfigKeys: []string{}, Services: []Link{}, UsedBy: []Link{}, Networks: []string{}}
	s, ok := src.find(r)
	if !ok {
		d.Builds = []Build{}
		return d
	}
	d.Ports = portsOf(s)
	d.Port, _ = strconv.Atoi(s.Spec.Labels[LabelPort])
	d.Storage = mountsOf(s)
	d.SSL = c.sslInfo(r, s.domains())
	for _, n := range s.Spec.TaskTemplate.Networks {
		if name := src.nets[n.Target]; name != "" {
			d.Networks = append(d.Networks, name)
		}
	}
	vars := s.env()
	for k := range vars {
		d.ConfigKeys = append(d.ConfigKeys, k)
	}
	sort.Strings(d.ConfigKeys)
	for _, o := range src.services {
		or := o.ref()
		if or == r || !or.Valid() || !shareNetwork(s, o) {
			continue
		}
		if v := referencing(vars, or.Service()); len(v) > 0 {
			d.Services = append(d.Services, Link{App: or.App, Env: or.Env, Vars: v})
		}
		if v := referencing(o.env(), r.Service()); len(v) > 0 {
			d.UsedBy = append(d.UsedBy, Link{App: or.App, Env: or.Env, Vars: v})
		}
	}
	d.Containers = parseDetailContainers(src.ps, src.stats, r.Service(), s.ID)
	d.Builds = buildsOf(c.deploys(r))
	return d
}

// shareNetwork: só apps numa rede em comum se alcançam (a privada de cada
// ambiente é só dele, então na prática é uma rede do usuário).
func shareNetwork(a, b service) bool {
	for _, x := range a.Spec.TaskTemplate.Networks {
		for _, y := range b.Spec.TaskTemplate.Networks {
			if x.Target == y.Target {
				return true
			}
		}
	}
	return false
}

// referencing devolve as variáveis cujo valor aponta para o host de um
// serviço ("db-prod", "postgres://u@db-prod:5432/x"...).
func referencing(config map[string]string, host string) []string {
	re := regexp.MustCompile(`(^|[/@:=\s,])` + regexp.QuoteMeta(host) + `([.:/]|$)`)
	vars := []string{}
	for k, v := range config {
		if re.MatchString(v) {
			vars = append(vars, k)
		}
	}
	sort.Strings(vars)
	return vars
}

// sslInfo: com cert próprio lê o arquivo; senão procura o que o Caddy
// emitiu no volume de dados. Sem cert ainda: enabled = tem domínio.
func (c *Client) sslInfo(r Ref, domains []string) SSL {
	ssl := SSL{Enabled: len(domains) > 0, Hostnames: domains, Kind: "auto"}
	if ssl.Hostnames == nil {
		ssl.Hostnames = []string{}
	}
	crt, _ := c.certPaths(r)
	if b, err := os.ReadFile(crt); err == nil {
		ssl.Kind = "custom"
		fillCert(&ssl, b)
		return ssl
	}
	if len(domains) == 0 {
		return ssl
	}
	// Caddy guarda em /data/caddy/certificates/<emissor>/<domínio>/<domínio>.crt.
	files, _ := filepath.Glob(filepath.Join(c.caddyDir(), "data", "caddy", "certificates", "*", domains[0], domains[0]+".crt"))
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil {
			fillCert(&ssl, b)
			break
		}
	}
	return ssl
}

func fillCert(ssl *SSL, pemBytes []byte) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return
	}
	ssl.Enabled = true
	ssl.ExpiresAt = cert.NotAfter.UTC().Format(time.RFC3339)
	ssl.Issuer = cert.Issuer.CommonName
	if ssl.Issuer == "" && len(cert.Issuer.Organization) > 0 {
		ssl.Issuer = cert.Issuer.Organization[0]
	}
	if len(cert.DNSNames) > 0 {
		ssl.Hostnames = cert.DNSNames
	}
}

type containerStats struct{ Name, CPUPerc, MemUsage, MemPerc string }

// parseStats lê `docker stats --format {{json .}}`, indexado pelo nome.
func parseStats(out string) map[string]containerStats {
	stats := map[string]containerStats{}
	for _, line := range strings.Split(out, "\n") {
		var s containerStats
		if json.Unmarshal([]byte(line), &s) == nil {
			stats[s.Name] = s
		}
	}
	return stats
}

// parseDetailContainers filtra os containers das tasks do serviço pelo
// label com.docker.swarm.service.name (o nome do container não é lido). Com
// id, os de um serviço anterior de mesmo nome (ainda saindo) ficam de fora.
func parseDetailContainers(out string, stats map[string]containerStats, svc, id string) []Container {
	containers := []Container{}
	for _, line := range strings.Split(out, "\n") {
		var p struct{ Names, State, Status, Image, CreatedAt, Labels string }
		if json.Unmarshal([]byte(line), &p) != nil {
			continue
		}
		mine := false
		for _, label := range strings.Split(p.Labels, ",") {
			if label == "com.docker.swarm.service.name="+svc {
				mine = true
			}
		}
		if id != "" && strings.Contains(p.Labels, "com.docker.swarm.service.id=") && !strings.Contains(p.Labels, "com.docker.swarm.service.id="+id+",") && !strings.HasSuffix(p.Labels, "com.docker.swarm.service.id="+id) {
			mine = false
		}
		if !mine {
			continue
		}
		c := Container{
			Name:     p.Names,
			Process:  "web",
			State:    p.State,
			Status:   p.Status,
			Image:    p.Image,
			Created:  p.CreatedAt,
			Retiring: p.State != "running",
		}
		if s, ok := stats[p.Names]; ok {
			c.CPU, c.Memory, c.MemPerc = s.CPUPerc, s.MemUsage, s.MemPerc
		}
		containers = append(containers, c)
	}
	sort.Slice(containers, func(i, j int) bool {
		if containers[i].Retiring != containers[j].Retiring {
			return !containers[i].Retiring
		}
		return containers[i].Created > containers[j].Created
	})
	return containers
}

var ansi = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)

func StripANSI(s string) string { return ansi.ReplaceAllString(s, "") }

// StreamLogs roda `docker service logs -f` e entrega cada linha até o
// contexto acabar (o processo é morto junto). Cada linha vem como
// "<RFC3339Nano> <texto>".
func (c *Client) StreamLogs(ctx context.Context, r Ref, tail int, line func(string)) error {
	cmd := exec.CommandContext(ctx, "docker", logsArgs(r, tail)...)
	ownGroup(cmd)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	readLines(out, line)
	return cmd.Wait()
}

func logsArgs(r Ref, tail int) []string {
	return []string{"service", "logs", "--raw", "--timestamps", "--no-trunc", "-f", "--tail", strconv.Itoa(tail), r.Service()}
}

func readLines(r io.Reader, line func(string)) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line(StripANSI(sc.Text()))
	}
}
