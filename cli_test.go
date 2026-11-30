package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"dokk/client"
	"dokk/swarm"
)

var update = flag.Bool("update", false, "regrava os golden files de testdata/cli")

func init() { time.Local = time.UTC } // goldens independentes do fuso da máquina

var fixedNow = func() time.Time { return time.Date(2026, 10, 31, 14, 5, 9, 0, time.UTC) }

// fakePanel é um painel dokk falso com duas apps, releases e install.
type fakePanel struct {
	mu        sync.Mutex
	installed string
	polls     int
	execCmd   []string
}

func (f *fakePanel) server(t *testing.T) *httptest.Server {
	mux := http.NewServeMux()
	last := time.Date(2026, 10, 31, 13, 0, 0, 0, time.UTC).Format(time.RFC3339)
	webApp := func() map[string]any {
		img := "ghcr.io/acme/web:v1.0.0"
		if f.installed != "" {
			img = f.installed
		}
		return map[string]any{
			"name": "web", "deployed": true, "deploy-source": "docker-image", "git-sha": img,
			"domains": []string{"web.acme.dev"}, "ssl": true,
			"processes": map[string]any{"web": map[string]int{"running": 2, "total": 2}, "worker": map[string]int{"running": 0, "total": 1}},
			"checks":    map[string]any{"status": "healthy", "last-check-at": last},
		}
	}
	mux.HandleFunc("GET /api/session", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"email":"edu@acme.dev","lang":"pt-BR"}`)
	})
	mux.HandleFunc("GET /api/apps", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]any{
			webApp(),
			map[string]any{"name": "api-com-um-nome-bem-comprido", "deploy-source": "docker-image", "git-sha": "registry.example.com/acme/api-service-with-long-name:v2.3.4", "domains": []string{"api.acme.dev"}, "checks": map[string]any{"status": "degraded"}},
			map[string]any{"name": "日本語", "deploy-source": "git", "git-sha": "abc", "checks": map[string]any{"status": "suspended"}},
			map[string]any{"name": "jobs", "deploy-source": "docker-image", "git-sha": "acme/jobs:v1", "action": "restart", "checks": map[string]any{"status": "restarting"}},
		})
	})
	mux.HandleFunc("GET /api/apps/web", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var action any
		app := webApp()
		if f.installed != "" {
			f.polls++
			action = map[string]any{"name": "install", "running": f.polls < 2}
			if f.polls < 2 {
				app["checks"] = map[string]any{"status": "restarting"}
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"app": app, "action": action})
	})
	mux.HandleFunc("GET /api/apps/web/github", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"repo":"acme/web","installed":true,"tagFormat":"v{version}"}`)
	})
	mux.HandleFunc("GET /api/apps/web/github/releases", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `[{"tag":"v1.0.0","sha":"0123456789abcdef","url":"https://github.com/acme/web/releases/tag/v1.0.0","createdAt":"2026-10-30T12:00:00Z"},{"tag":"v0.9.0","sha":"fedcba9876543210","url":"https://github.com/acme/web/releases/tag/v0.9.0","createdAt":"2026-10-01T12:00:00Z","prerelease":true}]`)
	})
	mux.HandleFunc("POST /api/apps/web/github/releases", func(w http.ResponseWriter, r *http.Request) {
		var nr client.NewRelease
		json.NewDecoder(r.Body).Decode(&nr)
		json.NewEncoder(w).Encode(client.CreatedRelease{Tag: nr.Tag, URL: "https://github.com/acme/web/releases/tag/" + nr.Tag})
	})
	mux.HandleFunc("GET /api/apps/web/releases", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"image": "ghcr.io/acme/web", "current": webApp()["git-sha"],
			"releases": []map[string]string{{"tag": "v1.0.0"}, {"tag": "v0.9.0"}}})
	})
	mux.HandleFunc("POST /api/apps/web/install", func(w http.ResponseWriter, r *http.Request) {
		var b struct{ Image string }
		json.NewDecoder(r.Body).Decode(&b)
		f.mu.Lock()
		f.installed = b.Image
		f.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, `{}`)
	})
	mux.HandleFunc("POST /api/apps/web/exec", func(w http.ResponseWriter, r *http.Request) {
		var b client.ExecRequest
		json.NewDecoder(r.Body).Decode(&b)
		f.mu.Lock()
		f.execCmd = b.Cmd
		f.mu.Unlock()
		io.WriteString(w, "{\"output\":\"\\u001b[32mok\\u001b[0m\\n\",\"exitCode\":3}")
	})
	mux.HandleFunc("GET /api/apps/web/logs", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"lines":[{"time":"2026-11-28T10:00:00.000000000Z","task":"abcdefghijkl","slot":"1","image":"nginx:1","text":"\u001b[36mweb.1\u001b[0m started"},{"time":"2026-11-28T10:00:01.000000000Z","task":"abcdefghijkl","slot":"1","image":"nginx:1","text":"web.1 listening :5000"}],"before":""}`)
	})
	mux.HandleFunc("GET /api/apps/nope", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":"app não encontrada"}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

type cliRun struct {
	stdout, stderr string
	code           int
}

func runCmd(t *testing.T, srv *httptest.Server, color bool, args ...string) cliRun {
	t.Helper()
	tm := term{now: fixedNow}
	if color {
		tm = term{prof: profTrue, width: 80, now: fixedNow}
	}
	var out, errb bytes.Buffer
	c := &cli{
		stdout: &out, stderr: &errb, stdin: strings.NewReader(""), out: tm, err: tm,
		open: func(string) error { return nil }, runner: mcpFakeRunner{}, poll: time.Millisecond,
		newClient: func() (*client.Client, error) {
			if srv == nil {
				return nil, client.ErrNotLoggedIn
			}
			return &client.Client{URL: srv.URL, Token: "t"}, nil
		},
	}
	code := c.main(context.Background(), args)
	norm := func(s string) string {
		if srv != nil {
			s = strings.ReplaceAll(s, srv.URL, "http://dokk.test")
		}
		return s
	}
	return cliRun{norm(out.String()), norm(errb.String()), code}
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "cli", name+".golden")
	if *update {
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (rode go test -run TestCLIGolden -update)", err)
	}
	if string(want) != got {
		t.Errorf("%s difere do golden.\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

func TestCLIGolden(t *testing.T) {
	cases := []struct {
		name string
		args []string
		code int
	}{
		{"apps", []string{"apps"}, 0},
		{"status", []string{"status", "web"}, 0},
		{"releases", []string{"releases", "web"}, 0},
		{"install", []string{"install", "web", "v1.1.0"}, 0},
		{"release", []string{"release", "--app", "web", "--bump", "minor", "--install"}, 0},
		{"whoami", []string{"whoami"}, 0},
		{"not-found", []string{"status", "nope"}, 1},
		{"usage", []string{"install", "web"}, 2},
	}
	for _, tc := range cases {
		for _, color := range []bool{false, true} {
			mode := "plain"
			if color {
				mode = "color"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				srv := (&fakePanel{}).server(t)
				r := runCmd(t, srv, color, tc.args...)
				if r.code != tc.code {
					t.Errorf("exit %d, want %d\nstderr: %s", r.code, tc.code, r.stderr)
				}
				if !color && strings.Contains(r.stdout+r.stderr, "\x1b") {
					t.Error("modo plain com ANSI")
				}
				golden(t, tc.name+"."+mode, "# stdout\n"+r.stdout+"# stderr\n"+r.stderr)
			})
		}
	}
	t.Run("not-logged-in", func(t *testing.T) {
		r := runCmd(t, nil, false, "apps")
		if r.code != 1 {
			t.Errorf("exit %d", r.code)
		}
		golden(t, "not-logged-in.plain", r.stderr)
	})
}

func TestCLIJSON(t *testing.T) {
	srv := (&fakePanel{}).server(t)
	for _, args := range [][]string{{"apps", "--json"}, {"status", "web", "--json"}, {"releases", "--json", "web"}, {"whoami", "--json"}, {"logs", "web", "--json"}, {"install", "web", "v2", "--json"}} {
		r := runCmd(t, srv, true, args...)
		if r.code != 0 || !json.Valid([]byte(r.stdout)) || strings.Contains(r.stdout, "\x1b") {
			t.Errorf("%v: code %d, stdout %q", args, r.code, r.stdout)
		}
	}
}

func TestCLIExecPropagatesExitCode(t *testing.T) {
	f := &fakePanel{}
	srv := f.server(t)
	r := runCmd(t, srv, false, "exec", "web", "--run", "--", "ls", "-la")
	if r.code != 3 {
		t.Errorf("exit %d", r.code)
	}
	if strings.Join(f.execCmd, " ") != "ls -la" {
		t.Errorf("cmd = %v", f.execCmd)
	}
	// sem "--": flags do comando remoto não são da CLI
	r = runCmd(t, srv, false, "exec", "web", "grep", "-v", "x")
	if r.code != 3 || strings.Join(f.execCmd, " ") != "grep -v x" {
		t.Errorf("exit %d cmd %v (%s)", r.code, f.execCmd, r.stderr)
	}
}

func TestCLILogsAndHelp(t *testing.T) {
	srv := (&fakePanel{}).server(t)
	r := runCmd(t, srv, false, "logs", "web", "-n", "5")
	if r.code != 0 || !strings.Contains(r.stdout, "web.1 listening") {
		t.Errorf("logs: %+v", r)
	}
	r = runCmd(t, srv, false, "help")
	for _, c := range []string{"apps", "status", "logs", "start", "stop", "restart", "exec", "releases", "install", "release", "build-log", "login", "logout", "whoami", "mcp"} {
		if !strings.Contains(r.stdout, " "+c+" ") {
			t.Errorf("help sem %s", c)
		}
	}
}

// Um subcomando desconhecido não pode cair no servidor do painel: foi assim
// que um "dokk version" no host subiu um segundo painel na porta do serviço.
func TestCLIVersionAndUnknown(t *testing.T) {
	srv := (&fakePanel{}).server(t)
	if r := runCmd(t, srv, false, "version"); r.code != 0 || !strings.HasPrefix(r.stdout, "dokk ") {
		t.Errorf("version: %+v", r)
	}
	if r := runCmd(t, srv, false, "versão"); r.code != 2 || !strings.Contains(r.stderr, "não é um comando") {
		t.Errorf("desconhecido: %+v", r)
	}
}

func TestParseInterleaved(t *testing.T) {
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	n := fs.Int("n", 0, "")
	pos, rest, err := parse(fs, []string{"web", "-n", "5"}, 1)
	if err != nil || *n != 5 || len(pos) != 1 || pos[0] != "web" || len(rest) != 0 {
		t.Fatalf("pos %v rest %v n %d err %v", pos, rest, *n, err)
	}
}

func TestStripAndWidth(t *testing.T) {
	if got := client.StripANSI("\x1b[38;2;1;2;3mazul\x1b[0m \x1b]8;;http://x\x07link\x1b]8;;\x07\n\x1b[2K 50%\r100%"); got != "azul link\n100%" {
		t.Errorf("strip = %q", got)
	}
	if w := width("\x1b[1m日本語\x1b[0m ok"); w != 9 {
		t.Errorf("width = %d", w)
	}
	if got := truncate("日本語テキスト", 7); got != "日本語…" || width(got) != 7 {
		t.Errorf("truncate = %q (%d)", got, width(got))
	}
	if to256(0x4d, 0x84, 0xff) != 111 {
		t.Errorf("to256 = %d", to256(0x4d, 0x84, 0xff))
	}
}

func TestTableFitsWidth(t *testing.T) {
	var b bytes.Buffer
	tm := term{prof: profTrue, width: 40}
	tm.table(&b, []string{"a", "b"}, [][]cell{{plain("x"), {text: strings.Repeat("y", 100), style: tm.accent}}})
	for _, l := range strings.Split(strings.TrimRight(b.String(), "\n"), "\n") {
		if width(l) > 40 {
			t.Errorf("linha com %d colunas: %q", width(l), l)
		}
	}
	if !strings.Contains(b.String(), "…") {
		t.Error("sem reticências")
	}
}

func TestDetectTermFallbacks(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	tm := detectTerm(&bytes.Buffer{}, env(map[string]string{"COLORTERM": "truecolor"}))
	if tm.prof != profNone || tm.spinner {
		t.Error("não-TTY com cor")
	}
	if tm.color(cAccent, false) != "" {
		t.Error("cor sem perfil")
	}
	if got := (term{prof: prof256}).color(cAccent, false); got != "\x1b[38;5;111m" {
		t.Errorf("256 = %q", got)
	}
	if got := (term{prof: profTrue}).color(cAccent, false); got != "\x1b[38;2;77;132;255m" {
		t.Errorf("true = %q", got)
	}
}

// fakeDokkOAuth: metadata + token, e uma API que exige o token emitido.
func fakeDokkOAuth(t *testing.T) *httptest.Server {
	mux := http.NewServeMux()
	var srv *httptest.Server
	challenge := ""
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"authorization_endpoint": srv.URL + "/oauth/authorize", "token_endpoint": srv.URL + "/oauth/token"})
	})
	mux.HandleFunc("GET /oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		challenge = r.URL.Query().Get("code_challenge")
		http.Redirect(w, r, r.URL.Query().Get("redirect_uri")+"?code=k&state="+url.QueryEscape(r.URL.Query().Get("state")), http.StatusFound)
	})
	mux.HandleFunc("POST /oauth/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if client.PKCEChallenge(r.Form.Get("code_verifier")) != challenge || r.Form.Get("code") != "k" {
			w.WriteHeader(400)
			return
		}
		io.WriteString(w, `{"access_token":"dokk_new","token_type":"Bearer"}`)
	})
	mux.HandleFunc("GET /api/session", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"email":"edu@acme.dev"}`)
	})
	mux.HandleFunc("GET /api/apps", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer dokk_new" {
			w.WriteHeader(401)
			io.WriteString(w, `{"error":"unauthorized"}`)
			return
		}
		io.WriteString(w, `[{"name":"web","deploy-source":"docker-image","git-sha":"acme/web:v1","domains":["web.acme.dev"],"checks":{"status":"healthy"}}]`)
	})
	mux.HandleFunc("POST /api/apps/web/exec", func(w http.ResponseWriter, r *http.Request) {
		var body client.ExecRequest
		json.NewDecoder(r.Body).Decode(&body)
		json.NewEncoder(w).Encode(client.ExecResult{Output: strings.Join(body.Cmd, "|"), ExitCode: 0})
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// fakeBrowser segue o authorize como um navegador (com redirect).
func fakeBrowser(u string) error {
	go func() {
		if resp, err := http.Get(u); err == nil {
			resp.Body.Close()
		}
	}()
	return nil
}

func TestLoginCmdSavesCredential(t *testing.T) {
	srv := fakeDokkOAuth(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("DOKK_URL", "")
	t.Setenv("DOKK_TOKEN", "")
	var errb bytes.Buffer
	c := &cli{stdout: io.Discard, stderr: &errb, stdin: strings.NewReader(srv.URL + "\n"), open: fakeBrowser, newClient: client.FromEnv, err: term{now: fixedNow}}
	if code := c.main(context.Background(), []string{"login"}); code != 0 {
		t.Fatalf("code %d: %s", code, errb.String())
	}
	cl, err := client.FromEnv()
	if err != nil || cl.Token != "dokk_new" || cl.URL != srv.URL {
		t.Fatalf("FromEnv = %+v %v", cl, err)
	}
	if !strings.Contains(errb.String(), "/oauth/authorize?") || !strings.Contains(errb.String(), "edu@acme.dev") {
		t.Errorf("saída: %s", errb.String())
	}
	if code := c.main(context.Background(), []string{"logout"}); code != 0 {
		t.Fatal("logout")
	}
	if _, err := client.FromEnv(); err != client.ErrNotLoggedIn {
		t.Errorf("depois do logout: %v", err)
	}
}

func TestMCPLoginThenTools(t *testing.T) {
	srv := fakeDokkOAuth(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("DOKK_URL", "")
	t.Setenv("DOKK_TOKEN", "")
	s := &mcpServer{clientErr: client.ErrNotLoggedIn, open: fakeBrowser}
	text := func(msgs []map[string]any, id float64) (string, bool) {
		r := byID(msgs, id)["result"].(map[string]any)
		return r["content"].([]any)[0].(map[string]any)["text"].(string), r["isError"] == true
	}
	msgs := mcpRun(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_apps","arguments":{}}}`)
	if txt, isErr := text(msgs, 1); !isErr || !strings.Contains(txt, "tool login") {
		t.Fatalf("sem login: %q", txt)
	}
	msgs = mcpRun(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"login","arguments":{"url":"`+srv.URL+`"}}}`)
	if txt, isErr := text(msgs, 2); isErr {
		t.Fatalf("login: %s", txt)
	}
	msgs = mcpRun(t, s,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_apps","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"exec","arguments":{"app":"web","command":"ls -la"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"exec","arguments":{"app":"web","command":["env"]}}}`)
	if txt, _ := text(msgs, 3); txt != " APP  STATUS     IMAGEM       URL\n web  ● healthy  acme/web:v1  http://web.acme.dev\n" {
		t.Errorf("list_apps = %q", txt)
	}
	if a, _ := text(msgs, 4); a != "web/prod: exit code 0\nsh|-c|ls -la" {
		t.Errorf("exec = %q", a)
	}
	if b, _ := text(msgs, 5); b != "web/prod: exit code 0\nenv" {
		t.Errorf("exec = %q", b)
	}
}

func TestMCPStripsANSIFromServer(t *testing.T) {
	srv := (&fakePanel{}).server(t)
	s := &mcpServer{client: &client.Client{URL: srv.URL, Token: "t"}}
	msgs := mcpRun(t, s,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"app_logs","arguments":{"app":"web"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"exec","arguments":{"app":"web","command":"x"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"app_status","arguments":{"app":"nope"}}}`)
	for _, id := range []float64{1, 2, 3} {
		raw, _ := json.Marshal(byID(msgs, id))
		if strings.Contains(string(raw), `\u001b`) {
			t.Errorf("id %v com ANSI: %s", id, raw)
		}
	}
	r := byID(msgs, 3)["result"].(map[string]any)
	txt := r["content"].([]any)[0].(map[string]any)["text"].(string)
	if r["isError"] != true || !strings.Contains(txt, "list_apps") {
		t.Errorf("erro sem dica: %q", txt)
	}
}

func TestUILiveWindowAndFailureTail(t *testing.T) {
	var b bytes.Buffer
	u := newUIWith(&b, term{prof: profTrue, spinner: true, width: 60, now: fixedNow})
	u.Step("Build")
	w := u.Output()
	for i := 1; i <= 40; i++ {
		io.WriteString(w, "linha "+strconv.Itoa(i)+"\n")
	}
	u.mu.Lock()
	win := append([]string(nil), u.window...)
	u.mu.Unlock()
	if len(win) != windowLines || win[0] != "linha 35" || win[5] != "linha 40" {
		t.Errorf("janela = %v", win)
	}
	u.Done("", errors.New("boom"))
	out := b.String()
	i := strings.LastIndex(out, "✗")
	if i < 0 {
		t.Fatalf("sem ✗: %q", out)
	}
	after := client.StripANSI(out[i:])
	if !strings.Contains(after, "últimas 30 linhas") || !strings.Contains(after, "linha 11\n") || strings.Contains(after, "linha 10\n") || !strings.Contains(after, "linha 40") {
		t.Errorf("tail errado:\n%s", after)
	}
}

// recPanel grava "MÉTODO uri corpo" de cada requisição e responde como o
// painel: app web com prod e qa; ?env=stg não existe.
type recPanel struct {
	mu   sync.Mutex
	reqs []string
}

func (p *recPanel) saw(part string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range p.reqs {
		if strings.Contains(r, part) {
			return true
		}
	}
	return false
}

func (p *recPanel) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		p.reqs = append(p.reqs, strings.TrimSpace(r.Method+" "+r.URL.RequestURI()+" "+string(body)))
		p.mu.Unlock()
		switch path := r.URL.Path; {
		case r.URL.Query().Get("env") == "stg":
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"error":"environment stg not found","envs":["prod","qa"]}`)
		case path == "/api/networks" && r.Method == "GET":
			io.WriteString(w, `[{"name":"shared","apps":[{"app":"web","env":"qa"}]},{"name":"free","apps":[]}]`)
		case path == "/api/apps/web/versions":
			io.WriteString(w, `[{"id":"v1","image":"nginx:0","date":"2026-10-30T12:00:00Z","author":"edu","current":true}]`)
		case path == "/api/apps/web":
			io.WriteString(w, `{"app":{"name":"web","deploy-source":"docker-image","git-sha":"nginx:1","checks":{"status":"healthy"},"envs":[{"name":"prod"},{"name":"qa"}]},"detail":{"builds":[{"id":"old1","status":"succeeded","source":"nginx:0"},{"id":"bad1","status":"failed","source":"nginx:nope"}]}}`)
		case strings.HasSuffix(path, "/logs"):
			io.WriteString(w, `{"lines":[{"time":"2026-11-28T10:00:00.000000000Z","task":"abcdefghijkl","slot":"1","image":"nginx:1","text":"linha"}],"before":""}`)
		default:
			io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// --env vira ?env= (omitido em prod) e os comandos novos batem nas rotas certas.
func TestCLIEnvAndRoutes(t *testing.T) {
	t.Chdir(t.TempDir()) // sem dokk.yml por perto
	cases := []struct {
		args []string
		code int
		want string // requisição que precisa ter chegado ("" = nenhuma)
	}{
		{[]string{"logs", "web"}, 0, "GET /api/apps/web/logs?lines=200"},
		{[]string{"logs", "web", "--env", "prod"}, 0, "GET /api/apps/web/logs?lines=200"},
		{[]string{"logs", "--env", "qa", "web", "-n", "5"}, 0, "GET /api/apps/web/logs?lines=5&env=qa"},
		{[]string{"status", "web", "--env", "qa"}, 0, "GET /api/apps/web?env=qa"},
		{[]string{"restart", "web", "--env", "qa"}, 0, "POST /api/apps/web/restart?env=qa"},
		{[]string{"exec", "web", "--env", "qa", "--", "ls"}, 0, `POST /api/apps/web/exec?env=qa {"cmd":["ls"],"mode":"enter"}`},
		{[]string{"versions", "web", "--env", "qa"}, 0, "GET /api/apps/web/versions?env=qa"},
		{[]string{"rollback", "web", "--version", "v1", "--env", "qa"}, 0, `POST /api/apps/web/rollback?env=qa {"version":"v1"}`},
		{[]string{"rollback", "web", "--version", "nope"}, 1, ""},
		// id do histórico que /versions não lista (deploy mais antigo da mesma imagem).
		{[]string{"rollback", "web", "--version", "old1"}, 0, `POST /api/apps/web/rollback {"version":"old1"}`},
		{[]string{"rollback", "web", "--version", "bad1"}, 1, ""},
		{[]string{"rollback", "web", "v0", "--version", "v1"}, 2, ""},
		{[]string{"env", "list", "web"}, 0, "GET /api/apps/web"},
		{[]string{"env", "create", "web", "stg"}, 0, `POST /api/apps/web/envs {"name":"stg"}`},
		{[]string{"env", "remove", "web", "qa", "--yes"}, 0, `DELETE /api/apps/web/envs/qa {"confirm":"web-qa"}`},
		{[]string{"env", "remove", "web", "qa"}, 1, ""},
		{[]string{"env", "create", "web"}, 2, ""},
		{[]string{"env", "nope", "web"}, 2, ""},
		{[]string{"network", "list"}, 0, "GET /api/networks"},
		{[]string{"network", "create", "shared"}, 0, `POST /api/networks {"name":"shared"}`},
		{[]string{"network", "remove", "shared"}, 0, "DELETE /api/networks/shared"},
		{[]string{"network", "connect", "shared", "web", "--env", "qa"}, 0, `POST /api/networks/shared/connect {"app":"web","env":"qa"}`},
		{[]string{"network", "disconnect", "shared", "web"}, 0, `POST /api/networks/shared/disconnect {"app":"web"}`},
		{[]string{"network", "connect", "shared"}, 2, ""},
		{[]string{"network", "nope"}, 2, ""},
		{[]string{"domains", "set", "web", "a.example.com", "b.example.com", "--env", "qa"}, 0, `PUT /api/apps/web/domains?env=qa {"domains":["a.example.com","b.example.com"]}`},
		{[]string{"domains", "set", "web"}, 0, `PUT /api/apps/web/domains {"domains":[]}`},
		{[]string{"port", "set", "web", "8080"}, 0, `PUT /api/apps/web/port {"port":8080}`},
		{[]string{"port", "set", "web", "x"}, 2, ""},
		{[]string{"mounts", "set", "web", "data:/var/lib/data", "/srv/conf:/etc/conf:ro"}, 0, `PUT /api/apps/web/mounts {"mounts":[{"host":"data","container":"/var/lib/data","readonly":false},{"host":"/srv/conf","container":"/etc/conf","readonly":true}]}`},
		{[]string{"mounts", "set", "web", "semcaminho"}, 2, ""},
		{[]string{"domains", "get", "web"}, 2, ""},
	}
	for _, tc := range cases {
		rec := &recPanel{}
		r := runCmd(t, rec.server(t), false, tc.args...)
		if r.code != tc.code {
			t.Errorf("%v: exit %d, quer %d\n%s", tc.args, r.code, tc.code, r.stderr)
		}
		exact := false
		for _, q := range rec.reqs {
			exact = exact || q == tc.want
		}
		if tc.want != "" && !exact || tc.want == "" && tc.code == 2 && len(rec.reqs) > 0 || tc.want == "" && rec.saw("DELETE") {
			t.Errorf("%v: requisições %q, quer %q", tc.args, rec.reqs, tc.want)
		}
	}
	rec := &recPanel{}
	srv := rec.server(t)
	if r := runCmd(t, srv, false, "status", "web", "--env", "stg"); r.code != 1 || !strings.Contains(r.stderr, "ambientes disponíveis: prod, qa") {
		t.Errorf("ambiente inexistente: %+v", r)
	}
	if r := runCmd(t, srv, false, "env", "list", "web"); r.stdout != "prod\nqa\n" {
		t.Errorf("env list = %q", r.stdout)
	}
	if r := runCmd(t, srv, false, "versions", "web"); !strings.Contains(r.stdout, "v1") || !strings.Contains(r.stdout, "nginx:0") {
		t.Errorf("versions = %q", r.stdout)
	}
	if r := runCmd(t, srv, false, "network", "list"); !strings.Contains(r.stdout, "web-qa") {
		t.Errorf("network list = %q", r.stdout)
	}
	r := runCmd(t, srv, false, "help")
	for _, c := range []string{"env", "network", "domains", "port", "mounts", "certs", "versions"} {
		if !strings.Contains(r.stdout, " "+c+" ") {
			t.Errorf("help sem %s", c)
		}
	}
	if !strings.Contains(r.stdout, "--env") || !strings.Contains(r.stdout, "--version <id>") {
		t.Errorf("help sem --env/--version: %s", r.stdout)
	}
}

func selfSignedFiles(t *testing.T, dir, name, domain string) (crt, key string) {
	t.Helper()
	cb, kb := selfSigned(t, domain, time.Now().Add(time.Hour))
	crt, key = filepath.Join(dir, name+".crt"), filepath.Join(dir, name+".key")
	os.WriteFile(crt, cb, 0o600)
	os.WriteFile(key, kb, 0o600)
	return crt, key
}

func selfSigned(t *testing.T, domain string, notAfter time.Time) (crt, key []byte) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{domain}, NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(k)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
}

// `dokk certs` é local: fala com o swarm da máquina e nunca monta o
// cliente HTTP (não precisa de URL nem de token).
func TestCertsIsLocal(t *testing.T) {
	t.Setenv("DOKK_URL", "")
	t.Setenv("DOKK_TOKEN", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	service := fmt.Sprintf(`[{"ID":"id","Spec":{"Name":"web-qa","Labels":{"dokk.app":"web","dokk.env":"qa",%q:"web.example.com"},"TaskTemplate":{"ContainerSpec":{}}}}]`, swarm.LabelDomains)
	docker := &scriptRunner{rules: map[string]string{
		"docker service ls":      "web-qa 1/1\n",
		"docker service inspect": service,
		"docker inspect":         "ERR:no such container",
	}}
	data, files := t.TempDir(), t.TempDir()
	run := func(args ...string) cliRun {
		var out, errb bytes.Buffer
		c := &cli{
			stdout: &out, stderr: &errb, stdin: strings.NewReader(""), out: term{now: fixedNow}, err: term{now: fixedNow},
			swarmRunner: docker,
			newClient: func() (*client.Client, error) {
				t.Errorf("certs %v pediu o cliente HTTP", args)
				return nil, client.ErrNotLoggedIn
			},
		}
		code := c.main(context.Background(), append(append([]string{"certs"}, args...), "--env", "qa", "--data", data))
		return cliRun{out.String(), errb.String(), code}
	}
	crt, key := selfSignedFiles(t, files, "ok", "web.example.com")
	_, otherKey := selfSignedFiles(t, files, "other", "web.example.com")
	wrongCrt, wrongKey := selfSignedFiles(t, files, "wrong", "outro.example.com")
	installed := filepath.Join(data, "caddy", "certs", "web-qa.crt")

	if r := run("set", "web", "--cert", crt, "--key", otherKey); r.code != 1 || !strings.Contains(r.stderr, "não combinam") {
		t.Errorf("par trocado: %+v", r)
	}
	if r := run("set", "web", "--cert", wrongCrt, "--key", wrongKey); r.code != 1 || !strings.Contains(r.stderr, "não cobre") {
		t.Errorf("domínio não coberto: %+v", r)
	}
	if r := run("set", "web", "--cert", crt); r.code != 2 {
		t.Errorf("sem --key: %+v", r)
	}
	if _, err := os.Stat(installed); err == nil {
		t.Fatal("certificado recusado foi instalado")
	}
	if r := run("set", "web", "--cert", crt, "--key", key); r.code != 0 {
		t.Fatalf("set: %+v", r)
	}
	if st, err := os.Stat(installed); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("%s: %v %v", installed, st, err)
	}
	if r := run("show", "web", "--json"); r.code != 0 || !strings.Contains(r.stdout, `"kind": "custom"`) || strings.Contains(r.stdout, "PRIVATE") {
		t.Errorf("show: %+v", r)
	}
	if r := run("remove", "web"); r.code != 0 {
		t.Errorf("remove: %+v", r)
	}
	if _, err := os.Stat(installed); err == nil {
		t.Error("remove deixou o arquivo")
	}
	if r := run("upload", "web"); r.code != 2 {
		t.Errorf("subcomando desconhecido: %+v", r)
	}
	for _, c := range docker.calls {
		if strings.Contains(c, "PRIVATE KEY") {
			t.Errorf("chave num comando: %s", c)
		}
	}
}

// Certificado pela API e pelo MCP: a mesma validação da CLI, e a chave só
// entra pelo corpo (limitado), nunca na URL, e não aparece em nenhuma
// resposta, erro ou comando. A UI não tem tela: nenhum fonte chama a rota.
func TestCertOverHTTPAndMCPSafeguards(t *testing.T) {
	mux, run, _, sc := apiFixture(t)
	run.mu.Lock()
	run.rules["docker service inspect web-qa"] = strings.Replace("["+svc("qa", "n1")+"]", `"dokk.app"`, `"dokk.domains":"web.example.com","dokk.app"`, 1)
	run.rules["docker inspect"] = "ERR:no such container"
	run.mu.Unlock()
	crt, key := selfSigned(t, "web.example.com", time.Now().Add(time.Hour))
	_, otherKey := selfSigned(t, "web.example.com", time.Now().Add(time.Hour))
	wrongCrt, wrongKey := selfSigned(t, "outro.example.com", time.Now().Add(time.Hour))
	oldCrt, oldKey := selfSigned(t, "web.example.com", time.Now().Add(-time.Hour))
	const junk = "S3NT1NELc2VjcmV0"
	badKey := []byte("-----BEGIN EC PRIVATE KEY-----\n" + junk + "\n-----END EC PRIVATE KEY-----\n")
	installed := filepath.Join(sc.DataDir, "caddy", "certs", "web-qa.crt")

	// Tudo que sai (HTTP e MCP) passa por aqui: nada pode lembrar uma chave.
	var seen []string
	leak := func(where, out string) {
		t.Helper()
		seen = append(seen, out)
		for _, k := range [][]byte{key, otherKey, wrongKey, oldKey, badKey} {
			for _, line := range strings.Split(strings.TrimSpace(string(k)), "\n")[1:] {
				if !strings.HasPrefix(line, "-----") && strings.Contains(out, line) {
					t.Errorf("%s devolveu um trecho da chave: %s", where, out)
				}
			}
		}
		if strings.Contains(out, "PRIVATE KEY") || strings.Contains(out, junk) {
			t.Errorf("%s devolveu a chave: %s", where, out)
		}
	}
	body := func(c, k []byte) string {
		b, _ := json.Marshal(map[string]string{"cert": string(c), "key": string(k)})
		return string(b)
	}
	put := func(name, path, body string, code int, want string) {
		t.Helper()
		w := call(mux, "PUT", path, body)
		leak("PUT "+name, w.Body.String())
		if w.Code != code || !strings.Contains(w.Body.String(), want) {
			t.Errorf("PUT %s = %d %s, quer %d %q", name, w.Code, w.Body, code, want)
		}
	}
	const qa = "/api/apps/web/cert?env=qa"
	put("par trocado", qa, body(crt, otherKey), 400, "do not match")
	put("domínio não coberto", qa, body(wrongCrt, wrongKey), 400, "does not cover")
	put("vencido", qa, body(oldCrt, oldKey), 400, "expired")
	put("chave malformada", qa, body(crt, badKey), 400, "could not read")
	put("sem chave", qa, body(crt, nil), 400, "invalid request body")
	put("corpo que não é JSON", qa, string(key), 400, "invalid request body")
	put("corpo grande demais", qa, body(crt, append(bytes.Repeat([]byte("#\n"), 40<<10), key...)), 413, "invalid request body")
	put("chave na URL", qa+"&key="+url.QueryEscape(string(key)), body(crt, key), 400, "never in the URL")
	put("cert na URL", qa+"&cert=x", body(crt, key), 400, "never in the URL")
	put("app inexistente", "/api/apps/ghost/cert", body(crt, key), 404, "app not found")
	if _, err := os.Stat(installed); err == nil {
		t.Fatal("certificado recusado foi instalado")
	}
	put("válido", qa, body(crt, key), 200, `"kind":"custom"`)
	if st, err := os.Stat(strings.TrimSuffix(installed, ".crt") + ".key"); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("chave instalada: %v %v", st, err)
	}
	for _, path := range []string{qa, "/api/apps/web?env=qa"} {
		w := call(mux, "GET", path, "")
		leak("GET "+path, w.Body.String())
		if w.Code != 200 || path == qa && !strings.Contains(w.Body.String(), `"hostnames":["web.example.com"]`) {
			t.Errorf("GET %s = %d %s", path, w.Code, w.Body)
		}
	}

	// As mesmas regras pelo MCP, que fala com a mesma API.
	srv := httptest.NewServer(mux)
	defer srv.Close()
	dir := t.TempDir()
	crtFile, keyFile := selfSignedFiles(t, dir, "new", "web.example.com")
	_, strayKey := selfSignedFiles(t, dir, "stray", "web.example.com")
	tool := func(id int, name string, args map[string]any) string {
		args["app"], args["env"] = "web", "qa"
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
		return string(b)
	}
	msgs := mcpRun(t, &mcpServer{client: &client.Client{URL: srv.URL, Token: "t"}},
		tool(1, "set_cert", map[string]any{"cert_file": crtFile, "key_file": strayKey}),
		tool(2, "set_cert", map[string]any{"cert": string(crt), "key": string(badKey)}),
		tool(3, "set_cert", map[string]any{"cert": string(wrongCrt), "key": string(wrongKey)}),
		tool(4, "set_cert", map[string]any{"cert": string(oldCrt), "key": string(oldKey)}),
		tool(5, "set_cert", map[string]any{"cert_file": crtFile, "key_file": filepath.Join(dir, "nope.key")}),
		tool(6, "set_cert", map[string]any{"cert_file": crtFile}),
	)
	for id, want := range map[float64]string{1: "do not match", 2: "could not read", 3: "does not cover", 4: "expired", 5: "nope.key", 6: "key_file"} {
		r := byID(msgs, id)["result"].(map[string]any)
		txt := r["content"].([]any)[0].(map[string]any)["text"].(string)
		leak(fmt.Sprintf("MCP set_cert %v", id), txt)
		if r["isError"] != true || !strings.Contains(txt, want) {
			t.Errorf("MCP set_cert %v = %q, quer erro com %q", id, txt, want)
		}
	}
	// Cada passo numa conversa: as chamadas de uma mesma leva rodam em paralelo.
	for i, c := range []struct{ name, want string }{{"set_cert", "tipo: custom"}, {"show_cert", "domínios: web.example.com"}, {"remove_cert", "tipo: auto"}} {
		args := map[string]any{}
		if c.name == "set_cert" {
			args = map[string]any{"cert_file": crtFile, "key_file": keyFile}
		}
		r := byID(mcpRun(t, &mcpServer{client: &client.Client{URL: srv.URL, Token: "t"}}, tool(i, c.name, args)), float64(i))["result"].(map[string]any)
		txt := r["content"].([]any)[0].(map[string]any)["text"].(string)
		leak("MCP "+c.name, txt)
		if r["isError"] == true || !strings.Contains(txt, c.want) {
			t.Errorf("MCP %s = %q, quer %q", c.name, txt, c.want)
		}
	}
	if _, err := os.Stat(installed); err == nil {
		t.Error("remove_cert deixou o arquivo")
	}
	if w := call(mux, "DELETE", qa, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"kind":"auto"`) {
		t.Errorf("DELETE = %d %s", w.Code, w.Body)
	}
	if len(seen) < 19 {
		t.Fatalf("só %d respostas conferidas", len(seen))
	}
	for _, c := range run.called("") {
		if strings.Contains(c, "PRIVATE KEY") {
			t.Errorf("chave num comando: %s", c)
		}
	}
	// Nenhuma tool devolve a chave por desenho: o schema só a recebe.
	for _, tl := range mcpTools {
		if n := tl["name"].(string); strings.HasSuffix(n, "_cert") != (n == "set_cert" || n == "remove_cert" || n == "show_cert") {
			t.Errorf("tool de certificado inesperada: %s", n)
		}
	}

	// A UI não tem tela de certificado: nenhum fonte fala com a rota.
	route := regexp.MustCompile(`/cert\b`)
	files := 0
	filepath.WalkDir(filepath.Join("ui", "src"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files++
		src, _ := os.ReadFile(path)
		if route.Match(src) {
			t.Errorf("%s chama a rota de certificado", path)
		}
		return nil
	})
	if files < 10 {
		t.Fatalf("só %d fontes da UI: a varredura quebrou", files)
	}
}

// 7b: `dokk token create` não cria nada: aponta o painel (Configurações).
func TestTokenCreateOnlyInThePanel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a CLI chamou %s %s", r.Method, r.URL.Path)
	}))
	defer srv.Close()
	r := runCmd(t, srv, false, "token", "create", "ci", "--scope", "read", "--days", "7")
	if r.code != 1 || !strings.Contains(r.stderr, "http://dokk.test/settings") || !strings.Contains(r.stderr, "navegador") {
		t.Errorf("code %d, stderr %q", r.code, r.stderr)
	}
}
