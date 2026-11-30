package swarm

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"dokk/store"
)

// Importação dos logs do formato em arquivos (até a v0.7: segmentos em
// <data>/logs/<app>/<env>/<nanos>.log, cada um com o cabeçalho
// "#dokk-log 1 <json das marcas>"). Na primeira abertura do logs.db, tudo
// entra numa transação: as linhas na ordem dos segmentos, o espaço de cada
// ambiente e as marcas de retomada (o cabeçalho do último segmento válido
// mais as linhas gravadas depois dele, como o coletor antigo fazia), então a
// coleta continua sem perder nem repetir linha. Gravada a transação, a pasta
// vira <data>/logs.migrated.

const logHeader = "#dokk-log 1 "

func openLogs(dir string) (*store.DB, error) {
	// A política (logs/policy.json) vai para o dokk.db antes.
	if _, err := store.Data(dir); err != nil {
		return nil, err
	}
	return store.Open(filepath.Join(dir, LogsFile), store.Options{Synchronous: "NORMAL", AutoVacuum: true, Schema: logsSchema},
		func(db *store.DB) error { return importSegments(db, dir) })
}

func importSegments(db *store.DB, dir string) error {
	old := filepath.Join(dir, "logs")
	state := ""
	// O caso comum só lê: o painel grava logs sem parar, e esperar a trava de
	// escrita para nada pode passar do busy_timeout.
	if db.W.QueryRow(`SELECT value FROM meta WHERE key = 'segments'`).Scan(&state); state == "done" && !hasSegments(old) {
		return nil
	}
	err := db.Tx(func(tx *sql.Tx) error {
		err := tx.QueryRow(`SELECT value FROM meta WHERE key = 'segments'`).Scan(&state)
		if err == nil {
			if state == "done" && hasSegments(old) {
				return fmt.Errorf("%s já tem os logs migrados, mas %s tem segmentos de novo (um dokk anterior à migração rodou aqui?). "+
					"Mova a pasta para fora do diretório de dados e suba de novo; para voltar ao formato antigo, veja \"Downgrade to a version with JSON files\" no README", LogsFile, old)
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		apps, _ := os.ReadDir(old)
		for _, a := range apps {
			envs, _ := os.ReadDir(filepath.Join(old, a.Name()))
			for _, e := range envs {
				r := Ref{a.Name(), e.Name()}
				if !a.IsDir() || !e.IsDir() || !r.Valid() {
					continue
				}
				if err := importEnv(tx, r, filepath.Join(old, r.App, r.Env)); err != nil {
					return fmt.Errorf("migração dos logs de %s/%s: %w", r.App, r.Env, err)
				}
			}
		}
		state = "pending"
		_, err = tx.Exec(`INSERT INTO meta (key, value) VALUES ('segments', 'pending')`)
		return err
	})
	if err != nil || state != "pending" {
		return err
	}
	if _, err := os.Stat(old); err == nil {
		dst := old + ".migrated"
		for n := 2; ; n++ {
			if _, err := os.Lstat(dst); err != nil {
				break
			}
			dst = old + ".migrated." + strconv.Itoa(n)
		}
		if err := os.Rename(old, dst); err != nil {
			return fmt.Errorf("logs importados, mas não deu para renomear %s: %w", old, err)
		}
	}
	_, err = db.W.Exec(`UPDATE meta SET value = 'done' WHERE key = 'segments'`)
	return err
}

func hasSegments(old string) bool {
	found := false
	filepath.WalkDir(old, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && logSegRe.MatchString(d.Name()) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// importEnv grava os segmentos de um ambiente e as marcas dele.
func importEnv(tx *sql.Tx, r Ref, dir string) error {
	segs := logSegs(dir)
	if len(segs) == 0 {
		return nil
	}
	if _, err := tx.Exec(`INSERT INTO envs (app, env) VALUES (?, ?)`, r.App, r.Env); err != nil {
		return err
	}
	var env int64
	if err := tx.QueryRow(`SELECT id FROM envs WHERE app = ? AND env = ?`, r.App, r.Env).Scan(&env); err != nil {
		return err
	}
	// As marcas: o cabeçalho do último segmento válido e as linhas depois dele.
	marks := map[string]*logMark{}
	from := len(segs) - 1
	for ; from > 0; from-- {
		if m, ok := readLogHeader(filepath.Join(dir, segs[from])); ok {
			marks = m
			break
		}
	}
	if from == 0 {
		if m, ok := readLogHeader(filepath.Join(dir, segs[0])); ok {
			marks = m
		}
	}
	ins, err := tx.Prepare(`INSERT INTO lines (env, time, task, slot, image, text, size, at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer ins.Close()
	var total int64
	for i, name := range segs {
		path := filepath.Join(dir, name)
		st, err := os.Stat(path)
		if err != nil {
			return err
		}
		at := st.ModTime().UnixNano()
		var werr error
		if _, err := scanLog(path, 0, func(l LogLine, _ int64) {
			if werr != nil {
				return
			}
			size := lineSize(l)
			_, werr = ins.Exec(env, l.Time, l.Task, l.Slot, l.Image, l.Text, size, at)
			total += size
			if i >= from {
				m := marks[l.Task]
				if m == nil {
					m = &logMark{}
					marks[l.Task] = m
				}
				m.add(l.Time, l.Text)
			}
		}); err != nil {
			return err
		}
		if werr != nil {
			return werr
		}
	}
	for task, m := range marks {
		m.trim()
		win, _ := json.Marshal(m.Win)
		if _, err := tx.Exec(`INSERT INTO marks (env, task, max, win) VALUES (?, ?, ?, ?)`, env, task, m.Max, string(win)); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`UPDATE envs SET bytes = ? WHERE id = ?`, total, env)
	return err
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
