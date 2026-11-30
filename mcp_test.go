package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dokk/client"
)

func mcpRun(t *testing.T, s *mcpServer, lines ...string) []map[string]any {
	t.Helper()
	var out bytes.Buffer
	s.out = &out
	if s.log == nil {
		s.log = io.Discard
	}
	if err := s.serve(context.Background(), strings.NewReader(strings.Join(lines, "\n")+"\n")); err != nil {
		t.Fatal(err)
	}
	var msgs []map[string]any
	sc := bufio.NewScanner(&out)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("stdout com linha fora do protocolo: %q", sc.Text())
		}
		msgs = append(msgs, m)
	}
	return msgs
}

func byID(msgs []map[string]any, id float64) map[string]any {
	for _, m := range msgs {
		if m["id"] == id {
			return m
		}
	}
	return nil
}

func TestMCPHandshakeAndList(t *testing.T) {
	msgs := mcpRun(t, &mcpServer{},
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"nope"}`,
	)
	if len(msgs) != 3 {
		t.Fatalf("msgs = %v", msgs)
	}
	init := byID(msgs, 1)["result"].(map[string]any)
	if init["protocolVersion"] != "2025-03-26" {
		t.Errorf("init = %v", init)
	}
	if ins, _ := init["instructions"].(string); !strings.Contains(ins, "create_release") || !strings.Contains(ins, "skip_hooks") {
		t.Errorf("instructions = %q", ins)
	}
	for _, want := range []string{"prod", "<app>-<env>", "Caddy", "dokk certs", "Tudo é uma app"} {
		if !strings.Contains(init["instructions"].(string), want) {
			t.Errorf("instructions sem %q", want)
		}
	}
	if strings.Contains(strings.ToLower(init["instructions"].(string)), "dokku") {
		t.Error("instructions fala de Dokku")
	}
	tools := byID(msgs, 2)["result"].(map[string]any)["tools"].([]any)
	names := []string{}
	for _, tl := range tools {
		names = append(names, tl.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "list_apps,create_app,app_status,list_releases,list_versions,create_release,install_release,rollback_release,build_log,app_logs,logs_policy_show,logs_policy_set,logs_policy_reset,start_app,stop_app,restart_app,exec,proxy_show,proxy_set,token_list,token_revoke,github_link,rate_limit_show,rate_limit_set,app_access_log,set_access_log,show_access_log,remove_access_log,set_body_limit,show_body_limit,remove_body_limit,set_domains,set_port_timeout,set_port,set_mounts,set_cert,remove_cert,show_cert,set_mtls,remove_mtls,show_mtls,list_envs,create_env,remove_env,list_networks,create_network,remove_network,connect_network,disconnect_network,config,login" {
		t.Errorf("tools = %v", names)
	}
	if byID(msgs, 3)["error"] == nil {
		t.Error("método desconhecido sem erro")
	}
}

type mcpFakeRunner struct{}

func (mcpFakeRunner) Run(_ context.Context, _ string, out io.Writer, name string, args ...string) error {
	switch {
	case name == "git" && args[0] == "rev-parse" && args[1] == "--abbrev-ref":
		io.WriteString(out, "main\n")
	case name == "git" && args[0] == "rev-parse":
		io.WriteString(out, "abc1234\n")
	case name == "git" && args[0] == "show":
		io.WriteString(out, "1793000000\n")
	case name == "git":
		io.WriteString(out, "origin/main\n")
	default:
		io.WriteString(out, "#1 step one\n#2 step two\n")
	}
	return nil
}

func TestMCPCreateReleaseProgress(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/apps/web", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"app":{"name":"web","deploy-source":"docker-image","git-sha":"acme/web:v0.1.0","checks":{"status":"healthy"}}}`)
	})
	mux.HandleFunc("GET /api/apps/web/github", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"repo":"acme/web","installed":true,"tagFormat":"v{version}"}`)
	})
	mux.HandleFunc("GET /api/apps/web/github/releases", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `[{"tag":"v0.1.0"}]`)
	})
	mux.HandleFunc("POST /api/apps/web/github/releases", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"tag":"v0.1.1","url":"https://gh/r"}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	var stderr bytes.Buffer
	s := &mcpServer{client: &client.Client{URL: srv.URL, Token: "t"}, runner: mcpFakeRunner{}, log: &stderr}
	msgs := mcpRun(t, s,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"create_release","arguments":{"app":"web","dir":"/x"},"_meta":{"progressToken":"p1"}}}`)
	res := byID(msgs, 7)["result"].(map[string]any)
	if res["isError"] != false {
		t.Fatalf("res = %v", res)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "Release v0.1.1 criada") || !strings.Contains(text, "acme/web:v0.1.1") {
		t.Errorf("text = %s", text)
	}
	progress := 0
	for _, m := range msgs {
		if m["method"] == "notifications/progress" {
			progress++
		}
	}
	if progress == 0 {
		t.Error("sem notificações de progresso")
	}
	if !strings.Contains(stderr.String(), "#2 step two") {
		t.Errorf("build não foi para stderr: %q", stderr.String())
	}
}

func TestMCPWithoutConfig(t *testing.T) {
	msgs := mcpRun(t, &mcpServer{clientErr: io.EOF},
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_apps","arguments":{}}}`)
	if byID(msgs, 1)["result"].(map[string]any)["isError"] != true {
		t.Fatal("esperava isError")
	}
}

func TestInstallImage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"app":{"name":"web","deploy-source":"docker-image","git-sha":"localhost:5000/acme/web:v1"}}`)
	}))
	defer srv.Close()
	img, err := (&client.Client{URL: srv.URL, Token: "t"}).ImageForTag(context.Background(), "web", "v2")
	if err != nil || img != "localhost:5000/acme/web:v2" {
		t.Fatalf("img = %q, %v", img, err)
	}
}

func TestReleaseCmdExitCodes(t *testing.T) {
	if r := runCmd(t, nil, false, "release"); r.code != 2 {
		t.Errorf("sem --app: code %d", r.code)
	}
	if r := runCmd(t, nil, false, "release", "--app", "web"); r.code != 1 {
		t.Errorf("sem login: code %d", r.code)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":"app não encontrada"}`)
	}))
	defer srv.Close()
	if r := runCmd(t, srv, false, "release", "--app", "web"); r.code != 1 || !strings.Contains(r.stderr, "app não encontrada") || !strings.Contains(r.stderr, "dokk apps") {
		t.Errorf("code %d, stderr %q", r.code, r.stderr)
	}
}

// Toda tool de app aceita env (opcional), e ele chega ao servidor.
func TestMCPEnvAndNetworkTools(t *testing.T) {
	for _, tl := range mcpTools {
		sch := tl["inputSchema"].(map[string]any)
		props := sch["properties"].(map[string]any)
		if _, isApp := props["app"]; isApp && tl["name"] != "list_envs" {
			if _, ok := props["env"]; !ok {
				t.Errorf("%s sem env", tl["name"])
			}
		}
		req, _ := sch["required"].([]string)
		if n := tl["name"].(string); n != "create_env" && n != "remove_env" && strings.Contains(strings.Join(req, ","), "env") {
			t.Errorf("%s: env obrigatório", n)
		}
	}
	rec := &recPanel{}
	srv := rec.server(t)
	s := &mcpServer{client: &client.Client{URL: srv.URL, Token: "t"}}
	call := func(id int, name, args string) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, name, args)
	}
	msgs := mcpRun(t, s,
		call(1, "app_logs", `{"app":"web","env":"qa"}`),
		call(2, "app_logs", `{"app":"web","env":"stg"}`),
		call(3, "connect_network", `{"network":"shared","app":"web","env":"qa"}`),
		call(4, "remove_env", `{"app":"web","env":"qa"}`),
		call(5, "create_env", `{"app":"web","env":"stg"}`),
		call(6, "set_domains", `{"app":"web","domains":["a.example.com"]}`),
		call(7, "rollback_release", `{"app":"web","env":"qa","version_id":"v1","dir":"`+t.TempDir()+`"}`),
		call(8, "list_networks", `{}`),
		call(9, "nope", `{"app":"web"}`),
		call(10, "set_port", `{"app":"web","environment":"qa","port":8080}`),
		call(11, "set_port", `{"app":"web","env":"qa","port":8080}`),
		call(12, "list_apps", `{"app":"web"}`),
	)
	text := func(id float64) (string, bool) {
		r := byID(msgs, id)["result"].(map[string]any)
		return r["content"].([]any)[0].(map[string]any)["text"].(string), r["isError"] == true
	}
	// Parâmetro que a tool não tem é erro com o nome dele, e nada é enviado.
	if rec.saw(`PUT /api/apps/web/port {"port":8080}`) {
		t.Errorf("set_port com parâmetro desconhecido chegou em prod: %v", rec.reqs)
	}
	if txt, _ := text(11); !strings.Contains(txt, "web/qa") || !rec.saw(`PUT /api/apps/web/port?env=qa {"port":8080}`) {
		t.Errorf("set_port não diz o ambiente: %q %v", txt, rec.reqs)
	}
	if txt, _ := text(6); !strings.Contains(txt, "web/prod") {
		t.Errorf("set_domains não diz o ambiente: %q", txt)
	}
	for id, want := range map[float64]string{2: "prod, qa", 4: `"web-qa"`, 9: "Tool desconhecida", 10: `"environment"`, 12: `"app"`} {
		if txt, isErr := text(id); !isErr || !strings.Contains(txt, want) {
			t.Errorf("id %v = %q (erro %v), quer erro com %q", id, txt, isErr, want)
		}
	}
	for _, id := range []float64{1, 3, 5, 6, 7, 8} {
		if txt, isErr := text(id); isErr {
			t.Errorf("id %v falhou: %s", id, txt)
		}
	}
	if txt, _ := text(8); !strings.Contains(txt, "web-qa") {
		t.Errorf("list_networks = %q", txt)
	}
	for _, want := range []string{
		"GET /api/apps/web/logs?lines=200&env=qa",
		`POST /api/networks/shared/connect {"app":"web","env":"qa"}`,
		`POST /api/apps/web/envs {"name":"stg"}`,
		`PUT /api/apps/web/domains {"domains":["a.example.com"]}`,
		`POST /api/apps/web/rollback?env=qa {"version":"v1"}`,
	} {
		if !rec.saw(want) {
			t.Errorf("faltou %q em\n%s", want, strings.Join(rec.reqs, "\n"))
		}
	}
	if rec.saw("DELETE") {
		t.Errorf("remove_env sem confirm chegou ao servidor: %v", rec.reqs)
	}
}

// create_app e create_env só criam: o corpo não fala em domínio.
func TestMCPCreateApp(t *testing.T) {
	rec := &recPanel{}
	s := &mcpServer{client: &client.Client{URL: rec.server(t).URL, Token: "t"}}
	call := func(id int, name, args string) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, name, args)
	}
	msgs := mcpRun(t, s,
		call(1, "create_app", `{"name":"pg","image":"postgres:17","port":5432,"env":"qa","variables":{"POSTGRES_PASSWORD":"x"}}`),
		call(2, "create_app", `{"name":"site"}`),
		call(3, "create_env", `{"app":"web","env":"dev"}`),
		call(4, "create_app", `{}`),
	)
	for id, wantErr := range map[float64]bool{1: false, 2: false, 3: false, 4: true} {
		if r := byID(msgs, id)["result"].(map[string]any); (r["isError"] == true) != wantErr {
			t.Errorf("id %v = %v", id, r)
		}
	}
	for _, want := range []string{
		`POST /api/apps?env=qa {"name":"pg","image":"postgres:17","port":5432,"env":{"POSTGRES_PASSWORD":"x"}}`,
		`POST /api/apps {"name":"site"}`,
		`POST /api/apps/web/envs {"name":"dev"}`,
	} {
		if !rec.saw(want) {
			t.Errorf("faltou %q em\n%s", want, strings.Join(rec.reqs, "\n"))
		}
	}
}
