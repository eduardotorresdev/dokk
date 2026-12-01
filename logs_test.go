package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"dokk/client"
	"dokk/store"
	"dokk/swarm"
)

// seedLogs grava um segmento no formato em arquivos de antes do logs.db (a
// primeira leitura o importa): n linhas da imagem v1
// (task aaa…) e depois n da v2 (task bbb…), como fica depois de um deploy.
func seedLogs(t *testing.T, data string, ref swarm.Ref, n int) string {
	t.Helper()
	dir := filepath.Join(data, "logs", ref.App, ref.Env)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("#dokk-log 1 {}\n")
	at := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 2*n; i++ {
		task, image := strings.Repeat("a", 25), "nginx:1"
		if i >= n {
			task, image = strings.Repeat("b", 25), "nginx:2"
		}
		fmt.Fprintf(&b, "%s %s 1 %s %s n=%d\n", at.Add(time.Duration(i)*time.Second).Format("2006-01-02T15:04:05.000000000Z"), task, image, ref.Env, i)
	}
	path := filepath.Join(dir, fmt.Sprintf("%020d.log", at.UnixNano()))
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func logTexts(v swarm.LogView) string {
	var out []string
	for _, l := range v.Lines {
		out = append(out, l.Text)
	}
	return strings.Join(out, ",")
}

// C36/C40/R8: a API devolve o log persistido (com as linhas da versão
// anterior, horário, task e imagem), paginado por cursor, por ambiente, e
// sempre atrás do lookup da app.
func TestLogsRoute(t *testing.T) {
	mux, _, _, sc := apiFixture(t)
	seedLogs(t, sc.DataDir, swarm.Ref{App: "web", Env: "prod"}, 5)
	seedLogs(t, sc.DataDir, swarm.Ref{App: "web", Env: "qa"}, 1)
	get := func(path string) (swarm.LogView, int, string) {
		w := call(mux, "GET", path, "")
		var v swarm.LogView
		json.Unmarshal(w.Body.Bytes(), &v)
		return v, w.Code, w.Body.String()
	}
	v, code, body := get("/api/apps/web/logs?lines=3")
	if code != 200 || logTexts(v) != "prod n=7,prod n=8,prod n=9" || v.Before == "" {
		t.Fatalf("última página = %d %s", code, body)
	}
	if l := v.Lines[2]; l.Time != "2026-11-28T10:00:09.000000000Z" || l.Image != "nginx:2" || l.Task != strings.Repeat("b", 25) || l.Slot != "1" {
		t.Fatalf("linha sem horário/versão: %+v", l)
	}
	if v.Policy.MaxAge != "14d" || v.Policy.MaxSize != "200MB" || v.Policy.Override || v.Size < 500 {
		t.Fatalf("política e espaço: %+v %d", v.Policy, v.Size)
	}
	// "Mais antigas": a página anterior chega até a versão antiga e o começo.
	older, _, body := get("/api/apps/web/logs?lines=4&before=" + v.Before)
	if logTexts(older) != "prod n=3,prod n=4,prod n=5,prod n=6" || older.Lines[1].Image != "nginx:1" || older.Lines[2].Image != "nginx:2" {
		t.Fatalf("página anterior = %s", body)
	}
	if first, _, body := get("/api/apps/web/logs?before=" + older.Before); logTexts(first) != "prod n=0,prod n=1,prod n=2" || first.Before != "" {
		t.Fatalf("começo do log = %s", body)
	}
	if v, _, _ := get("/api/apps/web/logs?lines=50&env=qa"); logTexts(v) != "qa n=0,qa n=1" {
		t.Fatalf("qa = %+v", v.Lines)
	}
	for path, want := range map[string]int{
		"/api/apps/web/logs?lines=3&before=..%2F..%2Fauth.json:0": 400,
		"/api/apps/web/logs?lines=abc":                            400,
		"/api/apps/ghost/logs?lines=3":                            404,
		"/api/apps/web/logs?lines=3&env=stg":                      404,
		"/api/apps/web/logs?lines=3&env=..":                       400,
	} {
		if _, code, body := get(path); code != want {
			t.Errorf("%s = %d %s, quer %d", path, code, body, want)
		}
	}
}

// R3: o stream manda a última página persistida (evento history) e depois
// cada linha nova que chega ao disco.
func TestLogsStream(t *testing.T) {
	mux, _, _, sc := apiFixture(t)
	ref := swarm.Ref{App: "web", Env: "prod"}
	seedLogs(t, sc.DataDir, ref, 150)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/apps/web/logs", nil)
	req.Header.Set("Accept", "text/event-stream")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	sc2 := bufio.NewScanner(res.Body)
	sc2.Buffer(make([]byte, 64<<10), 4<<20)
	next := func() (event, data string) {
		for sc2.Scan() {
			switch line := sc2.Text(); {
			case strings.HasPrefix(line, "event: "):
				event = line[7:]
			case strings.HasPrefix(line, "data: "):
				return event, line[6:]
			}
		}
		t.Fatalf("stream acabou: %v", sc2.Err())
		return
	}
	event, data := next()
	var hist swarm.LogView
	if err := json.Unmarshal([]byte(data), &hist); err != nil || event != "history" || len(hist.Lines) != defaultLogTop || hist.Lines[0].Image != "nginx:1" || hist.Lines[199].Text != "prod n=299" || hist.Before == "" || hist.Policy.MaxSize != "200MB" {
		t.Fatalf("history = %q (%v): %d linhas", event, err, len(hist.Lines))
	}
	// Uma linha nova gravada (como o coletor grava) aparece no stream.
	db, err := store.Open(filepath.Join(sc.DataDir, swarm.LogsFile), store.Options{}, nil)
	if err == nil {
		_, err = db.W.Exec(`INSERT INTO lines (env, time, task, slot, image, text, size, at)
			SELECT id, '2026-11-28T11:00:00.000000000Z', ?, '1', 'nginx:3', 'ao vivo', 10, 0 FROM envs WHERE app = 'web' AND env = 'prod'`, strings.Repeat("c", 25))
	}
	if err != nil {
		t.Fatal(err)
	}
	event, data = next()
	var live swarm.LogLine
	if err := json.Unmarshal([]byte(data), &live); err != nil || event != "" || live.Text != "ao vivo" || live.Image != "nginx:3" || live.Cursor == "" {
		t.Fatalf("ao vivo = %q %s", event, data)
	}
}

// C39: a política muda pela API (global e por ambiente), valida os valores e
// grava 0600; nenhuma tela da UI fala com a rota.
func TestLogPolicyRoutes(t *testing.T) {
	mux, _, _, sc := apiFixture(t)
	type step struct {
		method, path, body string
		code               int
		want               string
	}
	for _, s := range []step{
		{"GET", "/api/logs/policy", "", 200, `"maxAge":"14d","maxSize":"200MB","maxAgeSeconds":1209600,"maxSizeBytes":209715200,"override":false`},
		{"PUT", "/api/logs/policy", `{"maxAge":"7d"}`, 200, `"maxAge":"7d","maxSize":"200MB"`},
		{"PUT", "/api/apps/web/logs/policy?env=qa", `{"maxSize":"1MB","maxAge":"1m"}`, 200, `"maxAge":"1m","maxSize":"1MB","maxAgeSeconds":60,"maxSizeBytes":1048576,"override":true`},
		{"GET", "/api/apps/web/logs/policy?env=qa", "", 200, `"maxSize":"1MB"`},
		{"GET", "/api/apps/web/logs/policy", "", 200, `"maxAge":"7d","maxSize":"200MB","maxAgeSeconds":604800,"maxSizeBytes":209715200,"override":false`},
		{"PUT", "/api/apps/web/logs/policy", `{"maxAge":"10s"}`, 400, "invalid max age"},
		{"PUT", "/api/apps/web/logs/policy", `{"maxSize":"12"}`, 400, "invalid max size"},
		{"PUT", "/api/apps/web/logs/policy", `{}`, 400, "max age, the max size"},
		{"PUT", "/api/apps/web/logs/policy", `nope`, 400, "invalid"},
		// Campo desconhecido é erro com o nome do campo, nada é gravado.
		{"PUT", "/api/apps/web/logs/policy", `{"max_age":"7d"}`, 400, "max_age"},
		{"PUT", "/api/apps/ghost/logs/policy", `{"maxAge":"7d"}`, 404, "app not found"},
		{"GET", "/api/apps/web/logs/policy?env=stg", "", 404, `"envs":["prod","qa"]`},
		{"DELETE", "/api/apps/web/logs/policy?env=qa", "", 200, `"maxAge":"7d","maxSize":"200MB"`},
		{"DELETE", "/api/logs/policy", "", 200, `"maxAge":"14d","maxSize":"200MB"`},
	} {
		if w := call(mux, s.method, s.path, s.body); w.Code != s.code || !strings.Contains(w.Body.String(), s.want) {
			t.Errorf("%s %s %s = %d %s, quer %d %q", s.method, s.path, s.body, w.Code, w.Body, s.code, s.want)
		}
	}
	if st, err := os.Stat(filepath.Join(sc.DataDir, "dokk.db")); err != nil || st.Mode().Perm() != 0o600 || doc(sc.DataDir, "log-policy") == nil {
		t.Errorf("política: %v %v", st, err)
	}

	// A UI só mostra a política (vem junto com o log): nenhum fonte chama a rota.
	route := regexp.MustCompile(`logs/policy`)
	files := 0
	filepath.WalkDir(filepath.Join("ui", "src"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files++
		if src, _ := os.ReadFile(path); route.Match(src) {
			t.Errorf("%s chama a rota da política de logs", path)
		}
		return nil
	})
	if files < 10 {
		t.Fatalf("só %d fontes da UI lidos", files)
	}
}

// C40: remover o ambiente apaga o log (e a política) dele; o do outro fica.
func TestRemoveEnvDropsLogs(t *testing.T) {
	mux, _, actions, sc := apiFixture(t)
	prod, qa := swarm.Ref{App: "web", Env: "prod"}, swarm.Ref{App: "web", Env: "qa"}
	seedLogs(t, sc.DataDir, prod, 3)
	seedLogs(t, sc.DataDir, qa, 3)
	if w := call(mux, "PUT", "/api/apps/web/logs/policy?env=qa", `{"maxAge":"1d"}`); w.Code != 200 {
		t.Fatalf("policy: %d %s", w.Code, w.Body)
	}
	if w := call(mux, "DELETE", "/api/apps/web/envs/qa", `{"confirm":"web-qa"}`); w.Code != 202 {
		t.Fatalf("remove: %d %s", w.Code, w.Body)
	}
	// Removido com sucesso, a ação some junto com o ambiente (não fica para
	// um qa recriado): espera a ação sair do log, e falha se ela terminar com erro.
	for i := 0; ; i++ {
		a := actions.get(qa)
		if a == nil {
			break
		}
		if !a.Running && a.Error != "" {
			t.Fatalf("remover qa: %s", a.Error)
		}
		if i > 6000 {
			t.Fatal("a remoção de qa não terminou")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(sc.DataDir, "logs", "web", "qa")); !os.IsNotExist(err) {
		t.Errorf("o log de qa ficou: %v", err)
	}
	if p, _ := sc.LogPolicy(qa); p.Override {
		t.Errorf("a política de qa ficou: %+v", p)
	}
	if v, _ := sc.LogView(prod, "", 10); len(v.Lines) != 6 {
		t.Errorf("prod perdeu o log: %d linhas", len(v.Lines))
	}
}

// C39: `dokk logs policy` é local (como o certs): grava direto no diretório
// de dados, sem cliente HTTP, e o painel enxerga a mudança.
func TestLogsPolicyIsLocal(t *testing.T) {
	t.Setenv("DOKK_URL", "")
	t.Setenv("DOKK_TOKEN", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	docker := &scriptRunner{rules: map[string]string{
		"docker service ls":      "web-qa 1/1\n",
		"docker service inspect": `[{"ID":"id","Spec":{"Name":"web-qa","Labels":{"dokk.app":"web","dokk.env":"qa"},"TaskTemplate":{"ContainerSpec":{}}}}]`,
	}}
	data := t.TempDir()
	run := func(args ...string) cliRun {
		var out, errb bytes.Buffer
		c := &cli{
			stdout: &out, stderr: &errb, stdin: strings.NewReader(""), out: term{now: fixedNow}, err: term{now: fixedNow},
			swarmRunner: docker,
			newClient: func() (*client.Client, error) {
				t.Errorf("logs policy %v pediu o cliente HTTP", args)
				return nil, client.ErrNotLoggedIn
			},
		}
		code := c.main(context.Background(), append(append([]string{"logs", "policy"}, args...), "--data", data))
		return cliRun{out.String(), errb.String(), code}
	}
	panel := swarm.NewClient(docker, data) // o painel, noutro processo
	qa := swarm.Ref{App: "web", Env: "qa"}

	if r := run("show"); r.code != 0 || !strings.Contains(r.stdout, "14d") || !strings.Contains(r.stdout, "200MB") || !strings.Contains(r.stdout, "padrão de fábrica") {
		t.Errorf("show: %+v", r)
	}
	if r := run("set", "--max-age", "30d"); r.code != 0 {
		t.Errorf("set global: %+v", r)
	}
	if r := run("set", "web", "--env", "qa", "--max-size", "50MB"); r.code != 0 {
		t.Errorf("set web/qa: %+v", r)
	}
	if p, _ := panel.LogPolicy(qa); p.MaxAge != "30d" || p.MaxSize != "50MB" || !p.Override {
		t.Errorf("o painel não viu a política da CLI: %+v", p)
	}
	if r := run("show", "web", "--env", "qa", "--json"); r.code != 0 || !strings.Contains(r.stdout, `"maxSize": "50MB"`) || !strings.Contains(r.stdout, `"maxAge": "30d"`) {
		t.Errorf("show --json: %+v", r)
	}
	if r := run("reset", "web", "--env", "qa"); r.code != 0 {
		t.Errorf("reset: %+v", r)
	}
	if p, _ := panel.LogPolicy(qa); p.MaxSize != "200MB" || p.Override {
		t.Errorf("reset não valeu: %+v", p)
	}
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"set", "web", "--env", "qa", "--max-age", "5s"}, 1, "idade máxima inválida"},
		{[]string{"set", "web", "--env", "qa", "--max-size", "big"}, 1, "tamanho máximo inválido"},
		{[]string{"set", "web", "--env", "qa"}, 1, "informe a idade"},
		{[]string{"show", "web"}, 1, "qa"},               // prod não existe: lista os que há
		{[]string{"show", "ghost"}, 1, "não encontrada"}, // app inexistente
		{[]string{"show", "--env", "qa"}, 2, "--env"},
		{[]string{"show", "web", "extra"}, 2, "uso:"},
	} {
		if r := run(c.args...); r.code != c.code || !strings.Contains(r.stderr, c.want) {
			t.Errorf("%v = %d %q, quer %d com %q", c.args, r.code, r.stderr, c.code, c.want)
		}
	}
	if st, err := os.Stat(filepath.Join(data, "dokk.db")); err != nil || st.Mode().Perm() != 0o600 || doc(data, "log-policy") == nil {
		t.Errorf("política: %v %v", st, err)
	}
}

// C36/C39: logs e política pelo MCP e pela CLI remota batem nas rotas certas
// e mostram horário, versão e o cursor das mais antigas.
func TestLogsOverMCPAndCLI(t *testing.T) {
	mux, _, _, sc := apiFixture(t)
	seedLogs(t, sc.DataDir, swarm.Ref{App: "web", Env: "qa"}, 3)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	s := &mcpServer{client: &client.Client{URL: srv.URL, Token: "t"}}
	tool := func(id int, name, args string) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, name, args)
	}
	msgs := mcpRun(t, s,
		tool(1, "app_logs", `{"app":"web","env":"qa","lines":2}`),
		tool(2, "logs_policy_set", `{"app":"web","env":"qa","max_age":"2d","max_size":"10MB"}`),
		tool(3, "logs_policy_set", `{"max_size":"1GB"}`),
		tool(4, "logs_policy_set", `{"app":"web"}`),
		tool(5, "logs_policy_set", `{"app":"web","max_age":"nope"}`),
		tool(6, "logs_policy_show", `{"env":"qa"}`),
	)
	text := func(m []map[string]any, id float64) (string, bool) {
		r := byID(m, id)["result"].(map[string]any)
		return r["content"].([]any)[0].(map[string]any)["text"].(string), r["isError"] == true
	}
	logs, isErr := text(msgs, 1)
	if isErr || !strings.Contains(logs, "2026-11-28T10:00:05.000000000Z [nginx:2 1.bbbbbbbb] qa n=5") || strings.Contains(logs, "n=3") || !strings.Contains(logs, "before=") {
		t.Fatalf("app_logs = %q", logs)
	}
	cursor := strings.TrimSpace(logs[strings.Index(logs, "before=")+7:])
	for id, want := range map[float64]string{2: "idade máxima: 2d", 3: "tamanho máximo: 1GB"} {
		if txt, isErr := text(msgs, id); isErr || !strings.Contains(txt, want) {
			t.Errorf("id %v = %q (erro %v), quer %q", id, txt, isErr, want)
		}
	}
	for id, want := range map[float64]string{4: "max_age", 5: "invalid max age", 6: "env só vale com app"} {
		if txt, isErr := text(msgs, id); !isErr || !strings.Contains(txt, want) {
			t.Errorf("id %v = %q (erro %v), quer erro com %q", id, txt, isErr, want)
		}
	}
	// Depois (as tools rodam em paralelo): show vê o que o set gravou, a
	// página anterior traz a versão antiga, e o reset desfaz.
	msgs = mcpRun(t, s,
		tool(1, "logs_policy_show", `{"app":"web","env":"qa"}`),
		tool(2, "logs_policy_show", `{"app":"web"}`),
		tool(3, "app_logs", `{"app":"web","env":"qa","lines":10,"before":"`+cursor+`"}`),
	)
	for id, want := range map[float64]string{1: "idade máxima: 2d\ntamanho máximo: 10MB\norigem: própria do ambiente", 2: "idade máxima: 14d\ntamanho máximo: 1GB\norigem: padrão global", 3: "[nginx:1 1.aaaaaaaa] qa n=0"} {
		if txt, isErr := text(msgs, id); isErr || !strings.Contains(txt, want) {
			t.Errorf("id %v = %q (erro %v), quer %q", id, txt, isErr, want)
		}
	}
	msgs = mcpRun(t, s, tool(1, "logs_policy_reset", `{"app":"web","env":"qa"}`))
	if txt, isErr := text(msgs, 1); isErr || !strings.Contains(txt, "tamanho máximo: 1GB\norigem: padrão global") {
		t.Errorf("reset = %q", txt)
	}

	// CLI remota: mesmas linhas, com a dica do cursor no stderr.
	r := runCmd(t, srv, false, "logs", "web", "--env", "qa", "-n", "2")
	if r.code != 0 || !strings.Contains(r.stdout, "[nginx:2 1.bbbbbbbb] qa n=5") || !strings.Contains(r.stderr, "--before "+cursor) {
		t.Errorf("dokk logs: %+v", r)
	}
	r = runCmd(t, srv, false, "logs", "web", "--env", "qa", "--before", cursor, "--json")
	if r.code != 0 || !strings.Contains(r.stdout, `"image": "nginx:1"`) || !strings.Contains(r.stdout, `"before": ""`) || !strings.Contains(r.stdout, `"maxSize": "1GB"`) {
		t.Errorf("dokk logs --json: %+v", r)
	}
	// S5: a retenção já apagou linhas anteriores às pedidas: API, CLI e MCP
	// avisam ao chegar ao começo do que ficou.
	db, err := store.Open(filepath.Join(sc.DataDir, swarm.LogsFile), store.Options{}, nil)
	if err == nil {
		_, err = db.W.Exec(`UPDATE envs SET cut = '2026-11-27T09:00:00.000000000Z' WHERE app = 'web' AND env = 'qa'`)
	}
	if err != nil {
		t.Fatal(err)
	}
	if w := call(mux, "GET", "/api/apps/web/logs?env=qa&lines=10&before="+cursor, ""); !strings.Contains(w.Body.String(), `"truncated":"2026-11-27T09:00:00.000000000Z"`) {
		t.Errorf("API = %s", w.Body)
	}
	if w := call(mux, "GET", "/api/apps/web/logs?env=qa&lines=2", ""); strings.Contains(w.Body.String(), `truncated`) {
		t.Errorf("API sem chegar ao começo = %s", w.Body)
	}
	r = runCmd(t, srv, false, "logs", "web", "--env", "qa", "--before", cursor)
	if r.code != 0 || !strings.Contains(r.stderr, "até 2026-11-27T09:00:00.000000000Z) foram apagadas pela retenção") {
		t.Errorf("dokk logs no começo: %+v", r)
	}
	msgs = mcpRun(t, s, tool(1, "app_logs", `{"app":"web","env":"qa","before":"`+cursor+`"}`))
	if txt, _ := text(msgs, 1); !strings.Contains(txt, "foram apagadas pela retenção") {
		t.Errorf("app_logs no começo = %q", txt)
	}
}
