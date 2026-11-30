package store

import (
	"database/sql"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	p := filepath.Join(dir, name)
	os.MkdirAll(filepath.Dir(p), 0o700)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationImportsEverythingAndRenames(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(func() { Forget(dir) })
	os.Chmod(dir, 0o755)
	write(t, dir, "users.json", `{"users":[{"id":"u1"}]}`)
	write(t, dir, "users.json.lock", ``)
	write(t, dir, "tokens.json", `[{"id":"t1","name":"ci","hash":"abc","owner":"u1","key":"k","createdAt":"2026-01-02T03:04:05Z","lastUsedAt":null}]`)
	write(t, dir, "prefs.json", `{"lang":"pt"}`)
	write(t, dir, "proxy.json", `{"trusted":[]}`)
	write(t, dir, "settings.json", `{"domain":"x.co"}`)
	write(t, dir, "deploys.json", `{"web-prod":[]}`)
	write(t, dir, "github.json", `{"privateKey":"-----BEGIN"}`)
	write(t, dir, "github-apps.json", `{}`)
	write(t, dir, "gitlab.json", `{}`)
	write(t, dir, "onboarding.json", `{}`)
	write(t, dir, "logs/policy.json", `{"default":{}}`)
	db, err := Data(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range jsonFiles {
		if f.file == "auth.json" {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, f.file)); !os.IsNotExist(err) {
			t.Errorf("%s ficou no lugar", f.file)
		}
		if _, err := os.Stat(filepath.Join(dir, f.file+".migrated")); err != nil {
			t.Errorf("%s.migrated: %v", f.file, err)
		}
		if f.doc != "" {
			if b, _, _ := db.Doc(f.doc); b == nil {
				t.Errorf("doc %s não importado", f.doc)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "users.json.lock")); !os.IsNotExist(err) {
		t.Error("users.json.lock ficou")
	}
	toks, err := db.Tokens(nil)
	if err != nil || len(toks) != 1 || toks[0].Hash != "abc" || toks[0].Owner != "u1" || toks[0].LastUsedAt != nil {
		t.Fatalf("tokens: %+v %v", toks, err)
	}
	// S3: arquivo, -wal e -shm 0600; diretório 0700.
	db.Put("x", 1)
	for _, p := range []string{DataFile, DataFile + "-wal", DataFile + "-shm"} {
		st, err := os.Stat(filepath.Join(dir, p))
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", p, st.Mode(), err)
		}
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o700 {
		t.Errorf("diretório %v", st.Mode())
	}
	var mode string
	db.R.QueryRow(`PRAGMA journal_mode`).Scan(&mode)
	if mode != "wal" {
		t.Errorf("journal_mode %q", mode)
	}
	// Idempotente: de novo, sem nada para importar.
	Forget(dir)
	if _, err := Data(dir); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationFailureLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(func() { Forget(dir) })
	write(t, dir, "users.json", `{"users":[]}`)
	write(t, dir, "deploys.json", `{corrompido`)
	_, err := Data(dir)
	if err == nil || !strings.Contains(err.Error(), "deploys.json") {
		t.Fatalf("err = %v", err)
	}
	for _, p := range []string{DataFile, DataFile + "-wal", DataFile + "-shm", "users.json.migrated"} {
		if _, err := os.Stat(filepath.Join(dir, p)); !os.IsNotExist(err) {
			t.Errorf("%s ficou: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "users.json")); err != nil {
		t.Error("users.json foi mexido")
	}
	// Corrigido o arquivo, a migração passa.
	write(t, dir, "deploys.json", `{}`)
	if _, err := Data(dir); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationRefusesStrayJSON(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(func() { Forget(dir) })
	if _, err := Data(dir); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "tokens.json", `[]`)
	Forget(dir)
	if _, err := Data(dir); err == nil || !strings.Contains(err.Error(), "tokens.json") {
		t.Fatalf("err = %v", err)
	}
}

// Queda entre o commit e as renomeações: a subida seguinte só termina de
// renomear (não reimporta, não recusa).
func TestMigrationFinishesRenames(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(func() { Forget(dir) })
	write(t, dir, "prefs.json", `{"lang":"es"}`)
	db, err := Data(dir)
	if err != nil {
		t.Fatal(err)
	}
	os.Rename(filepath.Join(dir, "prefs.json.migrated"), filepath.Join(dir, "prefs.json"))
	db.Tx(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE meta SET value = '["prefs.json"]' WHERE key = 'json'`)
		return err
	})
	Forget(dir)
	db, err = Data(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "prefs.json.migrated")); err != nil {
		t.Fatal(err)
	}
	if _, v, _ := db.Doc("prefs"); v != 1 {
		t.Fatalf("reimportou: versão %d", v)
	}
}

func TestNewerSchemaRefused(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(func() { Forget(dir) })
	db, err := Data(dir)
	if err != nil {
		t.Fatal(err)
	}
	db.W.Exec(`PRAGMA user_version = 99`)
	Forget(dir)
	if _, err := Data(dir); err == nil || !strings.Contains(err.Error(), "v99") {
		t.Fatalf("err = %v", err)
	}
}

func TestEditIsAtomic(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(func() { Forget(dir) })
	db, _ := Data(dir)
	done := make(chan bool)
	for range 8 {
		go func() {
			for range 25 {
				var n int
				db.Edit("n", &n, func() error { n++; return nil })
			}
			done <- true
		}()
	}
	for range 8 {
		<-done
	}
	var n int
	db.Get("n", &n)
	if n != 200 {
		t.Fatalf("n = %d", n)
	}
}

// O painel e a CLI local são processos diferentes no mesmo dokk.db: com o
// BEGIN IMMEDIATE e o busy_timeout, nenhuma gravação se perde. Os escritores
// pausam entre uma gravação e outra, como os do painel: a espera do SQLite
// não é uma fila, e escritores colados um no outro por mais que o
// busy_timeout deixam um terceiro sem vez (a gravação dele falha com erro).
func TestEditAcrossProcesses(t *testing.T) {
	edits := func(db *DB) {
		for range 10 {
			var n int
			if err := db.Edit("n", &n, func() error { n++; return nil }); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Duration(5+rand.IntN(20)) * time.Millisecond)
		}
	}
	if dir := os.Getenv("DOKK_STORE_CHILD"); dir != "" {
		db, err := Data(dir)
		if err != nil {
			t.Fatal(err)
		}
		edits(db)
		return
	}
	dir := t.TempDir()
	t.Cleanup(func() { Forget(dir) })
	db, err := Data(dir)
	if err != nil {
		t.Fatal(err)
	}
	var cmds []*exec.Cmd
	for range 3 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestEditAcrossProcesses$")
		cmd.Env = append(os.Environ(), "DOKK_STORE_CHILD="+dir)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, cmd)
	}
	edits(db)
	for _, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	db.Get("n", &n)
	if n != 40 {
		t.Fatalf("n = %d, quer 40", n)
	}
}
