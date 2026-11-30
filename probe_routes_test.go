package main

import (
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"dokk/swarm"
)

// A porta que nunca abriu sai traduzida nos três idiomas, e a etapa da ação
// aparece enquanto ela roda e some quando termina.
func TestPortProbeMessageAndStep(t *testing.T) {
	for lang, want := range map[string]string{langEN: "port 8080 never opened", langES: "el puerto 8080 nunca abrió", langPT: "a porta 8080 nunca abriu"} {
		for _, err := range []error{&swarm.DeployRolledBackError{Message: "x", Port: 8080}, &swarm.DeployFailedError{Message: "x", Port: 8080}} {
			if m := errMsg(lang, err); !strings.Contains(m, want) {
				t.Errorf("%s: %q", lang, m)
			}
		}
	}
	// Sem porta configurada: o comando que conserta, com a app e (fora de prod) o ambiente.
	for ref, want := range map[swarm.Ref]string{{App: "web", Env: "prod"}: "`dokk port set web <porta>`", {App: "web", Env: "qa"}: "`dokk port set web <porta> --env qa`"} {
		m := errMsg(langPT, &swarm.DeployFailedError{Message: "x", Port: 80, DefaultPort: true, Ref: ref})
		if !strings.Contains(m, want) || !strings.Contains(m, "a porta 80 nunca abriu") {
			t.Errorf("%v: %q", ref, m)
		}
	}
	l, ref := newActions(), swarm.Ref{App: "web", Env: "prod"}
	act := l.start(ref, "install", nil)
	l.step(ref, swarm.StepPort)
	if a := l.get(ref); a.Step != "port" {
		t.Fatalf("etapa = %+v", a)
	}
	l.finish(act, nil)
	if a := l.get(ref); a.Step != "" {
		t.Fatalf("etapa ficou depois do fim: %+v", a)
	}
}

// Sem informação de build (go run, teste) a versão fica como está; com ela
// ganha o commit, e -dirty se havia mudança sem commit.
func TestVersionCarriesRevision(t *testing.T) {
	none := func() (*debug.BuildInfo, bool) { return nil, false }
	bare := func() (*debug.BuildInfo, bool) { return &debug.BuildInfo{}, true }
	vcs := func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "0123456789abcdef0123"}, {Key: "vcs.modified", Value: "true"}}}, true
	}
	for want, got := range map[string]string{
		"dev":                    withRevision("dev", none),
		"dev ":                   withRevision("dev", bare) + " ",
		"dev+0123456789ab-dirty": withRevision("dev", vcs),
		"v1.2.3":                 withRevision("v1.2.3", vcs),
	} {
		if got != want {
			t.Errorf("versão = %q, esperava %q", got, want)
		}
	}
}

// Remover e recriar com o mesmo nome: enquanto a remoção roda, criar é
// recusado (409); o fim da ação antiga não encerra a ação da app nova; e a
// app criada aparece na requisição seguinte.
func TestRecreateWhileDestroyRuns(t *testing.T) {
	mux, run, actions, _ := apiFixture(t)
	novo, stg := swarm.Ref{App: "novo", Env: "prod"}, swarm.Ref{App: "web", Env: "stg"}
	destroy, rmEnv := actions.start(novo, "destroy", nil), actions.start(stg, "destroy", nil)
	// O 409 diz que o nome está sendo removido (não "já existe").
	if w := call(mux, "POST", "/api/apps", `{"name":"novo"}`); w.Code != 409 || !strings.Contains(w.Body.String(), "being removed") {
		t.Fatalf("criar durante o destroy = %d %s", w.Code, w.Body)
	}
	if w := call(mux, "POST", "/api/apps/web/envs", `{"name":"stg"}`); w.Code != 409 || !strings.Contains(w.Body.String(), "being removed") {
		t.Fatalf("criar ambiente durante a remoção = %d %s", w.Code, w.Body)
	}
	if w := call(mux, "POST", "/api/apps/web/rename", `{"to":"novo"}`); w.Code != 409 {
		t.Fatalf("renomear para um nome em remoção = %d %s", w.Code, w.Body)
	}
	actions.finish(destroy, nil)
	actions.finish(rmEnv, nil)
	run.mu.Lock()
	run.on = func(cmd string) {
		if strings.HasPrefix(cmd, "docker service create") && strings.Contains(cmd, "--name novo-prod") {
			one := `{"ID":"n1","Spec":{"Name":"novo-prod","Labels":{"dokk.app":"novo","dokk.env":"prod"}}}`
			run.rules["docker service ls"] = "novo-prod 0/0\nweb-prod 1/1\nweb-qa 1/1\n"
			run.rules["docker service inspect novo-prod"] = "[" + one + "]"
			run.rules["docker service inspect novo-prod web-prod web-qa"] = "[" + one + "," + svc("prod", "") + "," + svc("qa", "n1") + "]"
		}
	}
	run.mu.Unlock()
	if w := call(mux, "POST", "/api/apps", `{"name":"novo"}`); w.Code != 201 {
		t.Fatalf("criar depois = %d %s", w.Code, w.Body)
	}
	for _, p := range []string{"/api/apps/novo", "/api/apps/novo/config"} {
		if w := call(mux, "GET", p, ""); w.Code != 200 {
			t.Fatalf("%s logo depois de criar = %d %s", p, w.Code, w.Body)
		}
	}
	// A ação antiga termina de novo (atrasada): a da app nova segue rodando.
	fresh := actions.start(novo, "deploy", nil)
	actions.finish(destroy, nil)
	if a := actions.get(novo); a == nil || !a.Running || fresh == nil {
		t.Fatalf("o fim da ação antiga encerrou a nova: %+v", a)
	}
}

// Desligando: ação nova é recusada com 503; a que testa um candidato é
// interrompida na hora; as outras têm até o prazo e depois são interrompidas.
func TestDrainActions(t *testing.T) {
	l := newActions()
	var candCanceled, otherCanceled bool
	cand := l.start(swarm.Ref{App: "a", Env: "prod"}, "install", func() { candCanceled = true })
	l.step(swarm.Ref{App: "a", Env: "prod"}, swarm.StepCandidate)
	other := l.start(swarm.Ref{App: "b", Env: "prod"}, "install", func() { otherCanceled = true })
	done := make(chan struct{})
	go func() { l.drain(200*time.Millisecond, 50*time.Millisecond); close(done) }()
	time.Sleep(50 * time.Millisecond)
	l.mu.Lock()
	early := candCanceled && !otherCanceled
	l.mu.Unlock()
	if !early {
		t.Fatalf("candidato interrompido = %v, outra = %v", candCanceled, otherCanceled)
	}
	if l.start(swarm.Ref{App: "c", Env: "prod"}, "install", nil) != nil || !l.closing() {
		t.Fatal("aceitou ação nova desligando")
	}
	l.finish(cand, nil)
	<-done
	if !otherCanceled {
		t.Fatal("a ação que passou do prazo não foi interrompida")
	}
	l.finish(other, nil)
}

// Candidato reprovado por crash numa app servida: a mensagem é o crash, não a
// porta (a porta só quando o motivo é ela).
func TestRejectedCandidateMessageKeepsReason(t *testing.T) {
	got := errMsg(langEN, &swarm.DeployRolledBackError{Service: "web-prod", Message: "task: non-zero exit (1)"})
	if !strings.Contains(got, "non-zero exit (1)") || strings.Contains(got, "port") {
		t.Fatalf("mensagem = %q", got)
	}
}
