package swarm

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Log de acesso do proxy, por ambiente e opcional. O Caddy de cada site com
// log ligado escreve uma linha JSON por requisição num socket unix
// (<data>/caddy/data/access.sock, a pasta que o container já monta em /data):
// sem arquivo, sem rotação. O painel escuta nesse socket, filtra o que importa
// e grava na tabela access do logs.db, na mesma conta de retenção das linhas
// de log do ambiente (envs.bytes; a limpeza apaga as mais velhas das duas).
//
// Nunca entram: corpo, cabeçalhos (Authorization, Cookie, os personalizados),
// query string (o Caddy a apaga do caminho antes de escrever; aqui se corta
// de novo) e cabeçalhos da resposta. Entrega de melhor esforço: com o painel
// parado o Caddy não trava nenhuma requisição e as linhas do período se
// perdem; a primeira depois da volta também pode cair.

// AccessLogConfig: os prefixos de caminho que são registrados (vazio = todos).
type AccessLogConfig struct {
	Paths []string `json:"paths,omitempty"`
}

// AccessLogInfo é a config como a API, a CLI e o MCP mostram.
type AccessLogInfo struct {
	Enabled bool     `json:"enabled"`
	Paths   []string `json:"paths"`
}

func accessLogInfo(cfg *AccessLogConfig) AccessLogInfo {
	if cfg == nil {
		return AccessLogInfo{Paths: []string{}}
	}
	return AccessLogInfo{Enabled: true, Paths: append([]string{}, cfg.Paths...)}
}

// AccessLine é uma requisição registrada. Time é o fim da resposta.
type AccessLine struct {
	Time    string `json:"time"`
	IP      string `json:"ip"`
	Method  string `json:"method"`
	Path    string `json:"path"`
	Status  int    `json:"status"`
	Ms      int64  `json:"ms"`
	Bytes   int64  `json:"bytes"` // bytes da resposta
	Verify  string `json:"verify,omitempty"`
	Subject string `json:"subject,omitempty"`
	Cursor  string `json:"cursor,omitempty"`
}

// AccessPage é uma página, da mais velha para a mais nova.
type AccessPage struct {
	Lines  []AccessLine `json:"lines"`
	Before string       `json:"before"`
}

// AccessView: a página com a política de retenção e o espaço do ambiente.
type AccessView struct {
	AccessPage
	Policy LogPolicyInfo `json:"policy"`
	Size   int64         `json:"size"`
}

func accessKey(r Ref) string { return r.App + "/" + r.Env }

// accessLoggerName: o nome do logger do Caddy do site.
func accessLoggerName(service string) string { return "dokk_acc_" + service }

func (c *Client) accessSock() string { return filepath.Join(c.caddyDir(), "data", "access.sock") }

// ---- config ----

// SetAccessLog liga o log do ambiente; paths vazio registra a app inteira.
func (c *Client) SetAccessLog(ctx context.Context, r Ref, paths []string) (AccessLogInfo, error) {
	if _, err := c.get(ctx, r); err != nil {
		return AccessLogInfo{}, err
	}
	if len(paths) > MaxMTLSPaths {
		return AccessLogInfo{}, &MTLSError{Reason: "paths-count"}
	}
	seen := map[string]bool{}
	var ps []string
	for _, p := range paths {
		if !ValidMTLSPath(p) {
			return AccessLogInfo{}, &MTLSError{Reason: "path", Detail: p}
		}
		if !seen[p] {
			seen[p] = true
			ps = append(ps, p)
		}
	}
	// O socket antes do reload: o Caddy o abre ao carregar a config.
	c.StartAccessCollector()
	cfg := AccessLogConfig{Paths: ps}
	return c.swapAccessLog(ctx, r, &cfg)
}

// RemoveAccessLog desliga o log (as linhas já gravadas ficam até a retenção).
func (c *Client) RemoveAccessLog(ctx context.Context, r Ref) (AccessLogInfo, error) {
	if _, err := c.get(ctx, r); err != nil {
		return AccessLogInfo{}, err
	}
	return c.swapAccessLog(ctx, r, nil)
}

// ShowAccessLog devolve a config do ambiente.
func (c *Client) ShowAccessLog(ctx context.Context, r Ref) (AccessLogInfo, error) {
	if _, err := c.get(ctx, r); err != nil {
		return AccessLogInfo{}, err
	}
	all, err := docMap[AccessLogConfig](c, "access-log")
	if err != nil {
		return AccessLogInfo{}, err
	}
	if cfg, ok := all[accessKey(r)]; ok {
		return accessLogInfo(&cfg), nil
	}
	return accessLogInfo(nil), nil
}

func (c *Client) swapAccessLog(ctx context.Context, r Ref, cfg *AccessLogConfig) (AccessLogInfo, error) {
	unlock, err := c.lockProxy()
	if err != nil {
		return AccessLogInfo{}, err
	}
	defer unlock()
	key := accessKey(r)
	var old AccessLogConfig
	var had bool
	set := func(v *AccessLogConfig) error {
		return editDocMap(c, "access-log", func(all map[string]AccessLogConfig) {
			old, had = all[key]
			if v == nil {
				delete(all, key)
			} else {
				all[key] = *v
			}
		})
	}
	if err := set(cfg); err != nil {
		return AccessLogInfo{}, err
	}
	prev, prevHad := old, had
	c.accessCache.Store(nil)
	if err := c.syncProxyLocked(ctx, false); err != nil {
		if prevHad {
			set(&prev)
		} else {
			set(nil)
		}
		c.accessCache.Store(nil)
		return AccessLogInfo{}, err
	}
	return accessLogInfo(cfg), nil
}

func (c *Client) dropAccessLog(r Ref) {
	editDocMap(c, "access-log", func(all map[string]AccessLogConfig) { delete(all, accessKey(r)) })
	c.accessCache.Store(nil)
}

func (c *Client) copyAccessLog(from, to Ref) {
	editDocMap(c, "access-log", func(all map[string]AccessLogConfig) {
		if v, ok := all[accessKey(from)]; ok {
			all[accessKey(to)] = v
		}
	})
	c.accessCache.Store(nil)
}

// accessConf: a config por ambiente, em cache até uma mudança (só o painel a
// muda). Ilegível = vazio aqui (o Caddyfile, que lê o doc direto, não é gerado).
func (c *Client) accessConf() map[string]AccessLogConfig {
	if m := c.accessCache.Load(); m != nil {
		return *m
	}
	all, err := docMap[AccessLogConfig](c, "access-log")
	if err != nil {
		return nil
	}
	c.accessCache.Store(&all)
	return all
}

// ---- Caddyfile ----

// accessLogBlock: o `log` do site (fora do route). soft_start: o Caddy sobe
// mesmo sem o painel (as linhas se perdem), em vez de recusar a config inteira. A query sai do caminho, e
// cabeçalhos, TLS e cabeçalhos da resposta são apagados antes de escrever.
func accessLogBlock(service string) string {
	return "\tlog " + accessLoggerName(service) + " {\n" +
		"\t\toutput net unix//data/access.sock {\n\t\t\tdial_timeout 1s\n\t\t\tsoft_start\n\t\t}\n" +
		"\t\tformat filter {\n\t\t\twrap json\n\t\t\tfields {\n" +
		"\t\t\t\trequest>headers delete\n\t\t\t\trequest>tls delete\n\t\t\t\trequest>uri regexp \\?.* \"\"\n\t\t\t\tresp_headers delete\n" +
		"\t\t\t}\n\t\t}\n\t}\n"
}

// accessLogRules: dentro do route, depois do mapa que define {dokk_verify}
// (com mTLS) e antes de qualquer resposta (o 403 e o 413 também entram no log).
func accessLogRules(cfg *AccessLogConfig, mtls bool) string {
	var b strings.Builder
	if len(cfg.Paths) > 0 {
		var pats []string
		for _, p := range cfg.Paths {
			pats = append(pats, caddyPathPattern(p))
		}
		b.WriteString("\t\t@dokk_nolog not path " + strings.Join(pats, " ") + "\n\t\tlog_skip @dokk_nolog\n")
	}
	if mtls {
		b.WriteString("\t\tlog_append verify {dokk_verify}\n\t\tlog_append subject {http.request.tls.client.subject}\n")
	}
	return b.String()
}

// ---- coleta ----

type accessItem struct {
	ref  Ref
	line AccessLine
	size int64
	done chan struct{}
}

var (
	accessMethodRe = regexp.MustCompile(`^[A-Z]{1,16}$`)
	accessVerifyRe = regexp.MustCompile(`^(SUCCESS|NONE)$`)
)

// StartAccessCollector abre o socket e começa a gravar (idempotente). Sem a
// pasta de dados do Caddy, não faz nada.
func (c *Client) StartAccessCollector() {
	if c.DataDir == "" {
		return
	}
	c.accessMu.Lock()
	defer c.accessMu.Unlock()
	if c.accessLn != nil {
		return
	}
	sock := c.accessSock()
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		log.Printf("access-log: %v", err)
		return
	}
	os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		log.Printf("access-log: %v", err)
		return
	}
	os.Chmod(sock, 0o600)
	c.accessLn = ln
	c.accessIn = make(chan accessItem, 20000)
	go c.accessWrite(c.accessIn)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go c.accessConn(conn, c.accessIn)
		}
	}()
}

// StopAccessCollector fecha o socket (testes e desligamento).
func (c *Client) StopAccessCollector() {
	c.accessMu.Lock()
	defer c.accessMu.Unlock()
	if c.accessLn != nil {
		c.accessLn.Close()
		os.Remove(c.accessSock())
		c.accessLn = nil
	}
}

// StartAccessCollectorIfUsed liga o socket na subida do painel quando algum
// ambiente já tem o log ligado.
func (c *Client) StartAccessCollectorIfUsed() {
	if len(c.accessConf()) > 0 {
		c.StartAccessCollector()
	}
}

func (c *Client) accessConn(conn net.Conn, in chan<- accessItem) {
	defer conn.Close()
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64<<10), 256<<10)
	for sc.Scan() {
		if it, ok := c.parseAccess(sc.Bytes()); ok {
			select {
			case in <- it:
			default: // fila cheia: melhor esforço, descarta
			}
		}
	}
}

// parseAccess lê uma linha do log do Caddy. Só vale a de um logger nosso, de
// um ambiente com o log ligado; cada campo é validado de novo.
func (c *Client) parseAccess(b []byte) (accessItem, bool) {
	var j struct {
		Ts      float64 `json:"ts"`
		Logger  string  `json:"logger"`
		Request struct {
			RemoteIP string `json:"remote_ip"`
			Method   string `json:"method"`
			URI      string `json:"uri"`
		} `json:"request"`
		Duration float64 `json:"duration"`
		Size     int64   `json:"size"`
		Status   int     `json:"status"`
		Verify   *string `json:"verify"`
		Subject  *string `json:"subject"`
	}
	if json.Unmarshal(b, &j) != nil {
		return accessItem{}, false
	}
	svc, ok := strings.CutPrefix(j.Logger, "http.log.access."+accessLoggerName(""))
	if !ok {
		return accessItem{}, false
	}
	i := strings.LastIndex(svc, "-")
	if i < 1 {
		return accessItem{}, false
	}
	ref := Ref{App: svc[:i], Env: svc[i+1:]}
	if !ref.Valid() {
		return accessItem{}, false
	}
	if _, on := c.accessConf()[accessKey(ref)]; !on {
		return accessItem{}, false
	}
	path := j.Request.URI
	if q := strings.IndexAny(path, "?#"); q >= 0 {
		path = path[:q]
	}
	if len(path) > 2048 {
		path = path[:2048]
	}
	l := AccessLine{
		Time:   time.Unix(0, int64(j.Ts*1e9)).UTC().Format(logTimeFmt),
		Method: j.Request.Method,
		Path:   strings.ToValidUTF8(path, ""),
		Status: j.Status,
		Ms:     int64(j.Duration*1000 + 0.5),
		Bytes:  max(j.Size, 0),
	}
	if ip := net.ParseIP(j.Request.RemoteIP); ip != nil {
		l.IP = ip.String()
	}
	if !accessMethodRe.MatchString(l.Method) || j.Status < 100 || j.Status > 599 || l.IP == "" {
		return accessItem{}, false
	}
	if j.Verify != nil && accessVerifyRe.MatchString(*j.Verify) {
		l.Verify = *j.Verify
	}
	if j.Subject != nil {
		s := *j.Subject
		if len(s) > 512 {
			s = s[:512]
		}
		if utf8.ValidString(s) {
			l.Subject = s
		}
	}
	size := int64(len(l.Time) + len(l.IP) + len(l.Method) + len(l.Path) + len(l.Verify) + len(l.Subject) + 24)
	return accessItem{ref: ref, line: l, size: size}, true
}

// AccessSync espera o escritor gravar o que já chegou (testes e leituras que
// querem ver o que acabou de entrar).
func (c *Client) AccessSync() {
	c.accessMu.Lock()
	in := c.accessIn
	c.accessMu.Unlock()
	if in == nil {
		return
	}
	done := make(chan struct{})
	in <- accessItem{done: done}
	<-done
}

func (c *Client) accessWrite(in <-chan accessItem) {
	var batch []accessItem
	var waiting []chan struct{}
	t := time.NewTimer(logBatchEvery)
	flush := func() {
		if len(batch) > 0 {
			c.accessCommit(batch)
			batch = batch[:0]
		}
		for _, d := range waiting {
			close(d)
		}
		waiting = waiting[:0]
		t.Reset(logBatchEvery)
	}
	for {
		select {
		case it := <-in:
			if it.done != nil {
				waiting = append(waiting, it.done)
				flush()
				continue
			}
			if batch = append(batch, it); len(batch) >= logBatchLines {
				flush()
			}
		case <-t.C:
			flush()
		}
	}
}

func (c *Client) accessCommit(batch []accessItem) {
	db, err := c.logsDB()
	if err != nil {
		log.Printf("access-log: %v", err)
		return
	}
	ps, _ := c.LogPolicies()
	conf := c.accessConf()
	now := time.Now()
	err = db.Tx(func(tx *sql.Tx) error {
		ins, err := tx.Prepare(`INSERT INTO access (env, time, ip, method, path, status, ms, bytes, verify, subject, size, at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer ins.Close()
		ids := map[Ref]int64{}
		added := map[Ref]int64{}
		for _, it := range batch {
			if _, on := conf[accessKey(it.ref)]; !on {
				continue // desligado ou removido enquanto a linha esperava
			}
			id, ok := ids[it.ref]
			if !ok {
				if _, err := tx.Exec(`INSERT OR IGNORE INTO envs (app, env) VALUES (?, ?)`, it.ref.App, it.ref.Env); err != nil {
					return err
				}
				if err := tx.QueryRow(`SELECT id FROM envs WHERE app = ? AND env = ?`, it.ref.App, it.ref.Env).Scan(&id); err != nil {
					return err
				}
				ids[it.ref] = id
			}
			l := it.line
			if _, err := ins.Exec(id, l.Time, l.IP, l.Method, l.Path, l.Status, l.Ms, l.Bytes, l.Verify, l.Subject, it.size, now.UnixNano()); err != nil {
				return err
			}
			added[it.ref] += it.size
		}
		for r, n := range added {
			if _, err := tx.Exec(`UPDATE envs SET bytes = bytes + ? WHERE id = ?`, n, ids[r]); err != nil {
				return err
			}
			p, _ := ps.For(r)
			if _, err := pruneEnv(tx, ids[r], p, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		log.Printf("access-log: lote de %d linhas não gravado: %v", len(batch), err)
	}
}

// ---- leitura ----

// ReadAccess devolve as últimas n linhas anteriores ao cursor before, só das
// que começam por um dos prefixos de paths (vazio = todas).
func (c *Client) ReadAccess(r Ref, paths []string, before string, n int) (AccessPage, error) {
	page := AccessPage{Lines: []AccessLine{}}
	end := int64(1<<63 - 1)
	if before != "" {
		if !logCursorRe.MatchString(before) {
			return page, &InvalidLogCursorError{Cursor: before}
		}
		end, _ = strconv.ParseInt(before, 10, 64)
	}
	db, err := c.logsDB()
	if err != nil {
		return page, err
	}
	tx, err := db.R.Begin()
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	var env int64
	if err := tx.QueryRow(`SELECT id FROM envs WHERE app = ? AND env = ?`, r.App, r.Env).Scan(&env); errors.Is(err, sql.ErrNoRows) {
		return page, nil
	} else if err != nil {
		return page, err
	}
	where, args := `env = ? AND id < ?`, []any{env, end}
	if len(paths) > 0 {
		var ors []string
		for _, p := range paths {
			ors = append(ors, `substr(path, 1, ?) = ?`)
			args = append(args, len(p), p)
		}
		where += ` AND (` + strings.Join(ors, " OR ") + `)`
	}
	rows, err := tx.Query(`SELECT id, time, ip, method, path, status, ms, bytes, verify, subject FROM access WHERE `+where+` ORDER BY id DESC LIMIT ?`, append(args, max(n, 0))...)
	if err != nil {
		return page, err
	}
	var rev []AccessLine
	oldest := end
	for rows.Next() {
		var l AccessLine
		var id int64
		if err := rows.Scan(&id, &l.Time, &l.IP, &l.Method, &l.Path, &l.Status, &l.Ms, &l.Bytes, &l.Verify, &l.Subject); err != nil {
			rows.Close()
			return page, err
		}
		l.Cursor = strconv.FormatInt(id, 10)
		rev = append(rev, l)
		oldest = id
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return page, err
	}
	for i := len(rev) - 1; i >= 0; i-- {
		page.Lines = append(page.Lines, rev[i])
	}
	var more bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM access WHERE `+where+`)`, replaceEnd(args, oldest)...).Scan(&more); err != nil {
		return page, err
	}
	if more && len(rev) > 0 {
		page.Before = strconv.FormatInt(oldest, 10)
	}
	return page, nil
}

// replaceEnd troca o limite (id < ?) dos argumentos pelo da página lida.
func replaceEnd(args []any, end int64) []any {
	out := append([]any{}, args...)
	out[1] = end
	return out
}

// AccessView lê a página com a política e o espaço do ambiente.
func (c *Client) AccessView(r Ref, paths []string, before string, n int) (AccessView, error) {
	page, err := c.ReadAccess(r, paths, before, n)
	if err != nil {
		return AccessView{}, err
	}
	pol, err := c.LogPolicy(r)
	return AccessView{AccessPage: page, Policy: pol, Size: c.LogUsage(r)}, err
}
