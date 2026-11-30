// Package store abre os bancos SQLite do dokk (<data>/dokk.db e
// <data>/logs.db): permissões, WAL, uma única conexão de escrita por
// processo, busy_timeout e o schema versionado por PRAGMA user_version.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"

	_ "modernc.org/sqlite"
)

// DB é um arquivo SQLite aberto: W tem uma só conexão (os escritores do
// processo fazem fila nela; entre processos, o busy_timeout espera) e toda
// transação de W começa com BEGIN IMMEDIATE, então ler-mudar-gravar dentro
// dela nunca perde uma escrita concorrente. R é o pool de leitura (WAL:
// leitores não esperam o escritor).
type DB struct {
	Path  string
	W, R  *sql.DB
	st    os.FileInfo
	scrub bool
}

// Options de um arquivo.
type Options struct {
	// Synchronous: FULL no dokk.db (poucas escritas, nenhuma pode sumir);
	// NORMAL no logs.db (em WAL, sobrevive a um kill -9; só uma queda de
	// energia pode levar as últimas transações).
	Synchronous string
	// AutoVacuum INCREMENTAL: o espaço que um DELETE libera volta ao disco
	// com PRAGMA incremental_vacuum. Só vale num arquivo novo.
	AutoVacuum bool
	// Schema: as migrações, em ordem; a i-ésima leva user_version de i a i+1.
	Schema []string
	// Scrub: o que é apagado ou sobrescrito não fica no disco (segredos do
	// dokk.db: o TOTP de um 2FA resetado, a chave de uma GitHub App trocada).
	// secure_delete zera o espaço liberado, e cada transação termina com um
	// checkpoint que esvazia o WAL, onde as versões velhas das páginas
	// ficariam até o próximo checkpoint.
	Scrub bool
}

var (
	mu    sync.Mutex
	cache = map[string]*DB{}
)

// Open devolve o banco de path, do cache do processo enquanto o arquivo for
// o mesmo (um teste pode apagar o diretório e recriar no mesmo caminho). Ao
// abrir de fato, aplica o schema e roda init (a importação do formato
// antigo); se init falhar, um arquivo criado agora é apagado.
func Open(path string, o Options, init func(*DB) error) (*DB, error) {
	mu.Lock()
	defer mu.Unlock()
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if db := cache[path]; db != nil {
		if st, err := os.Stat(path); err == nil && os.SameFile(st, db.st) {
			return db, nil
		}
		db.Close()
		delete(cache, path)
	}
	db, created, err := open(path, o)
	if err != nil {
		return nil, err
	}
	if init != nil {
		if err := init(db); err != nil {
			db.Close()
			if created {
				Remove(path)
			}
			return nil, err
		}
	}
	cache[path] = db
	return db, nil
}

func open(path string, o Options) (db *DB, created bool, err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, false, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, false, err
	}
	// O arquivo nasce 0600 antes de o SQLite abri-lo; o -wal e o -shm herdam
	// o modo dele. Um arquivo que já existia volta a 0600.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	switch {
	case err == nil:
		created = true
		f.Close()
	case errors.Is(err, os.ErrExist):
		for _, p := range []string{path, path + "-wal", path + "-shm"} {
			if err := os.Chmod(p, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, false, err
			}
		}
	default:
		return nil, false, err
	}
	db, err = connect(path, o)
	if err == nil {
		err = db.migrate(o.Schema)
	}
	if err != nil {
		if db != nil {
			db.Close()
		}
		if created {
			Remove(path)
		}
		return nil, false, err
	}
	return db, created, nil
}

func connect(path string, o Options) (*DB, error) {
	q := url.Values{}
	q.Set("_busy_timeout", "10000")
	if o.AutoVacuum {
		q.Set("_auto_vacuum", "INCREMENTAL")
	}
	q.Set("_journal_mode", "WAL")
	q.Set("_synchronous", o.Synchronous)
	// O WAL volta a no máximo 64 MiB a cada checkpoint (sem isso, o arquivo
	// fica do tamanho do maior lote que já passou por ele).
	q.Add("_pragma", "journal_size_limit(67108864)")
	if o.Scrub {
		q.Add("_pragma", "secure_delete(ON)")
	}
	w := q
	w.Set("_txlock", "immediate")
	wdb, err := sql.Open("sqlite", "file:"+path+"?"+w.Encode())
	if err != nil {
		return nil, err
	}
	wdb.SetMaxOpenConns(1)
	wdb.SetMaxIdleConns(1)
	wdb.SetConnMaxLifetime(0)
	r := url.Values{}
	r.Set("_busy_timeout", "10000")
	r.Set("_query_only", "1")
	rdb, err := sql.Open("sqlite", "file:"+path+"?"+r.Encode())
	if err != nil {
		wdb.Close()
		return nil, err
	}
	rdb.SetMaxIdleConns(4)
	st, err := os.Stat(path)
	db := &DB{Path: path, W: wdb, R: rdb, st: st, scrub: o.Scrub}
	if err == nil {
		// Abre a conexão de escrita já: é ela que liga o WAL no arquivo.
		err = wdb.PingContext(context.Background())
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// migrate aplica as migrações que faltam numa transação só.
func (db *DB) migrate(schema []string) error {
	// Em dia, nem pede a trava de escrita: com outro processo gravando sem
	// parar, a espera por ela pode passar do busy_timeout.
	var v int
	if err := db.W.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	if v == len(schema) {
		return nil
	}
	return db.Tx(func(tx *sql.Tx) error {
		var v int
		if err := tx.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
			return err
		}
		if v > len(schema) {
			return fmt.Errorf("%s tem o schema v%d, mais novo que o deste dokk (v%d): use o dokk que o gravou", filepath.Base(db.Path), v, len(schema))
		}
		for i := v; i < len(schema); i++ {
			if _, err := tx.Exec(schema[i]); err != nil {
				return fmt.Errorf("%s: migração %d: %w", filepath.Base(db.Path), i+1, err)
			}
		}
		if v == len(schema) {
			return nil
		}
		_, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", len(schema)))
		return err
	})
}

// Tx roda fn numa transação de escrita (BEGIN IMMEDIATE); erro de fn desfaz.
func (db *DB) Tx(fn func(*sql.Tx) error) error {
	unlock, err := lockWrite(db.Path + ".wlock")
	if err != nil {
		return err
	}
	defer unlock()
	tx, err := db.W.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if db.scrub {
		// Melhor esforço: com um leitor no meio, o WAL esvazia no próximo.
		// Sem esperar leitores: o TRUNCATE trava os outros escritores enquanto
		// espera, e com vários processos isso passava do busy_timeout deles.
		ctx := context.Background()
		c, err := db.W.Conn(ctx)
		if err != nil {
			return nil
		}
		defer c.Close()
		c.ExecContext(ctx, `PRAGMA busy_timeout = 0`)
		c.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
		c.ExecContext(ctx, `PRAGMA busy_timeout = 10000`)
	}
	return nil
}

func (db *DB) Close() {
	db.W.Close()
	db.R.Close()
}

// Remove apaga o arquivo e o -wal/-shm dele.
func Remove(path string) {
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		os.Remove(p)
	}
}

// Forget fecha e tira do cache os bancos do diretório (testes que apagam o
// diretório no fim).
func Forget(dir string) {
	mu.Lock()
	defer mu.Unlock()
	dir, _ = filepath.Abs(dir)
	for p, db := range cache {
		if filepath.Dir(p) == dir {
			db.Close()
			delete(cache, p)
		}
	}
}
