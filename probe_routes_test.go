package main

import (
	"runtime/debug"
	"strings"
	"testing"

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
	l, ref := newActions(), swarm.Ref{App: "web", Env: "prod"}
	act := l.start(ref, "install")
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
	destroy, rmEnv := actions.start(novo, "destroy"), actions.start(stg, "destroy")
	if w := call(mux, "POST", "/api/apps", `{"name":"novo"}`); w.Code != 409 {
		t.Fatalf("criar durante o destroy = %d %s", w.Code, w.Body)
	}
	if w := call(mux, "POST", "/api/apps/web/envs", `{"name":"stg"}`); w.Code != 409 {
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
	fresh := actions.start(novo, "deploy")
	actions.finish(destroy, nil)
	if a := actions.get(novo); a == nil || !a.Running || fresh == nil {
		t.Fatalf("o fim da ação antiga encerrou a nova: %+v", a)
	}
}
