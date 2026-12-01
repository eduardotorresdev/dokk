package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"dokk/swarm"
)

var writeRoute = regexp.MustCompile(`mux\.HandleFunc\("((?:POST|PUT|DELETE) /api/(?:apps|networks)[^"]*)"`)

// Toda rota de escrita registrada (lida do código: rota nova sem caso aqui
// quebra o teste) que aceita ambiente, pela query ou pelo corpo, chega em
// web-qa quando o pedido diz qa, e nunca em web-prod.
func TestEveryEnvWriteRouteHitsQA(t *testing.T) {
	mux, run, actions, client := apiFixture(t)
	qa := swarm.Ref{App: "web", Env: "qa"}
	// qa sem task rodando (o /deploy recusa app saudável) e com domínio (cert).
	qaSvc := strings.Replace(svc("qa", "n1"), `"dokk.image"`, `"dokk.domains":"qa.example.com","dokk.image"`, 1)
	run.mu.Lock()
	run.rules["docker service ls"] = "web-prod 1/1\nweb-qa 0/0\n"
	run.rules["docker service inspect web-prod web-qa"] = "[" + svc("prod", "") + "," + qaSvc + "]"
	run.rules["docker service inspect web-qa"] = "[" + qaSvc + "]"
	run.mu.Unlock()
	a, err := newAuth(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var execOn []swarm.Ref
	mon := swarm.NewMonitor(client, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mon.Run(ctx)
	execRoutes(context.Background(), mux, a, lookupApp(mon), func(_ context.Context, _ string, r swarm.Ref, _ string, _ []string) (swarm.ExecResult, error) {
		execOn = append(execOn, r)
		return swarm.ExecResult{}, nil
	})
	crt, key := selfSigned(t, "qa.example.com", time.Now().Add(time.Hour))
	pair, _ := json.Marshal(map[string]string{"cert": string(crt), "key": string(key)})
	certFile := func(env string) bool {
		_, err := os.Stat(filepath.Join(client.DataDir, "caddy", "certs", "web-"+env+".crt"))
		return err == nil
	}
	mtlsBody, _ := json.Marshal(map[string]any{"ca": testClientCA(t, "BB Root", time.Now().Add(time.Hour)), "paths": []string{"/api/pagamentos/"}})
	mtlsOn := func(env string) bool {
		info, err := client.ShowMTLS(context.Background(), swarm.Ref{App: "web", Env: env})
		return err == nil && info.Enabled
	}
	bodyLimitOn := func(env string) bool {
		info, err := client.ShowBodyLimit(context.Background(), swarm.Ref{App: "web", Env: env})
		return err == nil && info.Enabled && info.Bytes == 50<<20
	}
	accessOn := func(env string) bool {
		info, err := client.ShowAccessLog(context.Background(), swarm.Ref{App: "web", Env: env})
		return err == nil && info.Enabled
	}
	docker := func(parts ...string) func() bool {
		return func() bool { return len(run.called(parts...)) > 0 }
	}
	logOverride := func(r swarm.Ref) bool {
		p, err := client.LogPolicy(r)
		return err == nil && p.Override
	}
	type req struct {
		method, path, body string
		hit                func() bool // prova de que chegou em qa
	}
	// Padrão registrado → pedidos com env=qa (query e, onde existe, corpo).
	cases := map[string][]req{
		"POST /api/apps":                       {{"POST", "/api/apps?env=qa", `{"name":"api"}`, docker("service create", "--name api-qa")}},
		"PUT /api/apps/{name}/config/{key}":    {{"PUT", "/api/apps/web/config/KEY?env=qa", `{"value":"1"}`, docker("service update", "--env-add KEY=1", " web-qa")}},
		"DELETE /api/apps/{name}/config/{key}": {{"DELETE", "/api/apps/web/config/WHO?env=qa", ``, docker("service update", "--env-rm WHO", " web-qa")}},
		"POST /api/apps/{name}/rollback":       {{"POST", "/api/apps/web/rollback?env=qa", `{"version":"v1"}`, docker("service update", "--image nginx:0", " web-qa")}},
		"PUT /api/apps/{name}/domains":         {{"PUT", "/api/apps/web/domains?env=qa", `{"domains":["qa.example.com"]}`, docker("service update", "dokk.domains=qa.example.com", " web-qa")}},
		"PUT /api/apps/{name}/port":            {{"PUT", "/api/apps/web/port?env=qa", `{"port":8080}`, docker("service update", "dokk.port=8080", " web-qa")}},
		"PUT /api/apps/{name}/port-timeout":    {{"PUT", "/api/apps/web/port-timeout?env=qa", `{"timeout":"90s"}`, docker("service update", "dokk.port-timeout=90s", " web-qa")}},
		// Registradas nesta ordem: o DELETE só prova algo depois do PUT ter dado override em qa.
		"PUT /api/apps/{name}/logs/policy":    {{"PUT", "/api/apps/web/logs/policy?env=qa", `{"maxAge":"30d"}`, func() bool { return logOverride(qa) && !logOverride(swarm.Ref{App: "web", Env: "prod"}) }}},
		"DELETE /api/apps/{name}/logs/policy": {{"DELETE", "/api/apps/web/logs/policy?env=qa", ``, func() bool { return !logOverride(qa) }}},
		"PUT /api/apps/{name}/cert":           {{"PUT", "/api/apps/web/cert?env=qa", string(pair), func() bool { return certFile("qa") }}},
		"DELETE /api/apps/{name}/cert":        {{"DELETE", "/api/apps/web/cert?env=qa", ``, func() bool { return !certFile("qa") }}},
		"PUT /api/apps/{name}/body-limit":     {{"PUT", "/api/apps/web/body-limit?env=qa", `{"size":"50MB"}`, func() bool { return bodyLimitOn("qa") && !bodyLimitOn("prod") }}},
		"DELETE /api/apps/{name}/body-limit":  {{"DELETE", "/api/apps/web/body-limit?env=qa", ``, func() bool { return !bodyLimitOn("qa") }}},
		"PUT /api/apps/{name}/access-log":     {{"PUT", "/api/apps/web/access-log?env=qa", `{"paths":["/api/pagamentos/"]}`, func() bool { return accessOn("qa") && !accessOn("prod") }}},
		"DELETE /api/apps/{name}/access-log":  {{"DELETE", "/api/apps/web/access-log?env=qa", ``, func() bool { return !accessOn("qa") }}},
		"PUT /api/apps/{name}/mtls":           {{"PUT", "/api/apps/web/mtls?env=qa", string(mtlsBody), func() bool { return mtlsOn("qa") && !mtlsOn("prod") }}},
		"DELETE /api/apps/{name}/mtls":        {{"DELETE", "/api/apps/web/mtls?env=qa", ``, func() bool { return !mtlsOn("qa") }}},
		"PUT /api/apps/{name}/mounts":         {{"PUT", "/api/apps/web/mounts?env=qa", `{"mounts":[{"host":"data","container":"/data"}]}`, docker("service update", "--mount-add", " web-qa")}},
		"POST /api/apps/{name}/install":       {{"POST", "/api/apps/web/install?env=qa", `{"image":"nginx:2"}`, docker("service update", "--image nginx:2", " web-qa")}},
		"POST /api/apps/{name}/deploy":        {{"POST", "/api/apps/web/deploy?env=qa", `{"image":"nginx:9"}`, docker("service update", "--image nginx:9", " web-qa")}},
		"POST /api/apps/{name}/exec":          {{"POST", "/api/apps/web/exec?env=qa", `{"cmd":["true"]}`, func() bool { return len(execOn) == 1 && execOn[0] == qa }}},
		"POST /api/apps/{name}/{action}": {
			{"POST", "/api/apps/web/restart?env=qa", ``, docker("service update", "--force", " web-qa")},
			{"POST", "/api/apps/web/start?env=qa", ``, docker("service update", "--replicas 1", " web-qa")},
			{"POST", "/api/apps/web/stop?env=qa", ``, docker("service update", "--replicas 0", " web-qa")},
		},
		"POST /api/networks/{name}/connect": {
			{"POST", "/api/networks/free/connect?env=qa", `{"app":"web"}`, docker("service update", "--network-add free", " web-qa")},
			{"POST", "/api/networks/free/connect", `{"app":"web","env":"qa"}`, func() bool { return len(run.called("service update", "--network-add free", " web-qa")) == 2 }},
			{"POST", "/api/networks/free/connect?env=qa", `{"app":"web","env":"qa"}`, func() bool { return len(run.called("service update", "--network-add free", " web-qa")) == 3 }},
		},
		"POST /api/networks/{name}/disconnect": {
			{"POST", "/api/networks/shared/disconnect?env=qa", `{"app":"web"}`, docker("service update", "--network-rm shared", " web-qa")},
			{"POST", "/api/networks/shared/disconnect", `{"app":"web","env":"qa"}`, func() bool { return len(run.called("service update", "--network-rm shared", " web-qa")) == 2 }},
		},
		// Por último: o ambiente vem no caminho.
		"DELETE /api/apps/{name}/envs/{env}": {{"DELETE", "/api/apps/web/envs/qa", `{"confirm":"web-qa"}`, docker("docker service rm web-qa")}},
	}
	// Rotas de escrita sem ambiente para escolher, com o motivo.
	noEnv := map[string]string{
		"POST /api/apps/{name}/envs":   "cria o ambiente nomeado no corpo",
		"POST /api/apps/{name}/rename": "vale para a app inteira",
		"DELETE /api/apps/{name}":      "vale para a app inteira",
		"POST /api/networks":           "rede não tem ambiente",
		"DELETE /api/networks/{name}":  "rede não tem ambiente",
	}
	var order []string
	for _, f := range []string{"main.go", "app_exec.go"} {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range writeRoute.FindAllStringSubmatch(string(src), -1) {
			if _, ok := cases[m[1]]; !ok && noEnv[m[1]] == "" {
				t.Errorf("rota %q sem caso neste teste (nem motivo em noEnv)", m[1])
			}
			if m[1] != "DELETE /api/apps/{name}/envs/{env}" && cases[m[1]] != nil {
				order = append(order, m[1])
			}
		}
	}
	if len(order) != len(cases)-1 {
		t.Fatalf("casos de rotas que não existem mais: %d registradas, %d casos", len(order), len(cases)-1)
	}
	for _, pattern := range append(order, "DELETE /api/apps/{name}/envs/{env}") {
		for _, c := range cases[pattern] {
			w := call(mux, c.method, c.path, c.body)
			if w.Code != 200 && w.Code != 201 && w.Code != 202 {
				t.Fatalf("%s %s = %d %s", c.method, c.path, w.Code, w.Body)
			}
			if w.Code == 202 && pattern != "DELETE /api/apps/{name}/envs/{env}" {
				if a := waitAction(t, actions, qa); a.Error != "" {
					t.Fatalf("%s %s: %s", c.method, c.path, a.Error)
				}
			}
			for i := 0; !c.hit(); i++ {
				if i > 6000 {
					t.Fatalf("%s %s %s não chegou em qa: %v", c.method, c.path, c.body, run.called("docker service"))
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	}
	// Conflito entre query e corpo é recusado, não resolvido para um dos dois.
	for _, p := range []string{"/api/networks/free/connect?env=qa", "/api/networks/shared/disconnect?env=qa"} {
		if w := call(mux, "POST", p, `{"app":"web","env":"prod"}`); w.Code != 400 {
			t.Errorf("%s: env da query diferente do corpo = %d %s", p, w.Code, w.Body)
		}
	}
	for _, write := range []string{"service update", "service rm", "service create", "service rollback"} {
		for _, name := range []string{"web-prod", "api-prod"} {
			if hit := run.called(write, name); len(hit) > 0 {
				t.Errorf("prod foi tocado: %v", hit)
			}
		}
	}
	if certFile("prod") || actions.get(swarm.Ref{App: "web", Env: "prod"}) != nil {
		t.Error("cert ou ação de qa apareceu em prod")
	}
}

func TestStrictBodies(t *testing.T) {
	mux, run, _, _ := apiFixture(t)
	for _, c := range []struct{ method, path, body string }{
		{"PUT", "/api/apps/web/port", `{"port":8080,"environment":"qa"}`},
		{"POST", "/api/networks/free/connect", `{"app":"web","environment":"qa"}`},
		{"POST", "/api/apps", `{"name":"api","ssl":true}`},
		{"DELETE", "/api/apps/web", `{"confirm":"web","force":true}`},
	} {
		w := call(mux, c.method, c.path, c.body)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "unknown field") {
			t.Errorf("%s %s %s = %d %s", c.method, c.path, c.body, w.Code, w.Body)
		}
	}
	if hit := append(run.called("service update"), run.called("service create")...); len(hit) > 0 {
		t.Errorf("pedido com campo desconhecido chegou no docker: %v", hit)
	}
}

// As rotas de certificado passam pelo middleware de verdade: sem sessão nem
// token, 401; escrita sem o cabeçalho da UI, 403.
func TestCertRoutesRequireAuth(t *testing.T) {
	mux, _, _, client := apiFixture(t)
	a, err := newAuth(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := sameOrigin(a.middleware(mux))
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		for hdr, want := range map[string]int{"1": 401, "": 403} {
			if method == "GET" {
				want = 401
			}
			r := httptest.NewRequest(method, "/api/apps/web/cert", strings.NewReader(`{"cert":"x","key":"y"}`))
			r.Header.Set("X-Dokk", hdr)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != want {
				t.Errorf("%s /cert (X-Dokk=%q) sem login = %d, quer %d", method, hdr, w.Code, want)
			}
		}
	}
	if files, _ := filepath.Glob(filepath.Join(client.DataDir, "caddy", "certs", "*")); len(files) != 0 {
		t.Errorf("cert gravado sem login: %v", files)
	}
}

// App removida e recriada com o mesmo nome (e ambiente removido e recriado):
// nada da anterior aparece na nova: variáveis, histórico, builds, ação.
func TestRecreateDoesNotLeakPreviousApp(t *testing.T) {
	mux, run, actions, client := apiFixture(t)
	putDoc(t, client.DataDir, "deploys", `{"web-prod":[{"id":"p1","image":"nginx:0","kind":"install","status":"succeeded"}],"web-qa":[{"id":"v1","image":"nginx:0","kind":"install","status":"succeeded"}]}`)
	fresh := func(env string) string {
		return `{"ID":"new-` + env + `","Spec":{"Name":"web-` + env + `","Labels":{"dokk.app":"web","dokk.env":"` + env + `"},"TaskTemplate":{"ContainerSpec":{"Env":["FRESH=1"]}}}}`
	}
	clean := func(what, env string) {
		t.Helper()
		if w := call(mux, "GET", "/api/apps/web/config?env="+env, ""); w.Code != 200 || strings.Contains(w.Body.String(), "WHO") || !strings.Contains(w.Body.String(), "FRESH") {
			t.Errorf("%s: config = %d %s", what, w.Code, w.Body)
		}
		var d struct {
			Action *Action
			Detail struct {
				Builds     []swarm.Build
				ConfigKeys []string `json:"config-keys"`
			}
		}
		json.Unmarshal(call(mux, "GET", "/api/apps/web?env="+env, "").Body.Bytes(), &d)
		if d.Action != nil || len(d.Detail.Builds) != 0 || strings.Join(d.Detail.ConfigKeys, ",") != "FRESH" {
			t.Errorf("%s: detalhe = %+v", what, d)
		}
		if w := call(mux, "GET", "/api/apps/web/versions?env="+env, ""); strings.TrimSpace(w.Body.String()) != "[]" {
			t.Errorf("%s: versions = %s", what, w.Body)
		}
	}

	// Ambiente: qa tem variável, histórico e uma ação terminada.
	if w := call(mux, "POST", "/api/apps/web/restart?env=qa", ""); w.Code != 202 {
		t.Fatalf("restart = %d", w.Code)
	}
	waitAction(t, actions, swarm.Ref{App: "web", Env: "qa"})
	if w := call(mux, "GET", "/api/apps/web/config?env=qa", ""); !strings.Contains(w.Body.String(), `"WHO":"qa"`) {
		t.Fatalf("config antes = %s", w.Body)
	}
	if w := call(mux, "DELETE", "/api/apps/web/envs/qa", `{"confirm":"web-qa"}`); w.Code != 202 {
		t.Fatalf("remove env = %d %s", w.Code, w.Body)
	}
	for i := 0; call(mux, "GET", "/api/apps/web?env=qa", "").Code != 404; i++ {
		if i > 6000 {
			t.Fatal("qa não saiu")
		}
		time.Sleep(10 * time.Millisecond)
	}
	run.mu.Lock()
	run.rules["docker service ls"] = "web-prod 1/1\n"
	run.rules["docker service inspect web-qa"] = "ERR:no such service"
	run.on = func(cmd string) {
		if strings.HasPrefix(cmd, "docker service create") && strings.Contains(cmd, "--name web-qa") {
			run.rules["docker service ls"] = "web-prod 1/1\nweb-qa 0/0\n"
			run.rules["docker service inspect web-qa"] = "[" + fresh("qa") + "]"
			run.rules["docker service inspect web-prod web-qa"] = "[" + svc("prod", "") + "," + fresh("qa") + "]"
		}
		if strings.HasPrefix(cmd, "docker service create") && strings.Contains(cmd, "--name web-prod") {
			run.rules["docker service ls"] = "web-prod 0/0\n"
			run.rules["docker service inspect web-prod"] = "[" + fresh("prod") + "]"
		}
	}
	run.mu.Unlock()
	if w := call(mux, "POST", "/api/apps/web/envs", `{"name":"qa"}`); w.Code != 201 {
		t.Fatalf("recriar qa = %d %s", w.Code, w.Body)
	}
	clean("ambiente recriado", "qa")

	// App inteira.
	if w := call(mux, "POST", "/api/apps/web/restart", ""); w.Code != 202 {
		t.Fatalf("restart = %d", w.Code)
	}
	waitAction(t, actions, swarm.Ref{App: "web", Env: "prod"})
	if w := call(mux, "DELETE", "/api/apps/web", `{"confirm":"web"}`); w.Code != 202 {
		t.Fatalf("destroy = %d %s", w.Code, w.Body)
	}
	for i := 0; call(mux, "GET", "/api/apps/web", "").Code != 404; i++ {
		if i > 6000 {
			t.Fatal("web não saiu")
		}
		time.Sleep(10 * time.Millisecond)
	}
	run.mu.Lock()
	run.rules["docker service ls"] = ""
	run.rules["docker service inspect web-prod"] = "ERR:no such service"
	run.mu.Unlock()
	if w := call(mux, "POST", "/api/apps", `{"name":"web"}`); w.Code != 201 {
		t.Fatalf("recriar web = %d %s", w.Code, w.Body)
	}
	clean("app recriada", "prod")
}

// Variável numa app parada: a ação termina bem e diz que o valor ficou
// gravado sem ser testado. E o start que falha depois não fala de versão
// anterior no ar.
func TestConfigOnStoppedAppSaysNotTried(t *testing.T) {
	mux, run, actions, _ := apiFixture(t)
	run.mu.Lock()
	run.rules["docker service ls"] = "web-prod 1/1\nweb-qa 0/0\n"
	run.mu.Unlock()
	call(mux, "POST", "/api/apps/web/restart", "") // a ação termina com Poke: nova coleta
	waitAction(t, actions, swarm.Ref{App: "web", Env: "prod"})
	for i := 0; ; i++ {
		var d struct{ App swarm.AppWithHistory }
		json.Unmarshal(call(mux, "GET", "/api/apps/web?env=qa", "").Body.Bytes(), &d)
		if d.App.Checks.Status == swarm.StatusSuspended {
			break
		}
		if i > 6000 {
			t.Fatal("qa não ficou parada")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if w := call(mux, "PUT", "/api/apps/web/config/KEY?env=qa", `{"value":"1"}`); w.Code != 202 {
		t.Fatalf("PUT = %d %s", w.Code, w.Body)
	}
	if a := waitAction(t, actions, swarm.Ref{App: "web", Env: "qa"}); a.Error != "" || !strings.Contains(a.Note, "without being tried") {
		t.Fatalf("ação = %+v", a)
	}
	// Em prod (no ar) não há aviso.
	run.mu.Lock()
	run.rules["docker service ps"] = "t1 Running 1 minute ago\n"
	run.mu.Unlock()
	call(mux, "PUT", "/api/apps/web/config/KEY", `{"value":"1"}`)
	if a := waitAction(t, actions, swarm.Ref{App: "web", Env: "prod"}); a.Error != "" || a.Note != "" {
		t.Fatalf("ação em prod = %+v", a)
	}
	for _, lang := range langs {
		if m := errMsg(lang, &swarm.DeployFailedError{Service: "web-qa", Message: "x"}); strings.Contains(m, "keeps running") || strings.Contains(m, "continua no ar") || strings.Contains(m, "sigue en") {
			t.Errorf("%s: start que falha fala de versão anterior no ar: %q", lang, m)
		}
		if m := errMsg(lang, &swarm.ConfigStoredError{Keys: []string{"A"}, Message: "x"}); !strings.Contains(m, "A") || m == (&swarm.ConfigStoredError{Keys: []string{"A"}, Message: "x"}).Error() {
			t.Errorf("%s: sem tradução: %q", lang, m)
		}
	}
	if errStatus(&swarm.DomainInUseError{}) != 409 || errStatus(&swarm.ConfigStoredError{}) != 422 {
		t.Error("status dos erros novos")
	}
}

// Rename que deu certo não deixa ação antiga: nem a de um rename anterior
// que falhou guardada no nome novo, nem as dos ambientes do nome antigo.
func TestRenameClearsStaleActions(t *testing.T) {
	mux, _, actions, _ := apiFixture(t)
	stale := &Action{Name: "rename", Error: "falhou antes", FinishedAt: time.Now()}
	actions.last[swarm.Ref{App: "site", Env: "qa"}] = stale
	actions.last[swarm.Ref{App: "site", Env: "prod"}] = stale
	actions.last[swarm.Ref{App: "web", Env: "qa"}] = &Action{Name: "restart", Error: "x"}
	if w := call(mux, "POST", "/api/apps/web/rename", `{"to":"site"}`); w.Code != 202 {
		t.Fatalf("rename = %d %s", w.Code, w.Body)
	}
	if a := waitAction(t, actions, swarm.Ref{App: "site", Env: "prod"}); a.Error != "" {
		t.Fatalf("ação do rename = %+v", a)
	}
	for _, r := range []swarm.Ref{{App: "site", Env: "qa"}, {App: "web", Env: "qa"}, {App: "web", Env: "prod"}} {
		if a := actions.get(r); a != nil {
			t.Errorf("ação antiga em %v: %+v", r, a)
		}
	}
}
