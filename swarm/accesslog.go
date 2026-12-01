package swarm

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Log de acesso do proxy, por ambiente e opcional. O Caddy de cada site com
// log ligado escreve uma linha JSON por requisição num ARQUIVO
// (<data>/caddy/data/access/<serviço>/access.log, na pasta que o container já
// monta em /data; rotação do próprio Caddy: 10MiB, 2 antigos). O painel lê
// os arquivos (tail a cada segundo, seguindo a rotação), filtra o que importa e
// grava na tabela access do logs.db, na mesma conta de retenção das linhas de
// log do ambiente (envs.bytes; a limpeza apaga as mais velhas das duas).
//
// Arquivo, e não um socket: escrever num socket cujo leitor está vivo e parado
// (SIGSTOP, depurador, VM migrando) prende CADA requisição do site na escrita
// do log. Num arquivo o Caddy nunca espera o painel: parado ou morto, as linhas
// ficam no arquivo e são lidas quando ele volta (as que a rotação já apagou
// se perdem).
//
// Nunca entram: corpo, cabeçalhos (Authorization, Cookie, os personalizados),
// query string, esquema, usuário e senha de uma URI em forma absoluta (o Caddy
// os apaga do caminho antes de escrever; aqui se corta de novo) e cabeçalhos
// da resposta.

// AccessLogConfig: os prefixos de caminho que são registrados (vazio = todos).
type AccessLogConfig struct {
	Paths []string `json:"paths,omitempty"`
	// Gen: um nome por ativação do log (access/<serviço>/<gen>/access.log). O
	// Caddy mantém aberto o writer de um arquivo que já abriu, mesmo depois de
	// o log sair da config e do arquivo ser apagado: religar com o mesmo caminho
	// reaproveitaria esse writer, que escreve num arquivo apagado.
	Gen string `json:"gen,omitempty"`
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

func (c *Client) accessBase(r Ref) string {
	return filepath.Join(c.caddyDir(), "data", "access", r.Service())
}

// AccessDir é a pasta do log de acesso do ambiente na ativação atual (onde o
// Caddy escreve; o painel lê daqui).
func (c *Client) AccessDir(r Ref) string { return c.accessDir(r) }

// accessDir: a pasta da geração atual do log do ambiente.
func (c *Client) accessDir(r Ref) string {
	if g := c.accessConf()[accessKey(r)].Gen; g != "" {
		return filepath.Join(c.accessBase(r), g)
	}
	return c.accessBase(r)
}

func (c *Client) accessFile(r Ref) string { return filepath.Join(c.accessDir(r), "access.log") }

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
				return
			}
			// Ligado de novo (ou ambiente recriado): outra geração, outro arquivo.
			// Mudar só os caminhos de quem já está ligado mantém o arquivo.
			if v.Gen == "" {
				if had && old.Gen != "" {
					v.Gen = old.Gen
				} else {
					v.Gen = newAccessGen()
				}
			}
			all[key] = *v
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

// cleanAccessFiles apaga o que não é mais de nenhum log ligado: a pasta de quem
// deixou de ter o log (ou de existir) e as gerações antigas de quem tem. Roda
// depois de o Caddy recarregar a config sem eles.
func (c *Client) cleanAccessFiles(sites []site) {
	want := map[string]string{}
	for _, s := range sites {
		if s.AccessLog != nil {
			want[s.Service] = s.AccessLog.Gen
		}
	}
	root := filepath.Join(c.caddyDir(), "data", "access")
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		gen, on := want[e.Name()]
		dir := filepath.Join(root, e.Name())
		if !e.IsDir() {
			continue
		}
		if !on {
			removeAccessTree(dir)
			continue
		}
		subs, _ := os.ReadDir(dir)
		for _, sub := range subs {
			if gen == "" && !sub.IsDir() {
				continue // geração sem nome (config antiga): os arquivos ficam
			}
			if sub.Name() != gen {
				removeAccessTree(filepath.Join(dir, sub.Name()))
			}
		}
	}
}

// removeAccessTree apaga a pasta; os arquivos são esvaziados antes, porque o
// Caddy pode manter um deles aberto (o espaço só volta com o arquivo vazio).
func removeAccessTree(dir string) {
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			os.Truncate(p, 0)
		}
		return nil
	})
	os.RemoveAll(dir)
}

func newAccessGen() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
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

// accessLogBlock: o `log` do site (fora do route). O caminho perde query,
// esquema, usuário e host de uma URI em forma absoluta; cabeçalhos, TLS e
// cabeçalhos da resposta são apagados antes de escrever.
func accessLogBlock(service, gen string) string {
	dir := "/data/access/" + service
	if gen != "" {
		dir += "/" + gen
	}
	return "\tlog " + accessLoggerName(service) + " {\n" +
		"\t\toutput file " + dir + "/access.log {\n\t\t\troll_size 10MiB\n\t\t\troll_uncompressed\n\t\t\troll_keep 4\n\t\t}\n" +
		"\t\tformat filter {\n\t\t\twrap json\n\t\t\tfields {\n" +
		"\t\t\t\trequest>headers delete\n\t\t\t\trequest>tls delete\n\t\t\t\trequest>uri regexp ([?#].*$|^[A-Za-z][A-Za-z0-9+.-]*://[^/?]*|^//[^/?]*) \"\"\n\t\t\t\tresp_headers delete\n" +
		"\t\t\t}\n\t\t}\n\t}\n"
}

// accessLogRules: dentro do route, depois do mapa que define {dokk_verify}
// (com mTLS) e antes de qualquer resposta (o 403 e o 413 também entram no log).
// raw: o site tem caminhos de mTLS; o log_skip usa o caminho normalizado, e as
// tentativas de contorno (";", "..", "\\") que o mTLS recusa não casam com o
// prefixo, então entram no log também.
func accessLogRules(cfg *AccessLogConfig, mtls, raw bool) string {
	var b strings.Builder
	if len(cfg.Paths) > 0 {
		var pats []string
		for _, p := range cfg.Paths {
			pats = append(pats, caddyPathPattern(p))
		}
		b.WriteString("\t\t@dokk_nolog {\n\t\t\tnot path " + strings.Join(pats, " ") + "\n")
		if raw {
			b.WriteString("\t\t\tnot expression `{http.request.uri}.matches('" + rawPathRe + "')`\n")
		}
		b.WriteString("\t\t}\n\t\tlog_skip @dokk_nolog\n")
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
	accessSchemeRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)
)

const (
	accessPollEvery = time.Second
	accessLineMax   = 256 << 10 // uma linha maior que isto é descartada
)

// accessTail é até onde o arquivo de um ambiente já foi lido.
type accessTail struct {
	info      os.FileInfo // o arquivo lido (para notar a rotação)
	head      []byte      // o começo dele: um arquivo novo pode reaproveitar o inode do antigo
	off       int64
	carry     []byte            // fim de linha ainda incompleto
	cut       string            // o horário da linha mais nova lida
	seen      map[string]string // chave → horário das linhas lidas na última janela (accessWindow antes de cut)
	initial   bool
	filtering bool   // a leitura em curso descarta o que já foi lido (ver accessSeen)
	gen       string // a geração do log a que este estado pertence
}

// StartAccessCollector começa a ler os arquivos do log de acesso (idempotente).
func (c *Client) StartAccessCollector() {
	if c.DataDir == "" {
		return
	}
	c.accessMu.Lock()
	defer c.accessMu.Unlock()
	if c.accessStop != nil {
		return
	}
	stop := make(chan struct{})
	in := make(chan accessItem, 20000)
	poke := make(chan chan struct{})
	c.accessStop, c.accessIn, c.accessPoke = stop, in, poke
	c.accessWG.Add(2)
	go func() {
		defer c.accessWG.Done()
		c.accessWrite(in, stop)
	}()
	go func() {
		defer c.accessWG.Done()
		tails := map[Ref]*accessTail{}
		t := time.NewTicker(accessPollEvery)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				c.accessPoll(tails, in, stop)
			case ack := <-poke:
				c.accessPoll(tails, in, stop)
				done := make(chan struct{})
				select {
				case in <- accessItem{done: done}:
					select {
					case <-done:
					case <-stop:
					}
				case <-stop:
				}
				close(ack)
			}
		}
	}()
}

// StopAccessCollector para a leitura (testes e desligamento).
func (c *Client) StopAccessCollector() {
	c.accessMu.Lock()
	defer c.accessMu.Unlock()
	if c.accessStop != nil {
		close(c.accessStop)
		c.accessStop, c.accessIn, c.accessPoke = nil, nil, nil
		c.accessWG.Wait() // nenhuma gravação em andamento depois daqui
	}
}

// StartAccessCollectorIfUsed liga a leitura na subida do painel quando algum
// ambiente já tem o log ligado.
func (c *Client) StartAccessCollectorIfUsed() {
	if len(c.accessConf()) > 0 {
		c.StartAccessCollector()
	}
}

// AccessSync lê o que já está nos arquivos e espera o escritor gravar (testes
// e leituras que querem ver o que acabou de entrar).
func (c *Client) AccessSync() {
	c.accessMu.Lock()
	poke := c.accessPoke
	c.accessMu.Unlock()
	if poke == nil {
		return
	}
	ack := make(chan struct{})
	select {
	case poke <- ack:
		<-ack
	case <-time.After(10 * time.Second):
	}
}

// accessPoll lê o que cresceu nos arquivos dos ambientes com o log ligado.
func (c *Client) accessPoll(tails map[Ref]*accessTail, in chan<- accessItem, stop <-chan struct{}) {
	conf := c.accessConf()
	on := map[Ref]bool{}
	for key, cfg := range conf {
		app, env, ok := strings.Cut(key, "/")
		if r := (Ref{App: app, Env: env}); ok && r.Valid() {
			on[r] = true
			if t := tails[r]; t != nil && t.gen != cfg.Gen {
				delete(tails, r) // outra ativação do log: outro arquivo, começa limpo
			}
		}
	}
	for r := range tails {
		if !on[r] {
			delete(tails, r)
		}
	}
	for r := range on {
		t := tails[r]
		if t == nil {
			t = c.newAccessTail(r)
			t.gen = conf[accessKey(r)].Gen
			tails[r] = t
		}
		c.accessTailOnce(r, t, in, stop)
	}
}

// accessWindow: o Caddy escreve as linhas com o horário de quando a resposta
// terminou, e requisições concorrentes podem gravar fora de ordem por alguns
// milissegundos. Tudo mais velho que a janela antes da linha mais nova lida
// já foi lido; dentro dela, só o que está em seen.
const accessWindow = time.Second

func accessKey2(l AccessLine) string {
	return l.Time + "|" + l.IP + "|" + l.Method + "|" + l.Path + "|" + strconv.Itoa(l.Status) + "|" + strconv.FormatInt(l.Ms, 10)
}

// newAccessTail começa a leitura de um ambiente a partir do que já está gravado.
func (c *Client) newAccessTail(r Ref) *accessTail {
	t := &accessTail{initial: true, seen: map[string]string{}}
	db, err := c.logsDB()
	if err != nil {
		return t
	}
	db.R.QueryRow(`SELECT coalesce(max(a.time), '') FROM access a JOIN envs e ON e.id = a.env WHERE e.app = ? AND e.env = ?`, r.App, r.Env).Scan(&t.cut)
	if t.cut == "" {
		return t
	}
	rows, err := db.R.Query(`SELECT a.time, a.ip, a.method, a.path, a.status, a.ms FROM access a JOIN envs e ON e.id = a.env WHERE e.app = ? AND e.env = ? AND a.time >= ?`, r.App, r.Env, t.floor())
	if err != nil {
		return t
	}
	defer rows.Close()
	for rows.Next() {
		var l AccessLine
		if rows.Scan(&l.Time, &l.IP, &l.Method, &l.Path, &l.Status, &l.Ms) == nil {
			t.seen[accessKey2(l)] = l.Time
		}
	}
	return t
}

// floor: o horário abaixo do qual tudo já foi lido.
func (t *accessTail) floor() string {
	tm, err := time.Parse(logTimeFmt, t.cut)
	if err != nil {
		return ""
	}
	return tm.Add(-accessWindow).Format(logTimeFmt)
}

// read diz se a linha já foi lida; se não, marca como lida.
func (t *accessTail) readBefore(l AccessLine) bool {
	if t.cut != "" && l.Time < t.floor() {
		return true
	}
	if _, ok := t.seen[accessKey2(l)]; ok {
		return true
	}
	return false
}

func (t *accessTail) mark(l AccessLine) {
	t.seen[accessKey2(l)] = l.Time
	if l.Time > t.cut {
		t.cut = l.Time
	}
	if len(t.seen) > 50000 {
		f := t.floor()
		for k, ts := range t.seen {
			if ts < f {
				delete(t.seen, k)
			}
		}
	}
}

// accessRolled: os arquivos rodados pelo Caddy (access-<horário>-size.log, e
// .log.gz quando o Caddy os comprime), do mais antigo ao mais novo. O horário
// do nome é o da rotação (UTC): nenhuma linha do arquivo é posterior a ele.
func (c *Client) accessRolled(r Ref) []string {
	entries, _ := os.ReadDir(c.accessDir(r))
	var out []string
	for _, e := range entries {
		n := e.Name()
		if e.Type().IsRegular() && strings.HasPrefix(n, "access-") && (strings.HasSuffix(n, ".log") || strings.HasSuffix(n, ".log.gz")) {
			out = append(out, filepath.Join(c.accessDir(r), n))
		}
	}
	slices.Sort(out)
	return out
}

var accessRollTimeRe = regexp.MustCompile(`^access-(\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}\.\d{3})`)

// accessRollTime: o horário da rotação, no formato das linhas ("" = nome estranho).
func accessRollTime(path string) string {
	m := accessRollTimeRe.FindStringSubmatch(filepath.Base(path))
	if m == nil {
		return ""
	}
	tm, err := time.Parse("2006-01-02T15-04-05.000", m[1])
	if err != nil {
		return ""
	}
	return tm.UTC().Format(logTimeFmt)
}

// accessTailOnce lê o que falta do ambiente. Na primeira volta (painel
// recém-subido): os rodados e o atual desde o começo, sem repetir o que já
// está gravado (por horário). Depois: o que o atual cresceu. Se o Caddy rodou
// o arquivo (uma ou várias vezes, com o painel parado): o resto do arquivo que
// vinha sendo lido, achado pelo mesmo arquivo com outro nome, e todos os
// rodados depois dele, em ordem; se o arquivo rodado já foi comprimido (outro
// arquivo), os rodados posteriores à última linha lida, sem repetir por
// horário.
func (c *Client) accessTailOnce(r Ref, t *accessTail, in chan<- accessItem, stop <-chan struct{}) {
	f, err := os.Open(c.accessFile(r))
	var cur os.FileInfo
	if err == nil {
		defer f.Close()
		cur, err = f.Stat()
	}
	if err != nil {
		if t.info == nil && t.initial {
			// Sem o atual (o Caddy ainda não o criou): os rodados valem mesmo assim.
			c.accessCatchUp(r, t, in, stop)
			t.initial = false
		}
		return
	}
	hb := make([]byte, 64)
	hn, _ := f.ReadAt(hb, 0)
	hb = hb[:hn]
	same := t.info != nil && os.SameFile(t.info, cur) && len(hb) >= len(t.head) && bytes.Equal(hb[:len(t.head)], t.head)
	switch {
	case t.info == nil:
		c.accessCatchUp(r, t, in, stop)
		t.off, t.carry = 0, nil
	case !same:
		rolled := c.accessRolled(r)
		from := -1
		for i, p := range rolled {
			if c.accessIsSameFile(t, p) {
				from = i
			}
		}
		if from >= 0 {
			// O mesmo arquivo com outro nome: o que faltava nele, depois os mais novos.
			c.accessReadPath(r, t, rolled[from], t.off, false, in, stop)
			for _, p := range rolled[from+1:] {
				c.accessReadPath(r, t, p, 0, false, in, stop)
			}
		} else {
			c.accessCatchUp(r, t, in, stop)
		}
		t.off, t.carry = 0, nil
	case cur.Size() < t.off:
		t.off, t.carry = 0, nil
	}
	t.info = cur
	t.head = append(t.head[:0], hb...)
	c.accessRead(r, t, f, in, stop)
	t.initial = false
}

// accessIsSameFile diz se o rodado p é o arquivo que vinha sendo lido, só com
// o nome mudado. Um .gz nunca é (é outro arquivo, lido de uma vez), mesmo que
// herde o número do inode; num sem compressão, o mesmo inode e o mesmo começo.
func (c *Client) accessIsSameFile(t *accessTail, p string) bool {
	if strings.HasSuffix(p, ".gz") {
		return false
	}
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !os.SameFile(t.info, fi) {
		return false
	}
	hb := make([]byte, len(t.head))
	n, _ := f.ReadAt(hb, 0)
	return n == len(t.head) && bytes.Equal(hb, t.head)
}

// accessCatchUp lê os rodados que podem ter linhas depois da última gravada
// (o nome diz quando rodou), descartando por horário o que já foi lido.
func (c *Client) accessCatchUp(r Ref, t *accessTail, in chan<- accessItem, stop <-chan struct{}) {
	for _, p := range c.accessRolled(r) {
		if rt := accessRollTime(p); rt != "" && t.cut != "" && rt < t.floor() {
			continue // rodou antes da janela: nada nele é novo
		}
		c.accessReadPath(r, t, p, 0, true, in, stop)
	}
}

// accessReadPath lê um arquivo rodado (plain ou .gz) a partir de off. filter:
// descarta o que tem horário até o último já lido.
func (c *Client) accessReadPath(r Ref, t *accessTail, path string, off int64, filter bool, in chan<- accessItem, stop <-chan struct{}) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	var src io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return
		}
		defer gz.Close()
		src, off = gz, 0
	} else if _, err := f.Seek(off, 0); err != nil {
		return
	}
	saved := *t
	t.carry = nil
	prev := t.filtering
	t.filtering = filter || prev
	c.accessStream(r, t, src, in, stop, nil)
	t.filtering = prev
	t.off, t.carry = saved.off, saved.carry
}

// accessRead lê o arquivo atual de t.off até o fim.
func (c *Client) accessRead(r Ref, t *accessTail, f *os.File, in chan<- accessItem, stop <-chan struct{}) {
	if _, err := f.Seek(t.off, 0); err != nil {
		return
	}
	t.filtering = t.initial
	c.accessStream(r, t, f, in, stop, &t.off)
	t.filtering = false
}

// accessStream lê as linhas completas de src até o fim; a fila do escritor
// segura quando enche (um atraso do painel, nunca do Caddy). off, se dado, é
// avançado pelos bytes lidos (o atual); a linha incompleta fica em t.carry.
func (c *Client) accessStream(r Ref, t *accessTail, src io.Reader, in chan<- accessItem, stop <-chan struct{}, off *int64) {
	buf := make([]byte, 256<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if off != nil {
				*off += int64(n)
			}
			data := append(t.carry, buf[:n]...)
			for {
				i := bytes.IndexByte(data, '\n')
				if i < 0 {
					break
				}
				if !c.accessLine(r, t, data[:i], in, stop) {
					return
				}
				data = data[i+1:]
			}
			if len(data) > accessLineMax {
				data = nil
			}
			t.carry = append([]byte(nil), data...)
		}
		if err != nil || n == 0 {
			return
		}
	}
}

// accessLine entrega a linha ao escritor; false = o coletor foi parado.
func (c *Client) accessLine(r Ref, t *accessTail, b []byte, in chan<- accessItem, stop <-chan struct{}) bool {
	it, ok := c.parseAccess(b)
	if !ok || it.ref != r {
		return true
	}
	if t.filtering && t.readBefore(it.line) {
		return true // já lida (gravada antes de o painel reiniciar, ou numa volta anterior)
	}
	select {
	case in <- it:
		t.mark(it.line)
		return true
	case <-stop:
		return false
	}
}

// cleanAccessPath deixa só o caminho: sem query, sem esquema, usuário, senha e
// host de uma URI em forma absoluta (`GET https://u:p@h/x`, `//u:p@h/x`).
func cleanAccessPath(uri string) string {
	if q := strings.IndexAny(uri, "?#"); q >= 0 {
		uri = uri[:q]
	}
	if m := accessSchemeRe.FindString(uri); m != "" {
		uri = uri[len(m):]
		uri = uri[strings.IndexByte(uri+"/", '/'):]
	} else if strings.HasPrefix(uri, "//") {
		uri = uri[2:]
		uri = uri[strings.IndexByte(uri+"/", '/'):]
	} else if !strings.HasPrefix(uri, "/") {
		return "/" // authority-form (CONNECT host:port) ou lixo
	}
	if len(uri) > 2048 {
		uri = uri[:2048]
	}
	return strings.ToValidUTF8(uri, "")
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
	l := AccessLine{
		Time:   time.Unix(0, int64(j.Ts*1e9)).UTC().Format(logTimeFmt),
		Method: j.Request.Method,
		Path:   cleanAccessPath(j.Request.URI),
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

func (c *Client) accessWrite(in <-chan accessItem, stop <-chan struct{}) {
	var batch []accessItem
	var waiting []chan struct{}
	t := time.NewTimer(logBatchEvery)
	defer t.Stop()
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
		case <-stop:
			return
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
