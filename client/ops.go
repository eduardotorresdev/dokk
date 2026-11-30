package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"dokk/swarm"
)

// ExecRequest é o corpo de POST /api/apps/{name}/exec. O comando roda
// dentro do container da app, nunca no host.
type ExecRequest struct {
	Cmd     []string `json:"cmd"`
	Mode    string   `json:"mode,omitempty"` // enter (padrão) | run
	Process string   `json:"process,omitempty"`
}

// ExecResult é a resposta do exec.
type ExecResult struct {
	Output   string `json:"output"`
	ExitCode int    `json:"exitCode"`
}

// Exec roda um comando no container da app.
func (c *Client) Exec(ctx context.Context, name string, r ExecRequest) (ExecResult, error) {
	if len(r.Cmd) == 0 {
		return ExecResult{}, fmt.Errorf("comando vazio")
	}
	if r.Mode == "" {
		r.Mode = "enter"
	}
	if r.Mode != "enter" && r.Mode != "run" {
		return ExecResult{}, fmt.Errorf("mode inválido %q (enter ou run)", r.Mode)
	}
	data, err := c.Do(ctx, http.MethodPost, appPath(name, "exec"), r)
	if err != nil {
		return ExecResult{}, err
	}
	var out ExecResult
	err = json.Unmarshal(data, &out)
	return out, err
}

// Logs devolve uma página do log persistido do ambiente (de todas as
// versões da app): as últimas `lines` linhas anteriores ao cursor before
// ("" = as mais novas), com a política de retenção e o espaço usado.
func (c *Client) Logs(ctx context.Context, name string, lines int, before string) (swarm.LogView, error) {
	if lines <= 0 {
		lines = 200
	}
	q := "?lines=" + strconv.Itoa(lines)
	if before != "" {
		q += "&before=" + url.QueryEscape(before)
	}
	var v swarm.LogView
	err := c.getJSON(ctx, appPath(name, "logs")+q, &v)
	return v, err
}

// FormatLogs: uma linha de log por linha, "<horário> [<imagem> <slot>.<task>] <texto>".
// A imagem e a task dizem qual versão da app escreveu a linha.
func FormatLogs(lines []swarm.LogLine) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l.Time + " [" + l.Image + " " + l.Slot + "." + l.Task[:min(len(l.Task), 8)] + "] " + l.Text + "\n")
	}
	return b.String()
}

// logPolicyPath: a política do ambiente; app vazia é o padrão global.
func logPolicyPath(app string) string {
	if app == "" {
		return "/api/logs/policy"
	}
	return appPath(app, "logs", "policy")
}

func (c *Client) logPolicy(ctx context.Context, method, app string, body any) (swarm.LogPolicyInfo, error) {
	var p swarm.LogPolicyInfo
	data, err := c.Do(ctx, method, logPolicyPath(app), body)
	if err != nil {
		return p, err
	}
	return p, json.Unmarshal(data, &p)
}

// LogPolicy devolve a política de retenção dos logs em vigor no ambiente
// (app vazia: o padrão global).
func (c *Client) LogPolicy(ctx context.Context, app string) (swarm.LogPolicyInfo, error) {
	return c.logPolicy(ctx, http.MethodGet, app, nil)
}

// SetLogPolicy grava a idade ("14d") e/ou o tamanho ("200MB") máximos; o
// que vier vazio fica como estava.
func (c *Client) SetLogPolicy(ctx context.Context, app, maxAge, maxSize string) (swarm.LogPolicyInfo, error) {
	return c.logPolicy(ctx, http.MethodPut, app, map[string]string{"maxAge": maxAge, "maxSize": maxSize})
}

// ResetLogPolicy tira a política própria do ambiente (app vazia: volta o
// padrão global ao de fábrica).
func (c *Client) ResetLogPolicy(ctx context.Context, app string) (swarm.LogPolicyInfo, error) {
	return c.logPolicy(ctx, http.MethodDelete, app, nil)
}

// AppAction dispara start, stop ou restart e acompanha até terminar
// (start/restart: até healthy).
func (c *Client) AppAction(ctx context.Context, name, action string, every time.Duration, progress func(string)) error {
	switch action {
	case "start", "stop", "restart":
	default:
		return fmt.Errorf("ação inválida %q", action)
	}
	if _, err := c.Do(ctx, http.MethodPost, appPath(name, action), nil); err != nil {
		return err
	}
	return c.WaitAction(ctx, name, every, action != "stop", progress)
}

// TrustedProxies devolve os IPs/CIDRs dos proxies reversos em que o painel
// confia (X-Forwarded-*); vazio = nenhum.
func (c *Client) TrustedProxies(ctx context.Context) ([]string, error) {
	var out struct{ Trusted []string }
	err := c.getJSON(ctx, "/api/proxy", &out)
	return out.Trusted, err
}

// SetTrustedProxies troca a lista inteira (vazia = nenhum proxy) e devolve
// a forma canônica gravada.
func (c *Client) SetTrustedProxies(ctx context.Context, list []string) ([]string, error) {
	if list == nil {
		list = []string{}
	}
	var out struct{ Trusted []string }
	data, err := c.Do(ctx, http.MethodPut, "/api/proxy", map[string][]string{"trusted": list})
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(data, &out)
	return out.Trusted, err
}

// TokenScope é o escopo de um token: níveis (read, operate, admin) e apps
// (vazio = todas).
type TokenScope struct {
	Levels []string `json:"levels"`
	Apps   []string `json:"apps,omitempty"`
}

// APIToken é um token manual (o valor em claro só vem na criação).
type APIToken struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	CreatedAt  time.Time   `json:"createdAt"`
	LastUsedAt *time.Time  `json:"lastUsedAt,omitempty"`
	ExpiresAt  time.Time   `json:"expiresAt"`
	Scope      *TokenScope `json:"scope"` // nil = token antigo, sem escopo
	Legacy     bool        `json:"legacy,omitempty"`
	Token      string      `json:"token,omitempty"`
}

// Tokens lista os tokens do usuário.
func (c *Client) Tokens(ctx context.Context) ([]APIToken, error) {
	var out []APIToken
	err := c.getJSON(ctx, "/api/tokens", &out)
	return out, err
}

// CreateToken cria um token com escopo e validade (7, 30 ou 90 dias).
func (c *Client) CreateToken(ctx context.Context, name string, scope TokenScope, days int) (APIToken, error) {
	var out APIToken
	data, err := c.Do(ctx, http.MethodPost, "/api/tokens", map[string]any{"name": name, "scope": scope, "days": days})
	if err == nil {
		err = json.Unmarshal(data, &out)
	}
	return out, err
}

// RevokeToken apaga um token do usuário.
func (c *Client) RevokeToken(ctx context.Context, id string) error {
	_, err := c.Do(ctx, http.MethodDelete, "/api/tokens/"+url.PathEscape(id), nil)
	return err
}

// RateLimit é o limite de requisições por minuto por token.
func (c *Client) RateLimit(ctx context.Context) (int, error) {
	var out struct{ PerMinute int }
	err := c.getJSON(ctx, "/api/rate-limit", &out)
	return out.PerMinute, err
}

// SetRateLimit troca o limite (só admin).
func (c *Client) SetRateLimit(ctx context.Context, perMinute int) (int, error) {
	var out struct{ PerMinute int }
	data, err := c.Do(ctx, http.MethodPut, "/api/rate-limit", map[string]int{"perMinute": perMinute})
	if err == nil {
		err = json.Unmarshal(data, &out)
	}
	return out.PerMinute, err
}
