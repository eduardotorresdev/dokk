package swarm

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Logs persistidos das apps. O Swarm guarda o log nas tasks e o perde quando
// elas são trocadas e limpas; o dokk copia cada linha para o disco:
//
//	<data>/logs/policy.json               política de retenção (global + por ambiente)
//	<data>/logs/lock                      flock de quem grava a política
//	<data>/logs/collector.lock            flock do processo que coleta (um por vez)
//	<data>/logs/<app>/<env>/<nanos>.log   segmentos (0600), o nome é o instante de criação
//
// Cada linha de um segmento é
//
//	<RFC3339Nano UTC> <id da task> <slot> <imagem|-> <texto>\n
//
// e a primeira é o cabeçalho "#dokk-log 1 <json>" com as marcas de retomada
// (ver logMark) no momento em que o segmento nasceu. Só o último segmento
// recebe escrita (sempre append); a limpeza apaga segmentos fechados inteiros
// e nunca corta um arquivo no lugar.

const (
	DefaultLogMaxAge  = 14 * 24 * time.Hour
	DefaultLogMaxSize = 200 << 20

	logSegMaxSize = 8 << 20
	logSegMaxAge  = 24 * time.Hour
	// logMaxLine corta o texto de uma linha (o resto é descartado).
	logMaxLine = 64 << 10
	// logPageBytes limita o texto de uma página lida, além do nº de linhas.
	logPageBytes = 4 << 20
	logHeader    = "#dokk-log 1 "
	logTimeFmt   = "2006-01-02T15:04:05.000000000Z" // largura fixa: ordena como texto
	// logWindow: quanto para trás da última linha de uma task as marcas
	// guardam cada linha (o Docker pode entregar stdout e stderr com os
	// horários levemente fora de ordem).
	logWindow = time.Second
)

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
// o cursor das anteriores; "" quando não há mais.
type LogPage struct {
	Lines  []LogLine `json:"lines"`
	Before string    `json:"before"`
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

// logMark é até onde o log de uma task já está no disco: Max é o maior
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

// logRef é o estado em memória do log de um ambiente. Tudo sob mu.
type logRef struct {
	mu     sync.Mutex
	dir    string
	loaded bool
	gone   bool // removido ou renomeado: nada mais é gravado
	f      *os.File
	seg    string // segmento ativo; "" = a próxima linha cria um
	size   int64
	data   bool // o segmento ativo tem linhas além do cabeçalho
	marks  map[string]*logMark
	pol    LogPolicy
}

func (c *Client) logsDir() string { return filepath.Join(c.DataDir, "logs") }

func (c *Client) logDir(r Ref) string { return filepath.Join(c.logsDir(), r.App, r.Env) }

// logRef devolve (criando) o estado do ambiente.
func (c *Client) logRef(r Ref) *logRef {
	c.logMu.Lock()
	defer c.logMu.Unlock()
	lr := c.logRefs[r]
	if lr == nil {
		if c.logRefs == nil {
			c.logRefs = map[Ref]*logRef{}
		}
		lr = &logRef{dir: c.logDir(r), pol: LogPolicy{}.or(LogPolicy{})}
		c.logRefs[r] = lr
	}
	return lr
}

// forget tira o estado do ambiente e o marca como morto: um coletor que
// ainda o segure não grava mais nada.
func (c *Client) forgetLog(r Ref) {
	c.logMu.Lock()
	lr := c.logRefs[r]
	delete(c.logRefs, r)
	c.logMu.Unlock()
	if lr != nil {
		lr.mu.Lock()
		lr.gone = true
		lr.closeFile()
		lr.mu.Unlock()
	}
}

var logSegRe = regexp.MustCompile(`^\d{20}\.log$`)

// logSegs lista os segmentos do diretório, do mais velho para o mais novo.
func logSegs(dir string) []string {
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		if logSegRe.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out
}

func logSegTime(name string) time.Time {
	n, _ := strconv.ParseInt(strings.TrimSuffix(name, ".log"), 10, 64)
	return time.Unix(0, n)
}

// logSegLimits: tamanho e idade com que o segmento ativo é fechado. São
// frações da política para que a limpeza (que só apaga segmentos fechados)
// tenha o que apagar mesmo com uma política minúscula.
func logSegLimits(p LogPolicy) (int64, time.Duration) {
	size := min(max(p.MaxSizeBytes/8, 4<<10), logSegMaxSize)
	age := min(max(time.Duration(p.MaxAgeSeconds)*time.Second/8, time.Second), logSegMaxAge)
	return size, age
}

func parseStoredLog(b []byte) (LogLine, bool) {
	if len(b) == 0 || b[0] == '#' {
		return LogLine{}, false
	}
	f := strings.SplitN(string(b), " ", 5)
	if len(f) != 5 {
		return LogLine{}, false
	}
	return LogLine{Time: f[0], Task: f[1], Slot: f[2], Image: f[3], Text: f[4]}, true
}

// scanLog lê o segmento a partir de off e entrega as linhas completas
// (terminadas em \n) com a posição de cada uma; devolve onde parou. Uma
// linha pela metade no fim (escrita em andamento) fica para a próxima.
func scanLog(path string, off int64, fn func(l LogLine, start int64)) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return off, err
	}
	defer f.Close()
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return off, err
	}
	br := bufio.NewReaderSize(f, 64<<10)
	var long []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			long = append(long, chunk...)
			continue
		}
		if err != nil {
			return off, nil // EOF: o que sobrou não tem \n
		}
		line := chunk
		if long != nil {
			line = append(long, chunk...)
			long = nil
		}
		if l, ok := parseStoredLog(line[:len(line)-1]); ok {
			fn(l, off)
		}
		off += int64(len(line))
	}
}

func readLogHeader(path string) (map[string]*logMark, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	line, err := bufio.NewReaderSize(f, 64<<10).ReadBytes('\n')
	rest, ok := bytes.CutPrefix(line, []byte(logHeader))
	if err != nil || !ok {
		return nil, false
	}
	marks := map[string]*logMark{}
	if json.Unmarshal(rest, &marks) != nil {
		return nil, false
	}
	for id, m := range marks {
		if m == nil {
			delete(marks, id)
		}
	}
	return marks, true
}

// load reconstrói as marcas a partir do disco, que é a única fonte: o
// cabeçalho do último segmento válido mais as linhas gravadas depois dele.
// Exige mu.
func (lr *logRef) load() {
	if lr.loaded {
		return
	}
	lr.loaded = true
	lr.marks = map[string]*logMark{}
	segs := logSegs(lr.dir)
	if len(segs) == 0 {
		return
	}
	i := len(segs) - 1
	for ; i > 0; i-- {
		if m, ok := readLogHeader(filepath.Join(lr.dir, segs[i])); ok {
			lr.marks = m
			break
		}
	}
	if i == 0 {
		if m, ok := readLogHeader(filepath.Join(lr.dir, segs[0])); ok {
			lr.marks = m
		}
	}
	for _, s := range segs[i:] {
		lr.data = false
		scanLog(filepath.Join(lr.dir, s), 0, func(l LogLine, _ int64) {
			lr.mark(l)
			lr.data = true
		})
	}
	lr.seg = segs[len(segs)-1]
}

func (lr *logRef) mark(l LogLine) {
	m := lr.marks[l.Task]
	if m == nil {
		m = &logMark{}
		lr.marks[l.Task] = m
	}
	m.add(l.Time, l.Text)
}

func (lr *logRef) closeFile() {
	if lr.f != nil {
		lr.f.Close()
		lr.f = nil
	}
}

// rotate fecha o segmento ativo se ele passou do tamanho ou, tendo linhas,
// da idade. Exige mu.
func (lr *logRef) rotate(now time.Time) {
	size, age := logSegLimits(lr.pol)
	if lr.seg != "" && (lr.size >= size || lr.data && now.Sub(logSegTime(lr.seg)) >= age) {
		lr.closeFile()
		lr.seg = ""
	}
}

// writer abre o segmento ativo, criando um (com o cabeçalho das marcas)
// quando não há. Exige mu.
func (lr *logRef) writer(now time.Time) (*os.File, error) {
	if lr.f != nil {
		return lr.f, nil
	}
	if lr.seg != "" {
		path := filepath.Join(lr.dir, lr.seg)
		f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0o600)
		if err == nil {
			st, err := f.Stat()
			if err != nil {
				f.Close()
				return nil, err
			}
			lr.size = st.Size()
			last := make([]byte, 1)
			if _, err := f.ReadAt(last, lr.size-1); lr.size == 0 || err == nil && last[0] == '\n' {
				lr.f = f
				return f, nil
			}
			// Linha cortada por uma queda: o segmento fica fechado como está
			// (quem lê ignora o resto sem \n) e a escrita segue num novo.
			f.Close()
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		lr.seg = ""
	}
	if err := os.MkdirAll(lr.dir, 0o700); err != nil {
		return nil, err
	}
	for _, m := range lr.marks {
		m.trim()
	}
	head, err := json.Marshal(lr.marks)
	if err != nil {
		return nil, err
	}
	// O nome ordena os segmentos: sempre depois do último, mesmo com um now
	// atrasado (a limpeza lê o relógio antes de pegar mu) ou o relógio voltando.
	n := now.UnixNano()
	if segs := logSegs(lr.dir); len(segs) > 0 {
		n = max(n, logSegTime(segs[len(segs)-1]).UnixNano()+1)
	}
	for ; ; n++ {
		name := fmt.Sprintf("%020d.log", n)
		f, err := os.OpenFile(filepath.Join(lr.dir, name), os.O_RDWR|os.O_APPEND|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		w, err := f.Write(append(append([]byte(logHeader), head...), '\n'))
		if err != nil {
			f.Close()
			return nil, err
		}
		lr.f, lr.seg, lr.size, lr.data = f, name, int64(w), false
		return f, nil
	}
}

// append grava uma linha (uma única escrita, sempre no fim do segmento
// ativo) e avança a marca da task.
func (lr *logRef) append(l LogLine) error {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	if lr.gone {
		return nil
	}
	lr.load()
	now := time.Now()
	was := lr.seg
	lr.rotate(now)
	f, err := lr.writer(now)
	if err != nil {
		return err
	}
	if was != "" && was != lr.seg {
		// Fechou um segmento: corta já, sem esperar a próxima passada, para
		// o total não passar do máximo entre duas limpezas.
		lr.cut(lr.seg, now)
	}
	if len(l.Text) > logMaxLine {
		l.Text = strings.ToValidUTF8(l.Text[:logMaxLine], "")
	}
	if l.Image == "" || strings.ContainsAny(l.Image, " \n") {
		l.Image = "-"
	}
	n, err := f.WriteString(l.Time + " " + l.Task + " " + l.Slot + " " + l.Image + " " + l.Text + "\n")
	lr.size += int64(n)
	if err != nil {
		// Reabre na próxima: o writer larga o segmento se a linha ficou pela metade.
		lr.closeFile()
		return err
	}
	lr.data = true
	lr.mark(l)
	return nil
}

// logResume é a cópia das marcas com que uma sessão de follow descarta o
// que o Docker reenvia.
type logResume map[string]*logResumeMark

type logResumeMark struct {
	floor string
	win   map[string]int
}

// seen diz se a linha já está no disco. As linhas gravadas de uma task são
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
// o Docker tem). tasks são as tasks que o Docker ainda guarda (nil = não
// deu para listar): as marcas das outras são descartadas, e o --since é o
// começo da janela mais antiga entre elas (ou a criação da task que ainda
// não gravou nada), com folga.
func (lr *logRef) resume(tasks map[string]logTask) (logResume, string) {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	lr.load()
	if tasks != nil {
		for id := range lr.marks {
			if _, ok := tasks[id]; !ok {
				delete(lr.marks, id)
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
		win := make(map[string]int, len(m.Win))
		for k, n := range m.Win {
			win[k] = n
		}
		res[id] = &logResumeMark{floor: logFloor(m.Max), win: win}
		oldest(logFloor(m.Max))
	}
	for id, t := range tasks {
		if lr.marks[id] != nil {
			continue
		}
		created, err := time.Parse(time.RFC3339Nano, t.Created)
		if err != nil {
			return res, ""
		}
		oldest(created.UTC().Format(logTimeFmt))
	}
	if t, err := time.Parse(logTimeFmt, since); err == nil {
		since = t.Add(-logWindow).Format(logTimeFmt)
	}
	return res, since
}

// prune aplica a política: fecha o segmento ativo vencido e apaga segmentos
// fechados, do mais velho para o mais novo, enquanto forem mais velhos que
// a idade máxima (pela última escrita) ou o total passar do tamanho máximo
// (menos um segmento de folga, para o ativo crescer entre duas limpezas).
// O segmento ativo nunca é apagado nem cortado; a trava é a mesma do append,
// segurada só durante a listagem e os unlink.
func (lr *logRef) prune(pol LogPolicy, now time.Time) {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	if lr.gone {
		return
	}
	lr.pol = pol
	segs := logSegs(lr.dir)
	if len(segs) == 0 {
		return
	}
	// Sem coletor ainda (não carregado), o último segmento é o que o load vai
	// reabrir: fica.
	active := segs[len(segs)-1]
	if lr.loaded {
		lr.rotate(now)
		if lr.seg == "" {
			// O mais novo guarda as marcas: antes de ele poder sair, nasce o
			// sucessor (só cabeçalho), senão a retomada reimportaria do Docker
			// o que a política já apagou.
			if _, err := lr.writer(now); err != nil {
				log.Printf("logs: %s: %v", lr.dir, err)
				return
			}
		}
		active = lr.seg
	}
	lr.cut(active, now)
}

// cut apaga os segmentos fechados que a política (lr.pol) manda sair; active
// fica sempre. Exige mu.
func (lr *logRef) cut(active string, now time.Time) {
	pol := lr.pol
	if pol == (LogPolicy{}) {
		return // a primeira passada da limpeza ainda não trouxe a política
	}
	type seg struct {
		name string
		size int64
		mod  time.Time
	}
	var total int64
	var closed []seg
	for _, name := range logSegs(lr.dir) {
		st, err := os.Stat(filepath.Join(lr.dir, name))
		if err != nil {
			continue
		}
		total += st.Size()
		if name != active {
			closed = append(closed, seg{name, st.Size(), st.ModTime()})
		}
	}
	// Folga de um segmento: o ativo cresce até lá antes do próximo corte.
	segSize, _ := logSegLimits(pol)
	maxAge := time.Duration(pol.MaxAgeSeconds) * time.Second
	for _, s := range closed {
		if now.Sub(s.mod) > maxAge || total > pol.MaxSizeBytes-segSize {
			if err := os.Remove(filepath.Join(lr.dir, s.name)); err == nil {
				total -= s.size
			}
		}
	}
}

// PruneLogs relê a política do disco (a CLI local pode tê-la mudado) e a
// aplica a todos os ambientes com log.
func (c *Client) PruneLogs() {
	ps, err := c.LogPolicies()
	if err != nil {
		log.Printf("logs: política ilegível, limpeza pulada: %v", err)
		return
	}
	now := time.Now()
	apps, _ := os.ReadDir(c.logsDir())
	for _, a := range apps {
		if !a.IsDir() {
			continue
		}
		envs, _ := os.ReadDir(filepath.Join(c.logsDir(), a.Name()))
		for _, e := range envs {
			if r := (Ref{a.Name(), e.Name()}); e.IsDir() && r.Valid() {
				p, _ := ps.For(r)
				c.logRef(r).prune(p, now)
			}
		}
	}
}

// LogUsage é o espaço em disco do log do ambiente.
func (c *Client) LogUsage(r Ref) int64 {
	var total int64
	for _, name := range logSegs(c.logDir(r)) {
		if st, err := os.Stat(filepath.Join(c.logDir(r), name)); err == nil {
			total += st.Size()
		}
	}
	return total
}

// dropLogs apaga o log (e a política própria) de um ambiente removido.
func (c *Client) dropLogs(r Ref) {
	if c.DataDir == "" {
		return
	}
	c.forgetLog(r)
	os.RemoveAll(c.logDir(r))
	os.Remove(filepath.Dir(c.logDir(r))) // a pasta da app, se ficou vazia
	c.editLogPolicies(func(ps *LogPolicies) error { delete(ps.Envs, logPolicyKey(r)); return nil })
}

// renameLogs leva os segmentos (e a política própria) para o nome novo. O
// serviço novo pode já ter gravado: os segmentos antigos entram antes, pelo
// nome (que é o instante de criação).
func (c *Client) renameLogs(from, to Ref) {
	if c.DataDir == "" {
		return
	}
	c.forgetLog(from)
	dst := c.logRef(to)
	dst.mu.Lock()
	if segs := logSegs(c.logDir(from)); len(segs) > 0 {
		if err := os.MkdirAll(dst.dir, 0o700); err != nil {
			log.Printf("logs: %s: %v", dst.dir, err)
		}
		for _, name := range segs {
			target := name
			for n := logSegTime(name).UnixNano(); ; n++ {
				target = fmt.Sprintf("%020d.log", n)
				if _, err := os.Lstat(filepath.Join(dst.dir, target)); err != nil {
					break
				}
			}
			if err := os.Rename(filepath.Join(c.logDir(from), name), filepath.Join(dst.dir, target)); err != nil {
				log.Printf("logs: %s: %v", name, err)
			}
		}
	}
	dst.mu.Unlock()
	os.RemoveAll(c.logDir(from))
	os.Remove(filepath.Dir(c.logDir(from)))
	c.editLogPolicies(func(ps *LogPolicies) error {
		if p, ok := ps.Envs[logPolicyKey(from)]; ok {
			ps.Envs[logPolicyKey(to)] = p
			delete(ps.Envs, logPolicyKey(from))
		}
		return nil
	})
}

// ---- leitura ----

var logCursorRe = regexp.MustCompile(`^(\d{20}):(\d{1,18})$`)

func logCursor(seg string, off int64) string {
	return strings.TrimSuffix(seg, ".log") + ":" + strconv.FormatInt(off, 10)
}

// logPos é uma posição no log: segmento e offset de um começo de linha.
type logPos struct {
	seg string
	off int64
}

// InvalidLogCursorError: o before não é um cursor devolvido pelo dokk.
type InvalidLogCursorError struct{ Cursor string }

func (e *InvalidLogCursorError) Error() string { return "invalid log cursor: " + e.Cursor }

// ReadLogs devolve as últimas n linhas anteriores ao cursor before ("" = o
// fim do log). Lê de trás para frente em blocos, nunca o arquivo inteiro.
func (c *Client) ReadLogs(r Ref, before string, n int) (LogPage, error) {
	page, _, err := c.readLogs(r, before, n)
	return page, err
}

// readLogs também devolve a posição de onde a leitura partiu (o fim do log,
// sem before): é de lá que o FollowLogs continua.
func (c *Client) readLogs(r Ref, before string, n int) (LogPage, logPos, error) {
	dir := c.logDir(r)
	segs := logSegs(dir)
	i, off := len(segs)-1, int64(-1)
	if before != "" {
		m := logCursorRe.FindStringSubmatch(before)
		if m == nil {
			return LogPage{}, logPos{}, &InvalidLogCursorError{Cursor: before}
		}
		// O segmento do cursor pode ter sido limpo: segue do anterior que restou.
		for i >= 0 && segs[i] > m[1]+".log" {
			i--
		}
		if i >= 0 && segs[i] == m[1]+".log" {
			off, _ = strconv.ParseInt(m[2], 10, 64)
		}
	}
	var rev []LogLine
	var start logPos
	budget := logPageBytes
	for first := true; i >= 0 && len(rev) < n && budget > 0; first = false {
		from, to, err := readLogBack(filepath.Join(dir, segs[i]), off, n-len(rev), &budget, func(l LogLine, at int64) {
			l.Cursor = logCursor(segs[i], at)
			rev = append(rev, l)
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return LogPage{}, logPos{}, err
		}
		if first {
			start = logPos{segs[i], to}
		}
		if off = from; off <= 0 {
			i, off = i-1, -1
		}
	}
	page := LogPage{Lines: make([]LogLine, len(rev))}
	for k, l := range rev {
		page.Lines[len(rev)-1-k] = l
	}
	if i >= 0 {
		if off < 0 {
			if st, err := os.Stat(filepath.Join(dir, segs[i])); err == nil {
				off = st.Size()
			}
		}
		page.Before = logCursor(segs[i], off)
	}
	return page, start, nil
}

// readLogBack lê o segmento de trás para frente a partir de end (-1 = fim
// do arquivo), em blocos de 64 KiB, e entrega até limit linhas (da mais nova
// para a mais velha) com a posição de cada uma. Devolve o offset da linha
// mais velha entregue (0 = chegou ao começo do arquivo) e o offset de onde
// partiu de fato (o fim da última linha completa).
func readLogBack(path string, end int64, limit int, budget *int, fn func(l LogLine, at int64)) (from, to int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, 0, err
	}
	if end < 0 || end > st.Size() {
		end = st.Size()
	}
	const block = 64 << 10
	// tail é o começo (já lido) de uma linha que continua no bloco anterior.
	// open: o último pedaço do bloco não é uma linha completa (fim do
	// arquivo com escrita pela metade, ou pedaço largado) e é descartado.
	// initial: ainda não achou o fim da última linha completa (to).
	var tail []byte
	pos, to, open, initial, got := end, end, true, true, 0
	for pos > 0 {
		start := max(0, pos-block)
		data := make([]byte, int(pos-start), int(pos-start)+len(tail))
		if _, err := f.ReadAt(data, start); err != nil {
			return 0, 0, err
		}
		data = append(data, tail...)
		parts := bytes.Split(data, []byte("\n"))
		hi := len(parts)
		at := start + int64(len(data))
		if open {
			hi--
			at -= int64(len(parts[hi]))
			if initial {
				to = at
			}
		} else {
			at++ // o \n que vem logo depois de data
		}
		lo := 1 // parts[0] começou antes de start, salvo no início do arquivo
		if start == 0 {
			lo = 0
		}
		for k := hi - 1; k >= lo; k-- {
			at -= int64(len(parts[k])) + 1
			if l, ok := parseStoredLog(parts[k]); ok {
				fn(l, at)
				got++
				*budget -= len(l.Text)
				if got >= limit || *budget <= 0 {
					return at, to, nil
				}
			}
		}
		if hi > 0 {
			// Havia um \n no bloco: parts[0] é o fim de uma linha anterior.
			open, initial, tail = false, false, parts[0]
			// Maior que qualquer linha que o dokk grava: arquivo estragado;
			// larga o pedaço em vez de crescer sem limite.
			if len(tail) > 4*logMaxLine {
				open, tail = true, nil
			}
		} else {
			tail = nil // nem um \n: o bloco inteiro segue incompleto
		}
		pos = start
	}
	return 0, to, nil
}

// readLogForward entrega as linhas gravadas depois de pos e devolve a nova
// posição. Lista os segmentos antes de ler: um segmento que não é o último
// da lista já está fechado, então lê-lo até o fim não perde nada.
func (c *Client) readLogForward(r Ref, pos logPos, fn func(LogLine)) logPos {
	dir := c.logDir(r)
	segs := logSegs(dir)
	i := 0
	for i < len(segs) && segs[i] < pos.seg {
		i++
	}
	if i == len(segs) {
		return pos
	}
	if segs[i] != pos.seg {
		pos = logPos{segs[i], 0} // o segmento da posição foi limpo
	}
	for {
		name := segs[i]
		end, _ := scanLog(filepath.Join(dir, name), pos.off, func(l LogLine, at int64) {
			l.Cursor = logCursor(name, at)
			fn(l)
		})
		pos.off = end
		if i++; i == len(segs) {
			return pos
		}
		pos = logPos{segs[i], 0}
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

// LogPolicies é o policy.json: o padrão global e as exceções por ambiente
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
	for i, u := range []string{"GB", "MB", "KB"} {
		if n := int64(1) << (10 * uint(3-i)); b%n == 0 {
			return strconv.FormatInt(b/n, 10) + u
		}
	}
	return strconv.FormatInt(b, 10) + "B"
}

func (c *Client) logPolicyPath() string { return filepath.Join(c.logsDir(), "policy.json") }

// LogPolicies lê o policy.json. Ausente é tudo no padrão; ilegível é erro
// (nada é gravado por cima nem limpo às cegas).
func (c *Client) LogPolicies() (LogPolicies, error) {
	ps := LogPolicies{Envs: map[string]LogPolicy{}}
	b, err := os.ReadFile(c.logPolicyPath())
	if errors.Is(err, fs.ErrNotExist) {
		return ps, nil
	}
	if err != nil {
		return ps, err
	}
	if err := json.Unmarshal(b, &ps); err != nil {
		return ps, err
	}
	if ps.Envs == nil {
		ps.Envs = map[string]LogPolicy{}
	}
	return ps, nil
}

// editLogPolicies lê, muda e grava o policy.json, um escritor por vez neste
// processo (logPolMu) e entre processos (flock em <data>/logs/lock): o
// `dokk logs policy` roda ao lado do painel.
func (c *Client) editLogPolicies(fn func(*LogPolicies) error) error {
	c.logPolMu.Lock()
	defer c.logPolMu.Unlock()
	if err := os.MkdirAll(c.logsDir(), 0o700); err != nil {
		return err
	}
	unlock, err := Flock(filepath.Join(c.logsDir(), "lock"))
	if err != nil {
		return err
	}
	defer unlock()
	ps, err := c.LogPolicies()
	if err != nil {
		return err
	}
	before, _ := json.Marshal(ps)
	if err := fn(&ps); err != nil {
		return err
	}
	if after, _ := json.Marshal(ps); bytes.Equal(before, after) {
		return nil
	}
	return writeJSON(c.logPolicyPath(), ps)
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
