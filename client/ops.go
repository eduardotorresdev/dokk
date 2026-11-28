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
