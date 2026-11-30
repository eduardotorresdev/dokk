package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// <data>/dokk.db: todo o estado do painel que antes ficava em arquivos JSON
// no diretório de dados. Os documentos de configuração (usuários, convites e
// fatores; preferências; proxies; settings; histórico de deploys; GitHub;
// GitLab; onboarding; política de logs) ficam em docs, um JSON por nome,
// lidos e gravados inteiros numa transação; tokens e o limite de tentativas
// têm tabela própria. O estado das apps continua só nos labels do Swarm.
const DataFile = "dokk.db"

var dataSchema = []string{
	// v1
	`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
	CREATE TABLE docs (name TEXT PRIMARY KEY, value BLOB NOT NULL, version INTEGER NOT NULL);
	CREATE TABLE tokens (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		hash TEXT NOT NULL UNIQUE,
		owner TEXT NOT NULL DEFAULT '',
		key TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		last_used_at TEXT
	);
	CREATE INDEX tokens_owner ON tokens (owner);
	CREATE TABLE limiter (key TEXT NOT NULL, at INTEGER NOT NULL);
	CREATE INDEX limiter_key ON limiter (key, at);`,
	// v2: tokens com escopo e validade; os de antes (scope '') valem mais 7
	// dias. Sessões do OAuth (uma por login) com o par access/refresh, e os
	// contadores do limite de requisições por token.
	`ALTER TABLE tokens ADD COLUMN scope TEXT NOT NULL DEFAULT '';
	ALTER TABLE tokens ADD COLUMN expires_at TEXT NOT NULL DEFAULT '';
	UPDATE tokens SET expires_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now', '+7 days');
	CREATE TABLE sessions (
		id TEXT PRIMARY KEY,
		owner TEXT NOT NULL,
		key TEXT NOT NULL,
		client TEXT NOT NULL,
		scope TEXT NOT NULL,
		created_at TEXT NOT NULL,
		expires_at TEXT NOT NULL,
		last_used_at TEXT NOT NULL
	);
	CREATE INDEX sessions_owner ON sessions (owner);
	CREATE TABLE session_tokens (
		hash TEXT PRIMARY KEY,
		session TEXT NOT NULL,
		kind TEXT NOT NULL,
		expires_at TEXT NOT NULL,
		used_at TEXT NOT NULL DEFAULT '',
		child TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX session_tokens_session ON session_tokens (session);
	CREATE TABLE rate (key TEXT NOT NULL, minute INTEGER NOT NULL, n INTEGER NOT NULL, PRIMARY KEY (key, minute));`,
}

// LegacyTokenGrace é quanto um token de antes dos escopos ainda vale depois
// da atualização (a migração v2 grava a data).
const LegacyTokenGrace = 7 * 24 * time.Hour

// jsonFiles: o que a migração importa (caminho relativo a <data> → doc).
// tokens.json vai para a tabela tokens.
var jsonFiles = []struct{ file, doc string }{
	{"users.json", "users"},
	{"auth.json", "auth"}, // o formato de antes dos múltiplos usuários; o painel converte
	{"tokens.json", ""},
	{"prefs.json", "prefs"},
	{"proxy.json", "proxy"},
	{"settings.json", "settings"},
	{"deploys.json", "deploys"},
	{"github.json", "github"},
	{"github-apps.json", "github-apps"},
	{"gitlab.json", "gitlab"},
	{"onboarding.json", "onboarding"},
	{filepath.Join("logs", "policy.json"), "log-policy"},
}

// JSONFiles lista os arquivos que a migração importa (para a documentação e
// os testes).
func JSONFiles() []string {
	out := make([]string, len(jsonFiles))
	for i, f := range jsonFiles {
		out[i] = f.file
	}
	return out
}

// Data abre o <dir>/dokk.db. Na primeira vez importa os JSON do diretório
// numa transação só; com ela gravada, cada arquivo vira <nome>.migrated.
// Falha na importação: nada é renomeado, o dokk.db criado agora é apagado e
// o erro sobe (o painel não sobe).
func Data(dir string) (*DB, error) {
	return Open(filepath.Join(dir, DataFile), Options{Synchronous: "FULL", Scrub: true, Schema: dataSchema},
		func(db *DB) error { return db.importJSON(dir) })
}

type legacyToken struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Hash       string     `json:"hash"`
	Owner      string     `json:"owner"`
	Key        string     `json:"key"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
}

const timeFmt = time.RFC3339Nano

func (db *DB) importJSON(dir string) error {
	var state string
	if db.W.QueryRow(`SELECT value FROM meta WHERE key = 'json'`).Scan(&state); state == "done" {
		return stray(dir) // o caso comum: só leitura, sem a trava de escrita
	}
	var pending []string
	done := false
	err := db.Tx(func(tx *sql.Tx) error {
		var state string
		err := tx.QueryRow(`SELECT value FROM meta WHERE key = 'json'`).Scan(&state)
		if err == nil {
			if state == "done" {
				done = true
				return stray(dir)
			}
			return json.Unmarshal([]byte(state), &pending) // renomeações por terminar
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		for _, f := range jsonFiles {
			b, err := os.ReadFile(filepath.Join(dir, f.file))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return fmt.Errorf("migração para %s: %w", DataFile, err)
			}
			if !json.Valid(b) {
				return fmt.Errorf("migração para %s: %s não é um JSON válido; corrija ou mova o arquivo e suba de novo", DataFile, filepath.Join(dir, f.file))
			}
			if f.doc != "" {
				err = PutDoc(tx, f.doc, b)
			} else {
				err = importTokens(tx, b)
			}
			if err != nil {
				return fmt.Errorf("migração para %s: %s: %w", DataFile, f.file, err)
			}
			pending = append(pending, f.file)
		}
		b, _ := json.Marshal(pending)
		_, err = tx.Exec(`INSERT INTO meta (key, value) VALUES ('json', ?)`, string(b))
		return err
	})
	if err != nil || done {
		return err
	}
	for _, f := range pending {
		p := filepath.Join(dir, f)
		if err := os.Rename(p, p+".migrated"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s importado, mas não deu para renomeá-lo: %w", p, err)
		}
	}
	os.Remove(filepath.Join(dir, "users.json.lock"))
	os.Remove(filepath.Join(dir, "logs", "lock"))
	_, err = db.W.Exec(`UPDATE meta SET value = 'done' WHERE key = 'json'`)
	return err
}

// stray recusa um diretório já migrado onde um JSON de estado reapareceu
// (um dokk antigo rodou nele depois): qual dos dois vale é decisão de quem
// opera, não do dokk.
func stray(dir string) error {
	var found []string
	for _, f := range jsonFiles {
		if _, err := os.Stat(filepath.Join(dir, f.file)); err == nil {
			found = append(found, f.file)
		}
	}
	if found == nil {
		return nil
	}
	return fmt.Errorf("%s já tem o estado migrado, mas %s reapareceu em %s (um dokk anterior à migração rodou aqui?). "+
		"Para ficar com o %s, apague ou renomeie esses arquivos; para voltar a eles, veja \"Downgrade to a version with JSON files\" no README",
		DataFile, strings.Join(found, ", "), dir, DataFile)
}

func importTokens(tx *sql.Tx, b []byte) error {
	var list []legacyToken
	if err := json.Unmarshal(b, &list); err != nil {
		return err
	}
	exp := time.Now().Add(LegacyTokenGrace)
	for _, t := range list {
		tok := Token{ID: t.ID, Name: t.Name, Hash: t.Hash, Owner: t.Owner, Key: t.Key, CreatedAt: t.CreatedAt, LastUsedAt: t.LastUsedAt, ExpiresAt: exp}
		if err := PutToken(tx, tok); err != nil {
			return err
		}
	}
	return nil
}

// ---- documentos ----

// Doc devolve o documento (nil se não existe) e a versão dele (0 se não
// existe; cada gravação soma 1).
func (db *DB) Doc(name string) ([]byte, int64, error) {
	return doc(db.R, name)
}

type queryer interface {
	QueryRow(string, ...any) *sql.Row
}

func doc(q queryer, name string) ([]byte, int64, error) {
	var b []byte
	var v int64
	err := q.QueryRow(`SELECT value, version FROM docs WHERE name = ?`, name).Scan(&b, &v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	return b, v, err
}

// TxDoc é o Doc dentro de uma transação de escrita.
func TxDoc(tx *sql.Tx, name string) ([]byte, int64, error) { return doc(tx, name) }

// DocVersion é só a versão (barato: dá para chamar a cada requisição).
func (db *DB) DocVersion(name string) (int64, error) {
	var v int64
	err := db.R.QueryRow(`SELECT version FROM docs WHERE name = ?`, name).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return v, err
}

// PutDoc grava o documento inteiro e devolve a versão nova.
func PutDoc(tx *sql.Tx, name string, b []byte) error {
	_, err := tx.Exec(`INSERT INTO docs (name, value, version) VALUES (?, ?, 1)
		ON CONFLICT (name) DO UPDATE SET value = excluded.value, version = version + 1`, name, b)
	return err
}

// DeleteDoc apaga o documento.
func DeleteDoc(tx *sql.Tx, name string) error {
	_, err := tx.Exec(`DELETE FROM docs WHERE name = ?`, name)
	return err
}

// Get lê o documento em v; false se não existe.
func (db *DB) Get(name string, v any) (bool, error) {
	b, _, err := db.Doc(name)
	if err != nil || b == nil {
		return false, err
	}
	return true, json.Unmarshal(b, v)
}

// Put grava v como o documento.
func (db *DB) Put(name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return db.Tx(func(tx *sql.Tx) error { return PutDoc(tx, name, b) })
}

// Edit lê o documento em v (zero se não existe), roda fn e grava, tudo numa
// transação: nenhum outro escritor (deste ou de outro processo) entra no
// meio. Erro de fn não grava nada. Documento ilegível é erro, e nada é
// gravado por cima.
func (db *DB) Edit(name string, v any, fn func() error) error {
	return db.Tx(func(tx *sql.Tx) error {
		b, _, err := TxDoc(tx, name)
		if err != nil {
			return err
		}
		if b != nil {
			if err := json.Unmarshal(b, v); err != nil {
				return err
			}
		}
		if err := fn(); err != nil {
			return err
		}
		out, err := json.Marshal(v)
		if err != nil {
			return err
		}
		return PutDoc(tx, name, out)
	})
}

// ---- tokens ----

// Token é uma linha da tabela tokens (o hash é o sha256 do token).
type Token struct {
	ID         string
	Name       string
	Hash       string
	Owner      string
	Key        string
	CreatedAt  time.Time
	LastUsedAt *time.Time
	// Scope é o escopo em JSON; "" = token de antes dos escopos (vale com as
	// permissões do dono até ExpiresAt).
	Scope     string
	ExpiresAt time.Time
}

func PutToken(tx *sql.Tx, t Token) error {
	var last any
	if t.LastUsedAt != nil {
		last = t.LastUsedAt.UTC().Format(timeFmt)
	}
	_, err := tx.Exec(`INSERT INTO tokens (id, name, hash, owner, key, created_at, last_used_at, scope, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Name, t.Hash, t.Owner, t.Key, t.CreatedAt.UTC().Format(timeFmt), last, t.Scope, t.ExpiresAt.UTC().Format(timeFmt))
	return err
}

const tokenCols = `id, name, hash, owner, key, created_at, last_used_at, scope, expires_at`

func scanToken(sc interface{ Scan(...any) error }) (Token, error) {
	var t Token
	var created, exp string
	var last sql.NullString
	if err := sc.Scan(&t.ID, &t.Name, &t.Hash, &t.Owner, &t.Key, &created, &last, &t.Scope, &exp); err != nil {
		return t, err
	}
	t.CreatedAt, _ = time.Parse(timeFmt, created)
	t.ExpiresAt, _ = time.Parse(timeFmt, exp)
	if last.Valid {
		l, _ := time.Parse(timeFmt, last.String)
		t.LastUsedAt = &l
	}
	return t, nil
}

// Tokens lista os tokens (todos, ou só os do dono), na ordem de criação.
func (db *DB) Tokens(owner *string) ([]Token, error) {
	q, args := `SELECT `+tokenCols+` FROM tokens ORDER BY created_at, id`, []any{}
	if owner != nil {
		q, args = `SELECT `+tokenCols+` FROM tokens WHERE owner = ? ORDER BY created_at, id`, []any{*owner}
	}
	rows, err := db.R.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Token
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// TokenByHash acha o token pelo hash; ok=false se não existe.
func (db *DB) TokenByHash(hash string) (Token, bool, error) {
	t, err := scanToken(db.R.QueryRow(`SELECT `+tokenCols+` FROM tokens WHERE hash = ?`, hash))
	if errors.Is(err, sql.ErrNoRows) {
		return t, false, nil
	}
	return t, err == nil, err
}

// TimeFmt é o formato das datas gravadas no dokk.db.
const TimeFmt = timeFmt

// TouchToken grava o último uso.
func (db *DB) TouchToken(id string, at time.Time) error {
	_, err := db.W.Exec(`UPDATE tokens SET last_used_at = ? WHERE id = ?`, at.UTC().Format(timeFmt), id)
	return err
}

// ---- limite de tentativas ----

// Fail conta uma tentativa errada de key e devolve quantas há desde since
// (as mais velhas que since são apagadas de passagem).
func (db *DB) Fail(key string, now, since time.Time) (int, error) {
	n := 0
	err := db.Tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM limiter WHERE at < ?`, since.UnixNano()); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO limiter (key, at) VALUES (?, ?)`, key, now.UnixNano()); err != nil {
			return err
		}
		return tx.QueryRow(`SELECT count(*) FROM limiter WHERE key = ? AND at >= ?`, key, since.UnixNano()).Scan(&n)
	})
	return n, err
}

// Fails conta as tentativas erradas de key desde since.
func (db *DB) Fails(key string, since time.Time) (int, error) {
	var n int
	err := db.R.QueryRow(`SELECT count(*) FROM limiter WHERE key = ? AND at >= ?`, key, since.UnixNano()).Scan(&n)
	return n, err
}

// ResetFails zera as tentativas de key.
func (db *DB) ResetFails(key string) error {
	_, err := db.W.Exec(`DELETE FROM limiter WHERE key = ?`, key)
	return err
}
