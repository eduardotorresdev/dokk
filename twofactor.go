package main

import (
	"bytes"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"rsc.io/qr"
)

// 2FA opcional por usuário, que o admin pode exigir de todos.
//
// Ter 2FA é ter o TOTP ligado (app autenticador). Com ele vêm 10 códigos de
// recuperação de uso único e, onde o navegador permite (HTTPS com domínio ou
// localhost), chaves de segurança WebAuthn como alternativa no segundo passo.
//
// Login: senha certa + 2FA → nenhuma sessão; o servidor devolve um desafio
// assinado (challengeTTL, preso ao usuário e à chave dele) e só o segundo
// passo — código TOTP, código de recuperação ou chave de segurança — abre a
// sessão. O limitador conta as falhas do segundo passo por IP e por usuário.
//
// Mexer no 2FA já ligado (desligar, códigos novos, chaves) pede a senha atual
// e um código do segundo fator. Zerar o 2FA de alguém só existe na CLI local:
// `dokk user reset-2fa`.
const (
	challengeTTL  = 5 * time.Minute
	recoveryCodes = 10
	maxKeys       = 10
	maxKeyName    = 64
	totpIssuer    = "dokk"
)

// securityKey é uma credencial WebAuthn do usuário. RPID é o host em que foi
// registrada: só serve nele (regra do WebAuthn).
type securityKey struct {
	ID         string              `json:"id"`
	Name       string              `json:"name"`
	RPID       string              `json:"rp-id"`
	CreatedAt  time.Time           `json:"created-at"`
	Credential webauthn.Credential `json:"credential"`
}

type ceremony struct {
	data webauthn.SessionData
	exp  time.Time
}

var (
	errBadCode      = errors.New("código inválido")
	errTwoFactorOn  = errors.New("2FA já ligado")
	errTwoFactorOff = errors.New("2FA desligado")
	errNoPending    = errors.New("sem inscrição pendente")
	errKeyNotFound  = errors.New("chave não encontrada")
	errTooManyKeys  = errors.New("limite de chaves")
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

func (u *user) has2FA() bool { return u != nil && len(u.TOTPSecret) > 0 }

// mustEnroll: o admin exige 2FA e este usuário ainda não tem.
func (a *auth) mustEnroll(u *user) bool { return !u.has2FA() && a.snapshot().Require2FA }

// ---------- desafio do segundo passo ----------

// O desafio é assinado com uma chave derivada da chave de sessão do usuário
// e leva o prefixo "2fa:": não passa por cookie de sessão (outra chave, outro
// formato) e morre quando a chave do usuário muda.
func challengeKey(u *user) []byte { return sessionMAC(u.SessionKey, []byte("dokk 2fa challenge")) }

func (a *auth) signChallenge(u *user) string {
	payload := []byte("2fa:" + u.ID + ":" + strconv.FormatInt(a.now().Add(challengeTTL).Unix(), 10))
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(sessionMAC(challengeKey(u), payload))
}

func (a *auth) challengeUser(token string) *user {
	p64, sig64, _ := strings.Cut(token, ".")
	payload, err1 := base64.RawURLEncoding.DecodeString(p64)
	sig, err2 := base64.RawURLEncoding.DecodeString(sig64)
	parts := strings.Split(string(payload), ":")
	if err1 != nil || err2 != nil || len(parts) != 3 || parts[0] != "2fa" {
		return nil
	}
	exp, err := strconv.ParseInt(parts[2], 10, 64)
	u := a.byID(parts[1])
	if err != nil || a.now().Unix() >= exp || u == nil || !u.has2FA() || subtle.ConstantTimeCompare(sig, sessionMAC(challengeKey(u), payload)) != 1 {
		return nil
	}
	return u
}

// ---------- códigos ----------

func newRecoveryCodes() (plain, hashed []string) {
	for range recoveryCodes {
		c := b32.EncodeToString(randomBytes(10)) // 80 bits
		plain = append(plain, c[:4]+"-"+c[4:8]+"-"+c[8:12]+"-"+c[12:])
		hashed = append(hashed, hashToken(c))
	}
	return plain, hashed
}

func normalizeRecovery(code string) string {
	return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(code))
}

func (db *usersFile) user(id string) (*user, error) {
	i := slices.IndexFunc(db.Users, func(u user) bool { return u.ID == id })
	if i < 0 {
		return nil, errUserNotFound
	}
	return &db.Users[i], nil
}

// useCode confere e CONSOME um código do segundo fator: o do TOTP marca o
// passo (não vale de novo) e o de recuperação é apagado.
func (a *auth) useCode(id, code string) error {
	code = strings.TrimSpace(code)
	return a.update(func(db *usersFile) error {
		u, err := db.user(id)
		if err != nil || !u.has2FA() || code == "" {
			return errBadCode
		}
		if step, ok := totpVerify(u.TOTPSecret, code, a.now(), u.TOTPStep); ok {
			u.TOTPStep = step
			return nil
		}
		h, found := []byte(hashToken(normalizeRecovery(code))), -1
		for i, x := range u.Recovery {
			if subtle.ConstantTimeCompare(h, []byte(x)) == 1 {
				found = i
			}
		}
		if found < 0 {
			return errBadCode
		}
		u.Recovery = slices.Delete(slices.Clone(u.Recovery), found, found+1)
		return nil
	})
}

// secondFactorFailed conta a falha por IP e por usuário (o bloqueio por
// usuário vale de qualquer IP e não some refazendo o passo da senha).
func (a *auth) secondFactorFailed(r *http.Request, u *user) {
	ip := clientIP(r)
	a.limiter.fail(ip)
	// Registro para o admin quando o limite da conta dispara (uma vez por
	// janela): quem chega aqui já acertou a senha dela.
	if a.limiter.fail("user:"+u.ID) == maxLoginFails {
		log.Printf("2fa: limite de tentativas da conta %s atingido (última do IP %s); o segundo fator fica bloqueado por %v", u.Email, ip, loginWindow)
	}
	time.Sleep(failDelay)
}

func (a *auth) secondFactorAllowed(w http.ResponseWriter, r *http.Request, u *user) bool {
	if !a.limiter.allow(clientIP(r)) || !a.limiter.allow("user:"+u.ID) {
		writeError(w, r, http.StatusTooManyRequests, "err.tooManyAttempts")
		return false
	}
	return true
}

func (a *auth) secondFactorOK(r *http.Request, u *user) {
	a.limiter.reset(clientIP(r))
	a.limiter.reset("user:" + u.ID)
}

// checkCode é o segundo fator por código, com o limitador; já responde o erro
// (failStatus: 401 no login, 403 numa sessão aberta).
func (a *auth) checkCode(w http.ResponseWriter, r *http.Request, u *user, code string, failStatus int) bool {
	if !a.secondFactorAllowed(w, r, u) {
		return false
	}
	if err := a.useCode(u.ID, code); err != nil {
		a.secondFactorFailed(r, u)
		writeError(w, r, failStatus, "err.badCode")
		return false
	}
	a.secondFactorOK(r, u)
	return true
}

// stepUp: operações sensíveis do 2FA pedem a senha atual e, se o usuário já
// tem 2FA, um código dele.
func (a *auth) stepUp(w http.ResponseWriter, r *http.Request, u *user, password, code string) bool {
	ip := clientIP(r)
	if !a.limiter.allow(ip) {
		writeError(w, r, http.StatusTooManyRequests, "err.tooManyAttempts")
		return false
	}
	if subtle.ConstantTimeCompare(hashPassword(password, u.Salt), u.Hash) != 1 {
		a.limiter.fail(ip)
		writeError(w, r, http.StatusForbidden, "err.wrongPassword")
		return false
	}
	return !u.has2FA() || a.checkCode(w, r, u, code, http.StatusForbidden)
}

// reset2FA apaga TOTP, chaves e códigos e troca a chave do usuário (sessões
// e tokens caem). Só a CLI local chama: não existe rota para isto.
func (a *auth) reset2FA(id string) error {
	err := a.update(func(db *usersFile) error {
		u, err := db.user(id)
		if err != nil {
			return err
		}
		u.TOTPSecret, u.TOTPStep, u.TOTPPending, u.Recovery, u.Keys = nil, 0, nil, nil, nil
		u.SessionKey = randomBytes(32)
		return nil
	})
	if err == nil {
		a.tokens.removeOwner(id)
	}
	return err
}

// ---------- WebAuthn ----------

// relyingParty monta o RP a partir do host por onde a requisição chegou
// (nunca de um campo do corpo). O WebAuthn só existe em HTTPS com domínio ou
// em localhost: um endereço IP não é um RP ID válido.
func relyingParty(r *http.Request) (*webauthn.WebAuthn, string, bool) {
	origin := publicOrigin(r)
	u, err := url.Parse(origin)
	if err != nil {
		return nil, "", false
	}
	host := strings.ToLower(u.Hostname())
	local := host == "localhost" || strings.HasSuffix(host, ".localhost")
	if host == "" || net.ParseIP(host) != nil || (u.Scheme != "https" && !local) {
		return nil, "", false
	}
	w, err := webauthn.New(&webauthn.Config{RPID: host, RPDisplayName: totpIssuer, RPOrigins: []string{origin}})
	return w, host, err == nil
}

// waUser apresenta o usuário à biblioteca, só com as chaves deste host.
type waUser struct {
	u    *user
	rpid string
}

func (w waUser) WebAuthnID() []byte   { return []byte(w.u.ID) }
func (w waUser) WebAuthnName() string { return w.u.Email }
func (w waUser) WebAuthnDisplayName() string {
	if w.u.Name != "" {
		return w.u.Name
	}
	return w.u.Email
}
func (w waUser) WebAuthnCredentials() []webauthn.Credential {
	out := []webauthn.Credential{}
	for _, k := range w.u.Keys {
		if k.RPID == w.rpid {
			out = append(out, k.Credential)
		}
	}
	return out
}

// As cerimônias em andamento ficam na memória, uma por usuário e tipo
// ("login" ou "register"), pelo mesmo prazo do desafio.
func (a *auth) putCeremony(key string, s *webauthn.SessionData) {
	a.waMu.Lock()
	defer a.waMu.Unlock()
	if a.wa == nil {
		a.wa = map[string]ceremony{}
	}
	a.wa[key] = ceremony{*s, a.now().Add(challengeTTL)}
}

func (a *auth) takeCeremony(key string) (webauthn.SessionData, bool) {
	a.waMu.Lock()
	defer a.waMu.Unlock()
	c, ok := a.wa[key]
	delete(a.wa, key)
	return c.data, ok && a.now().Before(c.exp)
}

// assertKey confere a asserção de uma chave do usuário contra a cerimônia
// guardada em ceremony e grava o contador novo da chave. ok=false: recusada
// (cerimônia vencida, assinatura errada ou contador que anda para trás, sinal
// de chave clonada).
func (a *auth) assertKey(wa *webauthn.WebAuthn, rpid string, u *user, ceremony string, raw json.RawMessage) (bool, error) {
	var cred *webauthn.Credential
	session, ok := a.takeCeremony(ceremony)
	parsed, err := protocol.ParseCredentialRequestResponseBody(bytes.NewReader(raw))
	if ok && err == nil {
		cred, err = wa.ValidateLogin(waUser{u, rpid}, session, parsed)
	}
	if !ok || err != nil || cred.Authenticator.CloneWarning {
		return false, nil
	}
	return true, a.update(func(db *usersFile) error {
		x, err := db.user(u.ID)
		if err != nil {
			return err
		}
		keys := slices.Clone(x.Keys)
		for i := range keys {
			if bytes.Equal(keys[i].Credential.ID, cred.ID) {
				keys[i].Credential = *cred
			}
		}
		x.Keys = keys
		return nil
	})
}

// passwordSecondFactor: com 2FA ligado, trocar a senha pede também um código
// (TOTP ou de recuperação) ou uma chave de segurança (cerimônia aberta em
// POST /api/password/webauthn/begin). Já responde o erro.
func (a *auth) passwordSecondFactor(w http.ResponseWriter, r *http.Request, u *user, code string, credential json.RawMessage) bool {
	switch {
	case !u.has2FA():
		return true
	case len(credential) > 0:
		wa, rpid, ok := relyingParty(r)
		if !ok {
			writeError(w, r, http.StatusBadRequest, "err.webauthnUnavailable")
			return false
		}
		if !a.secondFactorAllowed(w, r, u) {
			return false
		}
		ok, err := a.assertKey(wa, rpid, u, u.ID+":password", credential)
		if err != nil {
			writeErr(w, r, err)
			return false
		}
		if !ok {
			a.secondFactorFailed(r, u)
			writeError(w, r, http.StatusForbidden, "err.badCode")
			return false
		}
		a.secondFactorOK(r, u)
		return true
	case strings.TrimSpace(code) != "":
		return a.checkCode(w, r, u, code, http.StatusForbidden)
	}
	writeError(w, r, http.StatusBadRequest, "err.secondFactorRequired")
	return false
}

// ---------- rotas ----------

func twoFactorRoutes(mux *http.ServeMux, a *auth) {
	type body struct {
		Challenge  string          `json:"challenge"`
		Code       string          `json:"code"`
		Password   string          `json:"password"`
		Name       string          `json:"name"`
		Required   bool            `json:"required"`
		Credential json.RawMessage `json:"credential"`
	}
	read := func(r *http.Request) (b body) {
		json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&b)
		return b
	}
	fail := func(w http.ResponseWriter, r *http.Request, err error) {
		switch {
		case errors.Is(err, errBadCode):
			writeError(w, r, http.StatusForbidden, "err.badCode")
		case errors.Is(err, errTwoFactorOn):
			writeError(w, r, http.StatusConflict, "err.twoFactorOn")
		case errors.Is(err, errTwoFactorOff):
			writeError(w, r, http.StatusConflict, "err.twoFactorOff")
		case errors.Is(err, errNoPending):
			writeError(w, r, http.StatusConflict, "err.noPendingTotp")
		case errors.Is(err, errKeyNotFound):
			writeError(w, r, http.StatusNotFound, "err.keyNotFound")
		case errors.Is(err, errTooManyKeys):
			writeError(w, r, http.StatusConflict, "err.tooManyKeys", maxKeys)
		case errors.Is(err, errUserNotFound):
			writeError(w, r, http.StatusNotFound, "err.userNotFound")
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
	}
	// Toda resposta daqui pode levar segredo (desafio, segredo do TOTP,
	// códigos): nunca em cache.
	noStore := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			h(w, r)
		}
	}
	// loginUser: o usuário do desafio, já com o limitador conferido.
	loginUser := func(w http.ResponseWriter, r *http.Request, b body) *user {
		ip := clientIP(r)
		if !a.limiter.allow(ip) {
			writeError(w, r, http.StatusTooManyRequests, "err.tooManyAttempts")
			return nil
		}
		u := a.challengeUser(b.Challenge)
		if u == nil {
			a.limiter.fail(ip)
			writeError(w, r, http.StatusUnauthorized, "err.challengeExpired")
			return nil
		}
		if !a.secondFactorAllowed(w, r, u) {
			return nil
		}
		return u
	}
	// self: mexer no próprio 2FA exige a sessão do navegador, nunca um token.
	self := func(w http.ResponseWriter, r *http.Request) *user {
		u, _ := a.cookieOnly(w, r)
		return u
	}
	// Com o 2FA ligado: senha + código antes de qualquer mudança.
	confirmed := func(w http.ResponseWriter, r *http.Request, b body) *user {
		u := self(w, r)
		if u == nil {
			return nil
		}
		if !u.has2FA() {
			writeError(w, r, http.StatusConflict, "err.twoFactorOff")
			return nil
		}
		if !a.stepUp(w, r, u, b.Password, b.Code) {
			return nil
		}
		return u
	}
	rp := func(w http.ResponseWriter, r *http.Request) (*webauthn.WebAuthn, string, bool) {
		wa, rpid, ok := relyingParty(r)
		if !ok {
			writeError(w, r, http.StatusBadRequest, "err.webauthnUnavailable")
		}
		return wa, rpid, ok
	}

	// ----- segundo passo do login -----

	mux.HandleFunc("POST /api/login/2fa", noStore(func(w http.ResponseWriter, r *http.Request) {
		b := read(r)
		u := loginUser(w, r, b)
		if u == nil || !a.checkCode(w, r, u, b.Code, http.StatusUnauthorized) {
			return
		}
		a.startSession(w, r, u)
		writeJSON(w, http.StatusOK, userJSON(u))
	}))

	mux.HandleFunc("POST /api/login/webauthn/begin", noStore(func(w http.ResponseWriter, r *http.Request) {
		u := loginUser(w, r, read(r))
		if u == nil {
			return
		}
		wa, rpid, ok := rp(w, r)
		if !ok {
			return
		}
		opts, session, err := wa.BeginLogin(waUser{u, rpid})
		if err != nil {
			// Sem chave neste host, por exemplo.
			writeError(w, r, http.StatusBadRequest, "err.webauthnUnavailable")
			return
		}
		a.putCeremony(u.ID+":login", session)
		writeJSON(w, http.StatusOK, opts)
	}))

	mux.HandleFunc("POST /api/login/webauthn/finish", noStore(func(w http.ResponseWriter, r *http.Request) {
		b := read(r)
		u := loginUser(w, r, b)
		if u == nil {
			return
		}
		wa, rpid, ok := rp(w, r)
		if !ok {
			return
		}
		ok, err := a.assertKey(wa, rpid, u, u.ID+":login", b.Credential)
		if err == nil && !ok {
			a.secondFactorFailed(r, u)
			writeError(w, r, http.StatusUnauthorized, "err.badCode")
			return
		}
		if err != nil {
			fail(w, r, err)
			return
		}
		a.secondFactorOK(r, u)
		a.startSession(w, r, u)
		writeJSON(w, http.StatusOK, userJSON(u))
	}))

	// ----- o 2FA do próprio usuário -----

	type keyOut struct {
		ID        string    `json:"id"`
		Name      string    `json:"name"`
		Host      string    `json:"host"`
		CreatedAt time.Time `json:"createdAt"`
	}
	mux.HandleFunc("GET /api/2fa", noStore(func(w http.ResponseWriter, r *http.Request) {
		u := userOf(r)
		keys := []keyOut{}
		for _, k := range u.Keys {
			keys = append(keys, keyOut{k.ID, k.Name, k.RPID, k.CreatedAt})
		}
		_, _, webauthnOK := relyingParty(r)
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled": u.has2FA(), "recovery": len(u.Recovery), "keys": keys,
			"webauthn": webauthnOK, "required": a.snapshot().Require2FA,
		})
	}))

	// Começa a inscrição: o segredo novo fica pendente até o primeiro código
	// certo. Ele sai só aqui, no corpo (para digitar à mão), e dentro do QR.
	mux.HandleFunc("POST /api/2fa/totp", noStore(func(w http.ResponseWriter, r *http.Request) {
		u := self(w, r)
		if u == nil {
			return
		}
		secret := randomBytes(20)
		err := a.update(func(db *usersFile) error {
			x, err := db.user(u.ID)
			if err != nil {
				return err
			}
			if x.has2FA() {
				return errTwoFactorOn
			}
			x.TOTPPending = secret
			return nil
		})
		if err != nil {
			fail(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"secret": b32.EncodeToString(secret), "account": u.Email, "issuer": totpIssuer})
	}))

	// QR do segredo pendente de quem está logado (o URI otpauth vai dentro da
	// imagem; nada de segredo na URL).
	mux.HandleFunc("GET /api/2fa/totp/qr", noStore(func(w http.ResponseWriter, r *http.Request) {
		u := self(w, r)
		if u == nil {
			return
		}
		if len(u.TOTPPending) == 0 {
			writeError(w, r, http.StatusNotFound, "err.noPendingTotp")
			return
		}
		uri := url.URL{Scheme: "otpauth", Host: "totp", Path: "/" + totpIssuer + ":" + u.Email,
			RawQuery: url.Values{"secret": {b32.EncodeToString(u.TOTPPending)}, "issuer": {totpIssuer}}.Encode()}
		code, err := qr.Encode(uri.String(), qr.M)
		if err != nil {
			log.Printf("2fa: QR: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "qr"})
			return
		}
		code.Scale = 6
		w.Header().Set("Content-Type", "image/png")
		w.Write(code.PNG())
	}))

	// O primeiro código certo liga o 2FA e devolve os códigos de recuperação
	// (esta é a única vez em que aparecem).
	mux.HandleFunc("POST /api/2fa/totp/confirm", noStore(func(w http.ResponseWriter, r *http.Request) {
		u := self(w, r)
		if u == nil {
			return
		}
		ip := clientIP(r)
		if !a.limiter.allow(ip) {
			writeError(w, r, http.StatusTooManyRequests, "err.tooManyAttempts")
			return
		}
		code := strings.TrimSpace(read(r).Code)
		plain, hashed := newRecoveryCodes()
		err := a.update(func(db *usersFile) error {
			x, err := db.user(u.ID)
			switch {
			case err != nil:
				return err
			case x.has2FA():
				return errTwoFactorOn
			case len(x.TOTPPending) == 0:
				return errNoPending
			}
			step, ok := totpVerify(x.TOTPPending, code, a.now(), 0)
			if !ok {
				return errBadCode
			}
			x.TOTPSecret, x.TOTPStep, x.TOTPPending, x.Recovery = x.TOTPPending, step, nil, hashed
			return nil
		})
		if errors.Is(err, errBadCode) {
			a.limiter.fail(ip)
		}
		if err != nil {
			fail(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"recovery": plain})
	}))

	// Códigos novos: os antigos deixam de valer.
	mux.HandleFunc("POST /api/2fa/recovery", noStore(func(w http.ResponseWriter, r *http.Request) {
		u := confirmed(w, r, read(r))
		if u == nil {
			return
		}
		plain, hashed := newRecoveryCodes()
		err := a.update(func(db *usersFile) error {
			x, err := db.user(u.ID)
			if err == nil {
				x.Recovery = hashed
			}
			return err
		})
		if err != nil {
			fail(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"recovery": plain})
	}))

	// Desliga o 2FA: TOTP, chaves e códigos.
	mux.HandleFunc("DELETE /api/2fa", noStore(func(w http.ResponseWriter, r *http.Request) {
		u := confirmed(w, r, read(r))
		if u == nil {
			return
		}
		err := a.update(func(db *usersFile) error {
			x, err := db.user(u.ID)
			if err == nil {
				x.TOTPSecret, x.TOTPStep, x.TOTPPending, x.Recovery, x.Keys = nil, 0, nil, nil, nil
			}
			return err
		})
		if err != nil {
			fail(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{})
	}))

	// Troca de senha com chave de segurança: só o desafio; a senha atual e a
	// asserção vão juntas no PUT /api/password.
	mux.HandleFunc("POST /api/password/webauthn/begin", noStore(func(w http.ResponseWriter, r *http.Request) {
		u, ok := a.cookieOnly(w, r)
		if !ok {
			return
		}
		wa, rpid, ok := rp(w, r)
		if !ok {
			return
		}
		opts, session, err := wa.BeginLogin(waUser{u, rpid})
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "err.webauthnUnavailable")
			return
		}
		a.putCeremony(u.ID+":password", session)
		writeJSON(w, http.StatusOK, opts)
	}))

	// Chave de segurança nova (senha + código antes de o navegador pedir a chave).
	mux.HandleFunc("POST /api/2fa/webauthn/begin", noStore(func(w http.ResponseWriter, r *http.Request) {
		wa, rpid, ok := rp(w, r)
		if !ok {
			return
		}
		u := confirmed(w, r, read(r))
		if u == nil {
			return
		}
		who := waUser{u, rpid}
		opts, session, err := wa.BeginRegistration(who, webauthn.WithExclusions(webauthn.Credentials(who.WebAuthnCredentials()).CredentialDescriptors()))
		if err != nil {
			writeError(w, r, http.StatusBadRequest, "err.webauthnUnavailable")
			return
		}
		a.putCeremony(u.ID+":register", session)
		writeJSON(w, http.StatusOK, opts)
	}))

	mux.HandleFunc("POST /api/2fa/webauthn/finish", noStore(func(w http.ResponseWriter, r *http.Request) {
		wa, rpid, ok := rp(w, r)
		if !ok {
			return
		}
		u := self(w, r)
		if u == nil {
			return
		}
		b := read(r)
		name := strings.TrimSpace(b.Name)
		session, ok := a.takeCeremony(u.ID + ":register")
		parsed, err := protocol.ParseCredentialCreationResponseBody(bytes.NewReader(b.Credential))
		var cred *webauthn.Credential
		if ok && err == nil {
			cred, err = wa.CreateCredential(waUser{u, rpid}, session, parsed)
		}
		if !ok || err != nil || len(name) > maxKeyName {
			writeError(w, r, http.StatusBadRequest, "err.webauthnFailed")
			return
		}
		key := securityKey{ID: hex.EncodeToString(randomBytes(8)), Name: name, RPID: rpid, CreatedAt: a.now().UTC(), Credential: *cred}
		err = a.update(func(db *usersFile) error {
			x, err := db.user(u.ID)
			switch {
			case err != nil:
				return err
			case !x.has2FA():
				return errTwoFactorOff
			case len(x.Keys) >= maxKeys:
				return errTooManyKeys
			}
			x.Keys = append(slices.Clone(x.Keys), key)
			return nil
		})
		if err != nil {
			fail(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, keyOut{key.ID, key.Name, key.RPID, key.CreatedAt})
	}))

	mux.HandleFunc("DELETE /api/2fa/webauthn/{id}", noStore(func(w http.ResponseWriter, r *http.Request) {
		u := confirmed(w, r, read(r))
		if u == nil {
			return
		}
		err := a.update(func(db *usersFile) error {
			x, err := db.user(u.ID)
			if err != nil {
				return err
			}
			keys := slices.DeleteFunc(slices.Clone(x.Keys), func(k securityKey) bool { return k.ID == r.PathValue("id") })
			if len(keys) == len(x.Keys) {
				return errKeyNotFound
			}
			x.Keys = keys
			return nil
		})
		if err != nil {
			fail(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{})
	}))

	// Exigir 2FA de todos. Quem liga precisa já ter o seu: senão o próprio
	// admin ficaria preso na tela de inscrição sem ter testado o caminho.
	mux.HandleFunc("PUT /api/2fa/required", noStore(func(w http.ResponseWriter, r *http.Request) {
		u := self(w, r)
		if u == nil {
			return
		}
		b := read(r)
		if b.Required && !u.has2FA() {
			writeError(w, r, http.StatusConflict, "err.need2FAFirst")
			return
		}
		if err := a.update(func(db *usersFile) error { db.Require2FA = b.Required; return nil }); err != nil {
			fail(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"required": b.Required})
	}))
}
