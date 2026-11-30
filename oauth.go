package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sync"
	"time"
)

// OAuth 2.1 com PKCE para clientes nativos (RFC 8252): só redirect de
// loopback, só S256, cliente público (sem segredo). Cada login abre uma
// sessão (tokens.go) com o escopo escolhido no consentimento: access de 1 h e
// refresh rotativo de uso único, revogável em Configurações. Os codes ficam
// só em memória.

const codeTTL = 60 * time.Second

var (
	clientIDRe  = regexp.MustCompile(`^[\x21-\x7e][\x20-\x7e]{0,99}$`)
	challengeRe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)       // base64url(sha256) sem padding
	verifierRe  = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`) // RFC 7636
)

type authCode struct {
	clientID, redirect, challenge string
	exp                           time.Time
	owner                         string // id do usuário que consentiu: a sessão é dele
	scope                         tokenScope
}

type oauthServer struct {
	auth  *auth
	mu    sync.Mutex
	codes map[string]authCode
	now   func() time.Time
}

// authzParams são os parâmetros da autorização, validados.
type authzParams struct {
	ClientID    string `json:"client_id"`
	RedirectURI string `json:"redirect_uri"`
	Challenge   string `json:"code_challenge"`
	Method      string `json:"code_challenge_method"`
	State       string `json:"state"`
	Type        string `json:"response_type"`
	Scope       string `json:"scope"` // o que o cliente pede: "read operate admin app:<nome>…"
}

// loopbackRedirect: http://127.0.0.1|localhost|[::1]:<porta>/…, sem userinfo
// nem fragmento.
func loopbackRedirect(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return false
	}
	switch h := u.Hostname(); h {
	case "localhost":
		return true
	default:
		ip := net.ParseIP(h)
		return ip != nil && ip.IsLoopback()
	}
}

// validate devolve a chave de erro ("" = ok). redirectOK diz se o redirect
// já foi validado (só então dá para devolver erro para ele).
func (p authzParams) validate() (key string, redirectOK bool) {
	if !clientIDRe.MatchString(p.ClientID) {
		return "err.oauthClientID", false
	}
	if !loopbackRedirect(p.RedirectURI) {
		return "err.oauthRedirect", false
	}
	if p.Type != "code" {
		return "err.oauthResponseType", true
	}
	if p.Method != "S256" || !challengeRe.MatchString(p.Challenge) {
		return "err.oauthChallenge", true
	}
	if len(p.State) > 512 {
		return "err.oauthState", true
	}
	if _, ok := parseOAuthScope(p.Scope); !ok || len(p.Scope) > 4096 {
		return "err.oauthScope", true
	}
	return "", true
}

func paramsFrom(q url.Values) authzParams {
	return authzParams{ClientID: q.Get("client_id"), RedirectURI: q.Get("redirect_uri"), Challenge: q.Get("code_challenge"),
		Method: q.Get("code_challenge_method"), State: q.Get("state"), Type: q.Get("response_type"), Scope: q.Get("scope")}
}

// withQuery acrescenta parâmetros à query do redirect (mantendo os dele).
func withQuery(raw string, kv ...string) string {
	u, _ := url.Parse(raw)
	q := u.Query()
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] != "" || kv[i] != "state" {
			q.Set(kv[i], kv[i+1])
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// requestScheme é "https" quando a conexão é TLS (ou o proxy confiável diz
// que era); senão "http".
func requestScheme(r *http.Request) string {
	if r.TLS != nil || forwarded(r, "X-Forwarded-Proto") == "https" {
		return "https"
	}
	return "http"
}

// publicOrigin é a origem como o cliente vê: o Host e o TLS da própria
// requisição, ou os X-Forwarded-* vindos de um proxy confiável (proxy.go).
func publicOrigin(r *http.Request) string {
	host := r.Host
	if h := forwarded(r, "X-Forwarded-Host"); h != "" {
		host = h
	}
	return requestScheme(r) + "://" + host
}

// Página de erro do /oauth/authorize na identidade do dokk (usa os tokens e
// a fonte do painel; o servidor tem os assets).
var oauthErrorPage = template.Must(template.New("e").Parse(`<!doctype html>
<html lang="{{.Lang}}">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}} - dokk</title>
<link rel="icon" href="{{.Base}}/assets/favicon.svg" type="image/svg+xml">
<link rel="preconnect" href="https://fonts.gstatic.com" crossorigin>
<link rel="stylesheet" href="https://fonts.googleapis.com/css2?family=Geist:wght@400;500;600;700&family=Geist+Mono:wght@400;500&display=swap">
<link rel="stylesheet" href="{{.Base}}/src/style.css">
</head>
<body class="oauth-status-body">
<main class="oauth-status">
<a class="oauth-status-brand" href="{{.Base}}/"><img src="{{.Base}}/assets/favicon.svg" alt="" width="36" height="36"><span>dokk</span></a>
<section class="oauth-status-card">
<div class="oauth-status-badge" aria-hidden="true"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round"><path d="M12 7.5v5.5M12 16.5h.01"/></svg></div>
<h1>{{.Title}}</h1>
<p class="muted">{{.Msg}}</p>
<p class="oauth-status-hint muted">{{.Hint}}</p>
</section>
</main>
</body>
</html>`))

func (o *oauthServer) errorPage(w http.ResponseWriter, r *http.Request, key string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusBadRequest)
	oauthErrorPage.Execute(w, map[string]string{"Lang": requestLang(r), "Title": msg(r, "err.oauthTitle"), "Msg": msg(r, key), "Hint": msg(r, "err.oauthHint"), "Base": basePath})
}

func (o *oauthServer) issueCode(p authzParams, owner string, scope tokenScope) string {
	code := base64.RawURLEncoding.EncodeToString(randomBytes(32))
	o.mu.Lock()
	defer o.mu.Unlock()
	now := o.now()
	for k, c := range o.codes {
		if now.After(c.exp) {
			delete(o.codes, k)
		}
	}
	o.codes[code] = authCode{p.ClientID, p.RedirectURI, p.Challenge, now.Add(codeTTL), owner, scope}
	return code
}

// takeCode tira o code do mapa (uso único, mesmo quando a troca falha).
func (o *oauthServer) takeCode(code string) (authCode, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	c, ok := o.codes[code]
	delete(o.codes, code)
	if !ok || o.now().After(c.exp) {
		return authCode{}, false
	}
	return c, true
}

func oauthRoutes(mux *http.ServeMux, a *auth, ui http.Handler) *oauthServer {
	o := &oauthServer{auth: a, codes: map[string]authCode{}, now: time.Now}

	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		origin := panelURL(r)
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                                origin,
			"authorization_endpoint":                origin + "/oauth/authorize",
			"token_endpoint":                        origin + "/oauth/token",
			"code_challenge_methods_supported":      []string{"S256"},
			"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
			"scopes_supported":                      []string{scopeRead, scopeOperate, scopeAdmin},
			"response_types_supported":              []string{"code"},
			"token_endpoint_auth_methods_supported": []string{"none"},
		})
	})

	// GET: parâmetros inválidos → página de erro (nunca redireciona para uma
	// URI não validada). Válidos → a SPA mostra o consentimento (e, sem
	// sessão, o guard dela manda para o login e volta para esta URL).
	mux.HandleFunc("GET /oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		p := paramsFrom(r.URL.Query())
		if key, _ := p.validate(); key != "" {
			o.errorPage(w, r, key)
			return
		}
		ui.ServeHTTP(w, r)
	})

	// POST (da tela de consentimento): exige cookie e o X-Dokk do sameOrigin.
	// Devolve para onde o navegador deve ir.
	mux.HandleFunc("POST /oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		u := a.cookieOwner(r)
		if _, has := bearer(r); has || u == nil || r.Header.Get("X-Dokk") != "1" {
			writeError(w, r, http.StatusUnauthorized, "err.unauthenticated")
			return
		}
		var body struct {
			authzParams
			Approve bool `json:"approve"`
			// O escolhido na tela: nunca mais do que o cliente pediu.
			Levels []string `json:"levels"`
			Apps   []string `json:"apps"` // null = todas
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&body); err != nil {
			writeError(w, r, http.StatusBadRequest, "err.invalidBody")
			return
		}
		p := body.authzParams
		key, redirectOK := p.validate()
		switch {
		case key != "" && !redirectOK:
			writeError(w, r, http.StatusBadRequest, key)
		case key != "":
			writeJSON(w, http.StatusOK, map[string]string{"redirect": withQuery(p.RedirectURI, "error", "invalid_request", "state", p.State)})
		case !body.Approve:
			writeJSON(w, http.StatusOK, map[string]string{"redirect": withQuery(p.RedirectURI, "error", "access_denied", "state", p.State)})
		default:
			asked, _ := parseOAuthScope(p.Scope)
			chosen, ok := newScope(body.Levels, body.Apps)
			switch {
			case !ok:
				writeError(w, r, http.StatusBadRequest, "err.invalidScope")
			case chosen.Admin && !u.admin():
				// Membro com admin no pedido: forjado (a tela nem mostra).
				writeError(w, r, http.StatusForbidden, "err.oauthAdminForbidden")
			case !chosen.within(asked) || !grantable(u, chosen):
				writeError(w, r, http.StatusForbidden, "err.scopeTooWide")
			default:
				writeJSON(w, http.StatusOK, map[string]string{"redirect": withQuery(p.RedirectURI, "code", o.issueCode(p, u.ID, chosen), "state", p.State)})
			}
		}
	})

	mux.HandleFunc("POST /oauth/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		// error é o código padrão do OAuth; error_description segue o idioma
		// pedido (inglês sem Accept-Language), como as outras mensagens da API.
		fail := func(code int, e, key string) {
			writeJSON(w, code, map[string]string{"error": e, "error_description": msg(r, key)})
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		if err := r.ParseForm(); err != nil {
			fail(400, "invalid_request", "err.oauthBody")
			return
		}
		f := r.PostForm
		pair := func(p tokenPair) {
			writeJSON(w, http.StatusOK, map[string]any{"access_token": p.Access, "token_type": "Bearer", "expires_in": p.ExpiresIn,
				"refresh_token": p.Refresh, "scope": p.Scope})
		}
		switch f.Get("grant_type") {
		case "authorization_code":
		case "refresh_token":
			if f.Get("refresh_token") == "" || f.Get("client_id") == "" {
				fail(400, "invalid_request", "err.oauthRefreshParams")
				return
			}
			p, err := a.tokens.refresh(f.Get("refresh_token"), f.Get("client_id"), func(se session) bool {
				u := a.byID(se.Owner)
				return u != nil && se.Key == keyPrint(u) && !a.mustEnroll(u)
			})
			switch {
			case errors.Is(err, errRefreshInvalid):
				fail(400, "invalid_grant", "err.oauthRefreshInvalid")
			case errors.Is(err, errRefreshReused):
				fail(400, "invalid_grant", "err.oauthRefreshReused")
			case err != nil:
				fail(500, "server_error", "err.oauthServer")
			default:
				pair(p)
			}
			return
		default:
			fail(400, "unsupported_grant_type", "err.oauthGrantType")
			return
		}
		code, verifier := f.Get("code"), f.Get("code_verifier")
		if code == "" || f.Get("client_id") == "" || f.Get("redirect_uri") == "" || !verifierRe.MatchString(verifier) {
			fail(400, "invalid_request", "err.oauthCodeParams")
			return
		}
		c, ok := o.takeCode(code)
		if !ok {
			fail(400, "invalid_grant", "err.oauthCode")
			return
		}
		sum := sha256.Sum256([]byte(verifier))
		computed := base64.RawURLEncoding.EncodeToString(sum[:])
		if c.clientID != f.Get("client_id") || c.redirect != f.Get("redirect_uri") || subtle.ConstantTimeCompare([]byte(computed), []byte(c.challenge)) != 1 {
			fail(400, "invalid_grant", "err.oauthMismatch")
			return
		}
		// O dono pode ter sido removido entre o consentimento e a troca.
		owner := a.byID(c.owner)
		if owner == nil {
			fail(400, "invalid_grant", "err.oauthCode")
			return
		}
		p, err := a.tokens.newSession(owner, c.clientID, c.scope)
		switch {
		case errors.Is(err, errTooManySessions):
			fail(400, "invalid_request", "err.oauthTooManySessions")
		case err != nil:
			fail(500, "server_error", "err.oauthServer")
		default:
			pair(p)
		}
	})
	return o
}
