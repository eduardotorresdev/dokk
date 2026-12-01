package swarm

import (
	"bytes"
	"compress/gzip"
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
		"\tlog dokk_acc_web-prod {\n\t\toutput file /data/access/web-prod/access.log {\n\t\t\troll_size 10MiB\n\t\t\troll_uncompressed\n\t\t\troll_keep 4\n\t\t}\n",
		"request>headers delete", "request>tls delete", "resp_headers delete", `request>uri regexp ([?#].*$|^[A-Za-z][A-Za-z0-9+.-]*://[^/?]*|^//[^/?]*) ""`,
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

// seqLine: a linha n de uma sequência, com horário crescente e fixo (sem
// colisão de horário entre linhas de um teste).
func seqLine(base time.Time, n int) string {
	return fmt.Sprintf(`{"level":"info","ts":%f,"logger":"http.log.access.dokk_acc_web-prod","msg":"handled request","request":{"remote_ip":"10.0.0.1","method":"GET","uri":"/api/pagamentos/%d"},"duration":0.001,"size":9,"status":200}`,
		float64(base.UnixNano()+int64(n)*int64(time.Millisecond))/1e9, n)
}

func seqRange(base time.Time, from, to int) []string {
	var out []string
	for n := from; n <= to; n++ {
		out = append(out, seqLine(base, n))
	}
	return out
}

// stored devolve os números gravados, em ordem de gravação.
func storedSeq(t *testing.T, c *Client, r Ref) []int {
	t.Helper()
	var out []int
	before := ""
	var all []AccessLine
	for {
		pg, err := c.ReadAccess(r, nil, before, 1000)
		must(t, err)
		all = append(pg.Lines, all...)
		if pg.Before == "" {
			break
		}
		before = pg.Before
	}
	for _, l := range all {
		var n int
		fmt.Sscanf(l.Path, "/api/pagamentos/%d", &n)
		out = append(out, n)
	}
	return out
}

func wantSeq(from, to int) []int {
	var out []int
	for n := from; n <= to; n++ {
		out = append(out, n)
	}
	return out
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// rolledName: o nome que o Caddy dá ao rodado; o horário é o da rotação (depois das linhas).
func rolledName(c *Client, r Ref, n int) string {
	return filepath.Join(c.accessDir(r), "access-"+time.Now().UTC().Add(time.Duration(n)*time.Second).Format("2006-01-02T15-04-05.000")+"-size.log")
}

// N2: o Caddy roda o arquivo (sem comprimir) uma ou várias vezes entre duas
// leituras, com o painel ativo ou parado; nenhuma linha se perde nem se repete.
func TestAccessTailRotationsLoseNothing(t *testing.T) {
	c, r := accessFixture(t)
	base := time.Now().Add(-time.Hour)
	c.StartAccessCollector()
	writeAccessLines(t, c, r, false, seqRange(base, 1, 10)...)
	c.AccessSync()
	if got := storedSeq(t, c, r); !equalInts(got, wantSeq(1, 10)) {
		t.Fatalf("antes: %v", got)
	}

	// Painel PARADO por várias rotações.
	c.StopAccessCollector()
	writeAccessLines(t, c, r, true, seqRange(base, 11, 20)...)
	must(t, os.Rename(c.accessFile(r), rolledName(c, r, 1)))
	writeAccessLines(t, c, r, false, seqRange(base, 21, 30)...)
	must(t, os.Rename(c.accessFile(r), rolledName(c, r, 2)))
	writeAccessLines(t, c, r, false, seqRange(base, 31, 35)...)
	c.StartAccessCollector()
	c.AccessSync()
	if got := storedSeq(t, c, r); !equalInts(got, wantSeq(1, 35)) {
		t.Fatalf("painel parado: %v", got)
	}

	// Painel ATIVO: duas rotações entre duas leituras.
	writeAccessLines(t, c, r, true, seqRange(base, 36, 40)...)
	c.AccessSync()
	writeAccessLines(t, c, r, true, seqRange(base, 41, 50)...)
	must(t, os.Rename(c.accessFile(r), rolledName(c, r, 3)))
	writeAccessLines(t, c, r, false, seqRange(base, 51, 55)...)
	must(t, os.Rename(c.accessFile(r), rolledName(c, r, 4)))
	writeAccessLines(t, c, r, false, seqRange(base, 56, 60)...)
	c.AccessSync()
	if got := storedSeq(t, c, r); !equalInts(got, wantSeq(1, 60)) {
		t.Fatalf("duas rotações entre leituras: %v", got)
	}
	// Mais uma volta sem nada novo: nada se repete.
	c.AccessSync()
	if got := storedSeq(t, c, r); !equalInts(got, wantSeq(1, 60)) {
		t.Fatalf("volta sem novidade: %v", got)
	}
}

// N1: um arquivo maior que qualquer limite por volta não é gravado de novo a
// cada reinício do painel.
func TestAccessTailBigFileNoDuplicatesOnRestart(t *testing.T) {
	c, r := accessFixture(t)
	base := time.Now().Add(-time.Hour)
	const n = 40000 // ~9 MB
	writeAccessLines(t, c, r, false, seqRange(base, 1, n)...)
	if st, _ := os.Stat(c.accessFile(r)); st.Size() < 8<<20 {
		t.Fatalf("o arquivo de teste devia passar de 8 MiB: %d", st.Size())
	}
	c.StartAccessCollector()
	c.AccessSync()
	if got := storedSeq(t, c, r); len(got) != n || got[0] != 1 || got[n-1] != n {
		t.Fatalf("1ª leitura: %d linhas", len(got))
	}
	for i := 0; i < 2; i++ {
		c.StopAccessCollector()
		c.StartAccessCollector()
		c.AccessSync()
		if got := storedSeq(t, c, r); len(got) != n {
			t.Fatalf("reinício %d: %d linhas (queria %d): duplicou", i+1, len(got), n)
		}
	}
	// Linhas novas depois do reinício entram uma vez só.
	writeAccessLines(t, c, r, true, seqRange(base, n+1, n+5)...)
	c.AccessSync()
	if got := storedSeq(t, c, r); len(got) != n+5 {
		t.Fatalf("depois: %d", len(got))
	}
}

// O Caddy pode comprimir o rodado (o writer de um log já aberto antes da
// opção nova mantém a compressão): o arquivo antigo some e vira .log.gz, então
// o que falta é achado pelo horário, sem perder nem repetir.
func TestAccessTailReadsCompressedRolledFiles(t *testing.T) {
	c, r := accessFixture(t)
	base := time.Now().Add(-time.Hour)
	gz := func(n int, lines ...string) {
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		w.Write([]byte(strings.Join(lines, "\n") + "\n"))
		w.Close()
		must(t, os.MkdirAll(c.accessDir(r), 0o700))
		name := fmt.Sprintf("access-%s-size.log.gz", time.Now().UTC().Add(time.Duration(n)*time.Second).Format("2006-01-02T15-04-05.000"))
		must(t, os.WriteFile(filepath.Join(c.accessDir(r), name), buf.Bytes(), 0o600))
	}
	c.StartAccessCollector()
	writeAccessLines(t, c, r, false, seqRange(base, 1, 10)...)
	c.AccessSync()
	// Painel ativo: o arquivo lido é rodado e comprimido (outro arquivo, o antigo
	// some). Uma linha gravada DEPOIS, com horário anterior ao da última lida
	// (requisições concorrentes escrevem fora de ordem): não pode se perder.
	late := strings.Replace(seqLine(base, 5), "/api/pagamentos/5", "/api/pagamentos/99", 1)
	writeAccessLines(t, c, r, true, late)
	writeAccessLines(t, c, r, true, seqRange(base, 11, 20)...)
	old, _ := os.ReadFile(c.accessFile(r))
	gz(0, strings.Split(strings.TrimSpace(string(old)), "\n")...)
	must(t, os.Remove(c.accessFile(r)))
	writeAccessLines(t, c, r, false, seqRange(base, 21, 25)...) // novo atual (outro inode)
	c.AccessSync()
	want := append(append(wantSeq(1, 10), 99), append(wantSeq(11, 20), wantSeq(21, 25)...)...)
	if got := storedSeq(t, c, r); !equalInts(got, want) {
		t.Fatalf("comprimido, painel ativo: %v", got)
	}
	// Painel parado: dois rodados comprimidos e o atual.
	c.StopAccessCollector()
	writeAccessLines(t, c, r, true, seqRange(base, 26, 30)...)
	old, _ = os.ReadFile(c.accessFile(r))
	gz(1, strings.Split(strings.TrimSpace(string(old)), "\n")...)
	must(t, os.Remove(c.accessFile(r)))
	writeAccessLines(t, c, r, false, seqRange(base, 31, 40)...)
	old, _ = os.ReadFile(c.accessFile(r))
	gz(2, strings.Split(strings.TrimSpace(string(old)), "\n")...)
	must(t, os.Remove(c.accessFile(r)))
	writeAccessLines(t, c, r, false, seqRange(base, 41, 45)...)
	c.StartAccessCollector()
	c.AccessSync()
	want = append(want, append(wantSeq(26, 30), append(wantSeq(31, 40), wantSeq(41, 45)...)...)...)
	if got := storedSeq(t, c, r); !equalInts(got, want) {
		t.Fatalf("comprimido, painel parado: %v", got)
	}
	c.AccessSync()
	if got := storedSeq(t, c, r); !equalInts(got, want) {
		t.Fatalf("repetiu: %v", got)
	}
}

// O .gz de um rodado pode herdar o número do inode do arquivo que vinha sendo
// lido (o Caddy cria o .gz e apaga o original: o sistema de arquivos reaproveita
// o inode livre). Ele nunca é "o mesmo arquivo": o que faltava é achado pelo
// horário e nenhum rodado é pulado.
func TestAccessTailGzWithReusedInodeLosesNothing(t *testing.T) {
	c, r := accessFixture(t)
	base := time.Now().Add(-time.Hour)
	c.StartAccessCollector()
	writeAccessLines(t, c, r, false, seqRange(base, 1, 10)...)
	c.AccessSync() // o painel lê o access.log (inode X) até aqui

	// Painel sem ler: duas rotações, e depois o Caddy "comprime" os dois.
	writeAccessLines(t, c, r, true, seqRange(base, 11, 20)...)
	t1 := rolledName(c, r, 1)
	must(t, os.Rename(c.accessFile(r), t1)) // mesmo inode X, outro nome
	writeAccessLines(t, c, r, false, seqRange(base, 21, 30)...)
	t2 := rolledName(c, r, 2)
	must(t, os.Rename(c.accessFile(r), t2))
	writeAccessLines(t, c, r, false, seqRange(base, 31, 35)...)

	gzBytes := func(path string) []byte {
		b, err := os.ReadFile(path)
		must(t, err)
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		w.Write(b)
		w.Close()
		return buf.Bytes()
	}
	// t2: um .gz comum (outro inode).
	g2 := gzBytes(t2)
	must(t, os.WriteFile(t2+".gz", g2, 0o600))
	must(t, os.Remove(t2))
	// t1: o .gz com o MESMO inode X (hard link, o original some, o conteúdo vira gzip).
	g1 := gzBytes(t1)
	must(t, os.Link(t1, t1+".gz"))
	must(t, os.Remove(t1))
	must(t, os.WriteFile(t1+".gz", g1, 0o600)) // O_TRUNC no mesmo inode
	c.AccessSync()
	if got := storedSeq(t, c, r); !equalInts(got, wantSeq(1, 35)) {
		t.Fatalf("o .gz com inode reaproveitado fez pular linhas: %v", got)
	}
	c.AccessSync()
	if got := storedSeq(t, c, r); !equalInts(got, wantSeq(1, 35)) {
		t.Fatalf("repetiu: %v", got)
	}
}

// accessIsSameFile: .gz nunca; sem compressão exige o mesmo inode E o mesmo começo.
func TestAccessIsSameFile(t *testing.T) {
	c, r := accessFixture(t)
	base := time.Now().Add(-time.Hour)
	writeAccessLines(t, c, r, false, seqRange(base, 1, 3)...)
	fi, _ := os.Stat(c.accessFile(r))
	f, _ := os.Open(c.accessFile(r))
	head := make([]byte, 64)
	n, _ := f.ReadAt(head, 0)
	f.Close()
	tl := &accessTail{info: fi, head: head[:n]}
	plain := rolledName(c, r, 1)
	must(t, os.Rename(c.accessFile(r), plain))
	if !c.accessIsSameFile(tl, plain) {
		t.Fatal("o mesmo arquivo com outro nome não foi reconhecido")
	}
	// um arquivo de outro conteúdo com o mesmo inode (reaproveitado) não vale
	must(t, os.WriteFile(plain, []byte("outra coisa inteira, com bem mais de sessenta e quatro bytes de conteudo aqui!!\n"), 0o600))
	if c.accessIsSameFile(tl, plain) {
		t.Fatal("conteúdo diferente no mesmo inode foi aceito")
	}
	gz := plain + ".gz"
	must(t, os.Rename(plain, gz))
	if c.accessIsSameFile(tl, gz) {
		t.Fatal(".gz aceito como o arquivo que vinha sendo lido")
	}
}

func accessGenOf(t *testing.T, c *Client, r Ref) string {
	t.Helper()
	all, err := docMap[AccessLogConfig](c, "access-log")
	must(t, err)
	return all[accessKey(r)].Gen
}

// O Caddy mantém aberto o writer de um arquivo que já abriu, mesmo depois de o
// log sair da config e o arquivo ser apagado; religar com o MESMO caminho
// reaproveitaria esse writer (um arquivo apagado: o log some sem erro). Cada
// ativação tem o seu arquivo: religar, ou recriar a app com o mesmo nome, é
// outro caminho; só trocar os caminhos de quem já está ligado mantém o arquivo.
func TestAccessLogEachActivationHasItsOwnFile(t *testing.T) {
	c, s, r, _ := mtlsFixture(t)
	t.Cleanup(c.StopAccessCollector)
	ctx := context.Background()
	base := time.Now().Add(-time.Hour)
	caddyfilePath := func() string {
		b := mustRead(t, c)
		i := strings.Index(b, "output file ")
		if i < 0 {
			return ""
		}
		return strings.Fields(b[i:])[2]
	}
	if _, err := c.SetAccessLog(ctx, r, []string{"/a/"}); err != nil {
		t.Fatal(err)
	}
	g1, p1 := accessGenOf(t, c, r), caddyfilePath()
	if g1 == "" || p1 != "/data/access/web-prod/"+g1+"/access.log" {
		t.Fatalf("1ª ativação: gen=%q caminho=%q", g1, p1)
	}
	// Só os caminhos mudam: o mesmo arquivo.
	if _, err := c.SetAccessLog(ctx, r, []string{"/a/", "/b/"}); err != nil {
		t.Fatal(err)
	}
	if g := accessGenOf(t, c, r); g != g1 || caddyfilePath() != p1 {
		t.Fatalf("trocar os caminhos mudou o arquivo: %q %q", g, caddyfilePath())
	}
	writeAccessLines(t, c, r, false, seqRange(base, 1, 5)...)
	c.StartAccessCollector()
	c.AccessSync()
	if got := storedSeq(t, c, r); !equalInts(got, wantSeq(1, 5)) {
		t.Fatalf("1ª geração: %v", got)
	}
	oldDir := c.accessDir(r)

	// Desligar e religar: outro arquivo; o antigo some (esvaziado e apagado).
	if _, err := c.RemoveAccessLog(ctx, r); err != nil {
		t.Fatal(err)
	}
	if fileExists(oldDir) {
		t.Fatal("a pasta da 1ª geração ficou depois de desligar")
	}
	if _, err := c.SetAccessLog(ctx, r, []string{"/a/"}); err != nil {
		t.Fatal(err)
	}
	g2, p2 := accessGenOf(t, c, r), caddyfilePath()
	if g2 == "" || g2 == g1 || p2 == p1 {
		t.Fatalf("religar reaproveitou o arquivo: %q/%q %q/%q", g1, g2, p1, p2)
	}
	// O painel lê o arquivo da geração nova; o que o Caddy escrever lá entra.
	writeAccessLines(t, c, r, false, seqRange(base, 6, 10)...)
	c.AccessSync()
	if got := storedSeq(t, c, r); !equalInts(got, wantSeq(1, 10)) {
		t.Fatalf("2ª geração: %v", got)
	}

	// App apagada e recriada com o mesmo nome (a config sai com ela).
	c.dropProxyConf(r)
	if fileExists(c.accessBase(r)) {
		t.Fatal("a pasta do ambiente removido ficou")
	}
	if _, err := c.SetAccessLog(ctx, r, nil); err != nil {
		t.Fatal(err)
	}
	if g3 := accessGenOf(t, c, r); g3 == "" || g3 == g2 || g3 == g1 {
		t.Fatalf("app recriada reaproveitou a geração: %q", g3)
	}
	_ = s
}

// As gerações antigas (config que mudou por fora, ou sobras) saem na limpeza,
// com os arquivos esvaziados antes: o Caddy pode manter um deles aberto.
func TestAccessCleanupRemovesOldGenerationsAndEmptiesFiles(t *testing.T) {
	c, r := accessFixture(t)
	gen := accessGenOf(t, c, r)
	root := c.accessBase(r)
	old := filepath.Join(root, "velha")
	must(t, os.MkdirAll(old, 0o700))
	f := filepath.Join(old, "access.log")
	must(t, os.WriteFile(f, []byte(strings.Repeat("x", 4096)), 0o600))
	held, err := os.Open(f) // "o Caddy" segura o arquivo aberto
	must(t, err)
	defer held.Close()
	cur := filepath.Join(root, gen)
	must(t, os.MkdirAll(cur, 0o700))
	must(t, os.WriteFile(filepath.Join(cur, "access.log"), []byte("fica\n"), 0o600))
	c.cleanAccessFiles([]site{{Service: "web-prod", AccessLog: &AccessLogConfig{Gen: gen}}})
	if fileExists(old) {
		t.Fatal("geração antiga ficou")
	}
	if !fileExists(filepath.Join(cur, "access.log")) {
		t.Fatal("a geração atual foi apagada")
	}
	if st, _ := held.Stat(); st.Size() != 0 {
		t.Fatalf("o arquivo que o Caddy ainda segura não foi esvaziado: %d bytes", st.Size())
	}
}

// Renomear a → b → a com o log ligado: o caminho de cada nome é sempre um que o
// Caddy nunca abriu (o gen é novo a cada cópia), e as linhas do nome de volta entram.
func TestAccessLogRenameBackGetsAFreshFile(t *testing.T) {
	c, a := accessFixture(t)
	ctx := context.Background()
	b := Ref{"web2", "prod"}
	base := time.Now().Add(-time.Hour)
	seen := map[string]bool{}
	path := func(r Ref) string {
		return filepath.Join("/data/access", r.Service(), accessGenOf(t, c, r), "access.log")
	}
	seen[path(a)] = true
	// a → b
	c.copyProxyConf(a, b)
	c.dropProxyConf(a)
	if p := path(b); seen[p] || accessGenOf(t, c, b) == "" {
		t.Fatalf("a→b reaproveitou um caminho: %s", p)
	} else {
		seen[p] = true
	}
	// b → a (o nome que a app já teve)
	c.copyProxyConf(b, a)
	c.dropProxyConf(b)
	p := path(a)
	if seen[p] {
		t.Fatalf("b→a voltou ao caminho da 1ª ativação: %s", p)
	}
	// o painel lê a pasta da geração nova
	writeAccessLines(t, c, a, false, seqRange(base, 1, 5)...)
	c.StartAccessCollector()
	c.AccessSync()
	if got := storedSeq(t, c, a); !equalInts(got, wantSeq(1, 5)) {
		t.Fatalf("depois do rename de volta: %v", got)
	}
	if _, err := c.ShowAccessLog(ctx, a); err != nil {
		t.Fatal(err)
	}
}
