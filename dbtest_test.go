package main

import (
	"database/sql"
	"os"
	"path/filepath"

	"dokk/store"
)

// diskBytes é tudo o que o dokk.db tem no disco (o arquivo e o WAL): o que
// um teste de "nada em claro no disco" precisa olhar.
func diskBytes(dir string) []byte {
	var out []byte
	for _, f := range []string{"dokk.db", "dokk.db-wal"} {
		b, _ := os.ReadFile(filepath.Join(dir, f))
		out = append(out, b...)
	}
	return out
}

// doc é o documento name do dokk.db de dir (nil se não existe).
func doc(dir, name string) []byte {
	db, err := store.Data(dir)
	if err != nil {
		return nil
	}
	b, _, _ := db.Doc(name)
	return b
}

// putDoc grava o documento name direto no banco (o que um teste antes
// escrevia no arquivo JSON).
func putDoc(t interface{ Fatal(...any) }, dir, name, body string) {
	db, err := store.Data(dir)
	if err == nil {
		err = db.Tx(func(tx *sql.Tx) error { return store.PutDoc(tx, name, []byte(body)) })
	}
	if err != nil {
		t.Fatal(err)
	}
}

// fullScope: token com tudo (o efetivo é o que o dono puder).
var fullScope = tokenScope{Read: true, Operate: true, Admin: true}
