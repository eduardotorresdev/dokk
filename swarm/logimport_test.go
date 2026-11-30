package swarm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dokk/store"
)

// S7: os segmentos do formato antigo entram no logs.db na primeira abertura,
// numa transação: todas as linhas, na ordem, com o espaço e as marcas, e a
// coleta segue de onde o coletor antigo parou. A pasta vira logs.migrated.
func TestLogImportSegments(t *testing.T) {
	dir := t.TempDir()
	seg := func(r Ref, n int64, body string) {
		d := filepath.Join(dir, "logs", r.App, r.Env)
		must(t, os.MkdirAll(d, 0o700))
		must(t, os.WriteFile(filepath.Join(d, fmt.Sprintf("%020d.log", n)), []byte(body), 0o600))
	}
	line := func(i int, task, text string) string {
		return ts(i) + " " + task + " 1 app:1 " + text + "\n"
	}
	web := Ref{"web", "prod"}
	// Segmento fechado, e o ativo com o cabeçalho das marcas (taskA até ts(1))
	// e uma linha cortada no fim (queda no meio da escrita).
	seg(web, 1, "#dokk-log 1 {}\n"+line(0, taskA, "a0")+line(1, taskA, "a1"))
	head, _ := json.Marshal(map[string]*logMark{taskA: {Max: ts(1), Win: map[string]int{logKey(ts(0), "a0"): 1, logKey(ts(1), "a1"): 1}}})
	seg(web, 2, "#dokk-log 1 "+string(head)+"\n"+line(2, taskA, "a2")+line(3, taskB, "b3")+ts(4)+" "+taskA+" 1 app:1 cortad")
	seg(Ref{"api", "qa"}, 5, "#dokk-log 1 {}\n"+line(0, taskB, "x"))
	must(t, os.WriteFile(filepath.Join(dir, "logs", "policy.json"), []byte(`{"default":{"maxSizeBytes":2097152}}`), 0o600))

	c := &Client{DataDir: dir}
	t.Cleanup(func() { store.Forget(dir) })
	if got := strings.Join(texts(allLogs(t, c, web)), ","); got != "a0,a1,a2,b3" {
		t.Fatalf("web: %s", got)
	}
	if got := texts(allLogs(t, c, Ref{"api", "qa"})); len(got) != 1 {
		t.Fatalf("api: %v", got)
	}
	if c.LogUsage(web) != int64(len(line(0, taskA, "a0"))*4) {
		t.Fatalf("usage %d", c.LogUsage(web))
	}
	if p, _ := c.LogPolicy(Ref{}); p.MaxSize != "2MB" {
		t.Fatalf("política: %+v", p)
	}
	if _, err := os.Stat(filepath.Join(dir, "logs")); !os.IsNotExist(err) {
		t.Fatalf("a pasta antiga ficou: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "logs.migrated", "web", "prod", fmt.Sprintf("%020d.log", 2))); err != nil {
		t.Fatal(err)
	}
	// As marcas: o Docker reenviando tudo não regrava nada, e a linha cortada
	// (que não estava inteira no disco) vem de novo.
	res, _, err := c.logRef(web).resume(nil)
	must(t, err)
	for i, text := range []string{"a0", "a1", "a2"} {
		if !res.seen(taskA, ts(i), text) {
			t.Fatalf("%s não está nas marcas", text)
		}
	}
	if res.seen(taskA, ts(4), "cortada") || !res.seen(taskB, ts(3), "b3") {
		t.Fatal("marcas erradas")
	}

	// Um dokk antigo voltou a gravar segmentos depois da migração: recusa.
	store.Forget(dir)
	seg(web, 9, "#dokk-log 1 {}\n"+line(9, taskA, "tarde"))
	if _, err := openLogs(dir); err == nil || !strings.Contains(err.Error(), "logs") {
		t.Fatalf("err = %v", err)
	}
}
