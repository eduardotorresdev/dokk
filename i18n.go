package main

// Mensagens que a API mostra ao usuário (o campo "error" do JSON) em três
// idiomas. A UI manda o idioma ativo no cabeçalho X-Dokk-Lang; sem ele vale o
// Accept-Language e, por fim, o inglês. Os logs continuam em pt-BR e o
// stderr do docker passa sem tradução.

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"dokk/swarm"
)

const (
	langEN      = "en"
	langES      = "es"
	langPT      = "pt-BR"
	defaultLang = langEN
)

var langs = []string{langEN, langES, langPT}

// normalizeLang aplica as mesmas regras da UI (i18n.js): só o subtag
// primário conta, e qualquer português vira pt-BR.
func normalizeLang(tag string) string {
	tag = strings.ToLower(strings.TrimSpace(tag))
	primary, _, _ := strings.Cut(strings.ReplaceAll(tag, "_", "-"), "-")
	switch primary {
	case "pt":
		return langPT
	case "es":
		return langES
	case "en":
		return langEN
	}
	return ""
}

// acceptLanguage ordena por q (estável, mantendo a ordem do cabeçalho no
// empate) e devolve o primeiro idioma suportado; "" se nenhum.
func acceptLanguage(h string) string {
	type entry struct {
		tag string
		q   float64
	}
	var list []entry
	for _, part := range strings.Split(h, ",") {
		tag, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		q := 1.0
		for _, p := range strings.Split(params, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
			if ok && strings.TrimSpace(k) == "q" {
				if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
					q = f
				}
			}
		}
		if tag = strings.TrimSpace(tag); tag != "" && q > 0 {
			list = append(list, entry{tag, q})
		}
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].q > list[j].q })
	for _, e := range list {
		if l := normalizeLang(e.tag); l != "" {
			return l
		}
	}
	return ""
}

// requestLang: X-Dokk-Lang → Accept-Language → inglês.
func requestLang(r *http.Request) string {
	if r == nil {
		return defaultLang
	}
	if l := normalizeLang(r.Header.Get("X-Dokk-Lang")); l != "" {
		return l
	}
	if l := acceptLanguage(r.Header.Get("Accept-Language")); l != "" {
		return l
	}
	return defaultLang
}

// msgLang procura a chave no idioma, depois em inglês, e por fim devolve a
// própria chave. Só formata (Sprintf) quando há argumentos.
func msgLang(lang, key string, args ...any) string {
	s, ok := catalog[lang][key]
	if !ok {
		s, ok = catalog[defaultLang][key]
	}
	if !ok {
		s = key
	}
	if len(args) > 0 {
		return fmt.Sprintf(s, args...)
	}
	return s
}

func msg(r *http.Request, key string, args ...any) string {
	return msgLang(requestLang(r), key, args...)
}

// errMsg traduz os erros tipados que o próprio dokk escreve no pacote swarm;
// o resto (stderr do docker) passa como veio.
func errMsg(lang string, err error) string {
	var (
		cfg    *swarm.ConfigSetError
		stored *swarm.ConfigStoredError
		domUse *swarm.DomainInUseError
		st     *swarm.RegistryStatusError
		login  *swarm.RegistryLoginError
		dc     *swarm.DockerConfigError
		envNF  *swarm.EnvNotFoundError
		envDup *swarm.EnvExistsError
		rb     *swarm.DeployRolledBackError
		df     *swarm.DeployFailedError
		caddy  *swarm.CaddyConfigError
		inUse  *swarm.NetworkInUseError
		netDup *swarm.NetworkExistsError
		netNF  *swarm.NetworkNotFoundError
		name   *swarm.InvalidNameError
		cert   *swarm.CertError
		mtls   *swarm.MTLSError
		bodyLm *swarm.BodyLimitError
		verNF  *swarm.VersionNotFoundError
		logPol *swarm.InvalidLogPolicyError
		logCur *swarm.InvalidLogCursorError
		intr   *swarm.InterruptedError
		closed *swarm.PortClosedError
		pwin   *swarm.InvalidProbeWindowError
	)
	switch {
	case errors.As(err, &pwin):
		return msgLang(lang, "err.invalidPortTimeout", pwin.Value)
	case errors.As(err, &closed):
		return msgLang(lang, "err.portNotOpen", closed.Port)
	case errors.As(err, &intr):
		if intr.Swapping {
			return msgLang(lang, "err.interruptedSwap")
		}
		return msgLang(lang, "err.interrupted")
	case errors.As(err, &stored):
		return msgLang(lang, "err.configStoredDown", strings.Join(stored.Keys, " "), stored.Message)
	case errors.As(err, &domUse):
		return msgLang(lang, "err.domainInUse", domUse.Domain, domUse.App, domUse.Env)
	case errors.As(err, &cfg):
		return msgLang(lang, "err.configSetFailed", strings.Join(cfg.Keys, " "))
	case errors.As(err, &st):
		return msgLang(lang, "err.registryStatus", st.Status)
	case errors.As(err, &login):
		return msgLang(lang, "err.registryLoginFailed", login.Server) + ": " + login.Stderr
	case errors.As(err, &dc):
		return msgLang(lang, "err.dockerConfig") + ": " + dc.Err.Error()
	case errors.Is(err, swarm.ErrNoVersion):
		return msgLang(lang, "job.dockerNoResponse")
	case errors.As(err, &envNF):
		if len(envNF.Available) == 0 {
			return msgLang(lang, "err.appNotFound")
		}
		return msgLang(lang, "err.envNotFound", envNF.Env, strings.Join(envNF.Available, ", "))
	case errors.As(err, &envDup):
		return msgLang(lang, "err.envExists", envDup.Env)
	case errors.As(err, &rb):
		if rb.Port > 0 {
			return msgLang(lang, "err.deployRolledBack", portClosedMsg(lang, rb.Port, rb.DefaultPort, rb.Ref))
		}
		return msgLang(lang, "err.deployRolledBack", rb.Message)
	case errors.As(err, &df):
		if df.Port > 0 {
			return msgLang(lang, "err.deployFailed", portClosedMsg(lang, df.Port, df.DefaultPort, df.Ref))
		}
		return msgLang(lang, "err.deployFailed", df.Message)
	case errors.As(err, &caddy):
		return msgLang(lang, "err.caddyConfig", caddy.Output)
	case errors.As(err, &inUse):
		return msgLang(lang, "err.networkInUse", inUse.Network, strings.Join(inUse.Apps, ", "))
	case errors.As(err, &netNF):
		return msgLang(lang, "err.networkNotFound", netNF.Network)
	case errors.As(err, &netDup):
		return msgLang(lang, "err.networkExists", netDup.Network)
	case errors.As(err, &name):
		key, ok := map[string]string{"app": "err.invalidAppName", "env": "err.invalidEnvName", "network": "err.invalidNetworkName"}[name.Kind]
		if !ok {
			return msgLang(lang, "err.invalidName", name.Name)
		}
		return msgLang(lang, key)
	case errors.As(err, &cert):
		key, ok := map[string]string{"mismatch": "err.certMismatch", "not-covering": "err.certNotCovering", "expired": "err.certExpired", "not-yet-valid": "err.certNotYetValid", "domains-not-covered": "err.certDomains"}[cert.Reason]
		if !ok {
			key = "err.certParse"
		}
		if cert.Detail == "" {
			return msgLang(lang, key)
		}
		return msgLang(lang, key) + ": " + cert.Detail
	case errors.As(err, &mtls):
		key, ok := map[string]string{"empty": "err.mtlsEmpty", "key": "err.mtlsKey", "not-ca": "err.mtlsNotCA", "expired": "err.mtlsExpired", "not-yet-valid": "err.mtlsNotYetValid", "too-big": "err.mtlsTooBig", "too-many": "err.mtlsTooMany", "path": "err.mtlsPath", "paths-count": "err.mtlsPaths", "cn": "err.mtlsCN", "subject": "err.mtlsSubject", "filter": "err.mtlsFilter", "filter-both": "err.mtlsFilterBoth"}[mtls.Reason]
		if !ok {
			key = "err.mtlsParse"
		}
		if mtls.Detail == "" {
			return msgLang(lang, key)
		}
		return msgLang(lang, key) + ": " + mtls.Detail
	case errors.As(err, &bodyLm):
		return msgLang(lang, "err.bodyLimit", bodyLm.Value)
	case errors.As(err, &verNF):
		return msgLang(lang, "err.versionNotFound", verNF.ID)
	case errors.As(err, &logPol):
		key, ok := map[string]string{"max-age": "err.logPolicyAge", "max-size": "err.logPolicySize"}[logPol.Field]
		if !ok {
			return msgLang(lang, "err.logPolicyEmpty")
		}
		return msgLang(lang, key, logPol.Value)
	case errors.As(err, &logCur):
		return msgLang(lang, "err.invalidLogCursor")
	}
	return err.Error()
}

// errStatus: status HTTP dos erros tipados do swarm; o resto é falha do
// Docker (502).
func errStatus(err error) int {
	for status, target := range map[int][]any{
		http.StatusNotFound:            {new(*swarm.EnvNotFoundError), new(*swarm.NetworkNotFoundError), new(*swarm.VersionNotFoundError)},
		http.StatusConflict:            {new(*swarm.EnvExistsError), new(*swarm.NetworkInUseError), new(*swarm.NetworkExistsError), new(*swarm.DomainInUseError)},
		http.StatusUnprocessableEntity: {new(*swarm.DeployRolledBackError), new(*swarm.DeployFailedError), new(*swarm.PortClosedError), new(*swarm.CaddyConfigError), new(*swarm.ConfigStoredError)},
		http.StatusServiceUnavailable:  {new(*swarm.InterruptedError)},
		http.StatusBadRequest:          {new(*swarm.InvalidProbeWindowError), new(*swarm.InvalidNameError), new(*swarm.CertError), new(*swarm.MTLSError), new(*swarm.BodyLimitError), new(*swarm.InvalidLogPolicyError), new(*swarm.InvalidLogCursorError)},
	} {
		for _, t := range target {
			if errors.As(err, t) {
				return status
			}
		}
	}
	return http.StatusBadGateway
}

// writeErr responde um erro do swarm traduzido, com o status de errStatus.
// Ambiente inexistente leva junto os que a app tem ("envs").
func writeErr(w http.ResponseWriter, r *http.Request, err error) {
	body := map[string]any{"error": errMsg(requestLang(r), err)}
	var nf *swarm.EnvNotFoundError
	if errors.As(err, &nf) && len(nf.Available) > 0 {
		body["envs"] = nf.Available
	}
	writeJSON(w, errStatus(err), body)
}

// writeError responde {"error": <mensagem traduzida>}.
func writeError(w http.ResponseWriter, r *http.Request, status int, key string, args ...any) {
	writeJSON(w, status, map[string]string{"error": msg(r, key, args...)})
}

// hostReasonKey traduz o ReasonCode do swarm.HostInfo para a chave do catálogo.
func hostReasonKey(code string) string {
	switch code {
	case "os":
		return "host.unsupportedOS"
	case "arch":
		return "host.unsupportedArch"
	case "root":
		return "host.needsRoot"
	}
	return ""
}

var catalog = map[string]map[string]string{
	langEN: {
		"err.invalidPortTimeout":      "invalid port timeout %q: use whole seconds from 5s to 300s (e.g. 90s, 2m)",
		"err.portNotOpen":             "port %d is not open in the running app; the port was not changed",
		"err.appBeingRemoved":         "an app with this name is being removed; try again in a few seconds",
		"err.envBeingRemoved":         "an environment with this name is being removed; try again in a few seconds",
		"err.shuttingDown":            "the panel is restarting; try again in a few seconds",
		"err.interrupted":             "the panel shut down before the switch; the running version was not touched",
		"err.interruptedSwap":         "the panel shut down during the switch; the Swarm finishes it and the history gets the result when the panel is back",
		"note.shuttingDown":           "the panel is restarting",
		"err.configSetFailed":         "could not save the variable(s) %s",
		"err.registryStatus":          "the registry answered %s",
		"err.registryLoginFailed":     "login to %s failed",
		"err.dockerConfig":            "couldn't read docker's config.json",
		"err.invalidBody":             "invalid request body",
		"err.appNotFound":             "app not found",
		"err.actionRunning":           "another action is already running on this app",
		"err.invalidAppName":          "invalid name: use lowercase letters, numbers and hyphens",
		"err.invalidImage":            "invalid image",
		"err.invalidPort":             "invalid port",
		"err.invalidEnvKey":           "invalid variable: %s",
		"err.appExists":               "an app with this name already exists",
		"err.invalidConfig":           "invalid name or value",
		"err.installSameImage":        "only versions of the app's current image can be installed",
		"err.alreadyDeployed":         "the app is already deployed; change the version in the Versions tab",
		"err.unknownAction":           "unknown action",
		"err.confirmMismatch":         "confirmation does not match the app name",
		"err.logNotFound":             "log not found",
		"err.streamingUnsupported":    "streaming not supported",
		"err.unauthenticated":         "not authenticated",
		"err.setupRequired":           "create the superuser first",
		"err.superuserExists":         "the superuser has already been created",
		"err.invalidEmail":            "invalid email",
		"err.passwordTooShort":        "the password must be at least %d characters long",
		"err.tooManyAttempts":         "too many attempts; wait a few minutes",
		"err.badCredentials":          "incorrect email or password",
		"err.invalidProxy":            "invalid trusted proxy list: each entry is an IP or CIDR (e.g. 10.0.0.5, 172.18.0.0/16), at most 64",
		"err.invalidLang":             "invalid language",
		"err.jobRunning":              "another task is already running",
		"err.serverReady":             "the server is already set up",
		"err.dockerNotInstalled":      "Docker is not installed",
		"err.invalidDomain":           "invalid domain",
		"err.nothingToConfigure":      "nothing to configure",
		"err.invalidRegistry":         "invalid registry",
		"err.invalidRegistryUser":     "invalid username",
		"err.invalidRegistryPassword": "invalid password or token",
		"err.registryNotFound":        "registry not found",
		"err.cookieRequired":          "this needs a browser session: sign in to the panel",
		"err.invalidTokenName":        "invalid token name",
		"err.tooManyTokens":           "limit of %d tokens reached",
		"err.tokenNotFound":           "token not found",
		"err.tokenMint":               "tokens and sessions are revoked from the browser session or a `dokk login`, never from an API token",
		"err.tokenCreateBrowser":      "API tokens are created in the panel, in Settings → API tokens, from a browser session (not from `dokk login`, the MCP or another token)",
		"err.invalidScope":            "invalid scope: choose read, operate and/or admin, and all apps or a list",
		"err.invalidTokenDays":        "invalid validity: 7, 30 or 90 days",
		"err.scopeTooWide":            "the scope goes beyond what you (or the request) can grant",
		"err.sessionNotFound":         "session not found",
		"err.accessExpired":           "access token expired: renew it with the refresh token (the CLI does this on its own)",
		"err.sessionExpired":          "login session expired: run `dokk login` again",
		"err.tokenExpired":            "this API token expired: create another in Settings → API tokens",
		"err.legacyTokenExpired":      "this token has no scope and stopped working 7 days after the update: run `dokk login` again, or create a scoped token for CI in Settings → API tokens",
		"err.oauthScope":              "invalid scope: use read, operate, admin and app:<name>",
		"err.oauthAdminForbidden":     "only an admin can grant the admin scope",
		"err.invalidRateLimit":        "the limit must be between %d and %d requests per minute",
		"err.rateLimited":             "too many requests: the limit is %d per minute per token",
		"warn.legacyToken":            "this token has no scope and stops working on %s: run `dokk login` again or create a scoped token (Settings → API tokens)",
		"err.forbidden":               "you don't have permission to do this",
		"err.lastAdmin":               "this is the last admin: promote someone else first",
		"err.userNotFound":            "user not found",
		"err.inviteInvalid":           "this invitation is invalid, already used or expired",
		"err.emailTaken":              "this email already has an account",
		"err.wrongPassword":           "the current password is wrong",
		"err.secondFactorRequired":    "a two-factor code, a recovery code or a security key is required",
		"err.badCode":                 "invalid or already used code",
		"err.challengeExpired":        "this sign-in expired; start again with your password",
		"err.enrollRequired":          "two-factor authentication is required: set it up to continue",
		"err.webauthnUnavailable":     "security keys only work over HTTPS with a domain name (or on localhost), not by IP address",
		"err.webauthnFailed":          "could not register the security key; try again",
		"err.need2FAFirst":            "turn on your own two-factor authentication before requiring it from everyone",
		"err.twoFactorOn":             "two-factor authentication is already on",
		"err.twoFactorOff":            "two-factor authentication is not on",
		"err.noPendingTotp":           "no two-factor setup in progress; start again",
		"err.keyNotFound":             "security key not found",
		"err.tooManyKeys":             "limit of %d security keys reached",
		"err.invalidAccess":           "invalid role or app permissions",
		"err.tooManyInvites":          "limit of %d pending invitations reached",
		"err.invalidGitHubAppID":      "invalid App ID",
		"err.invalidGitHubSlug":       "invalid App slug",
		"err.invalidGitHubOrg":        "invalid GitHub organization",
		"err.invalidTagFormat":        "tag format must have exactly one {version} and form a valid tag",
		"err.tagFormatMismatch":       "tag %s does not match this app's format %s",
		"err.invalidGitHubKey":        "invalid private key (RSA PEM)",
		"err.noRepo":                  "this app has no linked repository",
		"err.invalidProvider":         "invalid provider: use github or gitlab",
		"err.invalidGitLabURL":        "invalid GitLab URL (use https://…)",
		"err.invalidGitLabApp":        "invalid Application ID or Secret",
		"err.gitlabNoApp":             "set up the GitLab OAuth Application first",
		"err.gitlabNotConnected":      "GitLab is not connected",
		"err.gitlabNoAccess":          "the connected GitLab account has no access to this project (needs Developer or above)",
		"err.githubNotConfigured":     "the GitHub App is not configured",
		"err.githubNotInstalled":      "the GitHub App is not installed on this repository",
		"err.githubAdminNeeded":       "ask an admin to set up GitHub",
		"err.oauthBody":               "invalid request body",
		"err.oauthRefreshParams":      "refresh_token and client_id are required",
		"err.oauthRefreshInvalid":     "refresh token invalid or expired: run `dokk login` again",
		"err.oauthRefreshReused":      "refresh token already used: the session was revoked for safety; run `dokk login` again",
		"err.oauthServer":             "internal error",
		"err.oauthGrantType":          "use authorization_code or refresh_token",
		"err.oauthCodeParams":         "code, client_id, redirect_uri and code_verifier are required",
		"err.oauthCode":               "code invalid, expired or already used",
		"err.oauthMismatch":           "client_id, redirect_uri or code_verifier do not match",
		"err.oauthTooManySessions":    "session limit reached: revoke one in Settings",
		"err.repoLinked":              "the repository %s is already linked to another app (%s)",
		"err.repoLinkedAnon":          "the repository %s is already linked to another app",
		"err.githubRepoNotAccessible": "the GitHub App cannot see %s: install it or add the repository at %s",
		"err.invalidRepo":             "invalid repository: use owner/repo (GitLab: group/subgroup/project)",
		"err.invalidTag":              "invalid tag",
		"err.shaNotFound":             "commit not found in the repository",
		"err.tagExists":               "the tag %s already exists",
		"err.oauthTitle":              "Authorization failed",
		"err.oauthHint":               "Go back to the app that opened this page and start the sign-in again.",
		"err.oauthClientID":           "Invalid or missing client_id.",
		"err.oauthRedirect":           "The redirect_uri must be a loopback address (http://127.0.0.1:<port>/… or http://localhost:<port>/…).",
		"err.oauthResponseType":       "Only response_type=code is supported.",
		"err.oauthChallenge":          "A PKCE code_challenge with code_challenge_method=S256 is required.",
		"err.oauthState":              "The state parameter is too long.",
		"err.invalidCmd":              "invalid command",
		"err.invalidExecMode":         "invalid mode: use enter or run",
		"err.invalidProcess":          "invalid process type",
		"err.execTimeout":             "the command took longer than 5 minutes and was stopped",
		"err.invalidLines":            "invalid number of lines",
		"err.envNotFound":             "environment %s not found (available: %s)",
		"err.envExists":               "the environment %s already exists",
		"err.invalidEnvName":          "invalid environment name: use 1 to 16 lowercase letters or numbers",
		"err.envConfirmMismatch":      "confirmation does not match: type %s",
		"err.deployRolledBack":        "the new version did not come up and the deploy was rolled back; the previous version keeps running (%s)",
		"err.deployFailed":            "the app did not come up (%s); nothing was running before, so there is no previous version to go back to",
		"err.configStoredDown":        "the app was already down; the value of %s was stored and it is still down (%s)",
		"err.domainInUse":             "the domain %s is already used by %s/%s",
		"err.domainTaken":             "the domain %s is already in use",
		"err.envConflict":             "the environment in the query (%s) and in the body (%s) differ",
		"err.unknownField":            "unknown field %s",
		"note.configNotTried":         "the app is stopped: the value was stored without being tried and takes effect on the next start",
		"err.caddyConfig":             "Caddy rejected the configuration; the previous one stays in effect (%s)",
		"err.networkInUse":            "the network %s is in use by %s",
		"err.networkExists":           "the network %s already exists",
		"err.networkNotFound":         "network %s not found",
		"err.invalidNetworkName":      "invalid network name: use lowercase letters, numbers and hyphens (no reserved or dokk- names)",
		"err.invalidName":             "invalid name: %s",
		"err.certMismatch":            "the certificate and the key do not match",
		"err.certNotCovering":         "the certificate does not cover the app's domains",
		"err.certExpired":             "the certificate has expired",
		"err.certNotYetValid":         "the certificate is not valid yet",
		"err.portClosed":              "the container started but port %d never opened",
		"err.portClosedDefault":       "the container started but port %d never opened (no port configured: the domain's traffic goes to %d; set the app's port with `dokk port set %s <port>%s`)",
		"err.certDomains":             "the environment's custom certificate does not cover this domain; replace or remove the certificate first (dokk certs)",
		"err.certParse":               "could not read the certificate or the key",
		"err.certInQuery":             "send the certificate and the key in the request body, never in the URL",
		"err.mtlsEmpty":               "the client CA is empty: send the PEM of one or more CA certificates",
		"err.mtlsParse":               "could not read the client CA: send PEM CERTIFICATE blocks only",
		"err.mtlsKey":                 "that file has a private key: send only the CA certificate (the key is never needed or stored)",
		"err.mtlsNotCA":               "this certificate is not a CA (basicConstraints CA:TRUE); send the CA, not a client certificate",
		"err.mtlsExpired":             "the client CA has expired",
		"err.mtlsNotYetValid":         "the client CA is not valid yet",
		"err.mtlsTooBig":              "the client CA is too large (256 KB at most)",
		"err.mtlsTooMany":             "too many certificates in the client CA (20 at most)",
		"err.mtlsPath":                "invalid path: start with / and use only letters, digits and . _ ~ : @ + , = / - (no *, %, spaces, // or .. segments)",
		"err.mtlsPaths":               "too many paths (32 at most)",
		"err.mtlsCN":                  "invalid CN: letters, digits, space and . _ @ - only (64 characters at most)",
		"err.mtlsSubject":             "invalid subject: use the RFC 2253 form that `dokk mtls show` or X-Client-S-DN prints, e.g. CN=name,O=org",
		"err.mtlsFilter":              "the CN and subject filters need at least one path",
		"err.mtlsFilterBoth":          "use either the CN filter or the subject filter, not both",
		"err.mtlsInQuery":             "send the client CA in the request body, never in the URL",
		"err.bodyLimit":               "invalid body limit %q: use a size from 1KB to 1TB, such as 50MB (binary units: 50MB = 52428800 bytes)",
		"err.versionNotFound":         "version %s not found in this environment's history",
		"err.logPolicyAge":            "invalid max age %q: use a number and a unit, like 14d, 36h or 90m (at least 1m)",
		"err.logPolicySize":           "invalid max size %q: use a number and a unit, like 200MB or 1GB (at least 1MB)",
		"err.logPolicyEmpty":          "give the max age, the max size, or both",
		"err.invalidLogCursor":        "invalid log cursor: use the \"before\" value returned by the previous page",
		"err.invalidMount":            "invalid volume: use a volume name or absolute path, and an absolute path inside the container",
		"err.swarmInactive":           "Docker Swarm is not active; finish the installation first",
		"host.unsupportedOS":          "dokk only installs Docker on Linux (%s).",
		"host.unsupportedArch":        "Unsupported architecture (%s).",
		"host.needsRoot":              "dokk must run as root to install Docker.",
		"job.dockerNoResponse":        "Docker is installed but did not respond",
		"joblog.docker":               "Checking Docker",
		"joblog.swarm":                "Turning on Docker Swarm",
		"joblog.proxy":                "Starting Caddy",
		"joblog.installed":            "Docker %s, Swarm and Caddy are up",
		"joblog.domain":               "Global domain: %s",
		"joblog.acmeEmail":            "Let's Encrypt email: %s",
		"joblog.done":                 "Configuration complete",
	},
	langES: {
		"err.invalidPortTimeout":      "plazo del puerto %q inválido: segundos enteros de 5s a 300s (p. ej. 90s, 2m)",
		"err.portNotOpen":             "el puerto %d no está abierto en la app en ejecución; el puerto no se cambió",
		"err.appBeingRemoved":         "una app con ese nombre se está eliminando; inténtalo de nuevo en unos segundos",
		"err.envBeingRemoved":         "un entorno con ese nombre se está eliminando; inténtalo de nuevo en unos segundos",
		"err.shuttingDown":            "el panel se está reiniciando; inténtalo de nuevo en unos segundos",
		"err.interrupted":             "el panel se apagó antes del cambio; la versión en ejecución no se tocó",
		"err.interruptedSwap":         "el panel se apagó durante el cambio; el Swarm lo termina y el historial recibe el resultado cuando el panel vuelve",
		"note.shuttingDown":           "el panel se está reiniciando",
		"err.configSetFailed":         "no se pudieron guardar las variables %s",
		"err.registryStatus":          "el registry respondió %s",
		"err.registryLoginFailed":     "falló el inicio de sesión en %s",
		"err.dockerConfig":            "no se pudo leer el config.json de docker",
		"err.invalidBody":             "cuerpo de la solicitud inválido",
		"err.appNotFound":             "app no encontrada",
		"err.actionRunning":           "ya hay una acción en curso en esta app",
		"err.invalidAppName":          "nombre inválido: usa letras minúsculas, números y guiones",
		"err.invalidImage":            "imagen inválida",
		"err.invalidPort":             "puerto inválido",
		"err.invalidEnvKey":           "variable inválida: %s",
		"err.appExists":               "ya existe una app con ese nombre",
		"err.invalidConfig":           "nombre o valor inválido",
		"err.installSameImage":        "solo se pueden instalar versiones de la misma imagen de la app",
		"err.alreadyDeployed":         "la app ya tiene un deploy; cambia la versión en la pestaña Versiones",
		"err.unknownAction":           "acción desconocida",
		"err.confirmMismatch":         "la confirmación no coincide con el nombre de la app",
		"err.logNotFound":             "log no encontrado",
		"err.streamingUnsupported":    "streaming no soportado",
		"err.unauthenticated":         "no autenticado",
		"err.setupRequired":           "crea el superusuario primero",
		"err.superuserExists":         "el superusuario ya fue creado",
		"err.invalidEmail":            "correo electrónico inválido",
		"err.passwordTooShort":        "la contraseña debe tener al menos %d caracteres",
		"err.tooManyAttempts":         "demasiados intentos; espera unos minutos",
		"err.badCredentials":          "correo o contraseña incorrectos",
		"err.invalidProxy":            "lista de proxies de confianza inválida: cada elemento es una IP o un CIDR (p. ej. 10.0.0.5, 172.18.0.0/16), como máximo 64",
		"err.invalidLang":             "idioma inválido",
		"err.jobRunning":              "ya hay una tarea en curso",
		"err.serverReady":             "el servidor ya está preparado",
		"err.dockerNotInstalled":      "Docker no está instalado",
		"err.invalidDomain":           "dominio inválido",
		"err.nothingToConfigure":      "nada que configurar",
		"err.invalidRegistry":         "registry inválido",
		"err.invalidRegistryUser":     "usuario inválido",
		"err.invalidRegistryPassword": "contraseña o token inválido",
		"err.registryNotFound":        "registry no encontrado",
		"err.cookieRequired":          "esto requiere una sesión del navegador: inicia sesión en el panel",
		"err.invalidTokenName":        "nombre de token inválido",
		"err.tooManyTokens":           "se alcanzó el límite de %d tokens",
		"err.tokenNotFound":           "token no encontrado",
		"err.tokenMint":               "los tokens y las sesiones se revocan desde la sesión del navegador o un `dokk login`, nunca desde un token de API",
		"err.tokenCreateBrowser":      "los tokens de API se crean en el panel, en Configuración → Tokens de API, desde una sesión del navegador (no desde `dokk login`, el MCP ni otro token)",
		"err.invalidScope":            "alcance inválido: elige read, operate y/o admin, y todas las apps o una lista",
		"err.invalidTokenDays":        "validez inválida: 7, 30 o 90 días",
		"err.scopeTooWide":            "el alcance va más allá de lo que tú (o la solicitud) puedes conceder",
		"err.sessionNotFound":         "sesión no encontrada",
		"err.accessExpired":           "el access token expiró: renuévalo con el refresh token (la CLI lo hace sola)",
		"err.sessionExpired":          "la sesión de login expiró: ejecuta `dokk login` de nuevo",
		"err.tokenExpired":            "este token de API expiró: crea otro en Configuración → Tokens de API",
		"err.legacyTokenExpired":      "este token no tiene alcance y dejó de valer 7 días después de la actualización: ejecuta `dokk login` de nuevo, o crea un token con alcance para CI en Configuración → Tokens de API",
		"err.oauthScope":              "alcance inválido: usa read, operate, admin y app:<nombre>",
		"err.oauthAdminForbidden":     "solo un admin puede conceder el alcance admin",
		"err.invalidRateLimit":        "el límite debe estar entre %d y %d solicitudes por minuto",
		"err.rateLimited":             "demasiadas solicitudes: el límite es %d por minuto por token",
		"warn.legacyToken":            "este token no tiene alcance y deja de valer el %s: ejecuta `dokk login` de nuevo o crea un token con alcance (Configuración → Tokens de API)",
		"err.forbidden":               "no tienes permiso para hacer esto",
		"err.lastAdmin":               "es el último admin: promueve a otra persona antes",
		"err.userNotFound":            "usuario no encontrado",
		"err.inviteInvalid":           "esta invitación es inválida, ya fue usada o venció",
		"err.emailTaken":              "este correo ya tiene una cuenta",
		"err.wrongPassword":           "la contraseña actual es incorrecta",
		"err.secondFactorRequired":    "se necesita un código de doble factor, un código de recuperación o una llave de seguridad",
		"err.badCode":                 "código inválido o ya usado",
		"err.challengeExpired":        "este inicio de sesión venció; empieza de nuevo con tu contraseña",
		"err.enrollRequired":          "la autenticación en dos pasos es obligatoria: configúrala para continuar",
		"err.webauthnUnavailable":     "las llaves de seguridad solo funcionan por HTTPS con un dominio (o en localhost), no por dirección IP",
		"err.webauthnFailed":          "no se pudo registrar la llave de seguridad; inténtalo de nuevo",
		"err.need2FAFirst":            "activa tu propia autenticación en dos pasos antes de exigirla a todos",
		"err.twoFactorOn":             "la autenticación en dos pasos ya está activada",
		"err.twoFactorOff":            "la autenticación en dos pasos no está activada",
		"err.noPendingTotp":           "no hay una configuración de dos pasos en curso; empieza de nuevo",
		"err.keyNotFound":             "llave de seguridad no encontrada",
		"err.tooManyKeys":             "se alcanzó el límite de %d llaves de seguridad",
		"err.invalidAccess":           "rol o permisos de apps inválidos",
		"err.tooManyInvites":          "se alcanzó el límite de %d invitaciones pendientes",
		"err.invalidGitHubAppID":      "App ID inválido",
		"err.invalidGitHubSlug":       "slug de la App inválido",
		"err.invalidGitHubOrg":        "organización de GitHub inválida",
		"err.invalidTagFormat":        "el formato de tag debe tener exactamente un {version} y formar una tag válida",
		"err.tagFormatMismatch":       "la tag %s no coincide con el formato de esta app, %s",
		"err.invalidGitHubKey":        "clave privada inválida (PEM RSA)",
		"err.noRepo":                  "esta app no tiene un repositorio vinculado",
		"err.invalidProvider":         "proveedor inválido: usa github o gitlab",
		"err.invalidGitLabURL":        "URL de GitLab inválida (usa https://…)",
		"err.invalidGitLabApp":        "Application ID o Secret inválidos",
		"err.gitlabNoApp":             "configura primero la OAuth Application de GitLab",
		"err.gitlabNotConnected":      "GitLab no está conectado",
		"err.gitlabNoAccess":          "la cuenta de GitLab conectada no tiene acceso a este proyecto (necesita Developer o más)",
		"err.githubNotConfigured":     "la GitHub App no está configurada",
		"err.githubNotInstalled":      "la GitHub App no está instalada en este repositorio",
		"err.githubAdminNeeded":       "pide a un admin que configure GitHub",
		"err.oauthBody":               "cuerpo de la solicitud inválido",
		"err.oauthRefreshParams":      "refresh_token y client_id son obligatorios",
		"err.oauthRefreshInvalid":     "refresh token inválido o vencido: ejecuta `dokk login` de nuevo",
		"err.oauthRefreshReused":      "refresh token ya usado: la sesión se revocó por seguridad; ejecuta `dokk login` de nuevo",
		"err.oauthServer":             "error interno",
		"err.oauthGrantType":          "usa authorization_code o refresh_token",
		"err.oauthCodeParams":         "code, client_id, redirect_uri y code_verifier son obligatorios",
		"err.oauthCode":               "code inválido, vencido o ya usado",
		"err.oauthMismatch":           "client_id, redirect_uri o code_verifier no coinciden",
		"err.oauthTooManySessions":    "límite de sesiones alcanzado: revoca alguna en Configuración",
		"err.repoLinked":              "el repositorio %s ya está vinculado a otra app (%s)",
		"err.repoLinkedAnon":          "el repositorio %s ya está vinculado a otra app",
		"err.githubRepoNotAccessible": "la GitHub App no ve %s: instálala o agrega el repositorio en %s",
		"err.invalidRepo":             "repositorio inválido: usa owner/repo (GitLab: grupo/subgrupo/proyecto)",
		"err.invalidTag":              "tag inválida",
		"err.shaNotFound":             "commit no encontrado en el repositorio",
		"err.tagExists":               "la tag %s ya existe",
		"err.oauthTitle":              "La autorización falló",
		"err.oauthHint":               "Vuelve a la aplicación que abrió esta página e inicia sesión de nuevo.",
		"err.oauthClientID":           "client_id inválido o ausente.",
		"err.oauthRedirect":           "El redirect_uri debe ser una dirección loopback (http://127.0.0.1:<puerto>/… o http://localhost:<puerto>/…).",
		"err.oauthResponseType":       "Solo se admite response_type=code.",
		"err.oauthChallenge":          "Se requiere un code_challenge PKCE con code_challenge_method=S256.",
		"err.oauthState":              "El parámetro state es demasiado largo.",
		"err.invalidCmd":              "comando inválido",
		"err.invalidExecMode":         "modo inválido: usa enter o run",
		"err.invalidProcess":          "tipo de proceso inválido",
		"err.execTimeout":             "el comando tardó más de 5 minutos y se detuvo",
		"err.invalidLines":            "número de líneas inválido",
		"err.envNotFound":             "entorno %s no encontrado (disponibles: %s)",
		"err.envExists":               "el entorno %s ya existe",
		"err.invalidEnvName":          "nombre de entorno inválido: usa de 1 a 16 letras minúsculas o números",
		"err.envConfirmMismatch":      "la confirmación no coincide: escribe %s",
		"err.deployRolledBack":        "la nueva versión no arrancó y el deploy se revirtió; la versión anterior sigue en ejecución (%s)",
		"err.deployFailed":            "la app no arrancó (%s); no había nada en ejecución antes, así que no hay versión anterior a la que volver",
		"err.configStoredDown":        "la app ya estaba caída; el valor de %s quedó guardado y sigue caída (%s)",
		"err.domainInUse":             "el dominio %s ya lo usa %s/%s",
		"err.domainTaken":             "el dominio %s ya está en uso",
		"err.envConflict":             "el entorno de la query (%s) y el del cuerpo (%s) no coinciden",
		"err.unknownField":            "campo desconocido %s",
		"note.configNotTried":         "la app está detenida: el valor quedó guardado sin probarse y se aplica en el próximo inicio",
		"err.caddyConfig":             "Caddy rechazó la configuración; la anterior sigue vigente (%s)",
		"err.networkInUse":            "la red %s está en uso por %s",
		"err.networkExists":           "la red %s ya existe",
		"err.networkNotFound":         "red %s no encontrada",
		"err.invalidNetworkName":      "nombre de red inválido: usa letras minúsculas, números y guiones (sin nombres reservados ni dokk-)",
		"err.invalidName":             "nombre inválido: %s",
		"err.certMismatch":            "el certificado y la clave no coinciden",
		"err.certNotCovering":         "el certificado no cubre los dominios de la app",
		"err.certExpired":             "el certificado ha caducado",
		"err.certNotYetValid":         "el certificado todavía no es válido",
		"err.portClosed":              "el contenedor arrancó pero el puerto %d nunca abrió",
		"err.portClosedDefault":       "el contenedor arrancó pero el puerto %d nunca abrió (sin puerto configurado: el tráfico del dominio va al %d; configura el puerto de la app con `dokk port set %s <puerto>%s`)",
		"err.certDomains":             "el certificado propio del entorno no cubre este dominio; cambia o quita el certificado antes (dokk certs)",
		"err.certParse":               "no se pudo leer el certificado o la clave",
		"err.certInQuery":             "envía el certificado y la clave en el cuerpo de la solicitud, nunca en la URL",
		"err.mtlsEmpty":               "la CA de cliente está vacía: envía el PEM de uno o más certificados de CA",
		"err.mtlsParse":               "no se pudo leer la CA de cliente: envía solo bloques PEM CERTIFICATE",
		"err.mtlsKey":                 "ese archivo tiene una clave privada: envía solo el certificado de la CA (la clave nunca hace falta ni se guarda)",
		"err.mtlsNotCA":               "este certificado no es de una CA (basicConstraints CA:TRUE); envía la CA, no un certificado de cliente",
		"err.mtlsExpired":             "la CA de cliente ha caducado",
		"err.mtlsNotYetValid":         "la CA de cliente todavía no es válida",
		"err.mtlsTooBig":              "la CA de cliente es demasiado grande (256 KB como máximo)",
		"err.mtlsTooMany":             "demasiados certificados en la CA de cliente (20 como máximo)",
		"err.mtlsPath":                "ruta inválida: empieza con / y usa solo letras, dígitos y . _ ~ : @ + , = / - (sin *, %, espacios, // ni segmentos ..)",
		"err.mtlsPaths":               "demasiadas rutas (32 como máximo)",
		"err.mtlsCN":                  "CN inválido: solo letras, dígitos, espacio y . _ @ - (64 caracteres como máximo)",
		"err.mtlsSubject":             "subject inválido: usa la forma RFC 2253 que muestran `dokk mtls show` o X-Client-S-DN, p. ej. CN=nombre,O=org",
		"err.mtlsFilter":              "los filtros de CN y de subject necesitan al menos una ruta",
		"err.mtlsFilterBoth":          "usa el filtro de CN o el de subject, no los dos",
		"err.mtlsInQuery":             "envía la CA de cliente en el cuerpo de la solicitud, nunca en la URL",
		"err.bodyLimit":               "límite de cuerpo %q inválido: usa un tamaño de 1KB a 1TB, como 50MB (unidades binarias: 50MB = 52428800 bytes)",
		"err.versionNotFound":         "versión %s no encontrada en el historial de este entorno",
		"err.logPolicyAge":            "edad máxima inválida %q: usa un número y una unidad, como 14d, 36h o 90m (mínimo 1m)",
		"err.logPolicySize":           "tamaño máximo inválido %q: usa un número y una unidad, como 200MB o 1GB (mínimo 1MB)",
		"err.logPolicyEmpty":          "indica la edad máxima, el tamaño máximo o ambos",
		"err.invalidLogCursor":        "cursor de log inválido: usa el valor \"before\" devuelto por la página anterior",
		"err.invalidMount":            "volumen inválido: usa un nombre de volumen o una ruta absoluta, y una ruta absoluta dentro del contenedor",
		"err.swarmInactive":           "Docker Swarm no está activo; termina la instalación primero",
		"host.unsupportedOS":          "dokk solo instala Docker en Linux (%s).",
		"host.unsupportedArch":        "Arquitectura no soportada (%s).",
		"host.needsRoot":              "dokk necesita ejecutarse como root para instalar Docker.",
		"job.dockerNoResponse":        "Docker está instalado pero no respondió",
		"joblog.docker":               "Comprobando Docker",
		"joblog.swarm":                "Activando Docker Swarm",
		"joblog.proxy":                "Iniciando Caddy",
		"joblog.installed":            "Docker %s, Swarm y Caddy están en marcha",
		"joblog.domain":               "Dominio global: %s",
		"joblog.acmeEmail":            "Email de Let's Encrypt: %s",
		"joblog.done":                 "Configuración completada",
	},
	langPT: {
		"err.invalidPortTimeout":      "prazo da porta %q inválido: segundos inteiros de 5s a 300s (ex. 90s, 2m)",
		"err.portNotOpen":             "a porta %d não está aberta na app no ar; a porta não foi trocada",
		"err.appBeingRemoved":         "uma app com esse nome está sendo removida; tente de novo em alguns segundos",
		"err.envBeingRemoved":         "um ambiente com esse nome está sendo removido; tente de novo em alguns segundos",
		"err.shuttingDown":            "o painel está reiniciando; tente de novo em alguns segundos",
		"err.interrupted":             "o painel desligou antes da troca; a versão no ar não foi tocada",
		"err.interruptedSwap":         "o painel desligou durante a troca; o Swarm termina e o histórico recebe o resultado quando o painel volta",
		"note.shuttingDown":           "o painel está reiniciando",
		"err.configSetFailed":         "não foi possível salvar as variáveis %s",
		"err.registryStatus":          "o registry respondeu %s",
		"err.registryLoginFailed":     "o login em %s falhou",
		"err.dockerConfig":            "não foi possível ler o config.json do docker",
		"err.invalidBody":             "corpo inválido",
		"err.appNotFound":             "app não encontrada",
		"err.actionRunning":           "já existe uma ação em andamento nesta app",
		"err.invalidAppName":          "nome inválido: use letras minúsculas, números e hífen",
		"err.invalidImage":            "imagem inválida",
		"err.invalidPort":             "porta inválida",
		"err.invalidEnvKey":           "variável inválida: %s",
		"err.appExists":               "já existe uma app com esse nome",
		"err.invalidConfig":           "nome ou valor inválido",
		"err.installSameImage":        "só dá pra instalar versões da mesma imagem da app",
		"err.alreadyDeployed":         "a app já tem deploy; troque a versão pela aba Versões",
		"err.unknownAction":           "ação desconhecida",
		"err.confirmMismatch":         "confirmação não confere com o nome da app",
		"err.logNotFound":             "log não encontrado",
		"err.streamingUnsupported":    "streaming não suportado",
		"err.unauthenticated":         "não autenticado",
		"err.setupRequired":           "crie o superusuário primeiro",
		"err.superuserExists":         "o superusuário já foi criado",
		"err.invalidEmail":            "e-mail inválido",
		"err.passwordTooShort":        "a senha precisa ter pelo menos %d caracteres",
		"err.tooManyAttempts":         "muitas tentativas; espere alguns minutos",
		"err.badCredentials":          "e-mail ou senha incorretos",
		"err.invalidProxy":            "lista de proxies confiáveis inválida: cada item é um IP ou CIDR (ex. 10.0.0.5, 172.18.0.0/16), no máximo 64",
		"err.invalidLang":             "idioma inválido",
		"err.jobRunning":              "já existe uma tarefa em andamento",
		"err.serverReady":             "o servidor já está pronto",
		"err.dockerNotInstalled":      "o Docker não está instalado",
		"err.invalidDomain":           "domínio inválido",
		"err.nothingToConfigure":      "nada para configurar",
		"err.invalidRegistry":         "registry inválido",
		"err.invalidRegistryUser":     "usuário inválido",
		"err.invalidRegistryPassword": "senha ou token inválido",
		"err.registryNotFound":        "registry não encontrado",
		"err.cookieRequired":          "isto exige uma sessão do navegador: entre no painel",
		"err.invalidTokenName":        "nome de token inválido",
		"err.tooManyTokens":           "limite de %d tokens atingido",
		"err.tokenNotFound":           "token não encontrado",
		"err.tokenMint":               "tokens e sessões são revogados pela sessão do navegador ou por um `dokk login`, nunca por um token de API",
		"err.tokenCreateBrowser":      "tokens de API são criados no painel, em Configurações → Tokens de API, numa sessão do navegador (não pelo `dokk login`, pelo MCP nem por outro token)",
		"err.invalidScope":            "escopo inválido: escolha read, operate e/ou admin, e todas as apps ou uma lista",
		"err.invalidTokenDays":        "validade inválida: 7, 30 ou 90 dias",
		"err.scopeTooWide":            "o escopo passa do que você (ou o pedido) pode conceder",
		"err.sessionNotFound":         "sessão não encontrada",
		"err.accessExpired":           "o access token expirou: renove com o refresh token (a CLI faz isso sozinha)",
		"err.sessionExpired":          "a sessão de login expirou: rode `dokk login` de novo",
		"err.tokenExpired":            "este token de API expirou: crie outro em Configurações → Tokens de API",
		"err.legacyTokenExpired":      "este token não tem escopo e deixou de valer 7 dias depois da atualização: rode `dokk login` de novo, ou crie um token com escopo para CI em Configurações → Tokens de API",
		"err.oauthScope":              "escopo inválido: use read, operate, admin e app:<nome>",
		"err.oauthAdminForbidden":     "só um admin pode conceder o escopo admin",
		"err.invalidRateLimit":        "o limite deve ficar entre %d e %d requisições por minuto",
		"err.rateLimited":             "requisições demais: o limite é %d por minuto por token",
		"warn.legacyToken":            "este token não tem escopo e deixa de valer em %s: rode `dokk login` de novo ou crie um token com escopo (Configurações → Tokens de API)",
		"err.forbidden":               "você não tem permissão para fazer isso",
		"err.lastAdmin":               "este é o último admin: promova outra pessoa antes",
		"err.userNotFound":            "usuário não encontrado",
		"err.inviteInvalid":           "este convite é inválido, já foi usado ou venceu",
		"err.emailTaken":              "este e-mail já tem uma conta",
		"err.wrongPassword":           "a senha atual está errada",
		"err.secondFactorRequired":    "é preciso um código do segundo fator, um código de recuperação ou uma chave de segurança",
		"err.badCode":                 "código inválido ou já usado",
		"err.challengeExpired":        "este login expirou; comece de novo pela senha",
		"err.enrollRequired":          "a autenticação em duas etapas é obrigatória: configure a sua para continuar",
		"err.webauthnUnavailable":     "chaves de segurança só funcionam em HTTPS com domínio (ou em localhost), não por endereço IP",
		"err.webauthnFailed":          "não foi possível registrar a chave de segurança; tente de novo",
		"err.need2FAFirst":            "ligue a sua própria autenticação em duas etapas antes de exigir de todos",
		"err.twoFactorOn":             "a autenticação em duas etapas já está ligada",
		"err.twoFactorOff":            "a autenticação em duas etapas não está ligada",
		"err.noPendingTotp":           "nenhuma configuração de duas etapas em andamento; comece de novo",
		"err.keyNotFound":             "chave de segurança não encontrada",
		"err.tooManyKeys":             "limite de %d chaves de segurança atingido",
		"err.invalidAccess":           "papel ou permissões de apps inválidos",
		"err.tooManyInvites":          "limite de %d convites pendentes atingido",
		"err.invalidGitHubAppID":      "App ID inválido",
		"err.invalidGitHubSlug":       "slug da App inválido",
		"err.invalidGitHubOrg":        "organização do GitHub inválida",
		"err.invalidTagFormat":        "o formato de tag precisa ter exatamente um {version} e formar uma tag válida",
		"err.tagFormatMismatch":       "a tag %s não casa com o formato desta app, %s",
		"err.invalidGitHubKey":        "chave privada inválida (PEM RSA)",
		"err.noRepo":                  "esta app não tem repositório vinculado",
		"err.invalidProvider":         "provedor inválido: use github ou gitlab",
		"err.invalidGitLabURL":        "URL do GitLab inválida (use https://…)",
		"err.invalidGitLabApp":        "Application ID ou Secret inválido",
		"err.gitlabNoApp":             "configure antes a OAuth Application do GitLab",
		"err.gitlabNotConnected":      "o GitLab não está conectado",
		"err.gitlabNoAccess":          "a conta do GitLab conectada não tem acesso a este projeto (precisa ser Developer ou mais)",
		"err.githubNotConfigured":     "a GitHub App não está configurada",
		"err.githubNotInstalled":      "a GitHub App não está instalada neste repositório",
		"err.githubAdminNeeded":       "peça a um admin para configurar o GitHub",
		"err.oauthBody":               "corpo inválido",
		"err.oauthRefreshParams":      "refresh_token e client_id são obrigatórios",
		"err.oauthRefreshInvalid":     "refresh token inválido ou expirado: rode `dokk login` de novo",
		"err.oauthRefreshReused":      "refresh token já usado: a sessão foi revogada por segurança; rode `dokk login` de novo",
		"err.oauthServer":             "erro interno",
		"err.oauthGrantType":          "use authorization_code ou refresh_token",
		"err.oauthCodeParams":         "code, client_id, redirect_uri e code_verifier são obrigatórios",
		"err.oauthCode":               "code inválido, expirado ou já usado",
		"err.oauthMismatch":           "client_id, redirect_uri ou code_verifier não conferem",
		"err.oauthTooManySessions":    "limite de sessões atingido; revogue alguma em Configurações",
		"err.repoLinked":              "o repo %s já está vinculado a outra app (%s)",
		"err.repoLinkedAnon":          "o repo %s já está vinculado a outra app",
		"err.githubRepoNotAccessible": "a GitHub App não enxerga %s: instale-a ou adicione o repositório em %s",
		"err.invalidRepo":             "repositório inválido: use owner/repo (GitLab: grupo/subgrupo/projeto)",
		"err.invalidTag":              "tag inválida",
		"err.shaNotFound":             "commit não encontrado no repositório",
		"err.tagExists":               "a tag %s já existe",
		"err.oauthTitle":              "A autorização falhou",
		"err.oauthHint":               "Volte ao aplicativo que abriu esta página e comece o login de novo.",
		"err.oauthClientID":           "client_id inválido ou ausente.",
		"err.oauthRedirect":           "O redirect_uri precisa ser um endereço de loopback (http://127.0.0.1:<porta>/… ou http://localhost:<porta>/…).",
		"err.oauthResponseType":       "Só response_type=code é suportado.",
		"err.oauthChallenge":          "É preciso um code_challenge PKCE com code_challenge_method=S256.",
		"err.oauthState":              "O parâmetro state é longo demais.",
		"err.invalidCmd":              "comando inválido",
		"err.invalidExecMode":         "modo inválido: use enter ou run",
		"err.invalidProcess":          "tipo de processo inválido",
		"err.execTimeout":             "o comando passou de 5 minutos e foi interrompido",
		"err.invalidLines":            "número de linhas inválido",
		"err.envNotFound":             "ambiente %s não encontrado (disponíveis: %s)",
		"err.envExists":               "o ambiente %s já existe",
		"err.invalidEnvName":          "nome de ambiente inválido: use de 1 a 16 letras minúsculas ou números",
		"err.envConfirmMismatch":      "confirmação não confere: digite %s",
		"err.deployRolledBack":        "a nova versão não subiu e o deploy foi revertido; a versão anterior continua no ar (%s)",
		"err.deployFailed":            "a app não subiu (%s); nada estava no ar antes, então não há versão anterior para voltar",
		"err.configStoredDown":        "a app já estava caída; o valor de %s ficou gravado e ela continua caída (%s)",
		"err.domainInUse":             "o domínio %s já é usado por %s/%s",
		"err.domainTaken":             "o domínio %s já está em uso",
		"err.envConflict":             "o ambiente da query (%s) e o do corpo (%s) são diferentes",
		"err.unknownField":            "campo desconhecido %s",
		"note.configNotTried":         "a app está parada: o valor ficou gravado sem ser testado e vale no próximo start",
		"err.caddyConfig":             "o Caddy recusou a configuração; a anterior continua valendo (%s)",
		"err.networkInUse":            "a rede %s está em uso por %s",
		"err.networkExists":           "a rede %s já existe",
		"err.networkNotFound":         "rede %s não encontrada",
		"err.invalidNetworkName":      "nome de rede inválido: use letras minúsculas, números e hífen (sem nomes reservados nem dokk-)",
		"err.invalidName":             "nome inválido: %s",
		"err.certMismatch":            "o certificado e a chave não combinam",
		"err.certNotCovering":         "o certificado não cobre os domínios da app",
		"err.certExpired":             "o certificado expirou",
		"err.certNotYetValid":         "o certificado ainda não é válido",
		"err.portClosed":              "o container subiu mas a porta %d nunca abriu",
		"err.portClosedDefault":       "o container subiu mas a porta %d nunca abriu (sem porta configurada: o tráfego do domínio vai para a %d; configure a porta da app com `dokk port set %s <porta>%s`)",
		"err.certDomains":             "o certificado próprio do ambiente não cobre este domínio; troque ou remova o certificado antes (dokk certs)",
		"err.certParse":               "não foi possível ler o certificado ou a chave",
		"err.certInQuery":             "envie o certificado e a chave no corpo da requisição, nunca na URL",
		"err.mtlsEmpty":               "a CA de cliente está vazia: envie o PEM de um ou mais certificados de CA",
		"err.mtlsParse":               "não foi possível ler a CA de cliente: envie só blocos PEM CERTIFICATE",
		"err.mtlsKey":                 "esse arquivo tem uma chave privada: envie só o certificado da CA (a chave nunca é necessária nem guardada)",
		"err.mtlsNotCA":               "este certificado não é de uma CA (basicConstraints CA:TRUE); envie a CA, não um certificado de cliente",
		"err.mtlsExpired":             "a CA de cliente expirou",
		"err.mtlsNotYetValid":         "a CA de cliente ainda não é válida",
		"err.mtlsTooBig":              "a CA de cliente é grande demais (256 KB no máximo)",
		"err.mtlsTooMany":             "certificados demais na CA de cliente (20 no máximo)",
		"err.mtlsPath":                "caminho inválido: comece com / e use só letras, dígitos e . _ ~ : @ + , = / - (sem *, %, espaços, // nem segmentos ..)",
		"err.mtlsPaths":               "caminhos demais (32 no máximo)",
		"err.mtlsCN":                  "CN inválido: só letras, dígitos, espaço e . _ @ - (64 caracteres no máximo)",
		"err.mtlsSubject":             "subject inválido: use a forma RFC 2253 que `dokk mtls show` ou X-Client-S-DN mostram, ex. CN=nome,O=org",
		"err.mtlsFilter":              "os filtros de CN e de subject precisam de pelo menos um caminho",
		"err.mtlsFilterBoth":          "use o filtro de CN ou o de subject, não os dois",
		"err.mtlsInQuery":             "envie a CA de cliente no corpo da requisição, nunca na URL",
		"err.bodyLimit":               "limite de corpo %q inválido: use um tamanho de 1KB a 1TB, como 50MB (unidades binárias: 50MB = 52428800 bytes)",
		"err.versionNotFound":         "versão %s não encontrada no histórico deste ambiente",
		"err.logPolicyAge":            "idade máxima inválida %q: use um número e uma unidade, como 14d, 36h ou 90m (mínimo 1m)",
		"err.logPolicySize":           "tamanho máximo inválido %q: use um número e uma unidade, como 200MB ou 1GB (mínimo 1MB)",
		"err.logPolicyEmpty":          "informe a idade máxima, o tamanho máximo ou os dois",
		"err.invalidLogCursor":        "cursor de log inválido: use o valor \"before\" devolvido pela página anterior",
		"err.invalidMount":            "volume inválido: use um nome de volume ou caminho absoluto, e um caminho absoluto dentro do container",
		"err.swarmInactive":           "o Docker Swarm não está ativo; termine a instalação primeiro",
		"host.unsupportedOS":          "O dokk só instala o Docker em Linux (%s).",
		"host.unsupportedArch":        "Arquitetura não suportada (%s).",
		"host.needsRoot":              "O dokk precisa rodar como root para instalar o Docker.",
		"job.dockerNoResponse":        "o Docker está instalado mas não respondeu",
		"joblog.docker":               "Verificando o Docker",
		"joblog.swarm":                "Ligando o Docker Swarm",
		"joblog.proxy":                "Subindo o Caddy",
		"joblog.installed":            "Docker %s, Swarm e Caddy estão de pé",
		"joblog.domain":               "Domínio global: %s",
		"joblog.acmeEmail":            "E-mail do Let's Encrypt: %s",
		"joblog.done":                 "Configuração concluída",
	},
}

// portClosedMsg: a porta que não abriu; sem porta configurada (def), diz que
// era a padrão e como configurar outra.
func portClosedMsg(lang string, port int, def bool, r swarm.Ref) string {
	if def {
		app, env := swarm.PortSetArgs(r)
		return msgLang(lang, "err.portClosedDefault", port, port, app, env)
	}
	return msgLang(lang, "err.portClosed", port)
}
