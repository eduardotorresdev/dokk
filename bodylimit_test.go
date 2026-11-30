package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"dokk/client"
	"dokk/swarm"
)

func TestBodyLimitRoutesAndPolicy(t *testing.T) {
	for _, m := range []string{"GET", "PUT", "DELETE"} {
		if got := routePolicy[m+" /api/apps/{name}/body-limit"]; got != accAppOperate {
			t.Errorf("%s /body-limit = %v, quer operar a app", m, got)
		}
	}
	mux, _, _, sc := apiFixture(t)
	if w := call(mux, "GET", "/api/apps/web/body-limit", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":false`) || !strings.Contains(w.Body.String(), "no limit") {
		t.Fatalf("GET padrão = %d %s", w.Code, w.Body)
	}
	if w := call(mux, "PUT", "/api/apps/web/body-limit", `{"size":"50MB"}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"bytes":52428800`) || !strings.Contains(w.Body.String(), `"size":"50MB"`) {
		t.Fatalf("PUT = %d %s", w.Code, w.Body)
	}
	if info, _ := sc.ShowBodyLimit(t.Context(), swarm.Ref{App: "web", Env: "prod"}); info.Bytes != 50<<20 {
		t.Fatalf("não gravou: %+v", info)
	}
	for name, tc := range map[string]struct {
		body string
		want string
	}{
		"tamanho ruim":   {`{"size":"muito"}`, "invalid body limit"},
		"pequeno demais": {`{"size":"10"}`, "invalid body limit"},
		"sem tamanho":    {`{}`, "invalid request body"},
		"campo estranho": {`{"size":"1MB","per_path":1}`, "unknown field"},
		"sem corpo":      {``, "invalid request body"},
	} {
		if w := call(mux, "PUT", "/api/apps/web/body-limit", tc.body); w.Code != 400 || !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("%s = %d %s", name, w.Code, w.Body)
		}
	}
	if info, _ := sc.ShowBodyLimit(t.Context(), swarm.Ref{App: "web", Env: "prod"}); info.Bytes != 50<<20 {
		t.Fatal("um pedido recusado mudou o limite")
	}
	if w := call(mux, "PUT", "/api/apps/ghost/body-limit", `{"size":"1MB"}`); w.Code != 404 {
		t.Errorf("app inexistente = %d", w.Code)
	}
	if w := call(mux, "DELETE", "/api/apps/web/body-limit", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":false`) {
		t.Errorf("DELETE = %d %s", w.Code, w.Body)
	}
}

func TestBodyLimitCLIAndMCP(t *testing.T) {
	mux, _, _, _ := apiFixture(t)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	run := func(args ...string) cliRun {
		var out, errb bytes.Buffer
		c := &cli{stdout: &out, stderr: &errb, stdin: strings.NewReader(""), out: term{now: fixedNow}, err: term{now: fixedNow},
			newClient: func() (*client.Client, error) { return &client.Client{URL: srv.URL, Token: "t"}, nil }}
		code := c.main(context.Background(), append([]string{"proxy", "body-limit"}, args...))
		return cliRun{out.String(), errb.String(), code}
	}
	if r := run("web", "50MB", "--env", "qa"); r.code != 0 || !strings.Contains(r.stderr, "50MB") || !strings.Contains(r.stderr, "413") {
		t.Fatalf("set: %+v", r)
	}
	if r := run("show", "web", "--env", "qa"); r.code != 0 || !strings.Contains(r.stdout, "50MB") {
		t.Errorf("show: %+v", r)
	}
	if r := run("show", "web"); r.code != 0 || !strings.Contains(r.stdout, "sem limite") {
		t.Errorf("show em prod (outro ambiente): %+v", r)
	}
	if r := run("show", "web", "--env", "qa", "--json"); r.code != 0 || !strings.Contains(r.stdout, `"bytes": 52428800`) {
		t.Errorf("show --json: %+v", r)
	}
	for name, args := range map[string][]string{"tamanho ruim": {"web", "muito"}, "sem tamanho": {"web"}, "demais": {"web", "1MB", "2MB"}, "app ruim": {"Web!", "1MB"}} {
		if r := run(args...); r.code != 2 {
			t.Errorf("%s: %+v", name, r)
		}
	}
	if r := run("remove", "web", "--env", "qa"); r.code != 0 {
		t.Errorf("remove: %+v", r)
	}
	if r := run("show", "web", "--env", "qa"); !strings.Contains(r.stdout, "sem limite") {
		t.Errorf("depois de remover: %+v", r)
	}

	tool := func(id int, name string, args map[string]any) (string, bool) {
		args["app"], args["env"] = "web", "qa"
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
		r := byID(mcpRun(t, &mcpServer{client: &client.Client{URL: srv.URL, Token: "t"}}, string(b)), float64(id))["result"].(map[string]any)
		return r["content"].([]any)[0].(map[string]any)["text"].(string), r["isError"] == true
	}
	if txt, isErr := tool(1, "set_body_limit", map[string]any{"size": "10MB"}); isErr || !strings.Contains(txt, "10MB") || !strings.Contains(txt, "413") {
		t.Errorf("set_body_limit = %q", txt)
	}
	if txt, isErr := tool(2, "show_body_limit", map[string]any{}); isErr || !strings.Contains(txt, "10MB") {
		t.Errorf("show_body_limit = %q", txt)
	}
	if txt, isErr := tool(3, "set_body_limit", map[string]any{"size": "x"}); !isErr || !strings.Contains(txt, "invalid body limit") {
		t.Errorf("set_body_limit inválido = %q", txt)
	}
	if txt, isErr := tool(4, "set_body_limit", map[string]any{}); !isErr || !strings.Contains(txt, "size") {
		t.Errorf("set_body_limit sem size = %q", txt)
	}
	if txt, isErr := tool(5, "remove_body_limit", map[string]any{}); isErr || !strings.Contains(txt, "nenhum") {
		t.Errorf("remove_body_limit = %q", txt)
	}
}
