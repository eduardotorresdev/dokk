package swarm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"dokk/store"
)

const (
	taskA = "aaaaaaaaaaaaaaaaaaaaaaaaa"
	taskB = "bbbbbbbbbbbbbbbbbbbbbbbbb"
)

var logT0 = time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)

// ts é o horário da linha i (uma a cada 200ms).
func ts(i int) string {
	return logT0.Add(time.Duration(i) * 200 * time.Millisecond).Format(logTimeFmt)
}

func texts(lines []LogLine) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l.Text
	}
	return out
}

// allLogs lê o log inteiro paginando de 7 em 7 (exercita os cursores).
// Antes espera o escritor de c gravar a fila.
func allLogs(t *testing.T, c *Client, r Ref) []LogLine {
	t.Helper()
	c.logRef(r).sync()
	var all []LogLine
	for before := ""; ; {
		page, err := c.ReadLogs(r, before, 7)
		must(t, err)
		all = append(append([]LogLine{}, page.Lines...), all...)
		if before = page.Before; before == "" || len(page.Lines) == 0 {
			return all
		}
	}
}

func TestParseServiceLog(t *testing.T) {
	l, ok := parseServiceLog("2026-11-28T16:58:10.065539509Z web-prod.1.mwrmwcsrfotepg40hrmstu3cr@37dae872c299    | err=50 | x")
	if !ok || l.Time != "2026-11-28T16:58:10.065539509Z" || l.Task != "mwrmwcsrfotepg40hrmstu3cr" || l.Slot != "1" || l.Text != "err=50 | x" {
		t.Fatalf("%+v %v", l, ok)
	}
	// Horário com menos casas vira largura fixa; linha vazia continua linha.
	if l, ok := parseServiceLog("2026-11-28T16:58:10.5Z a.b-prod.12.tid@n | "); !ok || l.Time != "2026-11-28T16:58:10.500000000Z" || l.Slot != "12" || l.Text != "" {
		t.Fatalf("%+v %v", l, ok)
	}
	for _, bad := range []string{"", "error from daemon in stream: x", "2026-11-28T16:58:10Z sem prefixo", "2026-11-28T16:58:10Z web.1.t@n sem barra"} {
		if _, ok := parseServiceLog(bad); ok {
			t.Errorf("aceitou %q", bad)
		}
	}
}

// C36/C40: as linhas ficam por ambiente, com horário, task e imagem, e a
// leitura pagina de trás para frente com cursor.
func TestLogAppendAndPaginate(t *testing.T) {
	c := &Client{DataDir: t.TempDir()}
	r := Ref{"web", "prod"}
	lr := c.logRef(r)
	for i := 0; i < 30; i++ {
		task, image := taskA, "nginx:1.26"
		if i >= 20 {
			task, image = taskB, "nginx:1.27"
		}
		must(t, lr.append(LogLine{Time: ts(i), Task: task, Slot: "1", Image: image, Text: fmt.Sprintf("n=%d", i)}))
	}
	lr.sync()
	page, err := c.ReadLogs(r, "", 5)
	must(t, err)
	if got := strings.Join(texts(page.Lines), ","); got != "n=25,n=26,n=27,n=28,n=29" || page.Before == "" || page.Truncated != "" {
		t.Fatalf("última página: %q before=%q", got, page.Before)
	}
	if l := page.Lines[0]; l.Time != ts(25) || l.Task != taskB || l.Slot != "1" || l.Image != "nginx:1.27" || l.Cursor != page.Before {
		t.Fatalf("linha: %+v (before %q)", l, page.Before)
	}
	all := allLogs(t, c, r)
	if len(all) != 30 || all[0].Text != "n=0" || all[19].Image != "nginx:1.26" || all[20].Image != "nginx:1.27" {
		t.Fatalf("paginando: %d linhas %v", len(all), texts(all))
	}
	// O cursor de uma linha devolve as anteriores a ela.
	if page, _ := c.ReadLogs(r, all[3].Cursor, 10); strings.Join(texts(page.Lines), ",") != "n=0,n=1,n=2" || page.Before != "" || page.Truncated != "" {
		t.Fatalf("antes de n=3: %v before=%q", texts(page.Lines), page.Before)
	}
	for _, bad := range []string{"../../etc/passwd:0", "00000000000000000001:0", "-1", "1 OR 1=1", "9999999999999999999"} {
		if _, err := c.ReadLogs(r, bad, 10); !errors.As(err, new(*InvalidLogCursorError)) {
			t.Errorf("cursor %q: %v", bad, err)
		}
	}
	// Outro ambiente não vê nada; o logs.db (e o WAL) 0600, o diretório 0700.
	if page, _ := c.ReadLogs(Ref{"web", "qa"}, "", 10); len(page.Lines) != 0 || page.Before != "" {
		t.Fatalf("vazou entre ambientes: %v", page)
	}
	for _, f := range []string{LogsFile, LogsFile + "-wal", LogsFile + "-shm"} {
		if st, err := os.Stat(filepath.Join(c.DataDir, f)); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", f, st, err)
		}
	}
	if st, _ := os.Stat(c.DataDir); st.Mode().Perm() != 0o700 {
		t.Errorf("diretório: %v", st.Mode())
	}
	if c.LogUsage(r) < 30*40 {
		t.Fatalf("usage = %d", c.LogUsage(r))
	}
}

// Linha gigante é cortada (e continua UTF-8 válido).
func TestLogLongLines(t *testing.T) {
	c := &Client{DataDir: t.TempDir()}
	r := Ref{"web", "prod"}
	lr := c.logRef(r)
	must(t, lr.append(LogLine{Time: ts(0), Task: taskA, Slot: "1", Text: strings.Repeat("x", 3*logMaxLine)}))
	must(t, lr.append(LogLine{Time: ts(1), Task: taskA, Slot: "1", Text: "depois"}))
	all := allLogs(t, c, r)
	if len(all) != 2 || len(all[0].Text) != logMaxLine || all[1].Text != "depois" || all[1].Image != "-" {
		t.Fatalf("%d linhas", len(all))
	}
}

// C40: ler o fim de um log grande não carrega o log.
func TestLogReadIsBounded(t *testing.T) {
	c := &Client{DataDir: t.TempDir()}
	r := Ref{"big", "prod"}
	db, err := c.logsDB()
	must(t, err)
	const n = 300_000 // ~75 MB de texto
	must(t, db.Tx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO envs (app, env) VALUES ('big', 'prod')`)
		if err != nil {
			return err
		}
		env, _ := res.LastInsertId()
		ins, err := tx.Prepare(`INSERT INTO lines (env, time, task, slot, image, text, size, at) VALUES (?, ?, ?, '1', 'img:1', ?, 250, 0)`)
		if err != nil {
			return err
		}
		defer ins.Close()
		for i := 0; i < n; i++ {
			if _, err := ins.Exec(env, ts(i), taskA, strings.Repeat("y", 200)+strconv.Itoa(i)); err != nil {
				return err
			}
		}
		return nil
	}))
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	page, err := c.ReadLogs(r, "", 200)
	must(t, err)
	older, err := c.ReadLogs(r, page.Before, 200)
	must(t, err)
	runtime.ReadMemStats(&after)
	if len(page.Lines) != 200 || !strings.HasSuffix(page.Lines[199].Text, strconv.Itoa(n-1)) || !strings.HasSuffix(older.Lines[0].Text, strconv.Itoa(n-400)) {
		t.Fatalf("páginas erradas: %d %d", len(page.Lines), len(older.Lines))
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 2<<20 {
		t.Fatalf("duas páginas de 200 linhas alocaram %d bytes", alloc)
	}
	// O que o follow lê para frente também é só o que há de novo.
	_, pos, _ := c.readLogs(r, "", 1)
	runtime.ReadMemStats(&before)
	got := 0
	c.readLogForward(r, pos, func(LogLine) { got++ })
	runtime.ReadMemStats(&after)
	if alloc := after.TotalAlloc - before.TotalAlloc; got != 0 || alloc > 1<<20 {
		t.Fatalf("follow leu %d linhas e alocou %d", got, alloc)
	}
}

// fakeDocker faz o papel do `docker service logs --follow`: guarda o log de
// um serviço e o reenvia a partir do --since (inclusivo), como o Docker.
type fakeDocker struct {
	mu    sync.Mutex
	lines []string // "<horário> web-prod.1.<task>@node    | <texto>"
	tasks map[string]string
	calls []string // o --since de cada follow
	stop  int      // > 0: o follow acaba depois de entregar tantas linhas
	slow  time.Duration
}

func (d *fakeDocker) emit(task string, at string, text string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lines = append(d.lines, at+" web-prod.1."+task+"@node    | "+text)
}

func (d *fakeDocker) follow(ctx context.Context, args []string, line func(string)) error {
	since := ""
	for i, a := range args {
		if a == "--since" {
			since = args[i+1]
		}
	}
	d.mu.Lock()
	d.calls = append(d.calls, since)
	stop := d.stop
	d.stop = 0
	d.mu.Unlock()
	sent := 0
	for i := 0; ctx.Err() == nil; i++ {
		d.mu.Lock()
		if i >= len(d.lines) {
			d.mu.Unlock()
			return errors.New("follow acabou")
		}
		l := d.lines[i]
		d.mu.Unlock()
		if at, _, _ := strings.Cut(l, " "); at < since {
			continue
		}
		line(l)
		if d.slow > 0 {
			time.Sleep(d.slow)
		}
		if sent++; sent == stop {
			return errors.New("follow caiu")
		}
	}
	return ctx.Err()
}

// Run responde o `docker service ps` e o `docker inspect` das tasks.
func (d *fakeDocker) Run(_ context.Context, _ string, args ...string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for id, image := range d.tasks {
		if args[0] == "inspect" {
			out = append(out, id+` "`+logT0.Format(time.RFC3339Nano)+`" `+image+"@sha256:abc")
		} else {
			out = append(out, id)
		}
	}
	return strings.Join(out, "\n"), nil
}

// C37: reiniciar o dokk (aqui: outro Client no mesmo diretório) não perde
// nem duplica o que o Docker ainda tem, com várias linhas no mesmo horário,
// stdout/stderr fora de ordem, o follow caindo no meio e uma versão nova
// subindo enquanto o dokk estava fora.
func TestLogResumeNoGapNoDuplicate(t *testing.T) {
	dir := t.TempDir()
	r := Ref{"web", "prod"}
	d := &fakeDocker{tasks: map[string]string{taskA: "app:1"}}
	var want []string
	emit := func(task string, i int, text string) {
		d.emit(task, ts(i), text)
		want = append(want, text)
	}
	session := func(stop int) {
		d.mu.Lock()
		d.stop = stop
		d.mu.Unlock()
		c := &Client{DataDir: dir, Runner: d}
		c.logFollow = d.follow
		c.followOnce(context.Background(), "web-prod", c.logRef(r))
		c.logRef(r).sync()
	}
	check := func(when string, n int) {
		t.Helper()
		got := texts(allLogs(t, &Client{DataDir: dir}, r))
		if strings.Join(got, ",") != strings.Join(want[:n], ",") {
			t.Fatalf("%s:\n got %v\nwant %v", when, got, want[:n])
		}
	}
	for i := 0; i < 10; i++ {
		emit(taskA, i, fmt.Sprintf("n=%d", i))
	}
	// Três linhas no mesmo horário (duas com o mesmo texto) e um par
	// stdout/stderr que o Docker entrega fora de ordem.
	emit(taskA, 10, "igual")
	emit(taskA, 10, "igual")
	emit(taskA, 10, "outra")
	emit(taskA, 12, "stderr adiantado")
	emit(taskA, 11, "stdout atrasado")
	// O dokk morre no meio das linhas de mesmo horário (11 de 15 gravadas).
	session(11)
	check("primeira sessão", 11)
	// Volta, grava mais 3 (o Docker reenvia as 11 primeiras) e morre entre o
	// par fora de ordem.
	session(14)
	check("segunda sessão", 14)
	// Enquanto está fora: mais linhas, um deploy (task B, outra imagem) e a
	// task antiga ainda escreve na saída.
	for i := 13; i < 20; i++ {
		emit(taskA, i, fmt.Sprintf("n=%d", i))
	}
	d.mu.Lock()
	d.tasks[taskB] = "app:2"
	d.mu.Unlock()
	emit(taskB, 20, "v2 n=1")
	emit(taskA, 20, "v1 saindo")
	emit(taskB, 21, "v2 n=2")
	session(0)
	check("depois do deploy", len(want))
	// Mais uma volta sem nada novo: nada duplica.
	session(0)
	check("sem novidade", len(want))
	all := allLogs(t, &Client{DataDir: dir}, r)
	if l := all[len(all)-1]; l.Image != "app:2" || l.Task != taskB || all[0].Image != "app:1" {
		t.Fatalf("versão das linhas: %+v / %+v", all[0], l)
	}
	// A retomada pede ao Docker só a partir da marca mais antiga (com folga),
	// nunca o log inteiro de novo.
	if d.calls[0] != "" && d.calls[0] > ts(0) || d.calls[3] == "" || d.calls[3] < ts(10) {
		t.Fatalf("--since de cada sessão: %q", d.calls)
	}
}

// C37 de verdade: o dokk morre com kill -9 no meio de um lote (outro
// processo, este mesmo binário de teste) e o seguinte retoma sem perder nem
// repetir linha.
func TestLogKill9NoGapNoDuplicate(t *testing.T) {
	if testing.Short() {
		t.Skip("sobe um processo filho")
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLogKill9Child$")
	cmd.Env = append(os.Environ(), "DOKK_LOG_CHILD="+dir)
	cmd.Stderr = os.Stderr
	must(t, cmd.Start())
	r := Ref{"web", "prod"}
	reader := &Client{DataDir: dir}
	// Espera alguns lotes gravados e mata no meio do seguinte.
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if p, _ := reader.ReadLogs(r, "", killLines); len(p.Lines) >= 300 {
			break
		}
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			t.Fatal("o filho não gravou")
		}
	}
	time.Sleep(time.Duration(rand.IntN(400)) * time.Millisecond)
	must(t, cmd.Process.Signal(syscall.SIGKILL))
	cmd.Wait()
	before, _ := reader.ReadLogs(r, "", killLines)
	if len(before.Lines) >= killLines {
		t.Fatalf("o filho gravou tudo antes do kill (%d)", len(before.Lines))
	}
	// O dokk volta (outro processo: este) e o Docker reenvia tudo.
	d := killDocker()
	c := &Client{DataDir: dir, Runner: d}
	c.logFollow = d.follow
	c.followOnce(context.Background(), "web-prod", c.logRef(r))
	got := texts(allLogs(t, c, r))
	want := make([]string, 0, killLines)
	for _, l := range d.lines {
		_, text, _ := strings.Cut(l, "| ")
		want = append(want, text)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("depois do kill -9 (%d gravadas antes): %d linhas, quer %d", len(before.Lines), len(got), len(want))
	}
	t.Logf("kill -9 com %d de %d linhas gravadas; retomada sem buraco nem repetição", len(before.Lines), killLines)
}

const killLines = 3000

// killDocker: linhas com vários horários repetidos (e textos iguais no mesmo
// horário), como um app falante.
func killDocker() *fakeDocker {
	d := &fakeDocker{tasks: map[string]string{taskA: "app:1"}}
	for i := 0; i < killLines; i++ {
		text := fmt.Sprintf("n=%d", i)
		if i%7 == 0 {
			text = "repetida"
		}
		d.emit(taskA, ts(i/5), text)
	}
	return d
}

func TestLogKill9Child(t *testing.T) {
	dir := os.Getenv("DOKK_LOG_CHILD")
	if dir == "" {
		t.Skip("só como filho do TestLogKill9NoGapNoDuplicate")
	}
	d := killDocker()
	d.slow = 2 * time.Millisecond
	c := &Client{DataDir: dir, Runner: d}
	c.logFollow = d.follow
	c.followOnce(context.Background(), "web-prod", c.logRef(Ref{"web", "prod"}))
	select {} // o pai mata
}

// Com o tamanho cortando durante a escrita, a retomada continua exata: o
// que ficou é o fim inteiro do log, e o que o Docker reenvia do trecho
// cortado não volta.
func TestLogResumeAcrossCut(t *testing.T) {
	dir := t.TempDir()
	r := Ref{"web", "prod"}
	d := &fakeDocker{tasks: map[string]string{taskA: "app:1"}}
	var want []string
	for i := 0; i < 400; i++ {
		d.emit(taskA, ts(i/3), fmt.Sprintf("n=%d %s", i, strings.Repeat("z", 100)))
		want = append(want, fmt.Sprintf("n=%d %s", i, strings.Repeat("z", 100)))
	}
	for _, stop := range []int{50, 1, 120, 7, 0, 0} {
		d.stop = stop
		c := &Client{DataDir: dir, Runner: d}
		c.logFollow = d.follow
		lr := c.logRef(r)
		lr.pol = LogPolicy{MaxAgeSeconds: 3600, MaxSizeBytes: 16 << 10}
		c.followOnce(context.Background(), "web-prod", lr)
		lr.sync()
	}
	c := &Client{DataDir: dir}
	got := texts(allLogs(t, c, r))
	if len(got) == 0 || len(got) >= len(want) || strings.Join(got, ",") != strings.Join(want[len(want)-len(got):], ",") {
		t.Fatalf("%d linhas de %d: não é o fim inteiro do log", len(got), len(want))
	}
	if c.LogUsage(r) > 16<<10 {
		t.Fatalf("uso %d acima do limite", c.LogUsage(r))
	}
}

// Entre duas passadas da limpeza quem segura o tamanho é a própria escrita
// (cada lote corta o que passou); sem política conhecida, vale a de fábrica.
func TestLogSizeHoldsBetweenPrunes(t *testing.T) {
	c := &Client{DataDir: t.TempDir()}
	line := func(i int) LogLine {
		return LogLine{Time: ts(i), Task: taskA, Slot: "1", Image: "app:1", Text: strings.Repeat("p", 100)}
	}
	r := Ref{"web", "prod"}
	lr := c.logRef(r)
	lr.pol = LogPolicy{MaxAgeSeconds: 3600, MaxSizeBytes: 64 << 10}
	for i := 0; i < 4000; i++ {
		must(t, lr.append(line(i)))
		if i%250 == 0 {
			lr.sync()
			if use := c.LogUsage(r); use > 64<<10 {
				t.Fatalf("linha %d: uso %d acima do limite sem nenhuma passada da limpeza", i, use)
			}
		}
	}
	fresh := Ref{"new", "prod"}
	for i := 0; i < 400; i++ {
		must(t, c.logRef(fresh).append(line(i)))
	}
	if got := len(allLogs(t, c, fresh)); got != 400 {
		t.Fatalf("sem política carregada sobraram %d de 400 linhas", got)
	}
}

// C38: a limpeza apaga as linhas mais velhas por tamanho e por idade
// enquanto a escrita continua; depois do corte a sequência segue inteira, a
// leitura avisa o corte (S5) e as marcas sobrevivem.
func TestLogPruneBySizeAndAge(t *testing.T) {
	c := &Client{DataDir: t.TempDir()}
	r := Ref{"web", "prod"}
	lr := c.logRef(r)
	pol := LogPolicy{MaxAgeSeconds: 3600, MaxSizeBytes: 64 << 10}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		// A limpeza roda sem parar, junto com a escrita.
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_, err := lr.prune(pol, time.Now())
				must(t, err)
			}
		}
	}()
	const n = 4000 // ~480 KiB: várias vezes o limite
	for i := 0; i < n; i++ {
		must(t, lr.append(LogLine{Time: ts(i), Task: taskA, Slot: "1", Image: "app:1", Text: fmt.Sprintf("%06d %s", i, strings.Repeat("p", 100))}))
	}
	lr.sync()
	close(stop)
	wg.Wait()
	if use := c.LogUsage(r); use > pol.MaxSizeBytes {
		t.Fatalf("uso %d acima do limite %d", use, pol.MaxSizeBytes)
	}
	all := allLogs(t, c, r)
	first, _ := strconv.Atoi(all[0].Text[:6])
	if first == 0 || len(all) < 100 {
		t.Fatalf("nada foi limpo (ou limpou demais): começa em %d, %d linhas", first, len(all))
	}
	for i, l := range all {
		if got, _ := strconv.Atoi(l.Text[:6]); got != first+i {
			t.Fatalf("sequência quebrada depois do corte: linha %d é %d, queria %d", i, got, first+i)
		}
	}
	if last, _ := strconv.Atoi(all[len(all)-1].Text[:6]); last != n-1 {
		t.Fatalf("a última linha gravada sumiu: %d", last)
	}
	// S5: quem lê até o começo fica sabendo que a retenção cortou antes; a
	// página do fim (que ainda tem anteriores) não avisa nada.
	if p, _ := c.ReadLogs(r, all[2].Cursor, 50); len(p.Lines) != 2 || p.Before != "" || p.Truncated != ts(first-1) {
		t.Fatalf("começo do log: %d linhas, before %q, truncated %q (quer %q)", len(p.Lines), p.Before, p.Truncated, ts(first-1))
	}
	if p, _ := c.ReadLogs(r, "", 10); p.Truncated != "" || p.Before == "" {
		t.Fatalf("fim do log: %+v", p.Truncated)
	}

	// Idade: passado o prazo, tudo sai; as marcas ficam.
	_, err := lr.prune(pol, time.Now().Add(2*time.Hour))
	must(t, err)
	if got := texts(allLogs(t, c, r)); len(got) != 0 {
		t.Fatalf("linhas vencidas ficaram: %d", len(got))
	}
	if p, _ := c.ReadLogs(r, "", 10); p.Truncated != ts(n-1) {
		t.Fatalf("log vazio pela idade: truncated %q", p.Truncated)
	}
	// As marcas sobrevivem à limpeza: o Docker reenviar tudo não regrava nada.
	c2 := &Client{DataDir: c.DataDir}
	res, since, err := c2.logRef(r).resume(nil)
	must(t, err)
	if since == "" || !res.seen(taskA, ts(n-1), fmt.Sprintf("%06d %s", n-1, strings.Repeat("p", 100))) || !res.seen(taskA, ts(5), "velha") {
		t.Fatalf("marcas perdidas com a limpeza (since %q)", since)
	}
	// E a escrita segue normalmente depois.
	must(t, lr.append(LogLine{Time: ts(n), Task: taskA, Slot: "1", Text: "depois"}))
	if got := texts(allLogs(t, c, r)); len(got) != 1 || got[0] != "depois" {
		t.Fatalf("depois da limpeza: %v", got)
	}
}

// C38/C39: política global e por ambiente, relida do disco a cada limpeza
// (quem muda pode ser outro processo: a CLI local).
func TestLogPolicy(t *testing.T) {
	c := &Client{DataDir: t.TempDir()}
	web, api := Ref{"web", "prod"}, Ref{"api", "prod"}
	if p, _ := c.LogPolicy(Ref{}); p.MaxAge != "14d" || p.MaxSize != "200MB" || p.Override {
		t.Fatalf("padrão: %+v", p)
	}
	if _, err := c.SetLogPolicy(web, LogPolicy{MaxSizeBytes: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	if p, _ := c.LogPolicy(web); p.MaxAge != "14d" || p.MaxSize != "1MB" || !p.Override {
		t.Fatalf("web: %+v", p)
	}
	// Outro processo (outro Client) muda o global: vale para quem herda.
	other := &Client{DataDir: c.DataDir}
	if p, err := other.SetLogPolicy(Ref{}, LogPolicy{MaxAgeSeconds: 120, MaxSizeBytes: 8 << 20}); err != nil || p.MaxAge != "2m" || !p.Override {
		t.Fatalf("global: %+v %v", p, err)
	}
	if p, _ := c.LogPolicy(web); p.MaxAge != "2m" || p.MaxSize != "1MB" {
		t.Fatalf("web herdando a idade: %+v", p)
	}
	if p, _ := c.LogPolicy(api); p.MaxAge != "2m" || p.MaxSize != "8MB" || p.Override {
		t.Fatalf("api: %+v", p)
	}
	// A limpeza do painel pega a política que a CLI gravou.
	for _, r := range []Ref{web, api} {
		lr := c.logRef(r)
		for i := 0; i < 20000; i++ {
			must(t, lr.append(LogLine{Time: ts(i), Task: taskA, Slot: "1", Text: strings.Repeat("q", 150)}))
		}
		lr.sync()
	}
	c.PruneLogs()
	if w, a := c.LogUsage(web), c.LogUsage(api); w > 1<<20 || a < 3<<20 {
		t.Fatalf("uso depois da limpeza: web %d (limite 1MB), api %d (limite 8MB)", w, a)
	}
	if st, err := os.Stat(filepath.Join(c.DataDir, "dokk.db")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("dokk.db: %v %v", st, err)
	}
	if p, _ := c.ResetLogPolicy(web); p.MaxSize != "8MB" || p.Override {
		t.Fatalf("reset web: %+v", p)
	}
	if p, _ := c.ResetLogPolicy(Ref{}); p.MaxAge != "14d" || p.MaxSize != "200MB" || p.Override {
		t.Fatalf("reset global: %+v", p)
	}
	for _, p := range []LogPolicy{{}, {MaxAgeSeconds: 5}, {MaxSizeBytes: 1000}} {
		if _, err := c.SetLogPolicy(web, p); !errors.As(err, new(*InvalidLogPolicyError)) {
			t.Errorf("%+v: %v", p, err)
		}
	}
	// Política corrompida: erro, e nada é limpo nem sobrescrito.
	db, err := c.data()
	must(t, err)
	must(t, db.Tx(func(tx *sql.Tx) error { return store.PutDoc(tx, "log-policy", []byte("{")) }))
	if _, err := c.SetLogPolicy(web, LogPolicy{MaxSizeBytes: 1 << 20}); err == nil {
		t.Fatal("gravou por cima de uma política ilegível")
	}
}

func TestParseLogPolicyValues(t *testing.T) {
	for in, want := range map[string]int64{"14d": 14 * 86400, "36h": 36 * 3600, "1m": 60, "90s": 90, "1h30m": 5400} {
		if got, err := ParseLogAge(in); err != nil || got != want {
			t.Errorf("age %q = %d, %v", in, got, err)
		}
	}
	for in, want := range map[string]int64{"200MB": 200 << 20, "1gb": 1 << 30, "2048KB": 2 << 20, "1 GiB": 1 << 30, "1048576": 1 << 20, "5M": 5 << 20} {
		if got, err := ParseLogSize(in); err != nil || got != want {
			t.Errorf("size %q = %d, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "0", "59s", "-1d", "1.5d", "abc"} {
		if _, err := ParseLogAge(bad); err == nil {
			t.Errorf("age aceitou %q", bad)
		}
	}
	for _, bad := range []string{"", "1KB", "100", "-5MB", "1.5GB", "999999999999TB", "MB"} {
		if _, err := ParseLogSize(bad); err == nil {
			t.Errorf("size aceitou %q", bad)
		}
	}
	if FormatLogAge(90) != "90s" || FormatLogAge(7200) != "2h" || FormatLogSize(1536<<10) != "1536KB" || FormatLogSize(1000) != "1000B" {
		t.Error("formatação")
	}
}

// C40: renomear leva os logs (e a política própria); remover apaga.
func TestLogRenameAndDrop(t *testing.T) {
	c := &Client{DataDir: t.TempDir()}
	old, next := Ref{"web", "prod"}, Ref{"site", "prod"}
	lr := c.logRef(old)
	for i := 0; i < 5; i++ {
		must(t, lr.append(LogLine{Time: ts(i), Task: taskA, Slot: "1", Image: "app:1", Text: fmt.Sprintf("velho %d", i)}))
	}
	_, err := c.SetLogPolicy(old, LogPolicy{MaxSizeBytes: 5 << 20})
	must(t, err)
	// O serviço novo já escreveu antes de o antigo sair.
	must(t, c.logRef(next).append(LogLine{Time: ts(5), Task: taskB, Slot: "1", Image: "app:1", Text: "novo 0"}))
	c.renameLogs(old, next)
	// O coletor do serviço antigo ainda segura o estado: não grava mais nada.
	must(t, lr.append(LogLine{Time: ts(6), Task: taskA, Slot: "1", Text: "fantasma"}))
	must(t, c.logRef(next).append(LogLine{Time: ts(7), Task: taskB, Slot: "1", Image: "app:1", Text: "novo 1"}))
	if got := strings.Join(texts(allLogs(t, c, next)), ","); got != "velho 0,velho 1,velho 2,velho 3,velho 4,novo 0,novo 1" {
		t.Fatalf("depois do rename: %s", got)
	}
	if envs(t, c) != "site/prod" {
		t.Fatalf("o nome antigo ficou: %s", envs(t, c))
	}
	if p, _ := c.LogPolicy(next); p.MaxSize != "5MB" || !p.Override {
		t.Fatalf("a política não acompanhou: %+v", p)
	}
	if p, _ := c.LogPolicy(old); p.Override {
		t.Fatalf("a política antiga ficou: %+v", p)
	}

	// Remover o ambiente apaga o log, a política e trava o coletor antigo.
	qa := Ref{"site", "qa"}
	must(t, c.logRef(qa).append(LogLine{Time: ts(0), Task: taskA, Slot: "1", Text: "qa"}))
	held := c.logRef(next)
	c.dropLogs(next)
	must(t, held.append(LogLine{Time: ts(8), Task: taskB, Slot: "1", Text: "fantasma"}))
	held.sync()
	if envs(t, c) != "site/qa" {
		t.Fatalf("o log do ambiente removido ficou: %s", envs(t, c))
	}
	if p, _ := c.LogPolicy(next); p.Override {
		t.Fatalf("a política do ambiente removido ficou: %+v", p)
	}
	if got := texts(allLogs(t, c, qa)); len(got) != 1 {
		t.Fatalf("o outro ambiente perdeu o log: %v", got)
	}
	// Um ambiente recriado com o mesmo nome começa do zero e grava normalmente.
	must(t, c.logRef(next).append(LogLine{Time: ts(9), Task: taskB, Slot: "1", Text: "recriado"}))
	if got := texts(allLogs(t, c, next)); len(got) != 1 || got[0] != "recriado" {
		t.Fatalf("ambiente recriado: %v", got)
	}
	c.dropLogs(qa)
	c.dropLogs(next)
	if envs(t, c) != "" {
		t.Fatalf("a app removida ficou: %s", envs(t, c))
	}
	var n int
	db, _ := c.logsDB()
	db.R.QueryRow(`SELECT (SELECT count(*) FROM lines) + (SELECT count(*) FROM marks)`).Scan(&n)
	if n != 0 {
		t.Fatalf("sobraram %d linhas/marcas", n)
	}
}

// envs lista os ambientes com log no banco.
func envs(t *testing.T, c *Client) string {
	t.Helper()
	db, err := c.logsDB()
	must(t, err)
	var out string
	must(t, db.R.QueryRow(`SELECT coalesce(group_concat(app || '/' || env, ','), '') FROM (SELECT app, env FROM envs ORDER BY app, env)`).Scan(&out))
	return out
}

// R2: o coletor sobe para cada serviço (pelos labels), retoma quando o
// follow cai e para quando o serviço some.
func TestCollectLogsLifecycle(t *testing.T) {
	d := &fakeDocker{tasks: map[string]string{taskA: "app:1"}}
	for i := 0; i < 5; i++ {
		d.emit(taskA, ts(i), fmt.Sprintf("n=%d", i))
	}
	web := mkService(Ref{"web", "prod"}, nil)
	web.ID = "svc1"
	c := &Client{DataDir: t.TempDir(), Runner: d}
	c.logFollow = d.follow
	c.snap = &snapshot{services: []service{web}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { c.CollectLogs(ctx, 5*time.Millisecond); close(done) }()
	r := Ref{"web", "prod"}
	wait := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(60 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("esperando %s", what)
			}
		}
	}
	count := func() int { p, _ := c.ReadLogs(r, "", 100); return len(p.Lines) }
	wait("as 5 primeiras linhas", func() bool { return count() == 5 })
	// O follow do fake acaba quando as linhas acabam: o coletor volta sozinho
	// (com espera) e pega as novas, sem repetir as antigas.
	d.emit(taskA, ts(5), "n=5")
	wait("a linha nova depois da queda do follow", func() bool { return count() == 6 })
	// O FollowLogs entrega a página persistida e depois o que chega.
	fctx, fcancel := context.WithCancel(ctx)
	var first LogView
	live := make(chan LogLine, 10)
	go c.FollowLogs(fctx, r, 3, func(p LogView) { first = p }, func(l LogLine) { live <- l })
	d.emit(taskA, ts(6), "n=6")
	select {
	case l := <-live:
		if l.Text != "n=6" || l.Image != "app:1" || l.Cursor == "" || strings.Join(texts(first.Lines), ",") != "n=3,n=4,n=5" {
			t.Fatalf("follow: página %v, ao vivo %+v", texts(first.Lines), l)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("o follow não entregou a linha nova")
	}
	fcancel()
	// Serviço removido: o log some e o coletor para de gravar.
	c.mu.Lock()
	c.snap = &snapshot{}
	c.mu.Unlock()
	c.dropLogs(r)
	d.emit(taskA, ts(7), "n=7")
	time.Sleep(50 * time.Millisecond)
	c.logW.sync()
	if envs(t, c) != "" {
		t.Fatalf("o coletor regravou o log de um ambiente removido: %s", envs(t, c))
	}
	cancel()
	<-done
}

// C40, pelo caminho real: Client.Rename leva os logs de cada ambiente e
// Client.Destroy apaga os da app.
func TestRenameAndDestroyCarryLogs(t *testing.T) {
	r := Ref{"web", "prod"}
	s := &script{rules: map[string]string{
		"docker service ls":      "web-prod 0/0\n",
		"docker service inspect": svcJSON(t, r, nil, ""),
		"docker inspect":         "ERR:no such container",
	}}
	c := NewClient(s, t.TempDir())
	ctx := context.Background()
	must(t, c.logRef(r).append(LogLine{Time: ts(0), Task: taskA, Slot: "1", Image: "app:1", Text: "antes do rename"}))
	c.logRef(r).sync()
	must(t, c.Rename(ctx, "web", "site"))
	if !s.called("docker service rm web-prod") {
		t.Fatalf("rename não removeu o serviço antigo: %v", s.calls)
	}
	if got := texts(allLogs(t, c, Ref{"site", "prod"})); len(got) != 1 || got[0] != "antes do rename" {
		t.Fatalf("logs depois do rename: %v", got)
	}
	if got := texts(allLogs(t, c, r)); len(got) != 0 {
		t.Fatalf("o nome antigo ficou com log: %v", got)
	}
	s.mu.Lock()
	s.rules["docker service ls"] = "site-prod 0/0\n"
	s.rules["docker service inspect"] = svcJSON(t, Ref{"site", "prod"}, nil, "")
	s.mu.Unlock()
	must(t, c.Destroy(ctx, "site"))
	if envs(t, c) != "" {
		t.Fatalf("os logs da app removida ficaram: %s", envs(t, c))
	}
}
