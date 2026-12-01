package swarm

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// O proxy é um container Caddy avulso (fora do Swarm): sem socket do Docker
// e com a API de admin só num socket unix dentro do container (nenhuma
// porta TCP, nem no localhost; o socket não fica em volume). O dokk gera o
// Caddyfile inteiro a partir dos labels dos serviços e conecta o Caddy, a
// quente, na rede privada de cada ambiente que tem domínio.
const (
	CaddyContainer = "dokk-caddy"
	CaddyImage     = "caddy:2-alpine"
	defaultPort    = "80"
	// caddyAdmin: /run não é montado do host, então só "docker exec" alcança.
	caddyAdmin = "unix//run/caddy-admin.sock"
)

func (c *Client) caddyDir() string { return filepath.Join(c.DataDir, "caddy") }

// site é um bloco do Caddyfile.
type site struct {
	Service   string
	Domains   []string
	Port      string
	Cert, Key string           // caminhos dentro do container; vazio = ACME
	MTLS      *MTLS            // mTLS por caminho do ambiente (nil = sem)
	BodyLimit int64            // bytes; 0 = sem limite (padrão do Caddy)
	AccessLog *AccessLogConfig // log de acesso do ambiente (nil = desligado)
}

// GenerateCaddyfile monta o Caddyfile. Os labels podem ter sido editados
// fora do dokk, então domínio e porta são validados de novo aqui (nada de
// "{" ou quebra de linha entrando na config).
func GenerateCaddyfile(sites []site, email string) string {
	var b strings.Builder
	b.WriteString("# Gerado pelo dokk. Não edite: é reescrito a cada mudança.\n{\n\tadmin " + caddyAdmin + "\n")
	if ValidEmail(email) {
		b.WriteString("\temail " + email + "\n")
	}
	b.WriteString("}\n")
	sort.Slice(sites, func(i, j int) bool { return sites[i].Service < sites[j].Service })
	for _, s := range sites {
		var domains []string
		for _, d := range s.Domains {
			if ValidDomain(d) {
				domains = append(domains, d)
			}
		}
		if len(domains) == 0 || !ValidAppName(s.Service) {
			continue
		}
		port := s.Port
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			port = defaultPort
		}
		fmt.Fprintf(&b, "\n%s {\n", strings.Join(domains, ", "))
		switch {
		case s.MTLS != nil:
			// Opcional: sem certificado o acesso segue (NONE); um certificado
			// que não fecha com a CA do ambiente derruba o handshake.
			b.WriteString("\ttls")
			if s.Cert != "" {
				fmt.Fprintf(&b, " %s %s", s.Cert, s.Key)
			}
			fmt.Fprintf(&b, " {\n\t\tclient_auth {\n\t\t\tmode verify_if_given\n\t\t\ttrust_pool file /certs/%s.ca.pem\n\t\t}\n\t}\n", s.Service)
		case s.Cert != "":
			fmt.Fprintf(&b, "\ttls %s %s\n", s.Cert, s.Key)
		}
		// Tudo dentro de um route: a ordem é a escrita (fora dele o Caddy
		// ordena as diretivas iguais por matcher, e o apagar dos cabeçalhos
		// viria depois de defini-los). Os cabeçalhos que só o proxy define
		// saem de toda requisição, em todo site, antes de qualquer outra coisa.
		if s.AccessLog != nil {
			b.WriteString(accessLogBlock(s.Service, s.AccessLog.Gen))
		}
		b.WriteString("\troute {\n")
		for _, h := range proxyHeaders {
			fmt.Fprintf(&b, "\t\trequest_header -%s\n", h)
		}
		if s.MTLS != nil {
			writeMTLSRules(&b, s.MTLS, s.AccessLog)
		} else if s.AccessLog != nil {
			b.WriteString(accessLogRules(s.AccessLog, false, false))
		}
		// Sem o arquivo de rota (ou vazio) o destino viraria ":80", o próprio
		// Caddy, que responde 200 vazio ou 308: um webhook acharia que entregou.
		fmt.Fprintf(&b, "\t\tmap {file.%s/%s} {dokk_route} {\n\t\t\t~^$ no\n\t\t\tdefault yes\n\t\t}\n\t\t@dokk_noroute vars {dokk_route} no\n\t\trespond @dokk_noroute \"service unavailable\" 503\n", routesInCaddy, s.Service)
		if s.BodyLimit > 0 {
			fmt.Fprintf(&b, "\t\trequest_body {\n\t\t\tmax_size %d\n\t\t}\n", s.BodyLimit)
		}
		// O destino vem do arquivo de rota, lido a cada requisição (e a cada
		// tentativa): na troca de versão ele aponta para o candidato sem
		// reload do Caddy, que derruba conexões (ver route). Uma conexão
		// recusada é tentada de novo por proxyTry.
		fmt.Fprintf(&b, "\t\treverse_proxy {file.%s/%s}:%s {\n\t\t\tlb_try_duration %ds\n\t\t\tlb_try_interval 250ms\n\t\t}\n\t}\n}\n", routesInCaddy, s.Service, port, int(proxyTry/time.Second))
	}
	// Host sem site (um domínio no meio de um rename ou de uma remoção): sem
	// isto o Caddy responde 200 vazio, e um webhook acharia que entregou.
	if strings.Contains(b.String(), "reverse_proxy") {
		b.WriteString("\n:443 {\n\trespond \"no app serves this host\" 503\n}\n")
	}
	return b.String()
}

// sites lê os blocos a partir dos serviços; nets são as redes privadas que
// o Caddy precisa alcançar.
func (c *Client) sites(services []service) (sites []site, nets []string, err error) {
	mtls, err := c.mtlsAll()
	if err != nil {
		return nil, nil, err
	}
	limits, err := docMap[int64](c, "body-limit")
	if err != nil {
		return nil, nil, err
	}
	access, err := docMap[AccessLogConfig](c, "access-log")
	if err != nil {
		return nil, nil, err
	}
	owners := domainOwners(services)
	for _, s := range services {
		r := s.ref()
		var domains []string
		for _, d := range s.domains() {
			if owners[d] == r.Service() {
				domains = append(domains, d)
			}
		}
		if !r.Valid() || len(domains) == 0 {
			continue
		}
		st := site{Service: r.Service(), Domains: domains, Port: s.Spec.Labels[LabelPort]}
		crt, key := c.certPaths(r)
		if fileExists(crt) && fileExists(key) {
			st.Cert, st.Key = "/certs/"+filepath.Base(crt), "/certs/"+filepath.Base(key)
		}
		if m, ok := mtls[mtlsKey(r)]; ok {
			st.MTLS = &m
		}
		st.BodyLimit = limits[mtlsKey(r)]
		if a, ok := access[accessKey(r)]; ok {
			st.AccessLog = &a
		}
		sites = append(sites, st)
		nets = append(nets, r.Network())
	}
	return sites, nets, nil
}

// domainOwners resolve o domínio repetido em mais de um serviço (label
// editado fora do dokk, rename em andamento): fica com o serviço mais antigo
// (CreatedAt; no empate, o nome) e os outros o ignoram. Um label duplicado
// não derruba o proxy de todo mundo ("ambiguous site definition").
func domainOwners(services []service) map[string]string {
	sorted := append([]service(nil), services...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if !sorted[i].CreatedAt.Equal(sorted[j].CreatedAt) {
			return sorted[i].CreatedAt.Before(sorted[j].CreatedAt)
		}
		return sorted[i].ref().Service() < sorted[j].ref().Service()
	})
	owners := map[string]string{}
	for _, s := range sorted {
		if !s.ref().Valid() {
			continue
		}
		for _, d := range s.domains() {
			if _, taken := owners[d]; !taken {
				owners[d] = s.ref().Service()
			}
		}
	}
	return owners
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// EnsureProxy sobe o container do Caddy (ou religa um parado) e sincroniza.
func (c *Client) EnsureProxy(ctx context.Context) error {
	for _, d := range []string{"etc", "certs", "data", "config"} {
		if err := os.MkdirAll(filepath.Join(c.caddyDir(), d), 0o700); err != nil {
			return err
		}
	}
	state, err := c.Runner.Run(ctx, "docker", "inspect", "-f", "{{.State.Running}}", CaddyContainer)
	if err != nil || strings.TrimSpace(state) != "true" {
		// O Caddy sobe lendo o arquivo do disco sem validate (e um arquivo
		// ruim o deixaria reiniciando para sempre): sobe só com o bloco
		// global, e o SyncProxy abaixo valida e carrega o de verdade.
		cf := filepath.Join(c.caddyDir(), "etc", "Caddyfile")
		if werr := writeFile(cf, []byte(GenerateCaddyfile(nil, c.Settings().AcmeEmail))); werr != nil {
			return werr
		}
		args := []string{"start", CaddyContainer}
		if err != nil {
			args = caddyRunArgs(c.caddyDir())
		}
		if _, err := c.Runner.Run(ctx, "docker", args...); err != nil {
			return err
		}
	}
	return c.SyncProxy(ctx)
}

func caddyRunArgs(dir string) []string {
	return []string{"run", "-d", "--name", CaddyContainer, "--restart", "unless-stopped",
		"--label", "dokk.proxy=caddy",
		"-p", "80:80", "-p", "443:443", "-p", "443:443/udp",
		"-v", filepath.Join(dir, "etc") + ":/etc/caddy",
		"-v", filepath.Join(dir, "certs") + ":/certs:ro",
		"-v", filepath.Join(dir, "data") + ":/data",
		"-v", filepath.Join(dir, "config") + ":/config",
		CaddyImage}
}

// ProxyRunning diz se o container do Caddy está de pé.
func (c *Client) ProxyRunning(ctx context.Context) bool {
	out, err := c.Runner.Run(ctx, "docker", "inspect", "-f", "{{.State.Running}}", CaddyContainer)
	return err == nil && strings.TrimSpace(out) == "true"
}

// SyncProxy regenera o Caddyfile a partir dos labels e recarrega o Caddy.
// Ordem: conecta as redes novas → grava Caddyfile.new → caddy validate →
// troca o arquivo → caddy reload → desconecta as redes que sobraram. Se o
// validate ou o reload recusarem, o Caddyfile anterior continua valendo, no
// disco e no Caddy (CaddyConfigError). Sem o container (antes do onboarding)
// só grava o arquivo, sem validar: o EnsureProxy nunca sobe o Caddy com ele.
func (c *Client) SyncProxy(ctx context.Context) error { return c.syncProxy(ctx, false) }

// syncProxy com force recarrega mesmo com o Caddyfile igual: um cert trocado
// no mesmo caminho não muda o texto, e sem --force o Caddy ignora o reload.
func (c *Client) syncProxy(ctx context.Context, force bool) error {
	unlock, err := c.lockProxy()
	if err != nil {
		return err
	}
	defer unlock()
	return c.syncProxyLocked(ctx, force)
}

// lockProxy: uma regeneração do Caddyfile (ou troca de cert) por vez, neste
// processo (proxyMu) e entre processos (flock em <data>/caddy/lock): o
// `dokk certs` roda ao lado do painel.
func (c *Client) lockProxy() (unlock func(), err error) {
	c.proxyMu.Lock()
	release, err := func() {}, os.MkdirAll(c.caddyDir(), 0o700)
	if err == nil {
		release, err = Flock(filepath.Join(c.caddyDir(), "lock"))
	}
	if err != nil {
		c.proxyMu.Unlock()
		return nil, err
	}
	return func() { release(); c.proxyMu.Unlock() }, nil
}

func (c *Client) syncProxyLocked(ctx context.Context, force bool) error {
	snap, err := c.services(ctx)
	if err != nil {
		return err
	}
	sites, want, err := c.sites(snap.services)
	if err != nil {
		return err
	}
	// O arquivo da CA antes do validate, que o lê.
	if err := c.writeMTLSFiles(sites); err != nil {
		return err
	}
	text := GenerateCaddyfile(sites, c.Settings().AcmeEmail)
	etc := filepath.Join(c.caddyDir(), "etc")
	cf := filepath.Join(etc, "Caddyfile")
	// As rotas antes do Caddyfile que as lê: sem o arquivo o destino fica vazio.
	// A de um serviço que saiu (removido, renomeado, sem domínio) é apagada.
	served := map[string]bool{}
	for _, s := range sites {
		served[s.Service] = true
		if err := c.writeRoute(s.Service, c.routeOf(s.Service)); err != nil {
			return err
		}
	}
	if entries, err := os.ReadDir(c.routesDir()); err == nil {
		for _, e := range entries {
			if _, routed := c.routes[e.Name()]; e.Type().IsRegular() && !served[e.Name()] && !routed && !strings.HasPrefix(e.Name(), ".") {
				os.Remove(filepath.Join(c.routesDir(), e.Name()))
			}
		}
	}

	current, err := c.caddyNetworks(ctx)
	if err != nil {
		// shortcut: sem o container não dá para validar; o arquivo é lido
		// quando o onboarding subir o Caddy (EnsureProxy sincroniza de novo).
		c.cleanAccessFiles(sites)
		return writeFile(cf, []byte(text))
	}
	for _, n := range want {
		if !current[n] {
			// "not found": o ambiente foi removido depois da leitura dos
			// serviços; a remoção dele sincroniza de novo.
			if _, err := c.Runner.Run(ctx, "docker", "network", "connect", n, CaddyContainer); err != nil && !strings.Contains(err.Error(), "already exists") && !strings.Contains(err.Error(), "not found") {
				return err
			}
		}
	}
	if err := writeFile(cf+".new", []byte(text)); err != nil {
		return err
	}
	if _, err := c.Runner.Run(ctx, "docker", "exec", CaddyContainer, "caddy", "validate", "--config", "/etc/caddy/Caddyfile.new", "--adapter", "caddyfile"); err != nil {
		os.Remove(cf + ".new")
		return &CaddyConfigError{Output: caddyError(err.Error())}
	}
	old, oldErr := os.ReadFile(cf)
	if err := os.Rename(cf+".new", cf); err != nil {
		return err
	}
	reload := []string{"exec", CaddyContainer, "caddy", "reload", "--address", caddyAdmin, "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile"}
	if force {
		reload = append(reload, "--force")
	}
	_, err = c.Runner.Run(ctx, "docker", reload...)
	if err != nil && strings.Contains(err.Error(), "dial unix") {
		// Container de uma versão antiga (admin em localhost:2019) não tem o
		// socket: reinicia uma vez e ele sobe lendo o arquivo já validado.
		_, err = c.Runner.Run(ctx, "docker", "restart", CaddyContainer)
	}
	if err != nil {
		if oldErr == nil {
			// O Caddy pode ter chegado a carregar a config recusada: além do
			// arquivo, a config anterior volta para o Caddy que está no ar.
			writeFile(cf, old)
			if !force {
				reload = append(reload, "--force")
			}
			c.Runner.Run(ctx, "docker", reload...)
		}
		return &CaddyConfigError{Output: caddyError(err.Error())}
	}
	keep := map[string]bool{}
	for _, n := range want {
		keep[n] = true
	}
	for n := range current {
		if strings.HasPrefix(n, "dokk-") && !keep[n] {
			c.Runner.Run(ctx, "docker", "network", "disconnect", n, CaddyContainer)
		}
	}
	// Só depois do reload: até ele, o Caddy ainda escrevia nos arquivos.
	c.cleanAccessFiles(sites)
	return nil
}

// caddyError fica com a causa no stderr do caddy: a última linha de erro
// (log JSON com level error, ou "Error: ..."). As linhas de info ("adapted
// config to JSON") saem depois do erro em algumas versões e não são a causa.
func caddyError(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	fallback := ""
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			continue
		}
		var j struct{ Level, Msg string }
		if json.Unmarshal([]byte(l), &j) == nil && j.Msg != "" {
			if j.Level == "error" || j.Level == "fatal" {
				return j.Msg
			}
			continue
		}
		if i := strings.Index(l, "Error: "); i >= 0 {
			return l[i+len("Error: "):]
		}
		if fallback == "" {
			fallback = l
		}
	}
	if fallback != "" {
		return fallback
	}
	return s
}

// caddyNetworks: redes em que o container do Caddy está.
func (c *Client) caddyNetworks(ctx context.Context) (map[string]bool, error) {
	out, err := c.Runner.Run(ctx, "docker", "inspect", "-f", "{{json .NetworkSettings.Networks}}", CaddyContainer)
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &m); err != nil {
		return nil, err
	}
	nets := map[string]bool{}
	for k := range m {
		nets[k] = true
	}
	return nets, nil
}

// Rotas: o arquivo <data>/caddy/etc/routes/<serviço> diz para onde o Caddy
// manda o tráfego do ambiente (o próprio serviço, ou o candidato durante a
// troca). O Caddy lê o arquivo a cada requisição: trocar a rota não precisa
// de reload, e um reload derruba ~1 conexão em andamento (o Linux reseta a
// fila do socket que o Caddy fecha).
const routesInCaddy = "/etc/caddy/routes"

// proxyTry: por quanto tempo o Caddy tenta de novo uma conexão recusada. Com
// o candidato roteado na troca, 5 s, 10 s e 30 s deram as mesmas 0 falhas
// (bateria do 3c); fica o menor, que é o que espera quem acessa uma app caída.
var proxyTry = 5 * time.Second

func (c *Client) routesDir() string { return filepath.Join(c.caddyDir(), "etc", "routes") }

// routeOf: o destino atual do serviço (o candidato, se roteado). Exige proxyMu.
func (c *Client) routeOf(svc string) string {
	if to, ok := c.routes[svc]; ok {
		return to
	}
	return svc
}

// writeRoute grava o destino (sem quebra de linha: o Caddy usa o conteúdo
// como está), só se mudou.
func (c *Client) writeRoute(svc, to string) error {
	path := filepath.Join(c.routesDir(), svc)
	if b, err := os.ReadFile(path); err == nil && string(b) == to {
		return nil
	}
	return writeFile(path, []byte(to))
}

// route aponta o tráfego do serviço do ambiente para host ("" = de volta
// para o próprio serviço), sem recarregar o Caddy.
func (c *Client) route(r Ref, host string) error {
	unlock, err := c.lockProxy()
	if err != nil {
		return err
	}
	defer unlock()
	svc := r.Service()
	if host == "" {
		delete(c.routes, svc)
	} else {
		if c.routes == nil {
			c.routes = map[string]string{}
		}
		c.routes[svc] = host
	}
	return c.writeRoute(svc, c.routeOf(svc))
}

// routedFiles: os arquivos de rota que apontam para outro lugar que o próprio
// serviço (um dokk que morreu com o candidato roteado), serviço → destino.
func (c *Client) routedFiles() map[string]string {
	out := map[string]string{}
	entries, _ := os.ReadDir(c.routesDir())
	for _, e := range entries {
		if svc := e.Name(); e.Type().IsRegular() && ValidAppName(svc) {
			if b, err := os.ReadFile(filepath.Join(c.routesDir(), svc)); err == nil && string(b) != svc {
				out[svc] = string(b)
			}
		}
	}
	return out
}
