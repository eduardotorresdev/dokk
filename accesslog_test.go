package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dokk/client"
	"dokk/swarm"
)

// sendCaddyLine acrescenta uma linha ao arquivo do log de acesso, como o Caddy.
func sendCaddyLine(t *testing.T, sc *swarm.Client, svc, method, uri string, status int, extra string) {
	t.Helper()
	app, env, _ := strings.Cut(svc, "-")
	dir := sc.AccessDir(swarm.Ref{App: app, Env: env})
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "access.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fmt.Fprintf(f, `{"level":"info","ts":%f,"logger":"http.log.access.dokk_acc_%s","msg":"handled request","request":{"remote_ip":"10.9.8.7","method":%q,"uri":%q},"duration":0.002,"size":99,"status":%d%s}`+"\n",
		float64(time.Now().UnixNano())/1e9, svc, method, uri, status, extra)
}

func TestAccessLogAPIPolicyAndRead(t *testing.T) {
	for m, want := range map[string]access{"GET /api/apps/{name}/access-log": accAppOperate, "PUT /api/apps/{name}/access-log": accAppOperate, "DELETE /api/apps/{name}/access-log": accAppOperate, "GET /api/apps/{name}/access-log/lines": accAppView} {
		if routePolicy[m] != want {
			t.Errorf("%s = %v, quer %v", m, routePolicy[m], want)
		}
	}
	mux, _, _, sc := apiFixture(t)
	t.Cleanup(sc.StopAccessCollector)
	if w := call(mux, "GET", "/api/apps/web/access-log", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":false`) {
		t.Fatalf("GET desligado = %d %s", w.Code, w.Body)
	}
	for name, body := range map[string]string{"caminho ruim": `{"paths":["/a/*"]}`, "campo estranho": `{"paths":[],"body":true}`} {
		if w := call(mux, "PUT", "/api/apps/web/access-log", body); w.Code != 400 {
			t.Errorf("%s = %d %s", name, w.Code, w.Body)
		}
	}
	if w := call(mux, "PUT", "/api/apps/web/access-log", `{"paths":["/api/pagamentos/"]}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":true`) {
		t.Fatalf("PUT = %d %s", w.Code, w.Body)
	}
	sendCaddyLine(t, sc, "web-prod", "POST", "/api/pagamentos/x?token=SEGREDO", 403, `,"verify":"NONE"`)
	sendCaddyLine(t, sc, "web-prod", "GET", "/hook", 200, ``)
	sendCaddyLine(t, sc, "web-qa", "GET", "/qa", 200, ``) // outro ambiente, log desligado nele: ignorada
	sc.AccessSync()
	w := call(mux, "GET", "/api/apps/web/access-log/lines", "")
	var view swarm.AccessView
	if json.Unmarshal(w.Body.Bytes(), &view) != nil || w.Code != 200 || len(view.Lines) != 2 || strings.Contains(w.Body.String(), "SEGREDO") {
		t.Fatalf("lines = %d %s", w.Code, w.Body)
	}
	// As duas chegam por conexões diferentes: a ordem entre elas não é fixa.
	byPath := map[string]swarm.AccessLine{}
	for _, l := range view.Lines {
		byPath[l.Path] = l
	}
	if l := byPath["/api/pagamentos/x"]; l.Status != 403 || l.Verify != "NONE" || byPath["/hook"].Status != 200 {
		t.Fatalf("linhas: %s", w.Body)
	}
	if view.Policy.MaxAge == "" || view.Size == 0 {
		t.Errorf("política/espaço: %+v", view)
	}
	var f swarm.AccessView
	if w = call(mux, "GET", "/api/apps/web/access-log/lines?path=/hook&path=/nada", ""); json.Unmarshal(w.Body.Bytes(), &f) != nil || len(f.Lines) != 1 || f.Lines[0].Path != "/hook" {
		t.Errorf("filtro = %d %s", w.Code, w.Body)
	}
	for name, q := range map[string]string{"path ruim": "?path=/a/*", "cursor ruim": "?before=zz"} {
		if w = call(mux, "GET", "/api/apps/web/access-log/lines"+q, ""); w.Code != 400 {
			t.Errorf("%s = %d %s", name, w.Code, w.Body)
		}
	}
	if w = call(mux, "GET", "/api/apps/ghost/access-log/lines", ""); w.Code != 404 {
		t.Errorf("app inexistente = %d", w.Code)
	}
	if w = call(mux, "DELETE", "/api/apps/web/access-log", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":false`) {
		t.Errorf("DELETE = %d %s", w.Code, w.Body)
	}
	// Desligado: o que já estava gravado continua legível; o novo não entra.
	sendCaddyLine(t, sc, "web-prod", "GET", "/depois", 200, ``)
	sc.AccessSync()
	if w = call(mux, "GET", "/api/apps/web/access-log/lines", ""); json.Unmarshal(w.Body.Bytes(), &f) != nil || len(f.Lines) != 2 {
		t.Errorf("depois de desligar: %s", w.Body)
	}
}

func TestAccessLogCLIAndMCP(t *testing.T) {
	mux, _, _, sc := apiFixture(t)
	t.Cleanup(sc.StopAccessCollector)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	run := func(args ...string) cliRun {
		var out, errb bytes.Buffer
		c := &cli{stdout: &out, stderr: &errb, stdin: strings.NewReader(""), out: term{now: fixedNow}, err: term{now: fixedNow},
			newClient: func() (*client.Client, error) { return &client.Client{URL: srv.URL, Token: "t"}, nil }}
		code := c.main(context.Background(), args)
		return cliRun{out.String(), errb.String(), code}
	}
	if r := run("proxy", "access-log", "web", "on", "--path", "/api/pagamentos/", "--path", "/hook", "--env", "qa"); r.code != 0 || !strings.Contains(r.stdout, "/api/pagamentos/ /hook") {
		t.Fatalf("on: %+v", r)
	}
	if r := run("proxy", "access-log", "web", "show", "--env", "qa", "--json"); r.code != 0 || !strings.Contains(r.stdout, `"enabled": true`) {
		t.Errorf("show: %+v", r)
	}
	if r := run("proxy", "access-log", "web", "show"); !strings.Contains(r.stdout, "desligado") {
		t.Errorf("show em prod: %+v", r)
	}
	sendCaddyLine(t, sc, "web-qa", "POST", "/api/pagamentos/1", 413, `,"verify":"SUCCESS","subject":"CN=api.webhook.bb.com.br"`)
	sendCaddyLine(t, sc, "web-qa", "GET", "/hook/2", 200, ``)
	sc.AccessSync()
	if r := run("logs", "web", "--access", "--env", "qa"); r.code != 0 || !strings.Contains(r.stdout, "POST /api/pagamentos/1 413") || !strings.Contains(r.stdout, "verify=SUCCESS") || !strings.Contains(r.stdout, "subject=CN=api.webhook.bb.com.br") || !strings.Contains(r.stdout, "10.9.8.7") {
		t.Errorf("logs --access: %+v", r)
	}
	if r := run("logs", "web", "--access", "--path", "/hook", "--env", "qa", "-n", "1"); r.code != 0 || strings.Contains(r.stdout, "pagamentos") || !strings.Contains(r.stdout, "/hook/2") {
		t.Errorf("--path: %+v", r)
	}
	if r := run("logs", "web", "--path", "/hook", "--env", "qa"); r.code != 2 {
		t.Errorf("--path sem --access: %+v", r)
	}
	for name, args := range map[string][]string{"sem estado": {"proxy", "access-log", "web"}, "estado ruim": {"proxy", "access-log", "web", "talvez"}, "path no off": {"proxy", "access-log", "web", "off", "--path", "/a"}, "caminho ruim": {"proxy", "access-log", "web", "on", "--path", "a*"}} {
		if r := run(args...); r.code != 2 {
			t.Errorf("%s: %+v", name, r)
		}
	}

	tool := func(id int, name string, args map[string]any) (string, bool) {
		args["app"], args["env"] = "web", "qa"
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
		r := byID(mcpRun(t, &mcpServer{client: &client.Client{URL: srv.URL, Token: "t"}}, string(b)), float64(id))["result"].(map[string]any)
		return r["content"].([]any)[0].(map[string]any)["text"].(string), r["isError"] == true
	}
	if txt, isErr := tool(1, "app_access_log", map[string]any{"paths": []string{"/api/pagamentos/"}}); isErr || !strings.Contains(txt, "413") || strings.Contains(txt, "/hook/2") {
		t.Errorf("app_access_log = %q", txt)
	}
	if txt, isErr := tool(2, "app_logs", map[string]any{"access": true}); isErr || !strings.Contains(txt, "/hook/2") {
		t.Errorf("app_logs access = %q", txt)
	}
	if txt, isErr := tool(3, "show_access_log", map[string]any{}); isErr || !strings.Contains(txt, "ligado em /api/pagamentos/ /hook") {
		t.Errorf("show_access_log = %q", txt)
	}
	if txt, isErr := tool(4, "remove_access_log", map[string]any{}); isErr || !strings.Contains(txt, "desligado") {
		t.Errorf("remove_access_log = %q", txt)
	}
	if txt, isErr := tool(5, "set_access_log", map[string]any{"paths": []string{"/x/*"}}); !isErr || !strings.Contains(txt, "invalid path") {
		t.Errorf("set_access_log inválido = %q", txt)
	}
	if txt, isErr := tool(6, "set_access_log", map[string]any{}); isErr || !strings.Contains(txt, "a app toda") {
		t.Errorf("set_access_log sem paths = %q", txt)
	}
}
