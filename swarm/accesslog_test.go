package swarm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// caddyLine monta uma linha como a do Caddy (depois dos filtros).
func caddyLine(svc, ip, method, uri string, status int, extra string) string {
	return fmt.Sprintf(`{"level":"info","ts":%f,"logger":"http.log.access.dokk_acc_%s","msg":"handled request","request":{"remote_ip":%q,"client_ip":%q,"method":%q,"host":"x","uri":%q},"bytes_read":5,"duration":0.0123,"size":321,"status":%d%s}`,
		float64(time.Now().UnixNano())/1e9, svc, ip, ip, method, uri, status, extra)
}

func accessFixture(t *testing.T) (*Client, Ref) {
	c, _, r, _ := mtlsFixture(t)
	if _, err := c.SetAccessLog(context.Background(), r, []string{"/api/pagamentos/"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.StopAccessCollector)
	return c, r
}

func TestParseAccessValidates(t *testing.T) {
	c, _ := accessFixture(t)
	ok, good := c.parseAccess([]byte(caddyLine("web-prod", "10.1.2.3", "POST", "/api/pagamentos/x?token=SEGREDO&a=1", 403, `,"verify":"NONE","subject":null`)))
	if !good || ok.ref != (Ref{"web", "prod"}) || ok.line.Path != "/api/pagamentos/x" || ok.line.Status != 403 || ok.line.Verify != "NONE" || ok.line.Ms != 12 || ok.line.Bytes != 321 || ok.line.IP != "10.1.2.3" || ok.size < 20 {
		t.Fatalf("linha boa: %+v %v", ok, good)
	}
	if strings.Contains(fmt.Sprint(ok.line), "SEGREDO") {
		t.Fatal("a query ficou na linha")
	}
	for name, line := range map[string]string{
		"lixo":             `não é json`,
		"logger de outro":  strings.Replace(caddyLine("web-prod", "10.1.2.3", "GET", "/", 200, ""), "dokk_acc_", "outro_", 1),
		"ambiente sem log": caddyLine("outra-prod", "10.1.2.3", "GET", "/", 200, ""),
		"app inválida":     caddyLine("Web!-prod", "10.1.2.3", "GET", "/", 200, ""),
		"sem hífen":        caddyLine("webprod", "10.1.2.3", "GET", "/", 200, ""),
		"ip inválido":      caddyLine("web-prod", "999.1.1.1", "GET", "/", 200, ""),
		"método inválido":  caddyLine("web-prod", "10.1.2.3", "GET /x HTTP", "/", 200, ""),
		"status absurdo":   caddyLine("web-prod", "10.1.2.3", "GET", "/", 7, ""),
	} {
		if _, ok := c.parseAccess([]byte(line)); ok {
			t.Errorf("%s: aceita", name)
		}
	}
	// Valores de verify que não são os do proxy viram vazio; subject enorme é cortado.
	it, _ := c.parseAccess([]byte(caddyLine("web-prod", "10.1.2.3", "GET", "/", 200, `,"verify":"FAILED","subject":"`+strings.Repeat("a", 900)+`"`)))
	if it.line.Verify != "" || len(it.line.Subject) != 512 {
		t.Fatalf("verify/subject: %+v", it.line)
	}
}

// Ponta a ponta no banco: grava, lê com filtro de prefixo, pagina, e o que não
// foi pedido (segredos de query, cookie…) nunca chega ao arquivo.
func TestAccessStoreReadAndNoSecrets(t *testing.T) {
	c, r := accessFixture(t)
	c.StartAccessCollector()
	const secret = "S3gr3d0Pl4nt4d0"
	lines := []string{
		caddyLine("web-prod", "10.1.2.3", "POST", "/api/pagamentos/a?token="+secret, 403, `,"verify":"NONE"`),
		caddyLine("web-prod", "10.1.2.3", "POST", "/api/pagamentos/b", 200, `,"verify":"SUCCESS","subject":"CN=api.webhook.bb.com.br,O=BB"`),
		// campos que o Caddy não devia mandar mais: nunca são lidos
		strings.Replace(caddyLine("web-prod", "10.1.2.3", "GET", "/hook/c", 200, ""), `"host":"x"`, `"host":"x","headers":{"Authorization":["`+secret+`"],"Cookie":["s=`+secret+`"]}`, 1),
	}
	for _, l := range lines {
		if it, ok := c.parseAccess([]byte(l)); ok {
			c.accessIn <- it
		}
	}
	c.AccessSync()
	page, err := c.ReadAccess(r, nil, "", 10)
	if err != nil || len(page.Lines) != 3 || page.Lines[0].Status != 403 || page.Lines[1].Subject == "" || page.Before != "" {
		t.Fatalf("leitura: %+v %v", page, err)
	}
	pg, _ := c.ReadAccess(r, []string{"/api/pagamentos/"}, "", 10)
	if len(pg.Lines) != 2 {
		t.Fatalf("filtro por prefixo: %+v", pg)
	}
	pg, _ = c.ReadAccess(r, []string{"/hook", "/api/pagamentos/b"}, "", 10)
	if len(pg.Lines) != 2 {
		t.Fatalf("dois prefixos: %+v", pg)
	}
	p1, _ := c.ReadAccess(r, nil, "", 2)
	p2, _ := c.ReadAccess(r, nil, p1.Before, 2)
	if len(p1.Lines) != 2 || p1.Before == "" || len(p2.Lines) != 1 || p2.Before != "" || p2.Lines[0].Status != 403 {
		t.Fatalf("paginação: %+v %+v", p1, p2)
	}
	if _, err := c.ReadAccess(r, nil, "abc", 2); err == nil {
		t.Fatal("cursor inválido aceito")
	}
	// Nada do segredo nem em colunas nem no arquivo do banco.
	db, _ := c.logsDB()
	var n int
	db.R.QueryRow(`SELECT count(*) FROM access WHERE path LIKE ? OR subject LIKE ? OR ip LIKE ?`, "%"+secret+"%", "%"+secret+"%", "%"+secret+"%").Scan(&n)
	if n != 0 {
		t.Fatal("segredo no banco")
	}
	// A leitura de um ambiente não vê o do outro.
	if o, _ := c.ReadAccess(Ref{"web", "qa"}, nil, "", 10); len(o.Lines) != 0 {
		t.Fatalf("outro ambiente: %+v", o)
	}
}

// Retenção na mesma conta: linhas de log e de acesso saem juntas, as mais
// velhas primeiro; muito acesso empurra o log da app para fora.
func TestPruneCountsAccessAndLogsTogether(t *testing.T) {
	c, r := accessFixture(t)
	db, err := c.logsDB()
	must(t, err)
	var env int64
	must(t, db.Tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO envs (app, env) VALUES ('web', 'prod')`); err != nil {
			return err
		}
		return tx.QueryRow(`SELECT id FROM envs WHERE app='web' AND env='prod'`).Scan(&env)
	}))
	base := time.Now().Add(-time.Hour).UnixNano()
	must(t, db.Tx(func(tx *sql.Tx) error {
		// ordem de gravação: L1 A1 L2 A2 L3, 100 bytes cada
		for i, k := range []string{"l", "a", "l", "a", "l"} {
			at := base + int64(i)*int64(time.Second)
			if k == "l" {
				if _, err := tx.Exec(`INSERT INTO lines (env, time, task, slot, image, text, size, at) VALUES (?, 't', 'x', 's', 'i', ?, 100, ?)`, env, fmt.Sprint("L", i), at); err != nil {
					return err
				}
			} else if _, err := tx.Exec(`INSERT INTO access (env, time, ip, method, path, status, ms, bytes, verify, subject, size, at) VALUES (?, 't', '1.1.1.1', 'GET', ?, 200, 1, 1, '', '', 100, ?)`, env, fmt.Sprint("/a", i), at); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`UPDATE envs SET bytes = 500 WHERE id = ?`, env)
		return err
	}))
	// Tamanho máximo 400: corta até 90% (360): saem as 2 mais antigas (L0, A1), 300 sobram.
	must(t, db.Tx(func(tx *sql.Tx) error {
		n, err := pruneEnv(tx, env, LogPolicy{MaxAgeSeconds: 86400, MaxSizeBytes: 400}, time.Now())
		if n != 2 {
			t.Errorf("saíram %d, queria 2", n)
		}
		return err
	}))
	lp, _ := c.ReadLogs(r, "", 10)
	ap, _ := c.ReadAccess(r, nil, "", 10)
	if len(lp.Lines) != 2 || lp.Lines[0].Text != "L2" || len(ap.Lines) != 1 || ap.Lines[0].Path != "/a3" {
		t.Fatalf("sobrou: logs %+v acesso %+v", lp.Lines, ap.Lines)
	}
	var bytes int64
	db.R.QueryRow(`SELECT bytes FROM envs WHERE id = ?`, env).Scan(&bytes)
	if bytes != 300 {
		t.Fatalf("bytes = %d", bytes)
	}
	// Idade: tudo mais velho que 1 s sai, de qualquer tabela.
	must(t, db.Tx(func(tx *sql.Tx) error {
		_, err := pruneEnv(tx, env, LogPolicy{MaxAgeSeconds: 1, MaxSizeBytes: 1 << 30}, time.Now())
		return err
	}))
	if ap, _ = c.ReadAccess(r, nil, "", 10); len(ap.Lines) != 0 {
		t.Fatalf("idade não limpou o acesso: %+v", ap)
	}
}

func TestAccessLogCaddyfile(t *testing.T) {
	on := &AccessLogConfig{Paths: []string{"/api/pagamentos/", "/hook"}}
	got := GenerateCaddyfile([]site{
		{Service: "web-prod", Domains: []string{"web.example.com"}, AccessLog: on, MTLS: &MTLS{CA: "x", Paths: []string{"/api/pagamentos/"}}},
		{Service: "api-prod", Domains: []string{"api.example.com"}, AccessLog: &AccessLogConfig{}},
		{Service: "off-prod", Domains: []string{"off.example.com"}},
	}, "")
	block := func(host string) string {
		i := strings.Index(got, host+" {")
		return got[i : i+strings.Index(got[i:], "\n}\n")]
	}
	w := block("web.example.com")
	for _, want := range []string{
		"\tlog dokk_acc_web-prod {\n\t\toutput file /data/access/web-prod/access.log {\n\t\t\troll_size 10MiB\n\t\t\troll_keep 2\n\t\t}\n",
		"request>headers delete", "request>tls delete", "resp_headers delete", `request>uri regexp (\?.*$|^[A-Za-z][A-Za-z0-9+.-]*://[^/?]*|^//[^/?]*) ""`,
		// o que o mTLS recusa por caminho cru (;, .., \) também é logado, mesmo fora do prefixo
		"\t\t@dokk_nolog {\n\t\t\tnot path /api/pagamentos/* /hook*\n\t\t\tnot expression `{http.request.uri}.matches('" + rawPathRe + "')`\n\t\t}\n\t\tlog_skip @dokk_nolog\n\t\tlog_append verify {dokk_verify}\n\t\tlog_append subject {http.request.tls.client.subject}\n",
	} {
		if !strings.Contains(w, want) {
			t.Errorf("web: faltou %q:\n%s", want, w)
		}
	}
	// o log e o log_append vêm antes das respostas 403 do mTLS (que também entram no log)
	if strings.Index(w, "log_append verify") > strings.Index(w, "respond @dokk_deny") || strings.Index(w, "log dokk_acc") > strings.Index(w, "route {") {
		t.Errorf("ordem:\n%s", w)
	}
	if a := block("api.example.com"); !strings.Contains(a, "log dokk_acc_api-prod") || strings.Contains(a, "log_skip") || strings.Contains(a, "log_append") {
		t.Errorf("api (app toda, sem mTLS):\n%s", a)
	}
	// Desligado: nenhuma diretiva de log.
	if o := block("off.example.com"); strings.Contains(o, "log") && !strings.Contains(o, "dokk_noroute") || strings.Contains(o, "dokk_acc") || strings.Contains(o, "log_skip") || strings.Contains(o, "output file") {
		t.Errorf("off tem log:\n%s", o)
	}
	if strings.Count(got, "output file") != 2 {
		t.Errorf("diretivas de log: %d", strings.Count(got, "output file"))
	}
}

func TestAccessLogConfigRollbackAndLifecycle(t *testing.T) {
	c, s, r, _ := mtlsFixture(t)
	ctx := context.Background()
	t.Cleanup(c.StopAccessCollector)
	var me *MTLSError
	for _, bad := range [][]string{{"/a/*"}, {"sem"}, {"/a/../b"}} {
		if _, err := c.SetAccessLog(ctx, r, bad); !errors.As(err, &me) {
			t.Errorf("%v aceito: %v", bad, err)
		}
	}
	info, err := c.SetAccessLog(ctx, r, []string{"/b", "/a", "/a"})
	if err != nil || !info.Enabled || strings.Join(info.Paths, " ") != "/b /a" {
		t.Fatalf("set: %+v %v", info, err)
	}
	if b := mustRead(t, c); !strings.Contains(b, "log dokk_acc_web-prod") {
		t.Fatalf("Caddyfile sem log:\n%s", b)
	}
	// O Caddy recusa: o anterior fica.
	s.rules["docker inspect -f {{json .NetworkSettings.Networks}}"] = `{"bridge":{}}`
	s.rules["docker exec dokk-caddy caddy validate"] = "ERR:Error: adapting config: nope"
	var ce *CaddyConfigError
	if _, err := c.SetAccessLog(ctx, r, nil); !errors.As(err, &ce) {
		t.Fatalf("erro: %v", err)
	}
	if got, _ := c.ShowAccessLog(ctx, r); !got.Enabled || len(got.Paths) != 2 {
		t.Fatalf("config anterior não voltou: %+v", got)
	}
	delete(s.rules, "docker exec dokk-caddy caddy validate")
	// Rename/remoção
	to := Ref{"web2", "prod"}
	c.copyProxyConf(r, to)
	c.dropProxyConf(r)
	all, _ := docMap[AccessLogConfig](c, "access-log")
	if len(all) != 1 || all["web2/prod"].Paths == nil {
		t.Fatalf("ciclo de vida: %v", all)
	}
	if info, err = c.RemoveAccessLog(ctx, r); err != nil || info.Enabled {
		t.Fatalf("remove: %+v %v", info, err)
	}
	if b := mustRead(t, c); strings.Contains(b, "dokk_acc") {
		t.Fatalf("Caddyfile ainda com log depois de desligar:\n%s", b)
	}
}

func mustRead(t *testing.T, c *Client) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(c.DataDir, "caddy", "etc", "Caddyfile"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCleanAccessPath(t *testing.T) {
	for in, want := range map[string]string{
		"/api/pagamentos/x?token=SEGREDO":              "/api/pagamentos/x",
		"/a#frag":                                      "/a",
		"https://user:SENHA@host.example:18443/abs":    "/abs",
		"http://user:SENHA@host.example/abs?q=SEGREDO": "/abs",
		"//user:SENHA@host.example/abs4":               "/abs4",
		"//user:SENHA@host.example":                    "",
		"https://user:SENHA@host.example":              "",
		"HTTP://u:p@h/x":                               "/x",
		"host.example:443":                             "/",
		"user:SENHA@host.example:443":                  "/",
		"*":                                            "/",
		"/":                                            "/",
		"/ok.name/file.txt?a=b;c=d":                    "/ok.name/file.txt",
		"/a/\xff\xfeb":                                 "/a/b",
	} {
		if got := cleanAccessPath(in); got != want {
			t.Errorf("%q = %q, quer %q", in, got, want)
		}
		if strings.Contains(cleanAccessPath(in), "SENHA") || strings.Contains(cleanAccessPath(in), "SEGREDO") {
			t.Errorf("%q vazou", in)
		}
	}
	c, _ := accessFixture(t)
	it, ok := c.parseAccess([]byte(caddyLine("web-prod", "10.1.2.3", "GET", "https://user:SENHA@h.example/abs2", 200, "")))
	if !ok || it.line.Path != "/abs2" {
		t.Fatalf("userinfo: %+v %v", it, ok)
	}
}

func writeAccessLines(t *testing.T, c *Client, r Ref, append bool, lines ...string) {
	t.Helper()
	flag := os.O_CREATE | os.O_WRONLY
	if append {
		flag |= os.O_APPEND
	} else {
		flag |= os.O_TRUNC
	}
	must(t, os.MkdirAll(c.accessDir(r), 0o700))
	f, err := os.OpenFile(c.accessFile(r), flag, 0o600)
	must(t, err)
	defer f.Close()
	for _, l := range lines {
		fmt.Fprintln(f, l)
	}
}

// O arquivo é a fonte: linhas completas, uma linha cortada no meio espera o
// resto, a rotação não perde o fim do arquivo antigo, e o que já está gravado
// não entra de novo depois de reiniciar o painel.
func TestAccessTailFollowsFileRotationAndRestart(t *testing.T) {
	c, r := accessFixture(t)
	c.StartAccessCollector()
	l1 := caddyLine("web-prod", "10.0.0.1", "GET", "/api/pagamentos/1", 200, "")
	l2 := caddyLine("web-prod", "10.0.0.1", "GET", "/api/pagamentos/2", 403, "")
	l3 := caddyLine("web-prod", "10.0.0.1", "GET", "/api/pagamentos/3", 200, "")
	l4 := caddyLine("web-prod", "10.0.0.1", "GET", "/api/pagamentos/4", 200, "")
	paths := func() string {
		pg, _ := c.ReadAccess(r, nil, "", 100)
		var ps []string
		for _, l := range pg.Lines {
			ps = append(ps, l.Path[len("/api/pagamentos/"):])
		}
		return strings.Join(ps, ",")
	}
	// uma linha completa e meia linha
	writeAccessLines(t, c, r, false, l1)
	f, _ := os.OpenFile(c.accessFile(r), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(l2[:40])
	f.Close()
	c.AccessSync()
	if got := paths(); got != "1" {
		t.Fatalf("linha cortada entrou: %q", got)
	}
	f, _ = os.OpenFile(c.accessFile(r), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(l2[40:] + "\n")
	f.Close()
	c.AccessSync()
	if got := paths(); got != "1,2" {
		t.Fatalf("depois de completar: %q", got)
	}
	// Rotação: a linha 3 cai no arquivo antigo depois da última leitura, que é
	// renomeado; o novo começa com a 4.
	writeAccessLines(t, c, r, true, l3)
	must(t, os.Rename(c.accessFile(r), filepath.Join(c.accessDir(r), "access-rolled.log")))
	writeAccessLines(t, c, r, false, l4)
	c.AccessSync()
	if got := paths(); got != "1,2,3,4" {
		t.Fatalf("rotação perdeu linha ou repetiu: %q", got)
	}
	// Painel reiniciado: as linhas já gravadas não voltam; as que chegaram com ele parado entram.
	c.StopAccessCollector()
	writeAccessLines(t, c, r, true, caddyLine("web-prod", "10.0.0.1", "GET", "/api/pagamentos/5", 200, ""))
	c.StartAccessCollector()
	c.AccessSync()
	if got := paths(); got != "1,2,3,4,5" {
		t.Fatalf("depois de reiniciar: %q", got)
	}
	// Arquivo truncado (recomeçou): lê do começo.
	writeAccessLines(t, c, r, false, caddyLine("web-prod", "10.0.0.1", "GET", "/api/pagamentos/6", 200, ""))
	c.AccessSync()
	if got := paths(); got != "1,2,3,4,5,6" {
		t.Fatalf("depois de truncar: %q", got)
	}
}

// Desligar apaga a pasta do log; o arquivo de outro ambiente fica.
func TestAccessFilesFollowTheSetting(t *testing.T) {
	c, r := accessFixture(t)
	writeAccessLines(t, c, r, false, caddyLine("web-prod", "10.0.0.1", "GET", "/a", 200, ""))
	other := Ref{"outra", "prod"}
	writeAccessLines(t, c, other, false, "x")
	if _, err := c.RemoveAccessLog(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if fileExists(c.accessDir(r)) || fileExists(c.accessDir(other)) {
		t.Fatalf("pasta do ambiente desligado ou órfã ficou: %v %v", fileExists(c.accessDir(r)), fileExists(c.accessDir(other)))
	}
}
