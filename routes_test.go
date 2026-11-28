package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"dokk/swarm"
)

// scriptRunner responde pelo maior prefixo do comando e grava as chamadas;
// resposta "ERR:..." vira erro e comando sem regra devolve vazio.
type scriptRunner struct {
	mu    sync.Mutex
	rules map[string]string
	calls []string
	on    func(cmd string) // antes de responder, com mu travado
}

func (s *scriptRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	cmd := strings.Join(append([]string{name}, args...), " ")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, cmd)
	if s.on != nil {
		s.on(cmd)
	}
	best := ""
	for k := range s.rules {
		if strings.HasPrefix(cmd, k) && len(k) > len(best) {
			best = k
		}
	}
	out := s.rules[best]
	if e, ok := strings.CutPrefix(out, "ERR:"); ok {
		return "", fmt.Errorf("%s: exit 1: %s", cmd, e)
	}
	return out, nil
}

// called devolve os comandos gravados que contêm todos os trechos.
func (s *scriptRunner) called(parts ...string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
next:
	for _, c := range s.calls {
		for _, p := range parts {
			if !strings.Contains(c, p) {
				continue next
			}
		}
		out = append(out, c)
	}
	return out
}

func svc(env, network string) string {
	return fmt.Sprintf(`{"ID":"id-%[1]s","Spec":{"Name":"web-%[1]s","Labels":{"dokk.app":"web","dokk.env":"%[1]s","dokk.image":"nginx:1"},"TaskTemplate":{"ContainerSpec":{"Env":["WHO=%[1]s"]},"Networks":[{"Target":"%[2]s"}]}}}`, env, network)
}

// apiFixture: app "web" com prod e qa (qa ligada à rede "shared"), rede
// "free" sem ninguém, e o histórico de qa com a versão "v1".
func apiFixture(t *testing.T) (*http.ServeMux, *scriptRunner, *actionLog, *swarm.Client) {
	t.Helper()
	run := &scriptRunner{rules: map[string]string{
		"docker service ls":                      "web-prod 1/1\nweb-qa 1/1\n",
		"docker service inspect web-prod web-qa": "[" + svc("prod", "") + "," + svc("qa", "n1") + "]",
		"docker service inspect web-prod":        "[" + svc("prod", "") + "]",
		"docker service inspect web-qa":          "[" + svc("qa", "n1") + "]",
		"docker service inspect":                 "ERR:no such service",
		"docker network ls --no-trunc --filter":  "n1 shared\nn2 free\n",
	}}
	dir := t.TempDir()
	hist := `{"web-qa":[{"id":"v1","image":"nginx:0","kind":"install","status":"succeeded"}]}`
	if err := os.WriteFile(filepath.Join(dir, "deploys.json"), []byte(hist), 0o600); err != nil {
		t.Fatal(err)
	}
	client := swarm.NewClient(run, dir)
	monitor := swarm.NewMonitor(client, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go monitor.Run(ctx)
	actions := newActions()
	mux := http.NewServeMux()
	users, _ := newAuth(filepath.Join(dir, "auth.json"))
	appRoutes(ctx, mux, client, monitor, actions, newReleaseCache(client), &digestTagCache{m: map[string]string{}}, users)
	return mux, run, actions, client
}

func call(mux *http.ServeMux, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	// Sem o middleware de acesso: quem chama é um admin.
	mux.ServeHTTP(w, withUser(httptest.NewRequest(method, path, strings.NewReader(body)), &user{Name: "edu", Role: roleAdmin}))
	return w
}

// waitAction espera a ação em segundo plano do ambiente terminar.
func waitAction(t *testing.T, actions *actionLog, ref swarm.Ref) *Action {
	t.Helper()
	for i := 0; i < 500; i++ {
		if a := actions.get(ref); a != nil && !a.Running {
			return a
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("ação em %v não terminou", ref)
	return nil
}

func TestEnvResolution(t *testing.T) {
	mux, _, _, _ := apiFixture(t)
	cases := []struct {
		path string
		code int
		want string
	}{
		{"/api/apps/web/config", 200, `"WHO":"prod"`},
		{"/api/apps/web/config?env=prod", 200, `"WHO":"prod"`},
		{"/api/apps/web/config?env=qa", 200, `"WHO":"qa"`},
		{"/api/apps/web/config?env=stg", 404, `"envs":["prod","qa"]`},
		{"/api/apps/web/config?env=QA!", 400, "invalid environment name"},
		{"/api/apps/ghost/config", 404, "app not found"},
		{"/api/apps/ghost/config?env=qa", 404, "app not found"},
		{"/api/apps/web/versions?env=qa", 200, `"id":"v1"`},
		{"/api/apps/web/versions", 200, "[]"},
	}
	for _, c := range cases {
		if w := call(mux, "GET", c.path, ""); w.Code != c.code || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s = %d %s, quer %d %q", c.path, w.Code, w.Body, c.code, c.want)
		}
	}
}

// Escrita com ?env=qa chega no serviço web-qa e nunca no de prod.
func TestWriteHitsRequestedEnv(t *testing.T) {
	mux, run, actions, _ := apiFixture(t)
	writes := []struct{ method, path, body, arg string }{
		{"PUT", "/api/apps/web/config/KEY?env=qa", `{"value":"1"}`, "--env-add"},
		{"DELETE", "/api/apps/web/config/WHO?env=qa", ``, "--env-rm"},
		{"PUT", "/api/apps/web/port?env=qa", `{"port":8080}`, "dokk.port=8080"},
		{"PUT", "/api/apps/web/domains?env=qa", `{"domains":["qa.example.com"]}`, "dokk.domains=qa.example.com"},
		{"PUT", "/api/apps/web/mounts?env=qa", `{"mounts":[{"host":"data","container":"/data"}]}`, "--mount-add"},
		{"POST", "/api/apps/web/restart?env=qa", ``, "service update"},
	}
	for _, c := range writes {
		w := call(mux, c.method, c.path, c.body)
		if w.Code != 200 && w.Code != 202 {
			t.Fatalf("%s %s = %d %s", c.method, c.path, w.Code, w.Body)
		}
		if w.Code == 202 {
			if a := waitAction(t, actions, swarm.Ref{App: "web", Env: "qa"}); a.Error != "" {
				t.Fatalf("%s %s: %s", c.method, c.path, a.Error)
			}
		}
		if len(run.called("service update", c.arg, " web-qa")) == 0 {
			t.Errorf("%s %s: nenhum update com %q em web-qa: %v", c.method, c.path, c.arg, run.called("service update"))
		}
	}
	if hit := run.called("service update", "web-prod"); len(hit) > 0 {
		t.Errorf("prod foi tocado: %v", hit)
	}
	// A ação fica no ambiente: prod continua livre.
	if actions.get(swarm.Ref{App: "web", Env: "prod"}) != nil {
		t.Error("ação de qa apareceu em prod")
	}
	for path, body := range map[string]string{
		"/api/apps/web/port":    `{"port":0}`,
		"/api/apps/web/domains": `{"domains":["-bad"]}`,
		"/api/apps/web/mounts":  `{"mounts":[{"host":"","container":"data"}]}`,
	} {
		if w := call(mux, "PUT", path, body); w.Code != 400 {
			t.Errorf("%s %s = %d", path, body, w.Code)
		}
	}
}

func TestEnvCreateRemove(t *testing.T) {
	mux, run, actions, _ := apiFixture(t)
	for _, c := range []struct {
		path, body string
		code       int
	}{
		{"/api/apps/web/envs", `{"name":"QA!"}`, 400},
		{"/api/apps/web/envs", `{"name":"qa"}`, 409},
		{"/api/apps/ghost/envs", `{"name":"qa"}`, 404},
		{"/api/apps/web/envs", `{"name":"stg"}`, 201},
	} {
		if w := call(mux, "POST", c.path, c.body); w.Code != c.code {
			t.Errorf("POST %s %s = %d %s, quer %d", c.path, c.body, w.Code, w.Body, c.code)
		}
	}
	if len(run.called("docker service create", "web-stg")) != 1 {
		t.Errorf("service create de web-stg: %v", run.called("service create"))
	}

	for _, c := range []struct {
		path, body string
		code       int
	}{
		{"/api/apps/web/envs/qa", `{"confirm":"qa"}`, 400},
		{"/api/apps/web/envs/nope", `{"confirm":"web-nope"}`, 404},
		{"/api/apps/ghost/envs/qa", `{"confirm":"ghost-qa"}`, 404},
		{"/api/apps/web/envs/qa", `{"confirm":"web-qa"}`, 202},
	} {
		if w := call(mux, "DELETE", c.path, c.body); w.Code != c.code {
			t.Errorf("DELETE %s %s = %d %s, quer %d", c.path, c.body, w.Code, w.Body, c.code)
		}
	}
	// Removido, o ambiente não deixa ação guardada (um qa novo não a herda).
	for i := 0; actions.get(swarm.Ref{App: "web", Env: "qa"}) != nil; i++ {
		if a := actions.get(swarm.Ref{App: "web", Env: "qa"}); i > 500 || a != nil && a.Error != "" {
			t.Fatalf("remover qa: %+v", a)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(run.called("docker service rm web-qa")) != 1 || len(run.called("service rm web-prod")) != 0 {
		t.Errorf("service rm: %v", run.called("service rm"))
	}
	// Some da lista na hora; prod continua.
	if w := call(mux, "GET", "/api/apps/web/config?env=qa", ""); w.Code != 404 || !strings.Contains(w.Body.String(), `"envs":["prod"]`) {
		t.Errorf("qa depois de removido = %d %s", w.Code, w.Body)
	}
}

func TestNetworkRoutes(t *testing.T) {
	mux, run, _, _ := apiFixture(t)
	w := call(mux, "GET", "/api/networks", "")
	want := `[{"name":"free","apps":[]},{"name":"shared","apps":[{"app":"web","env":"qa"}]}]`
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != want {
		t.Fatalf("GET /api/networks = %d %s", w.Code, w.Body)
	}
	for _, c := range []struct {
		method, path, body string
		code               int
	}{
		{"POST", "/api/networks", `{"name":"dokk-x"}`, 400},
		{"POST", "/api/networks", `{}`, 400},
		{"POST", "/api/networks", `{"name":"backend"}`, 201},
		{"DELETE", "/api/networks/shared", ``, 409},
		{"DELETE", "/api/networks/nope", ``, 404},
		{"DELETE", "/api/networks/free", ``, 200},
		{"POST", "/api/networks/nope/connect", `{"app":"web"}`, 404},
		{"POST", "/api/networks/free/connect", `{"app":"web","env":"stg"}`, 404},
		{"POST", "/api/networks/free/connect", `{"app":"Web!"}`, 400},
		{"POST", "/api/networks/free/connect", `{"app":"web"}`, 200},
		{"POST", "/api/networks/shared/disconnect", `{"app":"web","env":"qa"}`, 200},
	} {
		if w := call(mux, c.method, c.path, c.body); w.Code != c.code {
			t.Errorf("%s %s %s = %d %s, quer %d", c.method, c.path, c.body, w.Code, w.Body, c.code)
		}
	}
	if len(run.called("docker network create", "backend")) != 1 || len(run.called("docker network rm free")) != 1 || len(run.called("docker network rm shared")) != 0 {
		t.Errorf("network create/rm: %v %v", run.called("network create"), run.called("network rm"))
	}
	// Sem env no corpo vale prod.
	if len(run.called("service update", "--network-add free", " web-prod")) != 1 || len(run.called("service update", "--network-rm shared", " web-qa")) != 1 {
		t.Errorf("connect/disconnect: %v", run.called("service update"))
	}
}

func TestRollbackRoute(t *testing.T) {
	mux, run, actions, client := apiFixture(t)
	if w := call(mux, "POST", "/api/apps/web/rollback?env=qa", `{"version":"nope"}`); w.Code != 404 {
		t.Errorf("versão desconhecida = %d %s", w.Code, w.Body)
	}
	// v1 é do histórico de qa, não do de prod.
	if w := call(mux, "POST", "/api/apps/web/rollback", `{"version":"v1"}`); w.Code != 404 {
		t.Errorf("versão de outro ambiente = %d %s", w.Code, w.Body)
	}
	if w := call(mux, "POST", "/api/apps/web/rollback?env=qa", `{"version":"v1"}`); w.Code != 202 {
		t.Fatalf("rollback = %d %s", w.Code, w.Body)
	}
	if a := waitAction(t, actions, swarm.Ref{App: "web", Env: "qa"}); a.Error != "" {
		t.Fatalf("rollback: %s", a.Error)
	}
	if len(run.called("service update", "--image nginx:0", " web-qa")) != 1 || len(run.called("service update", "web-prod")) != 0 {
		t.Errorf("update do rollback: %v", run.called("service update"))
	}
	// O histórico guarda quem pediu.
	var hist map[string][]swarm.Deploy
	b, _ := os.ReadFile(filepath.Join(client.DataDir, "deploys.json"))
	json.Unmarshal(b, &hist)
	if last := hist["web-qa"][len(hist["web-qa"])-1]; last.Kind != "rollback" || last.By != "edu" {
		t.Errorf("registro do rollback = %+v", last)
	}

	// Todo id que /versions ou detail.builds mostram vale no rollback, não só
	// o mais novo de cada imagem.
	os.WriteFile(filepath.Join(client.DataDir, "deploys.json"), []byte(`{"web-qa":[
		{"id":"a1","image":"nginx:0","kind":"install","status":"succeeded"},
		{"id":"b2","image":"nginx:0","kind":"rebuild","status":"succeeded"},
		{"id":"c3","image":"nginx:nope","kind":"install","status":"failed"}]}`), 0o600)
	if w := call(mux, "POST", "/api/apps/web/rollback?env=qa", `{"version":"c3"}`); w.Code != 404 {
		t.Errorf("rollback para deploy que falhou = %d %s", w.Code, w.Body)
	}
	var vs []swarm.Version
	json.Unmarshal(call(mux, "GET", "/api/apps/web/versions?env=qa", "").Body.Bytes(), &vs)
	if len(vs) != 1 || vs[0].ID != "b2" {
		t.Fatalf("versions = %+v", vs)
	}
	for _, id := range []string{"a1", "b2"} {
		if w := call(mux, "POST", "/api/apps/web/rollback?env=qa", `{"version":"`+id+`"}`); w.Code != 202 {
			t.Fatalf("rollback %s = %d %s", id, w.Code, w.Body)
		}
		waitAction(t, actions, swarm.Ref{App: "web", Env: "qa"})
	}

	// Histórico ilegível é erro, não lista vazia.
	os.WriteFile(filepath.Join(client.DataDir, "deploys.json"), []byte("{corrompido"), 0o600)
	if w := call(mux, "GET", "/api/apps/web/versions?env=qa", ""); w.Code != 500 {
		t.Errorf("versions com histórico corrompido = %d %s", w.Code, w.Body)
	}
	if w := call(mux, "POST", "/api/apps/web/rollback?env=qa", `{"version":"v1"}`); w.Code != 500 {
		t.Errorf("rollback com histórico corrompido = %d %s", w.Code, w.Body)
	}
}

// Criar com ?env= cria só aquele ambiente.
func TestCreateAppEnv(t *testing.T) {
	mux, run, _, _ := apiFixture(t)
	if w := call(mux, "POST", "/api/apps?env=qa", `{"name":"api"}`); w.Code != 201 {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	if len(run.called("docker service create", "api-qa")) != 1 || len(run.called("service create", "api-prod")) != 0 {
		t.Errorf("service create: %v", run.called("service create"))
	}
	for path, code := range map[string]int{"/api/apps?env=QA!": 400, "/api/apps": 409} {
		if w := call(mux, "POST", path, `{"name":"web"}`); w.Code != code {
			t.Errorf("POST %s = %d %s, quer %d", path, w.Code, w.Body, code)
		}
	}
}

// App e ambiente nascem sem domínio, mesmo com domínio global; a opção "no-domain"/"no_domain" não existe mais em lugar nenhum.
func TestCreateHasNoDomain(t *testing.T) {
	mux, run, _, client := apiFixture(t)
	if err := client.SaveSettings(context.Background(), swarm.Settings{Domain: "example.com"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ path, body, service string }{
		{"/api/apps", `{"name":"site"}`, "site-prod"},
		{"/api/apps/web/envs", `{"name":"dev"}`, "web-dev"},
	} {
		if w := call(mux, "POST", c.path, c.body); w.Code != 201 {
			t.Fatalf("POST %s %s = %d %s", c.path, c.body, w.Code, w.Body)
		}
		if cmds := run.called("docker service create", "--name "+c.service); len(cmds) != 1 || strings.Contains(cmds[0], swarm.LabelDomains) {
			t.Errorf("%s: service create = %v, quer sem domínio", c.service, cmds)
		}
	}
	if cmds := run.called("docker network connect"); len(cmds) != 0 {
		t.Errorf("Caddy entrou em rede sem domínio: %v", cmds)
	}
	tools, _ := json.Marshal(mcpTools)
	src := string(tools) + mcpInstructions
	for _, f := range []string{"main.go", "mcp.go", "cli.go", "client/envs.go", "swarm/actions.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src += string(b)
	}
	for _, gone := range []string{"no-domain", "no_domain", "noDomain", "NoDomain", "DefaultDomain"} {
		if strings.Contains(src, gone) {
			t.Errorf("%q ainda existe na API/MCP/cliente", gone)
		}
	}
}

// Depois do rename a ação responde pelo nome novo (a UI acompanha por ele) e
// some do antigo.
func TestRenameActionFollowsNewName(t *testing.T) {
	mux, _, actions, _ := apiFixture(t)
	if w := call(mux, "POST", "/api/apps/web/rename", `{"to":"site"}`); w.Code != 202 {
		t.Fatalf("rename = %d %s", w.Code, w.Body)
	}
	a := waitAction(t, actions, swarm.Ref{App: "site", Env: "prod"})
	if a.Name != "rename" || a.Error != "" {
		t.Fatalf("ação no nome novo = %+v", a)
	}
	if old := actions.get(swarm.Ref{App: "web", Env: "prod"}); old != nil {
		t.Fatalf("ação ficou no nome antigo: %+v", old)
	}
}

// Domínio fora do cert próprio do ambiente: 400 com a mensagem do catálogo.
func TestDomainsRefusedByCustomCert(t *testing.T) {
	if got := errStatus(&swarm.CertError{Reason: "domains-not-covered", Detail: "qa.example.org"}); got != 400 {
		t.Fatalf("status = %d", got)
	}
	if m := errMsg("en", &swarm.CertError{Reason: "domains-not-covered", Detail: "qa.example.org"}); !strings.Contains(m, "dokk certs") || !strings.Contains(m, "qa.example.org") {
		t.Fatalf("mensagem = %q", m)
	}
}

// Salvar porta ou domínios já aparece na leitura seguinte (a UI relê a app
// logo depois do PUT; com o snapshot antigo o campo voltava ao valor velho).
func TestRoutingWriteIsVisibleAtOnce(t *testing.T) {
	mux, run, _, _ := apiFixture(t)
	call(mux, "GET", "/api/apps/web?env=qa", "") // primeira coleta
	qa := strings.Replace(svc("qa", "n1"), `"dokk.image"`, `"dokk.port":"8080","dokk.domains":"qa.example.com","dokk.image"`, 1)
	run.mu.Lock()
	run.rules["docker service inspect web-prod web-qa"] = "[" + svc("prod", "") + "," + qa + "]"
	run.rules["docker service inspect web-qa"] = "[" + qa + "]"
	run.mu.Unlock()
	read := func() (out struct {
		App    struct{ Domains []string }
		Detail struct{ Port int }
	}) {
		json.Unmarshal(call(mux, "GET", "/api/apps/web?env=qa", "").Body.Bytes(), &out)
		return out
	}
	if w := call(mux, "PUT", "/api/apps/web/port?env=qa", `{"port":8080}`); w.Code != 200 {
		t.Fatalf("port = %d %s", w.Code, w.Body)
	}
	if got := read(); got.Detail.Port != 8080 {
		t.Errorf("porta logo depois do PUT = %d", got.Detail.Port)
	}
	if w := call(mux, "PUT", "/api/apps/web/domains?env=qa", `{"domains":["qa.example.com"]}`); w.Code != 200 {
		t.Fatalf("domains = %d %s", w.Code, w.Body)
	}
	if got := read(); len(got.App.Domains) != 1 || got.App.Domains[0] != "qa.example.com" {
		t.Errorf("domínios logo depois do PUT = %v", got.App.Domains)
	}
}

// Editar variável é sempre ação acompanhada (202): espera o rollout e, se o
// Swarm reverter, termina com erro, o valor antigo continua e a tentativa
// fica no histórico sem o valor. O "restart" opcional não existe mais.
func TestConfigWaitsForRollout(t *testing.T) {
	mux, run, actions, client := apiFixture(t)
	qa := swarm.Ref{App: "web", Env: "qa"}
	run.mu.Lock()
	run.rules["docker service ps"] = "t1 Running 1 minute ago\n"
	run.mu.Unlock()
	for _, c := range []struct{ method, path, body string }{
		{"PUT", "/api/apps/web/config/KEY?env=qa", `{"value":"1"}`},
		{"DELETE", "/api/apps/web/config/KEY?env=qa&restart=0", ``},
	} {
		w := call(mux, c.method, c.path, c.body)
		if w.Code != 202 || !strings.Contains(w.Body.String(), `"name":"config"`) {
			t.Fatalf("%s %s = %d %s", c.method, c.path, w.Code, w.Body)
		}
		if a := waitAction(t, actions, qa); a.Error != "" {
			t.Fatalf("%s: %s", c.method, a.Error)
		}
	}
	if len(run.called("service update", "--detach=false")) != 2 || len(run.called("service update", "--detach ")) != 0 {
		t.Errorf("update sem esperar o rollout: %v", run.called("service update"))
	}

	// O Swarm reverte: a spec volta à anterior (WHO=qa) com UpdateStatus de rollback.
	rolled := strings.TrimSuffix(svc("qa", "n1"), "}") + `,"UpdateStatus":{"State":"rollback_completed","StartedAt":"2026-01-02T00:00:00Z","Message":"rollback completed"}}`
	run.mu.Lock()
	run.on = func(cmd string) {
		if strings.HasPrefix(cmd, "docker service update") {
			run.rules["docker service inspect web-qa"] = "[" + rolled + "]"
		}
	}
	run.mu.Unlock()
	if w := call(mux, "PUT", "/api/apps/web/config/WHO?env=qa", `{"value":"s3cret"}`); w.Code != 202 {
		t.Fatalf("PUT = %d %s", w.Code, w.Body)
	}
	a := waitAction(t, actions, qa)
	if !strings.Contains(a.Error, "previous version keeps running") || strings.Contains(a.Error, "s3cret") {
		t.Errorf("erro da ação = %q", a.Error)
	}
	if w := call(mux, "GET", "/api/apps/web/config?env=qa", ""); !strings.Contains(w.Body.String(), `"WHO":"qa"`) || strings.Contains(w.Body.String(), "s3cret") {
		t.Errorf("config depois do rollback = %s", w.Body)
	}
	var hist map[string][]swarm.Deploy
	b, _ := os.ReadFile(filepath.Join(client.DataDir, "deploys.json"))
	json.Unmarshal(b, &hist)
	if last := hist["web-qa"][len(hist["web-qa"])-1]; last.Kind != "config" || last.Status != "failed" || last.By != "edu" || !strings.HasPrefix(last.Log, "WHO: ") || strings.Contains(string(b), "s3cret") {
		t.Errorf("registro da tentativa = %+v", last)
	}
	var d struct {
		Detail struct{ Builds []swarm.Build }
	}
	json.Unmarshal(call(mux, "GET", "/api/apps/web?env=qa", "").Body.Bytes(), &d)
	if len(d.Detail.Builds) == 0 || d.Detail.Builds[0].Kind != "config" || d.Detail.Builds[0].Status != "failed" {
		t.Errorf("builds = %+v", d.Detail.Builds)
	}
}
