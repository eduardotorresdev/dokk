package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"dokk/swarm"
)

// Comando dentro do container da app (docker exec numa task, ou um
// container descartável da mesma imagem), sem TTY. Não é shell no host.

const (
	execTimeout   = 5 * time.Minute
	execGrace     = 8 * time.Second // < os 10s que o desligamento dá às requisições
	maxExecArgs   = 256
	maxExecBody   = 64 << 10
	maxLogLines   = 10000
	defaultLogTop = 200
)

var processRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}(\.[0-9]{1,4})?$`)

// execFunc tem a assinatura de swarm.Client.Exec.
type execFunc func(ctx context.Context, mode string, app swarm.Ref, process string, cmd []string) (swarm.ExecResult, error)

// parseCmd aceita lista de argumentos ou string (que vira sh -c).
func parseCmd(raw json.RawMessage) ([]string, bool) {
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		if len(list) == 0 || len(list) > maxExecArgs || strings.TrimSpace(list[0]) == "" {
			return nil, false
		}
		return list, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil && strings.TrimSpace(s) != "" {
		return []string{"/bin/sh", "-c", s}, true
	}
	return nil, false
}

// who identifica quem fez a requisição, para o log ("token t:<id>", "token
// s:<id>" de uma sessão do OAuth, ou "sessão" do navegador).
func (a *auth) who(r *http.Request) string {
	if u := userOf(r); u != nil && u.cred != nil {
		return "token " + u.cred.id
	}
	if _, has := bearer(r); has {
		return "token ?"
	}
	return "sessão"
}

// stopping acaba quando o painel começa a desligar: o exec em curso tem
// execGrace para terminar e depois é interrompido com um aviso.
func execRoutes(stopping context.Context, mux *http.ServeMux, a *auth, lookup appLookup, run execFunc) {
	mux.HandleFunc("POST /api/apps/{name}/exec", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		name := app.Ref().Service()
		var body struct {
			Cmd     json.RawMessage `json:"cmd"`
			Mode    string          `json:"mode"`
			Process string          `json:"process"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, maxExecBody)).Decode(&body); err != nil {
			writeError(w, r, http.StatusBadRequest, "err.invalidBody")
			return
		}
		cmd, ok := parseCmd(body.Cmd)
		if !ok {
			writeError(w, r, http.StatusBadRequest, "err.invalidCmd")
			return
		}
		if body.Mode == "" {
			body.Mode = "enter"
		}
		if body.Mode != "enter" && body.Mode != "run" {
			writeError(w, r, http.StatusBadRequest, "err.invalidExecMode")
			return
		}
		if body.Process == "" {
			body.Process = "web"
		}
		if !processRe.MatchString(body.Process) {
			writeError(w, r, http.StatusBadRequest, "err.invalidProcess")
			return
		}
		// Cancelado se o cliente desconectar (contexto da requisição) ou se
		// quem pediu perder o acesso no meio do caminho.
		watched, stop := a.watchAccess(r)
		defer stop()
		ctx, cancel := context.WithTimeout(watched, execTimeout)
		defer cancel()
		defer context.AfterFunc(stopping, func() { time.AfterFunc(execGrace, cancel) })()
		start := time.Now()
		log.Printf("exec: %s em %s (%s %s): %q", a.who(r), name, body.Mode, body.Process, cmd)
		res, err := run(ctx, body.Mode, app.Ref(), body.Process, cmd)
		if err != nil {
			log.Printf("exec: %s em %s falhou após %v: %v", a.who(r), name, time.Since(start).Round(time.Millisecond), err)
			if stopping.Err() != nil {
				writeError(w, r, http.StatusServiceUnavailable, "err.shuttingDown")
				return
			}
			if context.Cause(ctx) == errAccessRevoked {
				writeError(w, r, http.StatusForbidden, "err.forbidden")
				return
			}
			if ctx.Err() == context.DeadlineExceeded {
				writeError(w, r, http.StatusGatewayTimeout, "err.execTimeout")
				return
			}
			writeErr(w, r, err)
			return
		}
		log.Printf("exec: %s em %s terminou com %d em %v", a.who(r), name, res.ExitCode, time.Since(start).Round(time.Millisecond))
		writeJSON(w, http.StatusOK, map[string]any{"output": res.Output, "exitCode": res.ExitCode, "truncated": res.Truncated})
	})
}

// logsSnapshot: GET /api/apps/{name}/logs?lines=N&before=<cursor> sem
// streaming, em JSON: as N linhas persistidas anteriores ao cursor (sem
// cursor, as últimas) e o cursor das anteriores. Sem ?lines nem ?before o
// handler continua em SSE (o que a UI usa).
func logsSnapshot(w http.ResponseWriter, r *http.Request, logs func(swarm.Ref, string, int) (swarm.LogView, error), app swarm.Ref) {
	n := defaultLogTop
	if v := r.URL.Query().Get("lines"); v != "" {
		x, err := strconv.Atoi(v)
		if err != nil || x < 1 {
			writeError(w, r, http.StatusBadRequest, "err.invalidLines")
			return
		}
		n = min(x, maxLogLines)
	}
	view, err := logs(app, r.URL.Query().Get("before"), n)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, view)
}
