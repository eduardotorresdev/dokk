package main

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"dokk/swarm"
)

// Quem pode o quê. Este arquivo é o ÚNICO lugar que decide o acesso a uma
// rota: o middleware consulta routePolicy pelo padrão que o mux casou. Rota
// fora do mapa é só de admin (e o teste de rotas cobra a entrada de toda rota
// registrada). Os handlers só usam userOf para recortar o que devolvem
// (lista de apps, valores de variáveis, vínculos com outras apps).
type access int

const (
	accPublic     access = iota + 1 // sem login
	accAuth                         // qualquer usuário logado
	accAppView                      // membro com a app {name} liberada (ver ou operar)
	accAppOperate                   // membro com operar na app {name}
	accAdmin                        // só admin
)

// App não liberada para o membro é invisível: 404 igual ao de app que não
// existe. Liberada mas com nível insuficiente (ou rota de admin): 403.
var routePolicy = map[string]access{
	"GET /": accPublic, // arquivos da UI; ela mesma manda para o login

	"POST /api/setup":         accPublic,
	"POST /api/login":         accPublic,
	"POST /api/logout":        accPublic,
	"GET /api/session":        accPublic,
	"POST /api/invite/check":  accPublic, // quem tem o link do convite
	"POST /api/invite/accept": accPublic,

	"GET /.well-known/oauth-authorization-server": accPublic,
	"GET /oauth/authorize":                        accPublic, // a SPA mostra o consentimento
	"POST /oauth/token":                           accPublic, // troca o code (PKCE) pelo token
	"POST /oauth/authorize":                       accAuth,

	"GET /api/host":           accAuth,
	"GET /api/apps":           accAuth, // só as apps liberadas
	"GET /api/events":         accAuth, // idem, a cada evento
	"GET /api/networks":       accAuth, // só redes e apps liberadas
	"PUT /api/password":       accAuth,
	"GET /api/tokens":         accAuth, // cada um os seus
	"POST /api/tokens":        accAuth,
	"DELETE /api/tokens/{id}": accAuth,

	"GET /api/apps/{name}":                  accAppView,
	"GET /api/apps/{name}/config":           accAppView, // só os nomes; valores com operar
	"GET /api/apps/{name}/versions":         accAppView,
	"GET /api/apps/{name}/releases":         accAppView,
	"GET /api/apps/{name}/builds/{id}/log":  accAppView,
	"GET /api/apps/{name}/logs":             accAppView,
	"PUT /api/apps/{name}/port-timeout":     accAppOperate,
	"GET /api/logs/policy":                  accAdmin,
	"PUT /api/logs/policy":                  accAdmin,
	"DELETE /api/logs/policy":               accAdmin,
	"GET /api/apps/{name}/logs/policy":      accAdmin,
	"PUT /api/apps/{name}/logs/policy":      accAdmin,
	"DELETE /api/apps/{name}/logs/policy":   accAdmin,
	"GET /api/apps/{name}/repo":             accAppView,
	"GET /api/apps/{name}/repo/releases":    accAppView,
	"GET /api/apps/{name}/github":           accAppView,
	"GET /api/apps/{name}/github/releases":  accAppView,
	"PUT /api/apps/{name}/config/{key}":     accAppOperate,
	"DELETE /api/apps/{name}/config/{key}":  accAppOperate,
	"POST /api/apps/{name}/rollback":        accAppOperate,
	"POST /api/apps/{name}/install":         accAppOperate,
	"POST /api/apps/{name}/deploy":          accAppOperate,
	"POST /api/apps/{name}/{action}":        accAppOperate, // start, stop, restart
	"POST /api/apps/{name}/exec":            accAppOperate,
	"PUT /api/apps/{name}/domains":          accAppOperate,
	"PUT /api/apps/{name}/port":             accAppOperate,
	"POST /api/apps/{name}/repo/releases":   accAppOperate,
	"POST /api/apps/{name}/github/releases": accAppOperate,

	// Topologia e configuração da instalação: membro não mexe.
	"POST /api/apps":                       accAdmin,
	"DELETE /api/apps/{name}":              accAdmin,
	"POST /api/apps/{name}/rename":         accAdmin,
	"POST /api/apps/{name}/envs":           accAdmin,
	"DELETE /api/apps/{name}/envs/{env}":   accAdmin,
	"PUT /api/apps/{name}/mounts":          accAdmin,
	"GET /api/apps/{name}/cert":            accAdmin,
	"PUT /api/apps/{name}/cert":            accAdmin,
	"DELETE /api/apps/{name}/cert":         accAdmin,
	"PUT /api/apps/{name}/repo":            accAdmin,
	"DELETE /api/apps/{name}/repo":         accAdmin,
	"PUT /api/apps/{name}/github":          accAdmin,
	"DELETE /api/apps/{name}/github":       accAdmin,
	"POST /api/networks":                   accAdmin,
	"DELETE /api/networks/{name}":          accAdmin,
	"POST /api/networks/{name}/connect":    accAdmin,
	"POST /api/networks/{name}/disconnect": accAdmin,
	"GET /api/registries":                  accAdmin,
	"POST /api/registries":                 accAdmin,
	"DELETE /api/registries":               accAdmin,
	"PUT /api/prefs":                       accAdmin,
	"GET /api/onboarding":                  accAdmin,
	"POST /api/onboarding/install":         accAdmin,
	"POST /api/onboarding/configure":       accAdmin,
	"GET /api/onboarding/job":              accAdmin,
	"POST /api/onboarding/done":            accAdmin,
	"GET /api/repos":                       accAdmin,
	"GET /api/github":                      accAdmin,
	"PUT /api/github":                      accAdmin,
	"POST /api/github/manifest":            accAdmin,
	"GET /api/github/repos":                accAdmin,
	"GET /github/callback":                 accAdmin,
	"GET /github/installed":                accAdmin,
	"GET /api/gitlab":                      accAdmin,
	"PUT /api/gitlab":                      accAdmin,
	"POST /api/gitlab/connect":             accAdmin,
	"DELETE /api/gitlab/connection":        accAdmin,
	"GET /api/gitlab/repos":                accAdmin,
	"GET /gitlab/callback":                 accAdmin,
	"GET /api/users":                       accAdmin,
	"PUT /api/users/{id}":                  accAdmin,
	"DELETE /api/users/{id}":               accAdmin,
	"POST /api/invites":                    accAdmin,
	"DELETE /api/invites/{id}":             accAdmin,
}

type userKey struct{}

// userOf é o usuário que o middleware identificou (nil fora dele: quem
// recorta por usuário trata nil como "não vê nada").
func userOf(r *http.Request) *user {
	u, _ := r.Context().Value(userKey{}).(*user)
	return u
}

func withUser(r *http.Request, u *user) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), userKey{}, u))
}

// routeApp lê o {name} do caminho pelo padrão casado (o PathValue do mux só
// existe dentro do handler), com o mesmo unescape por segmento que ele faz.
func routeApp(pattern string, r *http.Request) string {
	_, p, _ := strings.Cut(pattern, " ")
	path := strings.Split(r.URL.EscapedPath(), "/")
	for i, seg := range strings.Split(p, "/") {
		if seg == "{name}" && i < len(path) {
			name, _ := url.PathUnescape(path[i])
			return name
		}
	}
	return ""
}

// middleware identifica o usuário e aplica routePolicy antes de qualquer
// handler.
func (a *auth) middleware(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pattern := mux.Handler(r)
		need, ok := routePolicy[pattern]
		api := strings.HasPrefix(r.URL.Path, "/api/")
		switch {
		case ok:
		case pattern == "" && !api:
			need = accPublic // nenhuma rota casa: o 404/405 é do mux
		default:
			need = accAdmin
		}
		u := a.identify(r)
		if u != nil {
			r = withUser(r, u)
		}
		switch {
		case need == accPublic:
		case u == nil:
			// Volta do GitHub/GitLab com a sessão vencida: login, não JSON.
			if !api && r.Method == http.MethodGet {
				http.Redirect(w, r, panelPath("/login"), http.StatusFound)
				return
			}
			writeError(w, r, http.StatusUnauthorized, "err.unauthenticated")
			return
		case need == accAuth, u.admin():
		case need == accAdmin:
			writeError(w, r, http.StatusForbidden, "err.forbidden")
			return
		default:
			level := u.level(routeApp(pattern, r))
			if level == "" {
				writeError(w, r, http.StatusNotFound, "err.appNotFound")
				return
			}
			if need == accAppOperate && level != levelOperate {
				writeError(w, r, http.StatusForbidden, "err.forbidden")
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

// visibleApps recorta a lista de apps para o usuário.
func visibleApps(u *user, apps []swarm.AppWithHistory) []swarm.AppWithHistory {
	out := []swarm.AppWithHistory{}
	for _, app := range apps {
		if u.level(app.Name) != "" {
			out = append(out, app)
		}
	}
	return out
}

// visibleDetail tira dos vínculos as apps que o usuário não enxerga: uma app
// liberada não revela o nome de outra que não é.
func visibleDetail(u *user, d swarm.Detail) swarm.Detail {
	hidden := func(l swarm.Link) bool { return u.level(l.App) == "" }
	d.Services = slices.DeleteFunc(slices.Clone(d.Services), hidden)
	d.UsedBy = slices.DeleteFunc(slices.Clone(d.UsedBy), hidden)
	return d
}

// visibleNetworks: admin vê todas; membro, só as redes das apps liberadas e,
// nelas, só essas apps.
func visibleNetworks(u *user, list []swarm.Network) []swarm.Network {
	if u.admin() {
		return list
	}
	out := []swarm.Network{}
	for _, n := range list {
		n.Apps = slices.DeleteFunc(slices.Clone(n.Apps), func(e swarm.EnvRef) bool { return u.level(e.App) == "" })
		if len(n.Apps) > 0 {
			out = append(out, n)
		}
	}
	return out
}

// configNames esconde os valores das variáveis de quem só pode ver.
func configNames(vars map[string]string) map[string]*string {
	out := map[string]*string{}
	for k := range vars {
		out[k] = nil
	}
	return out
}
