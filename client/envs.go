package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"dokk/swarm"
)

// Ambientes, redes, domínios, porta e volumes: as rotas do painel que não
// são do fluxo de release.

// WithEnv devolve uma cópia do cliente que fala com o ambiente env
// ("" = prod).
func (c *Client) WithEnv(env string) *Client {
	cp := *c
	cp.Env = env
	return &cp
}

// Versions é o histórico de deploys do ambiente; o ID de cada um é o que o
// RollbackVersion recebe.
func (c *Client) Versions(ctx context.Context, app string) ([]swarm.Version, error) {
	var l []swarm.Version
	err := c.getJSON(ctx, appPath(app, "versions"), &l)
	return l, err
}

// Envs lista os ambientes da app (mesmo quando ela não tem prod).
func (c *Client) Envs(ctx context.Context, app string) ([]string, error) {
	var s struct {
		App struct {
			Envs []struct {
				Name string `json:"name"`
			} `json:"envs"`
		} `json:"app"`
	}
	err := c.WithEnv("").getJSON(ctx, appPath(app), &s)
	if envs := AvailableEnvs(err); len(envs) > 0 {
		return envs, nil
	}
	out := []string{}
	for _, e := range s.App.Envs {
		out = append(out, e.Name)
	}
	return out, err
}

// CreateEnv cria o ambiente env na app (sem deploy, sem domínio).
func (c *Client) CreateEnv(ctx context.Context, app, env string) error {
	_, err := c.WithEnv("").Do(ctx, http.MethodPost, appPath(app, "envs"), map[string]string{"name": env})
	return err
}

// NewApp é o corpo do POST /api/apps ("env" são as variáveis).
type NewApp struct {
	Name      string            `json:"name"`
	Image     string            `json:"image,omitempty"`
	Port      int               `json:"port,omitempty"`
	Variables map[string]string `json:"env,omitempty"`
}

// CreateApp cria a app no ambiente env (vazio = prod), sem domínio; com
// imagem o painel já dispara o primeiro deploy em segundo plano.
func (c *Client) CreateApp(ctx context.Context, env string, a NewApp) error {
	path := "/api/apps"
	if env != "" {
		path += "?env=" + url.QueryEscape(env)
	}
	_, err := c.Do(ctx, http.MethodPost, path, a)
	return err
}

// RemoveEnv dispara a remoção do ambiente (ação em segundo plano no
// servidor). Quem chama já confirmou com o usuário.
func (c *Client) RemoveEnv(ctx context.Context, app, env string) error {
	_, err := c.WithEnv("").Do(ctx, http.MethodDelete, appPath(app, "envs", env), map[string]string{"confirm": app + "-" + env})
	return err
}

// SetDomains troca a lista de domínios do ambiente (vazia = sem domínio).
func (c *Client) SetDomains(ctx context.Context, app string, domains []string) error {
	if domains == nil {
		domains = []string{}
	}
	_, err := c.Do(ctx, http.MethodPut, appPath(app, "domains"), map[string]any{"domains": domains})
	return err
}

// SetPortTimeout define o prazo que a porta tem para abrir num deploy
// ("90s", "2m"; de 5s a 300s).
func (c *Client) SetPortTimeout(ctx context.Context, app, timeout string) error {
	_, err := c.Do(ctx, http.MethodPut, appPath(app, "port-timeout"), map[string]string{"timeout": timeout})
	return err
}

// SetPort define a porta do container que o Caddy alcança.
func (c *Client) SetPort(ctx context.Context, app string, port int) error {
	_, err := c.Do(ctx, http.MethodPut, appPath(app, "port"), map[string]int{"port": port})
	return err
}

// SetMounts troca os volumes do ambiente e espera a ação terminar (o
// container é recriado).
func (c *Client) SetMounts(ctx context.Context, app string, mounts []swarm.Mount) error {
	if mounts == nil {
		mounts = []swarm.Mount{}
	}
	if _, err := c.Do(ctx, http.MethodPut, appPath(app, "mounts"), map[string]any{"mounts": mounts}); err != nil {
		return err
	}
	return c.WaitAction(ctx, app, 0, false, nil)
}

// SetCert instala o certificado próprio do ambiente. O par PEM vai só no
// corpo; a resposta (como a de ShowCert e RemoveCert) é o resumo, sem chave.
func (c *Client) SetCert(ctx context.Context, app string, cert, key []byte) (swarm.SSL, error) {
	return c.cert(ctx, http.MethodPut, app, map[string]string{"cert": string(cert), "key": string(key)})
}

// RemoveCert volta o ambiente para o certificado automático.
func (c *Client) RemoveCert(ctx context.Context, app string) (swarm.SSL, error) {
	return c.cert(ctx, http.MethodDelete, app, nil)
}

// ShowCert devolve tipo, domínios, emissor e validade do certificado.
func (c *Client) ShowCert(ctx context.Context, app string) (swarm.SSL, error) {
	return c.cert(ctx, http.MethodGet, app, nil)
}

func (c *Client) cert(ctx context.Context, method, app string, body any) (swarm.SSL, error) {
	var ssl swarm.SSL
	data, err := c.Do(ctx, method, appPath(app, "cert"), body)
	if err != nil {
		return ssl, err
	}
	return ssl, json.Unmarshal(data, &ssl)
}

// Networks lista as redes do usuário e quem está em cada uma.
func (c *Client) Networks(ctx context.Context) ([]swarm.Network, error) {
	var l []swarm.Network
	err := c.getJSON(ctx, "/api/networks", &l)
	return l, err
}

// CreateNetwork cria uma rede.
func (c *Client) CreateNetwork(ctx context.Context, name string) error {
	_, err := c.Do(ctx, http.MethodPost, "/api/networks", map[string]string{"name": name})
	return err
}

// RemoveNetwork remove uma rede sem apps (em uso: 409).
func (c *Client) RemoveNetwork(ctx context.Context, name string) error {
	_, err := c.Do(ctx, http.MethodDelete, "/api/networks/"+url.PathEscape(name), nil)
	return err
}

// NetworkAttach liga (ou, com connect false, desliga) o ambiente c.Env da
// app à rede.
func (c *Client) NetworkAttach(ctx context.Context, network, app string, connect bool) error {
	if network == "" || app == "" {
		return errors.New("rede e app obrigatórias")
	}
	action := "disconnect"
	if connect {
		action = "connect"
	}
	body := map[string]string{"app": app}
	if c.Env != "" {
		body["env"] = c.Env
	}
	_, err := c.Do(ctx, http.MethodPost, "/api/networks/"+url.PathEscape(network)+"/"+action, body)
	return err
}

// SetMTLS liga o mTLS por caminho do ambiente (CA de cliente em PEM, caminhos
// que exigem certificado e filtro opcional de CN ou de subject). A CA vai só
// no corpo da requisição.
func (c *Client) SetMTLS(ctx context.Context, app, ca string, paths []string, cn, subject string) (swarm.MTLSInfo, error) {
	if paths == nil {
		paths = []string{}
	}
	return c.mtls(ctx, http.MethodPut, app, map[string]any{"ca": ca, "paths": paths, "cn": cn, "subject": subject})
}

// RemoveMTLS desliga o mTLS do ambiente.
func (c *Client) RemoveMTLS(ctx context.Context, app string) (swarm.MTLSInfo, error) {
	return c.mtls(ctx, http.MethodDelete, app, nil)
}

// ShowMTLS devolve a config de mTLS do ambiente (sem a CA em PEM).
func (c *Client) ShowMTLS(ctx context.Context, app string) (swarm.MTLSInfo, error) {
	return c.mtls(ctx, http.MethodGet, app, nil)
}

func (c *Client) mtls(ctx context.Context, method, app string, body any) (swarm.MTLSInfo, error) {
	var info swarm.MTLSInfo
	data, err := c.Do(ctx, method, appPath(app, "mtls"), body)
	if err != nil {
		return info, err
	}
	return info, json.Unmarshal(data, &info)
}

// SetBodyLimit define o limite de corpo das requisições do ambiente (ex. "50MB").
func (c *Client) SetBodyLimit(ctx context.Context, app, size string) (swarm.BodyLimitInfo, error) {
	return c.bodyLimit(ctx, http.MethodPut, app, map[string]string{"size": size})
}

// RemoveBodyLimit volta ao padrão do Caddy (sem limite).
func (c *Client) RemoveBodyLimit(ctx context.Context, app string) (swarm.BodyLimitInfo, error) {
	return c.bodyLimit(ctx, http.MethodDelete, app, nil)
}

// ShowBodyLimit devolve o limite do ambiente.
func (c *Client) ShowBodyLimit(ctx context.Context, app string) (swarm.BodyLimitInfo, error) {
	return c.bodyLimit(ctx, http.MethodGet, app, nil)
}

func (c *Client) bodyLimit(ctx context.Context, method, app string, body any) (swarm.BodyLimitInfo, error) {
	var info swarm.BodyLimitInfo
	data, err := c.Do(ctx, method, appPath(app, "body-limit"), body)
	if err != nil {
		return info, err
	}
	return info, json.Unmarshal(data, &info)
}

// SetAccessLog liga o log de acesso do ambiente (paths vazio = a app inteira).
func (c *Client) SetAccessLog(ctx context.Context, app string, paths []string) (swarm.AccessLogInfo, error) {
	if paths == nil {
		paths = []string{}
	}
	return c.accessLog(ctx, http.MethodPut, app, map[string]any{"paths": paths})
}

// RemoveAccessLog desliga o log de acesso.
func (c *Client) RemoveAccessLog(ctx context.Context, app string) (swarm.AccessLogInfo, error) {
	return c.accessLog(ctx, http.MethodDelete, app, nil)
}

// ShowAccessLog devolve se o log está ligado e em quais caminhos.
func (c *Client) ShowAccessLog(ctx context.Context, app string) (swarm.AccessLogInfo, error) {
	return c.accessLog(ctx, http.MethodGet, app, nil)
}

func (c *Client) accessLog(ctx context.Context, method, app string, body any) (swarm.AccessLogInfo, error) {
	var info swarm.AccessLogInfo
	data, err := c.Do(ctx, method, appPath(app, "access-log"), body)
	if err != nil {
		return info, err
	}
	return info, json.Unmarshal(data, &info)
}

// AccessLogs lê as últimas linhas do log de acesso (paths: prefixos, vazio = todas).
func (c *Client) AccessLogs(ctx context.Context, app string, paths []string, lines int, before string) (swarm.AccessView, error) {
	q := url.Values{}
	if lines > 0 {
		q.Set("lines", strconv.Itoa(lines))
	}
	for _, p := range paths {
		q.Add("path", p)
	}
	if before != "" {
		q.Set("before", before)
	}
	var v swarm.AccessView
	err := c.getJSON(ctx, appPath(app, "access-log", "lines")+"?"+q.Encode(), &v)
	return v, err
}

// FormatAccess: uma linha por requisição.
func FormatAccess(lines []swarm.AccessLine) string {
	var b strings.Builder
	for _, l := range lines {
		fmt.Fprintf(&b, "%s %s %s %s %d %dms %dB", l.Time, l.IP, l.Method, l.Path, l.Status, l.Ms, l.Bytes)
		if l.Verify != "" {
			b.WriteString(" verify=" + l.Verify)
		}
		if l.Subject != "" {
			b.WriteString(" subject=" + l.Subject)
		}
		b.WriteString("\n")
	}
	return b.String()
}
