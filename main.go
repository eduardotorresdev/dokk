package main

import (
	"cmp"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"dokk/store"
	"dokk/swarm"
)

// version é preenchido no build de release (-ldflags "-X main.version=v1.2.3").
// Num build comum (go build) ganha o commit que o Go embute: ver withRevision.
var version = "dev"

func init() { version = withRevision(version, debug.ReadBuildInfo) }

// withRevision junta ao "dev" o commit do build (e -dirty se havia mudança
// sem commit): dá para saber qual código está rodando. Sem essa informação
// (go run, build fora do git) fica como está.
func withRevision(v string, read func() (*debug.BuildInfo, bool)) string {
	info, ok := read()
	if v != "dev" || !ok || info == nil {
		return v
	}
	rev, dirty := "", ""
	for _, s := range info.Settings {
		switch {
		case s.Key == "vcs.revision":
			rev = s.Value
		case s.Key == "vcs.modified" && s.Value == "true":
			dirty = "-dirty"
		}
	}
	if rev == "" {
		return v
	}
	return v + "+" + rev[:min(12, len(rev))] + dirty
}

//go:embed ui/index.html ui/assets ui/src ui/node_modules/shablon
var uiFiles embed.FS

// defaultDataDir é o -data do servidor e o --data do `dokk certs`.
const defaultDataDir = "/var/lib/dokk"

func main() {
	// Subcomandos clientes (falam com um dokk remoto): ver cli.go.
	// Qualquer argumento posicional é subcomando: um nome desconhecido
	// ("dokk version") dá erro em vez de subir um segundo painel.
	if len(os.Args) > 1 && (isCLICommand(os.Args[1]) || !strings.HasPrefix(os.Args[1], "-")) {
		os.Exit(runCLI(os.Args[1:]))
	}

	addr := flag.String("addr", "127.0.0.1:7070", "endereço HTTP")
	dataDir := flag.String("data", defaultDataDir, "diretório de dados do dokk (superusuário)")
	interval := flag.Duration("interval", 5*time.Second, "intervalo entre checks")
	base := flag.String("base-path", os.Getenv("DOKK_BASE_PATH"), "sub-caminho em que o painel é servido atrás de um proxy (ex.: /panel; vazio = raiz)")
	gitlabInsecure := flag.Bool("gitlab-insecure-tls", envBool("DOKK_GITLAB_INSECURE_TLS"), "não verifica o certificado TLS do GitLab configurado (e subdomínios, ex.: registry); só para GitLab self-managed com certificado inválido")
	showVersion := flag.Bool("version", false, "mostra a versão e sai")
	flag.Parse()
	if *showVersion {
		fmt.Println("dokk", version)
		return
	}

	bp, err := normalizeBasePath(*base)
	if err != nil {
		log.Fatalf("-base-path: %v", err)
	}
	basePath = bp

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// O estado vive no <data>/dokk.db; na primeira subida desta versão, os
	// JSON do diretório são importados (ver store.Data). Falhou: não sobe.
	if _, err := store.Data(*dataDir); err != nil {
		log.Fatalf("dados: %v", err)
	}
	actions := newActions()
	client := swarm.NewClient(swarm.LocalRunner{}, *dataDir)
	// Um dokk que morreu no meio de um deploy deixa o candidato para trás e,
	// se morreu na troca, o registro do histórico em aberto.
	if err := client.CleanCandidates(ctx); err != nil {
		log.Printf("candidatos: %v", err)
	}
	go client.ReconcileHistory(ctx)
	// O socket do log de acesso do proxy antes do primeiro sync: o Caddy o abre
	// ao carregar a config.
	client.StartAccessCollectorIfUsed()
	// O Caddyfile gerado por uma versão anterior é refeito com o desta (ex.:
	// as tentativas de novo durante a troca de versão).
	go func() {
		if err := client.SyncProxy(ctx); err != nil {
			log.Printf("proxy: %v", err)
		}
	}()
	monitor := swarm.NewMonitor(client, *interval)
	go monitor.Run(ctx)
	// Os logs das apps vão para o disco enquanto o dokk roda.
	go client.CollectLogs(ctx, *interval)
	host := &hostSampler{}
	go host.run(ctx, 3*time.Second)
	releases := newReleaseCache(client)
	digestTags := &digestTagCache{m: map[string]string{}}
	go func() {
		// Aquece o cache das tags logo após a primeira coleta e a cada 5 min.
		t := time.NewTicker(5 * time.Minute)
		defer t.Stop()
		for {
			if apps, err := monitor.Apps(ctx); err == nil {
				releases.warm(ctx, apps)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()

	ui, err := fs.Sub(uiFiles, "ui")
	if err != nil {
		log.Fatal(err)
	}

	// Usuários (o primeiro admin nasce no formulário de setup). Um auth.json
	// de antes dos múltiplos usuários é migrado aqui.
	a, err := newAuth(*dataDir)
	if err != nil {
		log.Fatalf("auth: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/host", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		// version: qual build está rodando (commit, ver withRevision).
		writeJSON(w, http.StatusOK, struct {
			HostStats
			Version string `json:"version"`
		}{host.get(), version})
	})
	mux.Handle("GET /", uiHandler(ui))

	// Idioma da UI escolhido pelo usuário (vale para a instalação toda).
	p, err := loadPrefs(*dataDir)
	if err != nil {
		log.Fatalf("prefs: %v", err)
	}
	a.prefs = p
	appRoutes(ctx, mux, client, monitor, actions, releases, digestTags, a)
	userRoutes(mux, a)
	twoFactorRoutes(mux, a)
	prefsRoutes(mux, p)
	proxies, err := loadProxyConfig(*dataDir)
	if err != nil {
		log.Fatalf("proxy: %v", err)
	}
	proxyRoutes(mux, proxies)
	newOnboarding(*dataDir, client, monitor).routes(mux)
	registryRoutes(mux, client, monitor)
	if a.tokens, err = loadTokens(*dataDir); err != nil {
		log.Fatalf("tokens: %v", err)
	}
	if err := a.adoptTokens(); err != nil {
		log.Fatalf("tokens: %v", err)
	}
	a.pruneTokens()
	tokenRoutes(mux, a, a.tokens)
	if a.rate, err = newRateLimiter(a.tokens.st); err != nil {
		log.Fatalf("limite de requisições: %v", err)
	}
	go a.rate.run(ctx)
	rateRoutes(mux, a.rate)
	// DOKK_GITHUB_URL / DOKK_GITHUB_API_URL: GitHub Enterprise Server (ou o
	// GitHub falso dos testes); sem eles, github.com e api.github.com.
	gh, err := newGitHub(*dataDir, os.Getenv("DOKK_GITHUB_API_URL"))
	if err != nil {
		log.Fatalf("github: %v", err)
	}
	exists := func(ctx context.Context, name string) (bool, error) { return appExists(ctx, monitor, name) }
	gl, err := newGitLab(*dataDir)
	if err != nil {
		log.Fatalf("gitlab: %v", err)
	}
	if *gitlabInsecure {
		swarm.SetInsecureTLSHost(gl.Host)
		log.Printf("AVISO: -gitlab-insecure-tls ligado: o certificado TLS de %s (e subdomínios) NÃO é verificado", gl.Host())
	}
	githubRoutes(mux, gh)
	flow := manifestRoutes(mux, gh, a, os.Getenv("DOKK_GITHUB_URL"))
	gitlabRoutes(mux, gl, a)
	repoRoutes(mux, providers{links: gh, gh: gh, gl: gl}, exists)
	connectRoutes(mux, flow, exists)
	execRoutes(ctx, mux, a, lookupApp(monitor), client.Exec)
	oauthRoutes(mux, a, uiHandler(ui))
	mux.HandleFunc("POST /api/setup", a.setup)
	mux.HandleFunc("POST /api/login", a.login)
	mux.HandleFunc("POST /api/logout", a.logout)
	mux.HandleFunc("GET /api/session", a.session)

	srv := &http.Server{Addr: *addr, Handler: withBasePath(basePath, sameOrigin(a.middleware(mux)))}
	// Desligamento (SIGTERM/SIGINT), em até ~30s: para de aceitar conexões e
	// dá 10s às requisições em curso (eventos e exec fecham com aviso), recusa
	// ações novas, interrompe as que testam um candidato e espera as outras
	// (ver actionLog.drain). O histórico e os logs já vão para o disco a cada
	// gravação.
	var down sync.WaitGroup
	down.Add(1)
	go func() {
		defer down.Done()
		<-ctx.Done()
		log.Printf("desligando: esperando as requisições e as ações em curso")
		down.Add(1)
		go func() {
			defer down.Done()
			shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			srv.Shutdown(shutdown)
		}()
		actions.drain(25*time.Second, 4*time.Second)
	}()

	log.Printf("dokk ouvindo em http://%s%s/", *addr, basePath)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatal(err)
	}
	down.Wait()
	log.Printf("dokk desligado")
}

// appRoutes registra as rotas das apps, dos ambientes e das redes. ctx é o
// do processo: as ações em segundo plano sobrevivem à requisição.
func appRoutes(ctx context.Context, mux *http.ServeMux, client *swarm.Client, monitor *swarm.Monitor, actions *actionLog, releases *releaseCache, digestTags *digestTagCache, users *auth) {
	lookup := lookupApp(monitor)

	// Lista e eventos: cada usuário só recebe as apps liberadas para ele.
	mux.HandleFunc("GET /api/apps", func(w http.ResponseWriter, r *http.Request) {
		apps, err := monitor.Apps(r.Context())
		if err != nil {
			writeErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, visibleApps(userOf(r), apps))
	})
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, msg(r, "err.streamingUnsupported"), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")

		ping := time.NewTicker(25 * time.Second)
		defer ping.Stop()
		for {
			changed := monitor.Changed()
			apps, err := monitor.Apps(r.Context())
			if err != nil && r.Context().Err() != nil {
				return
			}
			// Relido a cada evento: usuário removido, senha trocada ou
			// acesso mudado valem na hora, sem esperar a conexão cair.
			u := users.identify(r)
			if u == nil {
				return
			}
			event, payload := "apps", any(visibleApps(u, apps))
			if err != nil {
				event, payload = "failure", map[string]string{"error": err.Error()}
			}
			data, _ := json.Marshal(payload)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
			flusher.Flush()

		wait:
			select {
			case <-r.Context().Done():
				return
			case <-ctx.Done():
				// Painel desligando: avisa e fecha (o EventSource reconecta).
				fmt.Fprint(w, "event: shutdown\ndata: {}\n\n")
				flusher.Flush()
				return
			case <-changed:
			case <-ping.C:
				fmt.Fprint(w, ": ping\n\n")
				flusher.Flush()
				goto wait
			}
		}
	})

	mux.HandleFunc("GET /api/apps/{name}", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		detail, err := monitor.Detail(r.Context(), app.Ref())
		if err != nil {
			writeErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"app": app, "detail": visibleDetail(userOf(r), detail), "action": actions.get(app.Ref())})
	})

	// Ações que reiniciam a app demoram (às vezes minutos): rodam em segundo
	// plano e o andamento aparece no detalhe e no status do monitor.
	// start registra e dispara fn em segundo plano; false se já houver
	// outra ação rodando no ambiente.
	// lang é o idioma de quem disparou: o erro guardado na ação sai traduzido.
	start := func(r *http.Request, ref swarm.Ref, label string, fn func(context.Context) error) (*Action, bool) {
		lang, by := requestLang(r), users.actor(r)
		// O contexto da ação não acaba com o do processo: no desligamento quem
		// decide o que interromper é o actions.drain.
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Minute)
		act := actions.start(ref, label, cancel)
		if act == nil {
			cancel()
			return nil, false
		}
		monitor.SetAction(ref, label)
		monitor.Poke()
		go func() {
			defer cancel()
			// A etapa (ex.: conferindo a porta) aparece na ação, na hora.
			pctx := swarm.WithProgress(actx, func(step string) {
				actions.step(ref, step)
				monitor.SetAction(ref, label)
			})
			// Quem pediu vai para o histórico de deploys.
			err := fn(swarm.WithActor(pctx, by))
			if err != nil {
				log.Printf("%s %s: %v", label, ref.Service(), err)
				err = errors.New(errMsg(lang, err))
			}
			actions.finish(act, err)
			monitor.SetAction(ref, "")
			monitor.Poke()
		}()
		return actions.get(ref), true
	}
	run := func(w http.ResponseWriter, r *http.Request, app swarm.Ref, label string, fn func(context.Context) error) {
		a, ok := start(r, app, label, fn)
		if !ok && actions.closing() {
			writeError(w, r, http.StatusServiceUnavailable, "err.shuttingDown")
			return
		}
		if !ok {
			writeError(w, r, http.StatusConflict, "err.actionRunning")
			return
		}
		writeJSON(w, http.StatusAccepted, a)
	}

	// Cria a app (ambiente ?env=, padrão prod, + porta + variáveis) e, com
	// imagem, já dispara o primeiro deploy em segundo plano. Nasce sem
	// domínio (nada exposto): PUT …/domains depois. No corpo, "env" são as
	// variáveis.
	mux.HandleFunc("POST /api/apps", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name  string            `json:"name"`
			Image string            `json:"image"`
			Port  int               `json:"port"`
			Env   map[string]string `json:"env"`
		}
		bad := func(key string, args ...any) { writeError(w, r, http.StatusBadRequest, key, args...) }
		if err := decodeBody(r, 1<<20, &body); err != nil {
			badBody(w, r, err)
			return
		}
		if !swarm.ValidAppName(body.Name) {
			bad("err.invalidAppName")
			return
		}
		if _, ok := swarm.ParseImage(body.Image); body.Image != "" && !ok {
			bad("err.invalidImage")
			return
		}
		if body.Port < 0 || body.Port > 65535 {
			bad("err.invalidPort")
			return
		}
		for k := range body.Env {
			if !swarm.ValidConfigKey(k) {
				bad("err.invalidEnvKey", k)
				return
			}
		}
		ref := swarm.Ref{App: body.Name, Env: cmp.Or(r.URL.Query().Get("env"), swarm.DefaultEnv)}
		if !swarm.ValidEnvName(ref.Env) {
			bad("err.invalidEnvName")
			return
		}
		// Um destroy desse nome ainda rodando (o serviço pode já ter saído e a
		// limpeza não): criar agora misturaria as duas apps.
		if actions.removing(body.Name, "") {
			writeError(w, r, http.StatusConflict, "err.appBeingRemoved")
			return
		}
		exists, err := appExists(r.Context(), monitor, body.Name)
		if err != nil {
			writeErr(w, r, err)
			return
		}
		if exists {
			writeError(w, r, http.StatusConflict, "err.appExists")
			return
		}
		if actions.busy(body.Name) {
			writeError(w, r, http.StatusConflict, "err.actionRunning")
			return
		}
		c, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		if err := client.CreateEnv(c, ref); err != nil {
			writeErr(w, r, err)
			return
		}
		// Um destroy recente com o mesmo nome a esconderia da lista, e a última
		// ação da app antiga não é desta.
		monitor.Added(ref)
		actions.drop(ref)
		// A app já existe: um erro daqui em diante não desfaz a criação.
		if body.Port > 0 {
			err = client.SetPort(c, ref, body.Port)
		}
		if err == nil && len(body.Env) > 0 {
			err = client.SetConfigs(c, ref, body.Env)
		}
		monitor.Refresh(c)
		if err != nil {
			writeJSON(w, errStatus(err), map[string]any{"error": errMsg(requestLang(r), err), "created": true, "name": body.Name})
			return
		}
		if body.Image == "" {
			writeJSON(w, http.StatusCreated, map[string]any{"name": body.Name, "action": nil})
			return
		}
		image := body.Image
		a, _ := start(r, ref, "deploy", func(c context.Context) error { return client.Install(c, ref, image) })
		writeJSON(w, http.StatusAccepted, map[string]any{"name": ref.App, "action": a})
	})

	mux.HandleFunc("GET /api/apps/{name}/config", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		vars, err := monitor.Config(r.Context(), app.Ref())
		if err != nil {
			writeErr(w, r, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		// Só com operar os valores saem; com ver, os nomes (valor null).
		if userOf(r).level(app.Name) != levelOperate {
			writeJSON(w, http.StatusOK, configNames(vars))
			return
		}
		writeJSON(w, http.StatusOK, vars)
	})

	// Variáveis: no Swarm toda mudança recria as tasks, então é sempre ação
	// acompanhada. Revertida, o cache relê o valor antigo.
	// App parada (ou sem deploy): o valor é gravado sem ser testado, e a ação
	// termina dizendo isso (note).
	config := func(w http.ResponseWriter, r *http.Request, app swarm.AppWithHistory, fn func(context.Context) error) {
		ref, stopped, lang := app.Ref(), len(app.Processes) == 0, requestLang(r)
		run(w, r, ref, "config", func(c context.Context) error {
			err := fn(c)
			monitor.RefreshConfig(c, ref)
			if err == nil && stopped {
				actions.note(ref, msgLang(lang, "note.configNotTried"))
			}
			return err
		})
	}

	mux.HandleFunc("PUT /api/apps/{name}/config/{key}", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		var body struct {
			Value string `json:"value"`
		}
		key := r.PathValue("key")
		if err := decodeBody(r, 1<<20, &body); err != nil {
			badBody(w, r, err)
			return
		}
		if !swarm.ValidConfigKey(key) {
			writeError(w, r, http.StatusBadRequest, "err.invalidConfig")
			return
		}
		config(w, r, app, func(c context.Context) error { return client.SetConfig(c, app.Ref(), key, body.Value) })
	})

	mux.HandleFunc("DELETE /api/apps/{name}/config/{key}", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		key := r.PathValue("key")
		if !swarm.ValidConfigKey(key) {
			writeError(w, r, http.StatusBadRequest, "err.invalidConfig")
			return
		}
		config(w, r, app, func(c context.Context) error { return client.UnsetConfig(c, app.Ref(), key) })
	})

	mux.HandleFunc("GET /api/apps/{name}/versions", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		// Histórico ilegível é erro, não lista vazia.
		list, err := client.VersionsErr(app.Ref(), app.GitSHA)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": errMsg(requestLang(r), err)})
			return
		}
		writeJSON(w, http.StatusOK, list)
	})

	// Volta para uma versão do histórico (o id que /versions devolve).
	mux.HandleFunc("POST /api/apps/{name}/rollback", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		var body struct {
			Version string `json:"version"`
		}
		if err := decodeBody(r, 4096, &body); err != nil {
			badBody(w, r, err)
			return
		}
		// Confere antes de virar ação: id desconhecido é 404 na hora. Vale
		// qualquer deploy do histórico (/versions e detail.builds).
		if _, err := client.RollbackImage(app.Ref(), body.Version); err != nil {
			var nf *swarm.VersionNotFoundError
			if errors.As(err, &nf) {
				writeErr(w, r, err)
			} else {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": errMsg(requestLang(r), err)})
			}
			return
		}
		run(w, r, app.Ref(), "install", func(c context.Context) error { return client.Rollback(c, app.Ref(), body.Version) })
	})

	// Domínios e porta: só labels e Caddyfile, sem recriar o container.
	mux.HandleFunc("PUT /api/apps/{name}/domains", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		var body struct {
			Domains []string `json:"domains"`
		}
		if err := decodeBody(r, 64<<10, &body); err != nil {
			badBody(w, r, err)
			return
		}
		if !slices.ContainsFunc(body.Domains, func(d string) bool { return !swarm.ValidDomain(d) }) {
			err := client.SetDomains(r.Context(), app.Ref(), body.Domains)
			// Coleta agora: a UI relê a app logo depois de salvar.
			monitor.Refresh(r.Context())
			// O dono do domínio só é dito a quem enxerga aquela app (C24).
			var inUse *swarm.DomainInUseError
			if errors.As(err, &inUse) && users.identify(r).level(inUse.App) == "" {
				writeError(w, r, http.StatusConflict, "err.domainTaken", inUse.Domain)
				return
			}
			if err != nil {
				writeErr(w, r, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"domains": body.Domains})
			return
		}
		writeError(w, r, http.StatusBadRequest, "err.invalidDomain")
	})

	// Prazo que a porta tem para abrir num deploy (5s a 300s; só o label).
	mux.HandleFunc("PUT /api/apps/{name}/port-timeout", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		var body struct {
			Timeout string `json:"timeout"`
		}
		if err := decodeBody(r, 4096, &body); err != nil {
			badBody(w, r, err)
			return
		}
		d, err := swarm.ParseProbeWindow(body.Timeout)
		if err == nil {
			err = client.SetProbeWindow(r.Context(), app.Ref(), d)
		}
		monitor.RefreshConfig(r.Context(), app.Ref())
		monitor.Poke()
		if err != nil {
			writeErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"timeout": strconv.Itoa(int(d/time.Second)) + "s"})
	})

	mux.HandleFunc("PUT /api/apps/{name}/port", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		var body struct {
			Port int `json:"port"`
		}
		if err := decodeBody(r, 4096, &body); err != nil {
			badBody(w, r, err)
			return
		}
		if body.Port < 1 || body.Port > 65535 {
			writeError(w, r, http.StatusBadRequest, "err.invalidPort")
			return
		}
		err := client.SetPort(r.Context(), app.Ref(), body.Port)
		monitor.RefreshConfig(r.Context(), app.Ref())
		monitor.Poke()
		if err != nil {
			writeErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]int{"port": body.Port})
	})

	// Certificado próprio do ambiente: CLI, API e MCP, sem tela na UI.
	// admin-only: hoje toda rota já exige o superusuário (sessão ou token de
	// API); na fase multiusuário estas três continuam só para admin.
	// A chave privada só entra pelo corpo do PUT (limitado) e nunca sai: nem
	// em resposta, nem em mensagem de erro, nem em log.
	cert := func(w http.ResponseWriter, r *http.Request, write func(context.Context, swarm.Ref) error) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		if write != nil {
			err := write(r.Context(), app.Ref())
			// Coleta agora: a UI mostra tipo e validade do certificado.
			monitor.Refresh(r.Context())
			if err != nil {
				writeErr(w, r, err)
				return
			}
		}
		ssl, err := client.ShowCert(r.Context(), app.Ref())
		if err != nil {
			writeErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, ssl)
	}
	mux.HandleFunc("GET /api/apps/{name}/cert", func(w http.ResponseWriter, r *http.Request) { cert(w, r, nil) })
	mux.HandleFunc("PUT /api/apps/{name}/cert", func(w http.ResponseWriter, r *http.Request) {
		// Na URL a chave ficaria em logs de proxy e histórico: recusa.
		if q := r.URL.Query(); q.Has("key") || q.Has("cert") {
			writeError(w, r, http.StatusBadRequest, "err.certInQuery")
			return
		}
		var body struct {
			Cert string `json:"cert"`
			Key  string `json:"key"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil || body.Cert == "" || body.Key == "" {
			status := http.StatusBadRequest
			if tooBig := new(*http.MaxBytesError); errors.As(err, tooBig) {
				status = http.StatusRequestEntityTooLarge
			}
			writeError(w, r, status, "err.invalidBody")
			return
		}
		cert(w, r, func(c context.Context, ref swarm.Ref) error {
			return client.SetCert(c, ref, []byte(body.Cert), []byte(body.Key))
		})
	})
	mux.HandleFunc("DELETE /api/apps/{name}/cert", func(w http.ResponseWriter, r *http.Request) { cert(w, r, client.RemoveCert) })

	// Log de acesso do proxy (operar a app liga e desliga; ver a app lê).
	mux.HandleFunc("GET /api/apps/{name}/access-log", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		info, err := client.ShowAccessLog(r.Context(), app.Ref())
		if err != nil {
			writeErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, info)
	})
	mux.HandleFunc("PUT /api/apps/{name}/access-log", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		var body struct {
			Paths []string `json:"paths"`
		}
		if err := decodeBody(r, 16<<10, &body); err != nil {
			badBody(w, r, err)
			return
		}
		info, err := client.SetAccessLog(r.Context(), app.Ref(), body.Paths)
		if err != nil {
			writeErr(w, r, err)
			return
		}
		monitor.Poke()
		writeJSON(w, http.StatusOK, info)
	})
	mux.HandleFunc("DELETE /api/apps/{name}/access-log", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		info, err := client.RemoveAccessLog(r.Context(), app.Ref())
		if err != nil {
			writeErr(w, r, err)
			return
		}
		monitor.Poke()
		writeJSON(w, http.StatusOK, info)
	})
	mux.HandleFunc("GET /api/apps/{name}/access-log/lines", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		q := r.URL.Query()
		n := 200
		if v := q.Get("lines"); v != "" {
			if n, _ = strconv.Atoi(v); n < 1 {
				n = 200
			}
		}
		n = min(n, 1000)
		paths := q["path"]
		for _, p := range paths {
			if !swarm.ValidMTLSPath(p) {
				writeErr(w, r, &swarm.MTLSError{Reason: "path", Detail: p})
				return
			}
		}
		view, err := client.AccessView(app.Ref(), paths, q.Get("before"), n)
		if err != nil {
			writeErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, view)
	})

	// Limite de corpo do ambiente (operar a app): 413 do proxy acima dele.
	bodyLimit := func(w http.ResponseWriter, r *http.Request, do func(context.Context, swarm.Ref) (swarm.BodyLimitInfo, error)) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		info, err := do(r.Context(), app.Ref())
		if err != nil {
			writeErr(w, r, err)
			return
		}
		monitor.Poke()
		writeJSON(w, http.StatusOK, info)
	}
	mux.HandleFunc("GET /api/apps/{name}/body-limit", func(w http.ResponseWriter, r *http.Request) { bodyLimit(w, r, client.ShowBodyLimit) })
	mux.HandleFunc("PUT /api/apps/{name}/body-limit", func(w http.ResponseWriter, r *http.Request) {
		// A app antes do corpo: app inexistente e app sem acesso respondem igual.
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		var body struct {
			Size string `json:"size"`
		}
		if err := decodeBody(r, 4<<10, &body); err != nil || body.Size == "" {
			if err == nil {
				err = errors.New("size")
			}
			badBody(w, r, err)
			return
		}
		info, err := client.SetBodyLimit(r.Context(), app.Ref(), body.Size)
		if err != nil {
			writeErr(w, r, err)
			return
		}
		monitor.Poke()
		writeJSON(w, http.StatusOK, info)
	})
	mux.HandleFunc("DELETE /api/apps/{name}/body-limit", func(w http.ResponseWriter, r *http.Request) { bodyLimit(w, r, client.RemoveBodyLimit) })

	// mTLS por caminho do ambiente: CLI (no servidor), API e MCP, admin-only
	// como o certificado. A CA (pública) vai só no corpo; na URL, recusada.
	mtls := func(w http.ResponseWriter, r *http.Request, do func(context.Context, swarm.Ref) (swarm.MTLSInfo, error)) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		info, err := do(r.Context(), app.Ref())
		if err != nil {
			writeErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, info)
	}
	mux.HandleFunc("GET /api/apps/{name}/mtls", func(w http.ResponseWriter, r *http.Request) { mtls(w, r, client.ShowMTLS) })
	mux.HandleFunc("PUT /api/apps/{name}/mtls", func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Has("ca") || q.Has("cert") {
			writeError(w, r, http.StatusBadRequest, "err.mtlsInQuery")
			return
		}
		var body struct {
			CA      string   `json:"ca"`
			Paths   []string `json:"paths"`
			CN      string   `json:"cn"`
			Subject string   `json:"subject"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, swarm.MaxMTLSCA+16<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil || body.CA == "" {
			status := http.StatusBadRequest
			if tooBig := new(*http.MaxBytesError); errors.As(err, tooBig) {
				status = http.StatusRequestEntityTooLarge
			} else if err != nil && strings.HasPrefix(err.Error(), "json: unknown field ") {
				badBody(w, r, err)
				return
			}
			writeError(w, r, status, "err.invalidBody")
			return
		}
		mtls(w, r, func(c context.Context, ref swarm.Ref) (swarm.MTLSInfo, error) {
			info, err := client.SetMTLS(c, ref, []byte(body.CA), body.Paths, body.CN, body.Subject)
			monitor.Poke()
			return info, err
		})
	})
	mux.HandleFunc("DELETE /api/apps/{name}/mtls", func(w http.ResponseWriter, r *http.Request) {
		mtls(w, r, func(c context.Context, ref swarm.Ref) (swarm.MTLSInfo, error) {
			info, err := client.RemoveMTLS(c, ref)
			monitor.Poke()
			return info, err
		})
	})

	// Volumes recriam o container: ação em segundo plano.
	mux.HandleFunc("PUT /api/apps/{name}/mounts", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		var body struct {
			Mounts []swarm.Mount `json:"mounts"`
		}
		if err := decodeBody(r, 64<<10, &body); err != nil {
			badBody(w, r, err)
			return
		}
		// A regra completa é do swarm (SetMounts); aqui só o formato.
		if slices.ContainsFunc(body.Mounts, func(m swarm.Mount) bool { return m.Host == "" || !strings.HasPrefix(m.Container, "/") }) {
			writeError(w, r, http.StatusBadRequest, "err.invalidMount")
			return
		}
		run(w, r, app.Ref(), "mounts", func(c context.Context) error { return client.SetMounts(c, app.Ref(), body.Mounts) })
	})

	// Ambientes. Criar é rápido (serviço sem réplicas); remover é ação.
	mux.HandleFunc("POST /api/apps/{name}/envs", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		var body struct {
			Name string `json:"name"`
		}
		if err := decodeBody(r, 4096, &body); err != nil {
			badBody(w, r, err)
			return
		}
		if !swarm.ValidEnvName(body.Name) {
			writeError(w, r, http.StatusBadRequest, "err.invalidEnvName")
			return
		}
		if ok, err := appExists(r.Context(), monitor, name); err != nil || !ok {
			if err != nil {
				writeErr(w, r, err)
			} else {
				writeError(w, r, http.StatusNotFound, "err.appNotFound")
			}
			return
		}
		ref := swarm.Ref{App: name, Env: body.Name}
		// O ambiente com esse nome (ou a app) pode estar no meio da remoção.
		if actions.removing(ref.App, ref.Env) {
			writeError(w, r, http.StatusConflict, "err.envBeingRemoved")
			return
		}
		if actions.removing(ref.App, "") {
			writeError(w, r, http.StatusConflict, "err.appBeingRemoved")
			return
		}
		if a := actions.get(ref); a != nil && a.Running {
			writeError(w, r, http.StatusConflict, "err.actionRunning")
			return
		}
		c, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		if err := client.CreateEnv(c, ref); err != nil {
			writeErr(w, r, err)
			return
		}
		monitor.Added(ref)
		actions.drop(ref)
		monitor.Refresh(c)
		writeJSON(w, http.StatusCreated, map[string]string{"name": ref.App, "env": ref.Env})
	})

	mux.HandleFunc("DELETE /api/apps/{name}/envs/{env}", func(w http.ResponseWriter, r *http.Request) {
		ref := swarm.Ref{App: r.PathValue("name"), Env: r.PathValue("env")}
		if !swarm.ValidEnvName(ref.Env) {
			writeError(w, r, http.StatusBadRequest, "err.invalidEnvName")
			return
		}
		cur, ok, err := monitor.App(r.Context(), ref.App, ref.Env)
		if err != nil || !ok {
			if err != nil {
				writeErr(w, r, err)
			} else {
				writeError(w, r, http.StatusNotFound, "err.appNotFound")
			}
			return
		}
		// Confirmação explícita: o corpo repete <app>-<env>.
		var body struct {
			Confirm string `json:"confirm"`
		}
		if err := decodeBody(r, 4096, &body); err != nil {
			badBody(w, r, err)
			return
		}
		if body.Confirm != ref.Service() {
			writeError(w, r, http.StatusBadRequest, "err.envConfirmMismatch", ref.Service())
			return
		}
		run(w, r, ref, "destroy", func(c context.Context) error {
			err := client.RemoveEnv(c, ref)
			if err == nil {
				// Some da lista na hora, antes de a ação terminar.
				monitor.RemoveEnv(ref, cur.ServiceID)
				actions.drop(ref)
				// Era o último ambiente: a app acabou, e os acessos com ela.
				if ok, err := appExists(c, monitor, ref.App); err == nil && !ok {
					users.appRemoved(ref.App)
				}
			}
			return err
		})
	})

	// Redes do usuário (as privadas de cada ambiente não aparecem).
	mux.HandleFunc("GET /api/networks", func(w http.ResponseWriter, r *http.Request) {
		list, err := client.Networks(r.Context())
		if err != nil {
			writeErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, visibleNetworks(userOf(r), list))
	})
	mux.HandleFunc("POST /api/networks", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name string `json:"name"`
		}
		if err := decodeBody(r, 4096, &body); err != nil {
			badBody(w, r, err)
			return
		}
		if err := client.CreateNetwork(r.Context(), body.Name); err != nil {
			writeErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]string{"name": body.Name})
	})
	mux.HandleFunc("DELETE /api/networks/{name}", func(w http.ResponseWriter, r *http.Request) {
		if err := client.RemoveNetwork(r.Context(), r.PathValue("name")); err != nil {
			writeErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{})
	})
	// connect/disconnect esperam o serviço reagendar (como o Swarm faz).
	network := func(do func(context.Context, string, swarm.Ref) error) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				App string `json:"app"`
				Env string `json:"env"`
			}
			if err := decodeBody(r, 4096, &body); err != nil {
				badBody(w, r, err)
				return
			}
			// O ambiente vale pela query (como nas rotas de app) ou pelo corpo;
			// os dois diferentes é pedido ambíguo, não "prod".
			q := r.URL.Query().Get("env")
			if q != "" && body.Env != "" && q != body.Env {
				writeError(w, r, http.StatusBadRequest, "err.envConflict", q, body.Env)
				return
			}
			ref := swarm.Ref{App: body.App, Env: cmp.Or(body.Env, q, swarm.DefaultEnv)}
			if !ref.Valid() {
				writeError(w, r, http.StatusBadRequest, "err.invalidBody")
				return
			}
			err := do(r.Context(), r.PathValue("name"), ref)
			monitor.Poke()
			if err != nil {
				writeErr(w, r, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{})
		}
	}
	mux.HandleFunc("POST /api/networks/{name}/connect", network(client.Connect))
	mux.HandleFunc("POST /api/networks/{name}/disconnect", network(client.Disconnect))

	// Tags publicadas no registry da imagem da app (só deploy por imagem).
	mux.HandleFunc("GET /api/apps/{name}/releases", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		ref, isImage := swarm.ParseImage(app.GitSHA)
		if !isImage || app.DeploySource != "docker-image" {
			writeJSON(w, http.StatusOK, map[string]any{"image": nil, "releases": []swarm.Release{}})
			return
		}
		list, err := releases.get(r.Context(), ref)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"image": ref.Name(), "releases": []swarm.Release{}, "error": errMsg(requestLang(r), err)})
			return
		}
		body := map[string]any{"image": ref.Name(), "current": app.GitSHA, "releases": list}
		if ref.Tag == "" && ref.Digest != "" {
			if tag := digestTags.resolve(r.Context(), client, ref, list); tag != "" {
				body["currentTag"] = tag
			}
		}
		writeJSON(w, http.StatusOK, body)
	})

	// Instala outra versão da mesma imagem. Só aceita o
	// mesmo repositório da imagem atual, nunca uma imagem qualquer.
	mux.HandleFunc("POST /api/apps/{name}/install", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		var body struct {
			Image string `json:"image"`
		}
		if err := decodeBody(r, 4096, &body); err != nil {
			badBody(w, r, err)
			return
		}
		cur, ok1 := swarm.ParseImage(app.GitSHA)
		next, ok2 := swarm.ParseImage(body.Image)
		if !ok1 || !ok2 || app.DeploySource != "docker-image" || cur.Name() != next.Name() {
			writeError(w, r, http.StatusBadRequest, "err.installSameImage")
			return
		}
		run(w, r, app.Ref(), "install", func(c context.Context) error { return client.Install(c, app.Ref(), body.Image) })
	})

	// Primeiro deploy (ou nova tentativa) de uma app criada pelo onboarding.
	mux.HandleFunc("POST /api/apps/{name}/deploy", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		// Já com deploy, só aceita se a app não está saudável (o primeiro
		// deploy subiu mas falha nos checks): o onboarding pode tentar de novo
		// ou trocar a imagem. Uma app saudável troca de versão pela aba Versões.
		if app.Deployed && (app.Checks.Status == swarm.StatusHealthy || app.Checks.Status == swarm.StatusStarting) {
			writeError(w, r, http.StatusConflict, "err.alreadyDeployed")
			return
		}
		var body struct {
			Image string `json:"image"`
		}
		if err := decodeBody(r, 4096, &body); err != nil {
			badBody(w, r, err)
			return
		}
		if _, ok := swarm.ParseImage(body.Image); !ok {
			writeError(w, r, http.StatusBadRequest, "err.invalidImage")
			return
		}
		// Mesma imagem: o Swarm não vê mudança no spec; força novas tasks.
		if app.DeploySource == "docker-image" && app.GitSHA == body.Image {
			run(w, r, app.Ref(), "deploy", func(c context.Context) error { return client.Rebuild(c, app.Ref()) })
			return
		}
		run(w, r, app.Ref(), "deploy", func(c context.Context) error { return client.Install(c, app.Ref(), body.Image) })
	})

	mux.HandleFunc("POST /api/apps/{name}/rename", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		var body struct {
			To string `json:"to"`
		}
		if err := decodeBody(r, 4096, &body); err != nil {
			badBody(w, r, err)
			return
		}
		if !swarm.ValidAppName(body.To) {
			writeError(w, r, http.StatusBadRequest, "err.invalidAppName")
			return
		}
		if exists, _ := appExists(r.Context(), monitor, body.To); exists {
			writeError(w, r, http.StatusConflict, "err.appExists")
			return
		}
		// O nome novo pode ser o de uma app removida há pouco (ver Added).
		for _, e := range app.Envs {
			monitor.Added(swarm.Ref{App: body.To, Env: e.Name})
		}
		if actions.busy(app.Name) || actions.busy(body.To) {
			writeError(w, r, http.StatusConflict, "err.actionRunning")
			return
		}
		// O que houver guardado no nome novo (rename anterior que falhou, app
		// removida) não é desta app.
		actions.dropApp(body.To)
		run(w, r, app.Ref(), "rename", func(c context.Context) error {
			// A ação segue para o nome novo: a UI acompanha por ele.
			to := swarm.Ref{App: body.To, Env: app.Env}
			actions.alias(app.Ref(), to)
			err := client.Rename(c, app.Name, body.To)
			if err == nil {
				actions.dropApp(app.Name)
				// O nome antigo some na hora (e o cache dele junto).
				monitor.Remove(app.Name, serviceIDs(app)...)
				users.appRenamed(app.Name, body.To)
			}
			return err
		})
	})

	mux.HandleFunc("POST /api/apps/{name}/{action}", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		action := r.PathValue("action")
		switch action {
		case "start", "stop", "restart":
		default:
			writeError(w, r, http.StatusNotFound, "err.unknownAction")
			return
		}
		run(w, r, app.Ref(), action, func(c context.Context) error { return client.PsAction(c, app.Ref(), action) })
	})

	mux.HandleFunc("DELETE /api/apps/{name}", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		// Confirmação explícita: o corpo precisa repetir o nome da app.
		var body struct {
			Confirm string `json:"confirm"`
		}
		if err := decodeBody(r, 4096, &body); err != nil {
			badBody(w, r, err)
			return
		}
		if body.Confirm != app.Name {
			writeError(w, r, http.StatusBadRequest, "err.confirmMismatch")
			return
		}
		// Vale para a app inteira: nenhum ambiente pode estar no meio de uma ação.
		if actions.busy(app.Name) {
			writeError(w, r, http.StatusConflict, "err.actionRunning")
			return
		}
		run(w, r, app.Ref(), "destroy", func(c context.Context) error {
			err := client.Destroy(c, app.Name)
			if err == nil {
				// Some da lista na hora (SSE inclusive), antes de a ação
				// terminar: quem a consulta já não acha a app.
				monitor.Remove(app.Name, serviceIDs(app)...)
				actions.dropApp(app.Name)
				users.appRemoved(app.Name)
			}
			return err
		})
	})

	mux.HandleFunc("GET /api/apps/{name}/builds/{id}/log", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		log, err := client.BuildLog(app.Ref(), r.PathValue("id"))
		if err != nil {
			writeError(w, r, http.StatusNotFound, "err.logNotFound")
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, log)
	})

	// Log persistido (de todas as versões da app) + ao vivo. O lookup é a
	// única porta de entrada de toda leitura de log: na fase multiusuário, a
	// permissão conferida ali vale para o histórico e para o ao vivo.
	mux.HandleFunc("GET /api/apps/{name}/logs", func(w http.ResponseWriter, r *http.Request) {
		app, ok := lookup(w, r)
		if !ok {
			return
		}
		// Cliente HTTP comum (sem EventSource), ?lines=N ou ?before=<cursor>:
		// uma página em JSON, sem streaming.
		if q := r.URL.Query(); q.Has("lines") || q.Has("before") || !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			logsSnapshot(w, r, client.LogView, app.Ref())
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, msg(r, "err.streamingUnsupported"), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		flusher.Flush()

		// O acesso é reconferido enquanto o stream durar: usuário removido ou
		// app tirada dele cortam os logs.
		watched, stopWatch := users.watchAccess(r)
		defer stopWatch()
		// Primeiro o evento history (última página persistida, política e
		// espaço usado), depois uma mensagem por linha nova.
		send := func(event string, v any) {
			data, _ := json.Marshal(v)
			fmt.Fprintf(w, "%sdata: %s\n\n", event, data)
			flusher.Flush()
		}
		fctx, stopFollow := context.WithCancel(watched)
		defer stopFollow()
		defer context.AfterFunc(ctx, stopFollow)()
		err := client.FollowLogs(fctx, app.Ref(), defaultLogTop,
			func(v swarm.LogView) { send("event: history\n", v) },
			func(l swarm.LogLine) { send("", l) })
		switch {
		case ctx.Err() != nil && r.Context().Err() == nil:
			send("event: shutdown\n", msgLang(requestLang(r), "note.shuttingDown"))
		case watched.Err() != nil: // cliente saiu ou perdeu o acesso: só corta
		case err != nil:
			send("event: failure\n", errMsg(requestLang(r), err))
		}
	})

	// Política de retenção dos logs (idade e tamanho máximos): global em
	// /api/logs/policy, própria do ambiente em /api/apps/{name}/logs/policy.
	// CLI no servidor (dokk logs policy), API e MCP, sem tela na UI. Só admin
	// (routePolicy).
	logPolicy := func(w http.ResponseWriter, r *http.Request, ref swarm.Ref) {
		var info swarm.LogPolicyInfo
		var err error
		switch r.Method {
		case http.MethodPut:
			var body struct {
				MaxAge  string `json:"maxAge"`
				MaxSize string `json:"maxSize"`
			}
			if err := decodeBody(r, 4096, &body); err != nil {
				badBody(w, r, err)
				return
			}
			var p swarm.LogPolicy
			if body.MaxAge != "" {
				p.MaxAgeSeconds, err = swarm.ParseLogAge(body.MaxAge)
			}
			if err == nil && body.MaxSize != "" {
				p.MaxSizeBytes, err = swarm.ParseLogSize(body.MaxSize)
			}
			if err == nil {
				info, err = client.SetLogPolicy(ref, p)
			}
		case http.MethodDelete:
			info, err = client.ResetLogPolicy(ref)
		default:
			info, err = client.LogPolicy(ref)
		}
		if err != nil {
			writeErr(w, r, err)
			return
		}
		if r.Method != http.MethodGet {
			go client.PruneLogs() // a política nova vale já
		}
		writeJSON(w, http.StatusOK, info)
	}
	hostPolicy := func(w http.ResponseWriter, r *http.Request) { logPolicy(w, r, swarm.Ref{}) }
	appPolicy := func(w http.ResponseWriter, r *http.Request) {
		if app, ok := lookup(w, r); ok {
			logPolicy(w, r, app.Ref())
		}
	}
	mux.HandleFunc("GET /api/logs/policy", hostPolicy)
	mux.HandleFunc("PUT /api/logs/policy", hostPolicy)
	mux.HandleFunc("DELETE /api/logs/policy", hostPolicy)
	mux.HandleFunc("GET /api/apps/{name}/logs/policy", appPolicy)
	mux.HandleFunc("PUT /api/apps/{name}/logs/policy", appPolicy)
	mux.HandleFunc("DELETE /api/apps/{name}/logs/policy", appPolicy)
}

// appLookup resolve {name} e ?env= (padrão prod) contra as apps conhecidas e
// já responde o erro: 400 ambiente inválido, 404 app ou ambiente inexistente.
type appLookup func(w http.ResponseWriter, r *http.Request) (swarm.AppWithHistory, bool)

// lookupApp é o único lugar que lê o ambiente da requisição. O nome vira
// argumento de comando, então nunca repassamos algo que não seja uma app real.
func lookupApp(m *swarm.Monitor) appLookup {
	return func(w http.ResponseWriter, r *http.Request) (swarm.AppWithHistory, bool) {
		env := r.URL.Query().Get("env")
		if env == "" {
			env = swarm.DefaultEnv
		}
		if !swarm.ValidEnvName(env) {
			writeError(w, r, http.StatusBadRequest, "err.invalidEnvName")
			return swarm.AppWithHistory{}, false
		}
		app, ok, err := m.App(r.Context(), r.PathValue("name"), env)
		switch {
		case err != nil:
			writeErr(w, r, err)
		case !ok:
			writeError(w, r, http.StatusNotFound, "err.appNotFound")
		}
		return app, err == nil && ok
	}
}

// appExists: a app tem algum ambiente (não precisa ter prod).
func appExists(ctx context.Context, m *swarm.Monitor, name string) (bool, error) {
	_, ok, err := m.App(ctx, name, swarm.DefaultEnv)
	var nf *swarm.EnvNotFoundError
	if errors.As(err, &nf) {
		return true, nil
	}
	return ok, err
}

// serviceIDs: os serviços dos ambientes da app, como a requisição os viu.
func serviceIDs(app swarm.AppWithHistory) []string {
	ids := make([]string, len(app.Envs))
	for i, e := range app.Envs {
		ids[i] = e.ServiceID
	}
	return ids
}

// uiHandler serve a UI embutida. Arquivos reais (src, assets, node_modules)
// vão pelo FileServer; qualquer outro caminho é rota da SPA ("/apps/foo",
// "/registries"...) e recebe o index.html, para que links diretos e o F5
// funcionem — o router do cliente decide a tela (inclusive o 404). Ficam de
// fora /api/* desconhecido, diretórios (sem listagem) e arquivo inexistente
// dentro de src/, assets/, node_modules/ ou na raiz com extensão
// ("/favicon.ico"), que respondem 404 de verdade em vez de HTML — senão um
// módulo JS faltando viraria HTML. Rota com ponto ("/apps/meu.app")
// continua indo para o index.
func uiHandler(ui fs.FS) http.Handler {
	static := http.FileServerFS(ui)
	index, err := fs.ReadFile(ui, "index.html")
	if err != nil {
		log.Fatalf("ui: %v", err)
	}
	// Com -base-path, as referências absolutas do HTML ganham o prefixo.
	index = withBaseHTML(index, basePath)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Os arquivos embutidos não têm data de modificação; sem no-cache o
		// navegador pode misturar módulos JS antigos e novos depois de um deploy.
		w.Header().Set("Cache-Control", "no-cache")
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p != "" {
			if st, err := fs.Stat(ui, p); err == nil && !st.IsDir() {
				if strings.HasSuffix(p, ".webmanifest") {
					w.Header().Set("Content-Type", "application/manifest+json")
					if basePath != "" {
						if b, err := fs.ReadFile(ui, p); err == nil {
							w.Write(withBaseManifest(b, basePath))
							return
						}
					}
				}
				static.ServeHTTP(w, r)
				return
			}
			top, _, nested := strings.Cut(p, "/")
			staticDir := false
			if st, err := fs.Stat(ui, top); err == nil && st.IsDir() {
				staticDir = true
			}
			if top == "api" || staticDir || (!nested && path.Ext(p) != "") {
				http.NotFound(w, r)
				return
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(index)
	})
}

// decodeBody lê o corpo JSON recusando campo desconhecido: um "environment"
// no lugar de "env" não pode cair em prod calado. Corpo vazio vale {}.
func decodeBody(r *http.Request, limit int64, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil && err != io.EOF {
		return err
	}
	return nil
}

// badBody responde 400; campo desconhecido sai com o nome dele.
func badBody(w http.ResponseWriter, r *http.Request, err error) {
	text := msg(r, "err.invalidBody")
	if f, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		text += ": " + msg(r, "err.unknownField", f)
	}
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": text})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// sameOrigin barra requisições que mudam estado vindas de outro site: só o
// fetch da própria UI manda o cabeçalho X-Dokk (um form externo não consegue).
func sameOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Com Bearer não há risco de CSRF (o navegador não manda esse
		// cabeçalho sozinho), e a auth ignora o cookie nesse caso.
		_, hasBearer := bearer(r)
		// O token endpoint do OAuth é chamado por clientes nativos e não usa
		// cookie: não há o que forjar.
		hasBearer = hasBearer || r.URL.Path == "/oauth/token"
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !hasBearer && r.Header.Get("X-Dokk") != "1" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// envBool: "1", "true", "yes", "on" (sem diferenciar maiúsculas) ligam.
func envBool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}
