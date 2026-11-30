package swarm

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"hash/fnv"
	"io"
	"log"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"dokk/store"
)

// Logs persistidos das apps. O Swarm guarda o log nas tasks e o perde quando
// elas são trocadas e limpas; o dokk copia cada linha para <data>/logs.db:
//
//	envs   um ambiente com log: bytes (o espaço que a política conta) e cut,
//	       o horário da linha mais nova que a retenção já apagou
//	lines  as linhas, na ordem de gravação (id crescente, AUTOINCREMENT:
//	       nunca reaproveitado, então o id é o cursor de leitura)
//	marks  até onde o log de cada task já está gravado (ver logMark)
//
// Um único escritor (logWriter) junta as linhas por até logBatchEvery ou
// logBatchLines e grava cada lote, com as marcas das tasks que ele tocou,
// numa transação: um kill -9 no meio perde o lote inteiro, linhas e marcas
// juntas, e a retomada pede de novo ao Docker exatamente o que faltou.
// A limpeza apaga as linhas mais velhas (DELETE) e devolve o espaço com
// PRAGMA incremental_vacuum.
const LogsFile = "logs.db"

const (
	DefaultLogMaxAge  = 14 * 24 * time.Hour
	DefaultLogMaxSize = 200 << 20

	// logMaxLine corta o texto de uma linha (o resto é descartado).
	logMaxLine = 64 << 10
	// logPageBytes limita o texto de uma página lida, além do nº de linhas.
	logPageBytes = 4 << 20
	logTimeFmt   = "2006-01-02T15:04:05.000000000Z" // largura fixa: ordena como texto
	// logWindow: quanto para trás da última linha de uma task as marcas
	// guardam cada linha (o Docker pode entregar stdout e stderr com os
	// horários levemente fora de ordem).
	logWindow = time.Second

	logBatchEvery = time.Second
	logBatchLines = 2000
	logQueue      = 20000
)

var logsSchema = []string{
	// v1
	`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
	CREATE TABLE envs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		app TEXT NOT NULL,
		env TEXT NOT NULL,
		bytes INTEGER NOT NULL DEFAULT 0,
		cut TEXT NOT NULL DEFAULT '',
		UNIQUE (app, env)
	);
	CREATE TABLE lines (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		env INTEGER NOT NULL,
		time TEXT NOT NULL,
		task TEXT NOT NULL,
		slot TEXT NOT NULL,
		image TEXT NOT NULL,
		text TEXT NOT NULL,
		size INTEGER NOT NULL,
		at INTEGER NOT NULL
	);
	CREATE INDEX lines_env ON lines (env, id);
	CREATE TABLE marks (
		env INTEGER NOT NULL,
		task TEXT NOT NULL,
		max TEXT NOT NULL,
		win TEXT NOT NULL,
		PRIMARY KEY (env, task)
	);`,
	// v2: o log de acesso do proxy (accesslog.go)
	`CREATE TABLE access (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		env INTEGER NOT NULL,
		time TEXT NOT NULL,
		ip TEXT NOT NULL,
		method TEXT NOT NULL,
		path TEXT NOT NULL,
		status INTEGER NOT NULL,
		ms INTEGER NOT NULL,
		bytes INTEGER NOT NULL,
		verify TEXT NOT NULL,
		subject TEXT NOT NULL,
		size INTEGER NOT NULL,
		at INTEGER NOT NULL
	);
	CREATE INDEX access_env ON access (env, id);`,
}

// LogLine é uma linha persistida. Task, Slot e Image dizem qual versão a
// escreveu; Cursor aponta a própria linha (ReadLogs(before=Cursor) devolve
// as anteriores a ela).
type LogLine struct {
	Time   string `json:"time"`
	Task   string `json:"task"`
	Slot   string `json:"slot"`
	Image  string `json:"image"`
	Text   string `json:"text"`
	Cursor string `json:"cursor,omitempty"`
}

// LogPage é uma página de linhas, da mais velha para a mais nova. Before é
// o cursor das anteriores; "" quando não há mais. Truncated: não há mais
// porque a retenção apagou as anteriores; é o horário da mais nova delas.
type LogPage struct {
	Lines     []LogLine `json:"lines"`
	Before    string    `json:"before"`
	Truncated string    `json:"truncated,omitempty"`
}

// LogView é o que a API devolve: a página, a política de retenção em vigor
// no ambiente e o espaço que o log dele ocupa.
type LogView struct {
	LogPage
	Policy LogPolicyInfo `json:"policy"`
	Size   int64         `json:"size"`
}

// LogView lê a página (ver ReadLogs) com a política e o espaço usado.
func (c *Client) LogView(r Ref, before string, n int) (LogView, error) {
	page, err := c.ReadLogs(r, before, n)
	if err != nil {
		return LogView{}, err
	}
	return c.logView(r, page)
}

func (c *Client) logView(r Ref, page LogPage) (LogView, error) {
	pol, err := c.LogPolicy(r)
	return LogView{LogPage: page, Policy: pol, Size: c.LogUsage(r)}, err
}

// logMark é até onde o log de uma task já está gravado: Max é o maior
// horário gravado e Win conta as linhas ("<horário> <hash do texto>") dos
// últimos logWindow antes dele. Na retomada, linha anterior à janela ou
// presente nela já foi gravada; a primeira que não está é nova.
type logMark struct {
	Max  string         `json:"max"`
	Win  map[string]int `json:"win"`
	adds int
}

func logKey(ts, text string) string {
	h := fnv.New64a()
	io.WriteString(h, text)
	return ts + " " + strconv.FormatUint(h.Sum64(), 36)
}

// logFloor: o começo da janela de uma marca.
func logFloor(max string) string {
	t, err := time.Parse(logTimeFmt, max)
	if err != nil {
		return ""
	}
	return t.Add(-logWindow).Format(logTimeFmt)
}

func (m *logMark) add(ts, text string) {
	if ts > m.Max {
		m.Max = ts
	}
	if m.Win == nil {
		m.Win = map[string]int{}
	}
	m.Win[logKey(ts, text)]++
	if m.adds++; m.adds >= 256 {
		m.trim()
	}
}

func (m *logMark) trim() {
	m.adds = 0
	floor := logFloor(m.Max)
	for k := range m.Win {
		if k < floor {
			delete(m.Win, k)
		}
	}
}

func (m *logMark) clone() *logMark {
	c := &logMark{Max: m.Max, Win: make(map[string]int, len(m.Win))}
	for k, n := range m.Win {
		c.Win[k] = n
	}
	return c
}

// logRef é o estado em memória do log de um ambiente. Tudo sob mu; o
// escritor segura mu durante a transação de um lote do ambiente.
type logRef struct {
	mu     sync.Mutex
	ref    Ref
	w      *logWriter
	id     int64 // envs.id; 0 = ainda não criado
	loaded bool  // marks reflete o banco
	gone   bool  // removido ou renomeado: nada mais entra na fila
	dead   bool  // e o que estava nela já foi gravado e levado (ou apagado)
	err    error // um lote falhou: nada mais entra até a próxima retomada
	marks  map[string]*logMark
	pol    LogPolicy
}

// logsDB abre o logs.db (importando os segmentos antigos na primeira vez,
// ver logimport.go).
func (c *Client) logsDB() (*store.DB, error) {
	if c.DataDir == "" {
		return nil, errors.New("logs: sem diretório de dados")
	}
	return openLogs(c.DataDir)
}

func (c *Client) logOpen() (*logWriter, error) {
	db, err := c.logsDB()
	if err != nil {
		return nil, err
	}
	c.logMu.Lock()
	defer c.logMu.Unlock()
	if c.logW == nil || c.logW.db != db {
		c.logW = newLogWriter(db)
	}
	return c.logW, nil
}

// logRef devolve (criando) o estado do ambiente.
func (c *Client) logRef(r Ref) *logRef {
	w, err := c.logOpen()
	if err != nil {
		log.Printf("logs: %v", err)
	}
	c.logMu.Lock()
	defer c.logMu.Unlock()
	lr := c.logRefs[r]
	if lr == nil || lr.w != w {
		if c.logRefs == nil {
			c.logRefs = map[Ref]*logRef{}
		}
		lr = &logRef{ref: r, w: w, err: err, pol: LogPolicy{}.or(LogPolicy{})}
		c.logRefs[r] = lr
	}
	return lr
}

// forgetLog tira o estado do ambiente e o marca como morto: um coletor que
// ainda o segure não grava mais nada, e o que estava na fila é descartado.
func (c *Client) forgetLog(r Ref) {
	c.logMu.Lock()
	lr := c.logRefs[r]
	delete(c.logRefs, r)
	c.logMu.Unlock()
	if lr != nil {
		lr.mu.Lock()
		lr.gone = true
		lr.mu.Unlock()
	}
}

type sqlQE interface {
	QueryRow(string, ...any) *sql.Row
	Exec(string, ...any) (sql.Result, error)
}

// envID acha (ou cria, com create) o ambiente no banco. Exige lr.mu.
func (lr *logRef) envID(q sqlQE, create bool) (int64, error) {
	if lr.id != 0 {
		return lr.id, nil
	}
	if create {
		if _, err := q.Exec(`INSERT OR IGNORE INTO envs (app, env) VALUES (?, ?)`, lr.ref.App, lr.ref.Env); err != nil {
			return 0, err
		}
	}
	var id int64
	err := q.QueryRow(`SELECT id FROM envs WHERE app = ? AND env = ?`, lr.ref.App, lr.ref.Env).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	lr.id = id
	return id, nil
}

// load lê as marcas do banco. Exige mu.
func (lr *logRef) load() error {
	if lr.loaded {
		return nil
	}
	marks := map[string]*logMark{}
	lr.id = 0 // renomeado ou removido por fora: relê
	id, err := lr.envID(lr.w.db.R, false)
	if err != nil {
		return err
	}
	if id != 0 {
		rows, err := lr.w.db.R.Query(`SELECT task, max, win FROM marks WHERE env = ?`, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var task, win string
			m := &logMark{}
			if err := rows.Scan(&task, &m.Max, &win); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(win), &m.Win); err != nil {
				return err
			}
			marks[task] = m
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	lr.marks, lr.loaded = marks, true
	return nil
}

// append põe a linha na fila do escritor. Erro: um lote anterior deste
// ambiente não foi gravado; quem coleta para e retoma (ver resume).
func (lr *logRef) append(l LogLine) error {
	lr.mu.Lock()
	gone, err := lr.gone, lr.err
	lr.mu.Unlock()
	if gone {
		return nil
	}
	if err != nil {
		return err
	}
	if len(l.Text) > logMaxLine {
		l.Text = strings.ToValidUTF8(l.Text[:logMaxLine], "")
	}
	if l.Image == "" || strings.ContainsAny(l.Image, " \n") {
		l.Image = "-"
	}
	lr.w.in <- logItem{lr: lr, line: l}
	return nil
}

// sync espera o escritor gravar tudo o que entrou na fila antes.
func (lr *logRef) sync() {
	if lr.w != nil {
		lr.w.sync()
	}
}

// ---- escritor ----

type logItem struct {
	lr   *logRef
	line LogLine
	done chan struct{} // marcador do sync: fecha quando tudo antes dele foi gravado
}

type logWriter struct {
	db *store.DB
	in chan logItem
}

func newLogWriter(db *store.DB) *logWriter {
	w := &logWriter{db: db, in: make(chan logItem, logQueue)}
	go w.run()
	return w
}

func (w *logWriter) sync() {
	done := make(chan struct{})
	w.in <- logItem{done: done}
	<-done
}

func (w *logWriter) run() {
	var batch []logItem
	var waiting []chan struct{}
	t := time.NewTimer(logBatchEvery)
	flush := func() {
		if len(batch) > 0 {
			w.commit(batch)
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
		case it := <-w.in:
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

func lineSize(l LogLine) int64 {
	return int64(len(l.Time) + len(l.Task) + len(l.Slot) + len(l.Image) + len(l.Text) + 5)
}

// commit grava o lote: as linhas, as marcas das tasks tocadas e o espaço de
// cada ambiente numa transação. Ambiente que passou do tamanho máximo é
// cortado na mesma transação. Falhou: os ambientes do lote ficam com err
// (o coletor para e retoma pelas marcas do banco, que não mudaram).
func (w *logWriter) commit(batch []logItem) {
	var refs []*logRef
	for _, it := range batch {
		if !slices.Contains(refs, it.lr) {
			refs = append(refs, it.lr)
		}
	}
	for _, lr := range refs {
		lr.mu.Lock()
	}
	defer func() {
		for _, lr := range refs {
			lr.mu.Unlock()
		}
	}()
	type touched struct {
		marks map[string]*logMark // cópias das marcas tocadas
		bytes int64
	}
	work := map[*logRef]*touched{}
	now := time.Now()
	err := w.db.Tx(func(tx *sql.Tx) error {
		ins, err := tx.Prepare(`INSERT INTO lines (env, time, task, slot, image, text, size, at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer ins.Close()
		for _, it := range batch {
			lr := it.lr
			if lr.dead || lr.err != nil {
				continue
			}
			if err := lr.load(); err != nil {
				return err
			}
			id, err := lr.envID(tx, true)
			if err != nil {
				return err
			}
			tw := work[lr]
			if tw == nil {
				tw = &touched{marks: map[string]*logMark{}}
				work[lr] = tw
			}
			l, size := it.line, lineSize(it.line)
			if _, err := ins.Exec(id, l.Time, l.Task, l.Slot, l.Image, l.Text, size, now.UnixNano()); err != nil {
				return err
			}
			m := tw.marks[l.Task]
			if m == nil {
				if old := lr.marks[l.Task]; old != nil {
					m = old.clone()
				} else {
					m = &logMark{}
				}
				tw.marks[l.Task] = m
			}
			m.add(l.Time, l.Text)
			tw.bytes += size
		}
		for lr, tw := range work {
			for task, m := range tw.marks {
				m.trim()
				win, _ := json.Marshal(m.Win)
				if _, err := tx.Exec(`INSERT INTO marks (env, task, max, win) VALUES (?, ?, ?, ?)
					ON CONFLICT (env, task) DO UPDATE SET max = excluded.max, win = excluded.win`, lr.id, task, m.Max, string(win)); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(`UPDATE envs SET bytes = bytes + ? WHERE id = ?`, tw.bytes, lr.id); err != nil {
				return err
			}
			if _, err := pruneEnv(tx, lr.id, lr.pol, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		log.Printf("logs: lote de %d linhas não gravado: %v", len(batch), err)
		for _, lr := range refs {
			if !lr.dead {
				lr.err, lr.loaded = err, false
			}
		}
		return
	}
	for lr, tw := range work {
		for task, m := range tw.marks {
			lr.marks[task] = m
		}
	}
}

// ---- retomada ----

// logResume é a cópia das marcas com que uma sessão de follow descarta o
// que o Docker reenvia.
type logResume map[string]*logResumeMark

type logResumeMark struct {
	floor string
	win   map[string]int
}

// seen diz se a linha já está gravada. As linhas gravadas de uma task são
// um prefixo do que o Docker reenvia: a primeira que não está encerra o
// filtro dela.
func (r logResume) seen(task, ts, text string) bool {
	m := r[task]
	if m == nil {
		return false
	}
	if ts < m.floor {
		return true
	}
	if k := logKey(ts, text); m.win[k] > 0 {
		m.win[k]--
		return true
	}
	delete(r, task)
	return false
}

// resume devolve o filtro da retomada e o --since do follow ("" = tudo que
// o Docker tem). Antes, espera o escritor gravar a fila (as marcas são as do
// banco) e libera o ambiente de um lote que falhou. tasks são as tasks que o
// Docker ainda guarda (nil = não deu para listar): as marcas das outras são
// descartadas, e o --since é o começo da janela mais antiga entre elas (ou a
// criação da task que ainda não gravou nada), com folga.
func (lr *logRef) resume(tasks map[string]logTask) (logResume, string, error) {
	lr.sync()
	lr.mu.Lock()
	defer lr.mu.Unlock()
	if lr.w == nil {
		return nil, "", lr.err
	}
	lr.err = nil
	if err := lr.load(); err != nil {
		lr.loaded = false
		return nil, "", err
	}
	if tasks != nil {
		for id := range lr.marks {
			if _, ok := tasks[id]; !ok {
				delete(lr.marks, id)
				if lr.id != 0 {
					lr.w.db.W.Exec(`DELETE FROM marks WHERE env = ? AND task = ?`, lr.id, id)
				}
			}
		}
	}
	res, since := logResume{}, ""
	oldest := func(ts string) {
		if since == "" || ts < since {
			since = ts
		}
	}
	for id, m := range lr.marks {
		m.trim()
		res[id] = &logResumeMark{floor: logFloor(m.Max), win: m.clone().Win}
		oldest(logFloor(m.Max))
	}
	for id, t := range tasks {
		if lr.marks[id] != nil {
			continue
		}
		created, err := time.Parse(time.RFC3339Nano, t.Created)
		if err != nil {
			return res, "", nil
		}
		oldest(created.UTC().Format(logTimeFmt))
	}
	if t, err := time.Parse(logTimeFmt, since); err == nil {
		since = t.Add(-logWindow).Format(logTimeFmt)
	}
	return res, since, nil
}

// ---- limpeza ----

// pruneEnv apaga as linhas mais velhas do ambiente (as de log e as de acesso,
// pela ordem de gravação) enquanto forem mais velhas que a idade máxima ou o
// total passar do tamanho máximo; passando do tamanho, corta até 90% dele
// (para não cortar uma linha a cada lote). Devolve quantas linhas saíram.
func pruneEnv(tx *sql.Tx, env int64, pol LogPolicy, now time.Time) (int64, error) {
	if pol == (LogPolicy{}) {
		return 0, nil
	}
	var bytes int64
	if err := tx.QueryRow(`SELECT bytes FROM envs WHERE id = ?`, env).Scan(&bytes); err != nil {
		return 0, err
	}
	oldest := now.Add(-time.Duration(pol.MaxAgeSeconds) * time.Second).UnixNano()
	target := bytes
	if bytes > pol.MaxSizeBytes {
		target = pol.MaxSizeBytes - pol.MaxSizeBytes/10
	}
	type cand struct {
		id, size, at int64
		ts           string
	}
	// Uma fila de candidatos por tabela, cada uma em ordem de id; sai primeiro
	// o de gravação mais antiga entre as duas cabeças.
	type feed struct {
		table   string
		buf     []cand
		after   int64
		done    bool
		last, n int64
		cut     string
	}
	fill := func(f *feed) error {
		if len(f.buf) > 0 || f.done {
			return nil
		}
		rows, err := tx.Query(`SELECT id, time, size, at FROM `+f.table+` WHERE env = ? AND id > ? ORDER BY id LIMIT 4096`, env, f.after)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c cand
			if err := rows.Scan(&c.id, &c.ts, &c.size, &c.at); err != nil {
				return err
			}
			f.buf, f.after = append(f.buf, c), c.id
		}
		if len(f.buf) == 0 {
			f.done = true
		}
		return rows.Err()
	}
	lines, acc := &feed{table: "lines"}, &feed{table: "access"}
	var removed int64
	for {
		if err := fill(lines); err != nil {
			return 0, err
		}
		if err := fill(acc); err != nil {
			return 0, err
		}
		var f *feed
		switch {
		case len(lines.buf) > 0 && (len(acc.buf) == 0 || lines.buf[0].at <= acc.buf[0].at):
			f = lines
		case len(acc.buf) > 0:
			f = acc
		}
		if f == nil {
			break
		}
		c := f.buf[0]
		if c.at >= oldest && bytes-removed <= target {
			break
		}
		f.buf = f.buf[1:]
		f.last, f.n, removed = c.id, f.n+1, removed+c.size
		if f == lines {
			f.cut = max(f.cut, c.ts)
		}
	}
	if lines.n+acc.n == 0 {
		return 0, nil
	}
	if lines.n > 0 {
		if _, err := tx.Exec(`DELETE FROM lines WHERE env = ? AND id <= ?`, env, lines.last); err != nil {
			return 0, err
		}
	}
	if acc.n > 0 {
		if _, err := tx.Exec(`DELETE FROM access WHERE env = ? AND id <= ?`, env, acc.last); err != nil {
			return 0, err
		}
	}
	_, err := tx.Exec(`UPDATE envs SET bytes = bytes - ?, cut = max(cut, ?) WHERE id = ?`, removed, lines.cut, env)
	return lines.n + acc.n, err
}

// PruneLogs relê a política (a CLI local pode tê-la mudado), aplica a todos
// os ambientes com log e devolve ao disco o espaço liberado.
func (c *Client) PruneLogs() {
	ps, err := c.LogPolicies()
	if err != nil {
		log.Printf("logs: política ilegível, limpeza pulada: %v", err)
		return
	}
	w, err := c.logOpen()
	if err != nil {
		log.Printf("logs: %v", err)
		return
	}
	rows, err := w.db.R.Query(`SELECT app, env FROM envs`)
	if err != nil {
		log.Printf("logs: %v", err)
		return
	}
	var refs []Ref
	for rows.Next() {
		var r Ref
		if rows.Scan(&r.App, &r.Env) == nil && r.Valid() {
			refs = append(refs, r)
		}
	}
	rows.Close()
	now := time.Now()
	for _, r := range refs {
		p, _ := ps.For(r)
		if _, err := c.logRef(r).prune(p, now); err != nil {
			log.Printf("logs: limpeza de %s/%s: %v", r.App, r.Env, err)
		}
	}
	// O que a limpeza, a escrita ou a remoção de um ambiente liberou volta ao disco.
	var free int64
	if w.db.R.QueryRow(`PRAGMA freelist_count`).Scan(&free); free > 0 {
		if _, err := w.db.W.Exec(`PRAGMA incremental_vacuum`); err != nil {
			log.Printf("logs: incremental_vacuum: %v", err)
		}
	}
}

// prune guarda a política (a escrita também corta pelo tamanho) e a aplica
// ao que já está gravado.
func (lr *logRef) prune(p LogPolicy, now time.Time) (n int64, err error) {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	lr.pol = p
	if lr.gone || lr.w == nil {
		return 0, nil
	}
	err = lr.w.db.Tx(func(tx *sql.Tx) error {
		id, err := lr.envID(tx, false)
		if err != nil || id == 0 {
			return err
		}
		n, err = pruneEnv(tx, id, p, now)
		return err
	})
	return n, err
}

// LogUsage é o espaço do log do ambiente (o que a política de tamanho conta:
// os bytes das linhas, como num arquivo de texto).
func (c *Client) LogUsage(r Ref) int64 {
	db, err := c.logsDB()
	if err != nil {
		return 0
	}
	var n int64
	db.R.QueryRow(`SELECT bytes FROM envs WHERE app = ? AND env = ?`, r.App, r.Env).Scan(&n)
	return n
}

// retire tira o ambiente de uso: nada mais entra na fila, o que já estava
// nela é gravado, e fn (que apaga ou leva as linhas) roda com o estado
// travado; a partir daí o escritor descarta o que ainda chegar.
func (c *Client) retire(r Ref, fn func(tx *sql.Tx) error) {
	lr := c.logRef(r)
	c.forgetLog(r)
	lr.sync()
	lr.mu.Lock()
	defer lr.mu.Unlock()
	lr.dead = true
	if lr.w == nil {
		return
	}
	if err := lr.w.db.Tx(fn); err != nil {
		log.Printf("logs: %s/%s: %v", r.App, r.Env, err)
	}
}

// dropLogs apaga o log (e a política própria) de um ambiente removido.
func (c *Client) dropLogs(r Ref) {
	if c.DataDir == "" {
		return
	}
	c.retire(r, func(tx *sql.Tx) error {
		for _, q := range []string{
			`DELETE FROM lines WHERE env = (SELECT id FROM envs WHERE app = ? AND env = ?)`,
			`DELETE FROM access WHERE env = (SELECT id FROM envs WHERE app = ? AND env = ?)`,
			`DELETE FROM marks WHERE env = (SELECT id FROM envs WHERE app = ? AND env = ?)`,
			`DELETE FROM envs WHERE app = ? AND env = ?`,
		} {
			if _, err := tx.Exec(q, r.App, r.Env); err != nil {
				return err
			}
		}
		return nil
	})
	c.editLogPolicies(func(ps *LogPolicies) error { delete(ps.Envs, logPolicyKey(r)); return nil })
}

// renameLogs leva as linhas, as marcas e a política própria para o nome
// novo. O serviço novo pode já ter gravado: as linhas antigas têm id menor
// e continuam antes.
func (c *Client) renameLogs(from, to Ref) {
	if c.DataDir == "" {
		return
	}
	c.retire(from, func(tx *sql.Tx) error {
		var old int64
		err := tx.QueryRow(`SELECT id FROM envs WHERE app = ? AND env = ?`, from.App, from.Env).Scan(&old)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO envs (app, env) VALUES (?, ?)`, to.App, to.Env); err != nil {
			return err
		}
		var id int64
		if err := tx.QueryRow(`SELECT id FROM envs WHERE app = ? AND env = ?`, to.App, to.Env).Scan(&id); err != nil {
			return err
		}
		for _, q := range []string{
			`UPDATE lines SET env = ?1 WHERE env = ?2`,
			`UPDATE access SET env = ?1 WHERE env = ?2`,
			`UPDATE OR REPLACE marks SET env = ?1 WHERE env = ?2`,
			`UPDATE envs SET bytes = bytes + (SELECT bytes FROM envs WHERE id = ?2), cut = max(cut, (SELECT cut FROM envs WHERE id = ?2)) WHERE id = ?1`,
		} {
			if _, err := tx.Exec(q, id, old); err != nil {
				return err
			}
		}
		_, err = tx.Exec(`DELETE FROM envs WHERE id = ?`, old)
		return err
	})
	// As marcas levadas passam a valer para o coletor do nome novo.
	dst := c.logRef(to)
	dst.mu.Lock()
	dst.loaded = false
	dst.mu.Unlock()
	c.editLogPolicies(func(ps *LogPolicies) error {
		if p, ok := ps.Envs[logPolicyKey(from)]; ok {
			ps.Envs[logPolicyKey(to)] = p
			delete(ps.Envs, logPolicyKey(from))
		}
		return nil
	})
}

// ---- leitura ----

var logCursorRe = regexp.MustCompile(`^\d{1,18}$`)

// InvalidLogCursorError: o before não é um cursor devolvido pelo dokk.
type InvalidLogCursorError struct{ Cursor string }

func (e *InvalidLogCursorError) Error() string { return "invalid log cursor: " + e.Cursor }

// ReadLogs devolve as últimas n linhas anteriores ao cursor before ("" = o
// fim do log).
func (c *Client) ReadLogs(r Ref, before string, n int) (LogPage, error) {
	page, _, err := c.readLogs(r, before, n)
	return page, err
}

// readLogs também devolve a posição de onde o FollowLogs continua: o id da
// linha mais nova lida (sem nenhuma, o maior id do banco).
func (c *Client) readLogs(r Ref, before string, n int) (LogPage, int64, error) {
	page := LogPage{Lines: []LogLine{}}
	end := int64(1<<63 - 1)
	if before != "" {
		if !logCursorRe.MatchString(before) {
			return page, 0, &InvalidLogCursorError{Cursor: before}
		}
		end, _ = strconv.ParseInt(before, 10, 64)
	}
	db, err := c.logsDB()
	if err != nil {
		return page, 0, err
	}
	// Uma transação de leitura: a página, o "tem mais" e o corte saem do
	// mesmo instante do banco.
	tx, err := db.R.Begin()
	if err != nil {
		return page, 0, err
	}
	defer tx.Rollback()
	var top int64
	if err := tx.QueryRow(`SELECT coalesce(max(id), 0) FROM lines`).Scan(&top); err != nil {
		return page, 0, err
	}
	var env int64
	var cut string
	err = tx.QueryRow(`SELECT id, cut FROM envs WHERE app = ? AND env = ?`, r.App, r.Env).Scan(&env, &cut)
	if errors.Is(err, sql.ErrNoRows) {
		return page, top, nil
	}
	if err != nil {
		return page, 0, err
	}
	rows, err := tx.Query(`SELECT id, time, task, slot, image, text FROM lines WHERE env = ? AND id < ? ORDER BY id DESC LIMIT ?`, env, end, max(n, 0))
	if err != nil {
		return page, 0, err
	}
	budget := logPageBytes
	var rev []LogLine
	oldest := end
	for budget > 0 && rows.Next() {
		var l LogLine
		var id int64
		if err := rows.Scan(&id, &l.Time, &l.Task, &l.Slot, &l.Image, &l.Text); err != nil {
			rows.Close()
			return page, 0, err
		}
		l.Cursor = strconv.FormatInt(id, 10)
		rev = append(rev, l)
		budget -= len(l.Text)
		oldest = id
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return page, 0, err
	}
	for i := len(rev) - 1; i >= 0; i-- {
		page.Lines = append(page.Lines, rev[i])
	}
	var more bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM lines WHERE env = ? AND id < ?)`, env, oldest).Scan(&more); err != nil {
		return page, 0, err
	}
	switch {
	case more:
		page.Before = strconv.FormatInt(oldest, 10)
	case cut != "":
		page.Truncated = cut
	}
	return page, top, nil
}

// readLogForward entrega as linhas gravadas depois de pos e devolve a nova
// posição.
func (c *Client) readLogForward(r Ref, pos int64, fn func(LogLine)) int64 {
	db, err := c.logsDB()
	if err != nil {
		return pos
	}
	for {
		rows, err := db.R.Query(`SELECT l.id, l.time, l.task, l.slot, l.image, l.text FROM lines l JOIN envs e ON e.id = l.env
			WHERE e.app = ? AND e.env = ? AND l.id > ? ORDER BY l.id LIMIT 1000`, r.App, r.Env, pos)
		if err != nil {
			return pos
		}
		got := 0
		for rows.Next() {
			var l LogLine
			var id int64
			if rows.Scan(&id, &l.Time, &l.Task, &l.Slot, &l.Image, &l.Text) != nil {
				break
			}
			l.Cursor = strconv.FormatInt(id, 10)
			fn(l)
			pos, got = id, got+1
		}
		rows.Close()
		if got < 1000 {
			return pos
		}
	}
}

// ---- política ----

// LogPolicy é a retenção: idade e tamanho máximos por ambiente (o que
// estourar primeiro). Zero num campo herda (o ambiente do padrão global, o
// padrão global do embutido).
type LogPolicy struct {
	MaxAgeSeconds int64 `json:"maxAgeSeconds,omitempty"`
	MaxSizeBytes  int64 `json:"maxSizeBytes,omitempty"`
}

func (p LogPolicy) or(d LogPolicy) LogPolicy {
	if p.MaxAgeSeconds == 0 {
		p.MaxAgeSeconds = cmp.Or(d.MaxAgeSeconds, int64(DefaultLogMaxAge/time.Second))
	}
	if p.MaxSizeBytes == 0 {
		p.MaxSizeBytes = cmp.Or(d.MaxSizeBytes, DefaultLogMaxSize)
	}
	return p
}

// LogPolicies é a política gravada: o padrão global e as exceções por ambiente
// (chave "<app>/<env>").
type LogPolicies struct {
	Default LogPolicy            `json:"default"`
	Envs    map[string]LogPolicy `json:"envs,omitempty"`
}

func logPolicyKey(r Ref) string { return r.App + "/" + r.Env }

// For devolve a política em vigor no ambiente (Ref{} = o padrão global) e se
// ela tem algo próprio (do ambiente; no global, diferente do embutido).
func (ps LogPolicies) For(r Ref) (LogPolicy, bool) {
	if r == (Ref{}) {
		return ps.Default.or(LogPolicy{}), ps.Default != LogPolicy{}
	}
	own, ok := ps.Envs[logPolicyKey(r)]
	return own.or(ps.Default), ok
}

// LogPolicyInfo é a política em vigor como a API, a CLI e o MCP mostram.
type LogPolicyInfo struct {
	MaxAge        string `json:"maxAge"`
	MaxSize       string `json:"maxSize"`
	MaxAgeSeconds int64  `json:"maxAgeSeconds"`
	MaxSizeBytes  int64  `json:"maxSizeBytes"`
	// Override: o ambiente tem política própria (no global: difere do padrão de fábrica).
	Override bool `json:"override"`
}

func logPolicyInfo(p LogPolicy, override bool) LogPolicyInfo {
	return LogPolicyInfo{FormatLogAge(p.MaxAgeSeconds), FormatLogSize(p.MaxSizeBytes), p.MaxAgeSeconds, p.MaxSizeBytes, override}
}

// InvalidLogPolicyError: valor de política recusado. Field é "max-age" ou
// "max-size"; "" quando nenhum dos dois veio.
type InvalidLogPolicyError struct{ Field, Value string }

func (e *InvalidLogPolicyError) Error() string {
	return "invalid log policy " + e.Field + ": " + e.Value
}

// Limites de uma política: abaixo disso a limpeza apagaria o que acabou de
// ser escrito.
const (
	MinLogMaxAge  = time.Minute
	MinLogMaxSize = 1 << 20
)

// ParseLogAge lê "14d", "36h", "90m", "45s" (ou o que time.ParseDuration aceita).
func ParseLogAge(s string) (int64, error) {
	bad := &InvalidLogPolicyError{Field: "max-age", Value: s}
	var d time.Duration
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseInt(days, 10, 32)
		if err != nil {
			return 0, bad
		}
		d = time.Duration(n) * 24 * time.Hour
	} else {
		var err error
		if d, err = time.ParseDuration(s); err != nil {
			return 0, bad
		}
	}
	if d < MinLogMaxAge || d%time.Second != 0 {
		return 0, bad
	}
	return int64(d / time.Second), nil
}

var logSizeRe = regexp.MustCompile(`^(\d{1,12})\s*([KMGT]?)I?B?$`)

// ParseLogSize lê "200MB", "1GB", "512KB" ou bytes; as unidades são binárias.
func ParseLogSize(s string) (int64, error) {
	bad := &InvalidLogPolicyError{Field: "max-size", Value: s}
	m := logSizeRe.FindStringSubmatch(strings.ToUpper(strings.TrimSpace(s)))
	if m == nil {
		return 0, bad
	}
	n, _ := strconv.ParseInt(m[1], 10, 64)
	shift := 10 * uint(strings.Index(" KMGT", cmp.Or(m[2], " ")))
	if n > 1<<50>>shift {
		return 0, bad
	}
	if n <<= shift; n < MinLogMaxSize {
		return 0, bad
	}
	return n, nil
}

func FormatLogAge(sec int64) string {
	for _, u := range []struct {
		n int64
		s string
	}{{86400, "d"}, {3600, "h"}, {60, "m"}} {
		if sec%u.n == 0 {
			return strconv.FormatInt(sec/u.n, 10) + u.s
		}
	}
	return strconv.FormatInt(sec, 10) + "s"
}

func FormatLogSize(b int64) string {
	for i, u := range []string{"TB", "GB", "MB", "KB"} {
		if n := int64(1) << (10 * uint(4-i)); b%n == 0 {
			return strconv.FormatInt(b/n, 10) + u
		}
	}
	return strconv.FormatInt(b, 10) + "B"
}

// LogPolicies lê a política (doc "log-policy" do dokk.db). Ausente é tudo
// no padrão; ilegível é erro (nada é gravado por cima nem limpo às cegas).
func (c *Client) LogPolicies() (LogPolicies, error) {
	ps := LogPolicies{Envs: map[string]LogPolicy{}}
	db, err := c.data()
	if err != nil {
		return ps, err
	}
	if _, err := db.Get("log-policy", &ps); err != nil {
		return ps, err
	}
	if ps.Envs == nil {
		ps.Envs = map[string]LogPolicy{}
	}
	return ps, nil
}

// editLogPolicies lê, muda e grava a política numa transação do dokk.db:
// o `dokk logs policy` roda ao lado do painel.
func (c *Client) editLogPolicies(fn func(*LogPolicies) error) error {
	db, err := c.data()
	if err != nil {
		return err
	}
	var ps LogPolicies
	return db.Edit("log-policy", &ps, func() error {
		if ps.Envs == nil {
			ps.Envs = map[string]LogPolicy{}
		}
		return fn(&ps)
	})
}

// LogPolicy devolve a política em vigor no ambiente (Ref{} = o padrão global).
func (c *Client) LogPolicy(r Ref) (LogPolicyInfo, error) {
	ps, err := c.LogPolicies()
	if err != nil {
		return LogPolicyInfo{}, err
	}
	return logPolicyInfo(ps.For(r)), nil
}

// SetLogPolicy grava os campos não-zero de p no ambiente (Ref{} = no padrão
// global); os outros ficam como estavam.
func (c *Client) SetLogPolicy(r Ref, p LogPolicy) (LogPolicyInfo, error) {
	switch {
	case p == LogPolicy{}:
		return LogPolicyInfo{}, &InvalidLogPolicyError{}
	case p.MaxAgeSeconds != 0 && p.MaxAgeSeconds < int64(MinLogMaxAge/time.Second):
		return LogPolicyInfo{}, &InvalidLogPolicyError{Field: "max-age", Value: strconv.FormatInt(p.MaxAgeSeconds, 10) + "s"}
	case p.MaxSizeBytes != 0 && p.MaxSizeBytes < MinLogMaxSize:
		return LogPolicyInfo{}, &InvalidLogPolicyError{Field: "max-size", Value: strconv.FormatInt(p.MaxSizeBytes, 10)}
	}
	return c.changeLogPolicy(r, func(cur LogPolicy) (LogPolicy, bool) {
		if p.MaxAgeSeconds != 0 {
			cur.MaxAgeSeconds = p.MaxAgeSeconds
		}
		if p.MaxSizeBytes != 0 {
			cur.MaxSizeBytes = p.MaxSizeBytes
		}
		return cur, true
	})
}

// ResetLogPolicy tira a política própria do ambiente (Ref{} = volta o padrão
// global ao de fábrica).
func (c *Client) ResetLogPolicy(r Ref) (LogPolicyInfo, error) {
	return c.changeLogPolicy(r, func(LogPolicy) (LogPolicy, bool) { return LogPolicy{}, false })
}

func (c *Client) changeLogPolicy(r Ref, fn func(LogPolicy) (p LogPolicy, keep bool)) (LogPolicyInfo, error) {
	var info LogPolicyInfo
	err := c.editLogPolicies(func(ps *LogPolicies) error {
		if r == (Ref{}) {
			ps.Default, _ = fn(ps.Default)
		} else if p, keep := fn(ps.Envs[logPolicyKey(r)]); keep {
			ps.Envs[logPolicyKey(r)] = p
		} else {
			delete(ps.Envs, logPolicyKey(r))
		}
		info = logPolicyInfo(ps.For(r))
		return nil
	})
	return info, err
}
