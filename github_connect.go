package main

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dokk/swarm"
)

// "Conectar GitHub" dentro da app: o botão leva ao GitHub na mesma aba
// (manifest → criar a App → instalar, ou direto a instalar) e o setup_url
// volta para a app, onde o repo novo é vinculado. O que o dokk guarda no
// meio, em memória, por sessão do navegador:
//   - o state (aleatório de 160 bits, só o servidor o conhece, o que o torna
//     tão infalsificável quanto um assinado): uso único, 10 min, preso ao
//     cookie de sessão; vai em installations/new?state= e volta no setup_url;
//   - o retorno pendente da sessão (uma app+env), de uso único também, que
//     vale quando o GitHub não devolve o state (a doc dele não promete);
//   - os repos novos a escolher, quando a volta traz mais de um.

const connectTTL = manifestStateTTL

type connectFlow struct {
	session  string
	app, env string
	before   map[string]bool // repos acessíveis antes de sair
	exp      time.Time
}

type connectChoice struct {
	repos []ghRepo
	exp   time.Time
}

type connectState struct {
	mu      sync.Mutex
	states  map[string]*connectFlow // state → fluxo
	pending map[string]*connectFlow // sessão → fluxo (o último que ela começou)
	choices map[string]connectChoice
	logged  atomic.Bool
}

func newConnectState() connectState {
	return connectState{states: map[string]*connectFlow{}, pending: map[string]*connectFlow{}, choices: map[string]connectChoice{}}
}

// start guarda o fluxo e devolve o state dele.
func (c *connectState) start(r *http.Request, now time.Time, app, env string, before map[string]bool) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, v := range c.states {
		if now.After(v.exp) {
			delete(c.states, k)
		}
	}
	for k, v := range c.pending {
		if now.After(v.exp) {
			delete(c.pending, k)
		}
	}
	fl := &connectFlow{session: sessionHash(r), app: app, env: env, before: before, exp: now.Add(connectTTL)}
	state := randomHex(20)
	c.states[state] = fl
	c.pending[fl.session] = fl
	return state
}

// take consome o fluxo (uso único). Com state, só vale o do state (inválido,
// de outra sessão ou já usado: recusa); sem state, o pendente da sessão.
func (c *connectState) take(r *http.Request, now time.Time, state string) *connectFlow {
	sess := sessionHash(r)
	c.mu.Lock()
	defer c.mu.Unlock()
	var fl *connectFlow
	if state != "" {
		fl = c.states[state]
		delete(c.states, state)
	} else {
		fl = c.pending[sess]
	}
	if fl == nil || sess == "" || fl.session != sess || now.After(fl.exp) {
		return nil
	}
	// Um fluxo gasta as duas pontas: o state velho não revive o pendente.
	delete(c.pending, sess)
	for k, v := range c.states {
		if v == fl {
			delete(c.states, k)
		}
	}
	return fl
}

func (c *connectState) setChoice(r *http.Request, now time.Time, app string, repos []ghRepo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.choices[sessionHash(r)+"\x00"+app] = connectChoice{repos, now.Add(connectTTL)}
}

func (c *connectState) choice(r *http.Request, now time.Time, app string) []ghRepo {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := sessionHash(r) + "\x00" + app
	ch, ok := c.choices[k]
	if !ok || now.After(ch.exp) {
		delete(c.choices, k)
		return nil
	}
	return ch.repos
}

func (c *connectState) clearChoice(r *http.Request, app string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.choices, sessionHash(r)+"\x00"+app)
}

func randomHex(n int) string { return hex.EncodeToString(randomBytes(n)) }

// installURL: a página de instalação (ou de atualização, se já instalada) da
// App, com o state que o GitHub devolve no setup_url.
func (m *manifestFlow) installURL(slug, state string) string {
	return m.webBase + "/apps/" + slug + "/installations/new?state=" + url.QueryEscape(state)
}

// returnTo: de volta à app (ou a Configurações, sem app), com o resultado.
func (m *manifestFlow) returnTo(app, env, result string, extra ...string) string {
	if app == "" {
		return panelPath("/settings?github=" + result)
	}
	q := url.Values{"github": {result}}
	if env != "" && env != "prod" {
		q.Set("env", env)
	}
	for i := 0; i+1 < len(extra); i += 2 {
		q.Set(extra[i], extra[i+1])
	}
	return panelPath("/apps/" + url.PathEscape(app) + "?" + q.Encode())
}

func repoSet(list []ghRepo) map[string]bool {
	out := map[string]bool{}
	for _, r := range list {
		out[strings.ToLower(r.FullName)] = true
	}
	return out
}

// repoOwner: a outra app a que o repo (do provedor) já está vinculado, ou "".
// O doc de vínculos é um só para GitHub e GitLab; sem provedor é GitHub.
func (g *github) repoOwner(provider, repo, except string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	for app, l := range g.links {
		lp := cmp.Or(l.Provider, providerGitHub)
		if app != except && lp == provider && strings.EqualFold(l.Repo, repo) {
			return app
		}
	}
	return ""
}

// linkRepo vincula a app ao repo do GitHub, mantendo o formato de tag.
func (m *manifestFlow) linkRepo(app, repo string) error {
	return m.g.setLink(app, providerGitHub, repo, m.g.link(app).TagFormat)
}

func connectRoutes(mux *http.ServeMux, m *manifestFlow, appExists func(context.Context, string) (bool, error)) {
	g := m.g
	app := func(w http.ResponseWriter, r *http.Request) (string, bool) {
		name := r.PathValue("name")
		ok, err := appExists(r.Context(), name)
		switch {
		case err != nil:
			writeErr(w, r, err)
		case !ok:
			writeError(w, r, http.StatusNotFound, "err.appNotFound")
		}
		return name, err == nil && ok
	}
	installLink := func() string {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.cfg.Slug == "" {
			return ""
		}
		return m.webBase + "/apps/" + g.cfg.Slug + "/installations/new"
	}

	// O que o cartão da app precisa: App pronta?, quem pode configurá-la e os
	// repos a escolher depois da volta.
	mux.HandleFunc("GET /api/apps/{name}/github/connect", func(w http.ResponseWriter, r *http.Request) {
		name, ok := app(w, r)
		if !ok {
			return
		}
		choices := m.conn.choice(r, g.now(), name)
		if choices == nil {
			choices = []ghRepo{}
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"configured": g.configured(), "canSetup": userOf(r).admin(), "installUrl": installLink(), "choices": choices})
	})

	// Começa o fluxo: devolve para onde o navegador vai (a instalação, se a
	// App já existe; senão o manifest, que só um admin cria).
	mux.HandleFunc("POST /api/apps/{name}/github/connect", func(w http.ResponseWriter, r *http.Request) {
		if _, has := bearer(r); has || !m.a.cookieLoggedIn(r) {
			writeError(w, r, http.StatusForbidden, "err.cookieRequired")
			return
		}
		name, ok := app(w, r)
		if !ok {
			return
		}
		var body struct {
			Env string `json:"env"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body); err != nil && err != io.EOF {
			writeError(w, r, http.StatusBadRequest, "err.invalidBody")
			return
		}
		env := strings.TrimSpace(body.Env)
		if env != "" && !swarm.ValidEnvName(env) {
			writeError(w, r, http.StatusBadRequest, "err.invalidBody")
			return
		}
		if g.configured() {
			before := map[string]bool{}
			if list, err := g.repos(r.Context()); err == nil {
				before = repoSet(list)
			}
			g.mu.Lock()
			slug := g.cfg.Slug
			g.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]string{"mode": "install", "url": m.installURL(slug, m.conn.start(r, g.now(), name, env, before))})
			return
		}
		if !userOf(r).admin() {
			writeError(w, r, http.StatusForbidden, "err.githubAdminNeeded")
			return
		}
		manifest, _ := json.Marshal(manifestFor(panelURL(r)))
		writeJSON(w, http.StatusOK, map[string]string{"mode": "manifest", "action": m.webBase + "/settings/apps/new?state=" + m.newState(r, name, env), "manifest": string(manifest)})
	})

	// setup_url da App: o GitHub volta aqui depois de instalar ou atualizar.
	mux.HandleFunc("GET /github/installed", func(w http.ResponseWriter, r *http.Request) {
		if !m.a.cookieLoggedIn(r) { // o GitHub chega aqui como navegação: login, não JSON
			http.Redirect(w, r, panelPath("/login"), http.StatusFound)
			return
		}
		q := r.URL.Query()
		if m.conn.logged.CompareAndSwap(false, true) {
			// A primeira chamada real: o que o GitHub manda varia e a doc dele
			// não é firme. Só os nomes dos parâmetros e o formato; nada de valor.
			keys := make([]string, 0, len(q))
			for k := range q {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			log.Printf("github: primeira chamada ao setup_url: parâmetros=%v state=%t setup_action=%q", keys, q.Get("state") != "", q.Get("setup_action"))
		}
		fl := m.conn.take(r, g.now(), q.Get("state"))
		if fl == nil {
			if q.Get("state") != "" {
				http.Redirect(w, r, panelPath("/settings?github=state"), http.StatusFound) // state velho, reusado ou de outra sessão
				return
			}
			http.Redirect(w, r, panelPath("/settings?github=installed"), http.StatusFound) // instalação sem fluxo da app
			return
		}
		// Quem volta tem de poder operar a app (a permissão pode ter mudado).
		if u := userOf(r); u == nil || u.level(fl.app) != levelOperate {
			http.Redirect(w, r, panelPath("/"), http.StatusFound)
			return
		}
		if q.Get("setup_action") == "request" { // instalação pedida a um dono de organização
			http.Redirect(w, r, m.returnTo(fl.app, fl.env, "pending"), http.StatusFound)
			return
		}
		list, err := g.repos(r.Context())
		if err != nil {
			http.Redirect(w, r, m.returnTo(fl.app, fl.env, "error"), http.StatusFound)
			return
		}
		var fresh []ghRepo
		taken := false
		for _, x := range list {
			if fl.before[strings.ToLower(x.FullName)] {
				continue
			}
			if g.repoOwner(providerGitHub, x.FullName, fl.app) != "" { // já é de outra app: não vincula sozinho
				taken = true
				continue
			}
			fresh = append(fresh, x)
		}
		switch {
		case len(fresh) == 0 && taken:
			http.Redirect(w, r, m.returnTo(fl.app, fl.env, "taken"), http.StatusFound)
		case len(fresh) == 0:
			http.Redirect(w, r, m.returnTo(fl.app, fl.env, "none"), http.StatusFound)
		case len(fresh) == 1:
			if err := m.linkRepo(fl.app, fresh[0].FullName); err != nil {
				http.Redirect(w, r, m.returnTo(fl.app, fl.env, "error"), http.StatusFound)
				return
			}
			http.Redirect(w, r, m.returnTo(fl.app, fl.env, "linked", "repo", fresh[0].FullName), http.StatusFound)
		default:
			m.conn.setChoice(r, g.now(), fl.app, fresh)
			http.Redirect(w, r, m.returnTo(fl.app, fl.env, "choose"), http.StatusFound)
		}
	})

	// Vincula a app a um repo que a App já enxerga: o que a lista de escolha
	// do navegador, a CLI e o MCP usam (operar a app basta).
	mux.HandleFunc("POST /api/apps/{name}/github/link", func(w http.ResponseWriter, r *http.Request) {
		name, ok := app(w, r)
		if !ok {
			return
		}
		var body struct {
			Repo  string `json:"repo"`
			Force bool   `json:"force"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
			writeError(w, r, http.StatusBadRequest, "err.invalidBody")
			return
		}
		repo := strings.Trim(strings.TrimSuffix(strings.TrimSpace(body.Repo), ".git"), "/")
		repo = strings.TrimPrefix(repo, "https://github.com/")
		if !repoRe.MatchString(repo) || strings.Contains(repo, "..") {
			writeError(w, r, http.StatusBadRequest, "err.invalidRepo")
			return
		}
		if !g.configured() {
			writeError(w, r, http.StatusBadRequest, "err.githubNotConfigured")
			return
		}
		// Um repo de outra app só com force, e force é do admin: quem opera X
		// não toma o repo de Y (e não descobre o nome de Y se não o enxerga).
		if other := g.repoOwner(providerGitHub, repo, name); other != "" && !strings.EqualFold(g.link(name).Repo, repo) {
			u := userOf(r)
			switch {
			case body.Force && !u.admin():
				writeError(w, r, http.StatusForbidden, "err.forbidden")
				return
			case !body.Force && u.level(other) != "":
				writeError(w, r, http.StatusConflict, "err.repoLinked", repo, other)
				return
			case !body.Force:
				writeError(w, r, http.StatusConflict, "err.repoLinkedAnon", repo)
				return
			}
		}
		if err := g.access(r.Context(), repo); err != nil {
			if ghStatus(err) == http.StatusNotFound {
				writeError(w, r, http.StatusBadRequest, "err.githubRepoNotAccessible", repo, installLink())
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		if err := m.linkRepo(name, repo); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		m.conn.clearChoice(r, name)
		writeJSON(w, http.StatusOK, map[string]any{"provider": providerGitHub, "repo": repo, "installed": true, "tagFormat": g.link(name).TagFormat})
	})
}
