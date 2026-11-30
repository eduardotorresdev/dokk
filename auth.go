package main

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"sync"
	"time"

	"dokk/store"
)

// Login por e-mail e senha com sessão em cookie assinado (HMAC), sem estado
// de sessão no servidor. Os usuários ficam no dokk.db (ver
// users.go); enquanto não houver nenhum, o site só mostra o formulário de
// primeira execução, que cria o primeiro admin.
const (
	sessionCookie = "dokk_session"
	sessionTTL    = 30 * 24 * time.Hour
	minPassword   = 10
)

// pbkdf2Iter é variável só para o TestMain baixar: 600 mil rodadas por
// senha deixavam o go test -race acima dos 10 minutos padrão.
var pbkdf2Iter = 600_000

type auth struct {
	dir     string    // o diretório de dados
	st      *store.DB // o dokk.db
	mu      sync.Mutex
	db      usersFile
	ver     int64 // versão do doc "users" lida: outro processo (dokk user) pode regravar
	limiter *loginLimiter
	waMu    sync.Mutex
	wa      map[string]ceremony // cerimônias WebAuthn em andamento (twofactor.go)
	prefs   *prefs              // idioma salvo; main.go liga depois do newAuth
	tokens  *tokenStore         // tokens de API (Bearer); main.go liga depois do newAuth
	rate    *rateLimiter        // limite por token; main.go liga (nil = sem limite)
	now     func() time.Time
}

var errSuperuserExists = errors.New("o superusuário já foi criado")

// newAuth abre o dokk.db do diretório de dados (migrando os JSON na
// primeira vez).
func newAuth(dir string) (*auth, error) {
	st, err := store.Data(dir)
	if err != nil {
		return nil, err
	}
	a := &auth{dir: dir, st: st, limiter: &loginLimiter{st: st}, now: time.Now}
	if err := a.load(); err != nil {
		return nil, err
	}
	return a, nil
}

func hashPassword(password string, salt []byte) []byte {
	h, _ := pbkdf2.Key(sha256.New, password, salt, pbkdf2Iter, 32)
	return h
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

// createSuperuser grava o primeiro admin (só se ainda não houver usuário).
func (a *auth) createSuperuser(name, email, password string) (*user, error) {
	u := newUser(name, email, password, roleAdmin, nil, a.now())
	err := a.update(func(db *usersFile) error {
		if len(db.Users) > 0 {
			return errSuperuserExists
		}
		db.Users = append(db.Users, u)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func sessionMAC(key, payload []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	return mac.Sum(nil)
}

// cookie = base64(id do usuário + ":" + expiração unix) + "." + base64(hmac),
// assinado com a chave DO usuário: trocar a senha ou remover o usuário
// derruba as sessões dele na hora.
func (a *auth) sign(u *user, exp time.Time) string {
	payload := []byte(u.ID + ":" + strconv.FormatInt(exp.Unix(), 10))
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(sessionMAC(u.SessionKey, payload))
}

// cookieUser devolve o dono de um cookie válido (nil caso contrário).
func (a *auth) cookieUser(token string) *user {
	p64, sig64, ok := strings.Cut(token, ".")
	if !ok {
		return nil
	}
	payload, err1 := base64.RawURLEncoding.DecodeString(p64)
	sig, err2 := base64.RawURLEncoding.DecodeString(sig64)
	if err1 != nil || err2 != nil {
		return nil
	}
	// Cookie de antes da migração só tem a expiração: vale para quem ainda
	// tem a chave que o assinou (o superusuário migrado).
	id, expStr, hasID := strings.Cut(string(payload), ":")
	if !hasID {
		id, expStr = "", id
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || a.now().Unix() >= exp {
		return nil
	}
	for _, u := range a.snapshot().Users {
		if (id == "" || u.ID == id) && len(u.SessionKey) >= 16 && hmac.Equal(sig, sessionMAC(u.SessionKey, payload)) {
			return &u
		}
	}
	return nil
}

// identify: com Authorization, só o Bearer conta (o cookie é ignorado); sem
// ele, vale o cookie de sessão. O Bearer vale enquanto o dono existir, não
// trocar a senha (a marca da chave é a de quando foi emitido) e não estiver
// devendo a inscrição no 2FA; e só com o escopo dele (user.scope).
func (a *auth) identify(r *http.Request) *user {
	u, _ := a.identifyKey(r)
	return u
}

// identifyKey é o identify com a mensagem da recusa de um Bearer que existe
// mas não vale mais (vencido); "" nos outros casos.
func (a *auth) identifyKey(r *http.Request) (*user, string) {
	tok, has := bearer(r)
	if !has {
		return a.cookieOwner(r), ""
	}
	owner, key, scope, c, why, ok := a.tokens.lookup(tok)
	if !ok {
		return nil, why
	}
	u := a.byID(owner)
	if u == nil || key != keyPrint(u) || a.mustEnroll(u) {
		return nil, ""
	}
	u.scope, u.cred = scope, &c
	return u, ""
}

func (a *auth) cookieOwner(r *http.Request) *user {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	return a.cookieUser(c.Value)
}

func (a *auth) cookieLoggedIn(r *http.Request) bool { return a.cookieOwner(r) != nil }

// cookieOnly: operações de conta exigem a sessão do navegador, nunca um token.
func (a *auth) cookieOnly(w http.ResponseWriter, r *http.Request) (*user, bool) {
	u := a.cookieOwner(r)
	if _, has := bearer(r); has || u == nil {
		writeError(w, r, http.StatusForbidden, "err.cookieRequired")
		return nil, false
	}
	return u, true
}

func (a *auth) setCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    value,
		Path:     panelPath("/"),
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   requestScheme(r) == "https",
		SameSite: http.SameSiteLaxMode,
	})
}

func (a *auth) startSession(w http.ResponseWriter, r *http.Request, u *user) {
	a.setCookie(w, r, a.sign(u, a.now().Add(sessionTTL)), int(sessionTTL.Seconds()))
}

// userJSON é o que a UI sabe de quem está logado: o papel e, para membro, o
// nível em cada app liberada (admin não precisa: pode tudo).
func userJSON(u *user) map[string]any {
	apps := map[string]string{}
	out := map[string]any{"id": u.ID, "name": u.Name, "email": u.Email, "role": u.Role, "apps": apps}
	if u.scope == nil {
		if !u.admin() {
			for k, v := range u.Grants {
				apps[k] = v
			}
		}
		return out
	}
	// Vindo de um token ou sessão do OAuth: o que vale é o escopo ∩ o dono, e é
	// isso que o agente vê (o papel e os níveis já cortados, mais o escopo).
	// "*" = toda app (escopo sem lista de apps, de um dono admin).
	out["scope"] = u.scope
	if u.admin() {
		out["role"] = roleAdmin
		return out
	}
	out["role"] = roleMember
	names := map[string]bool{}
	for k := range u.Grants {
		names[k] = true
	}
	for _, k := range u.scope.Apps {
		names[k] = true
	}
	for k := range names {
		if l := u.level(k); l != "" {
			apps[k] = l
		}
	}
	if u.Role == roleAdmin && u.scope.Apps == nil {
		if l := u.level("*"); l != "" {
			apps["*"] = l
		}
	}
	return out
}

// validAccount confere e-mail e senha de uma conta nova; "" = ok.
func validAccount(email, password string) (key string, args []any) {
	if addr, err := mail.ParseAddress(email); err != nil || addr.Address != email {
		return "err.invalidEmail", nil
	}
	if len(password) < minPassword {
		return "err.passwordTooShort", []any{minPassword}
	}
	return "", nil
}

// setup cria o primeiro admin na primeira execução e já abre a sessão.
func (a *auth) setup(w http.ResponseWriter, r *http.Request) {
	if a.hasUsers() {
		writeError(w, r, http.StatusConflict, "err.superuserExists")
		return
	}
	var body struct {
		Name     string `json:"name"`
		Email    string `json:"email"`
		Password string `json:"password"`
		Lang     string `json:"lang"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
	name := strings.TrimSpace(body.Name)
	email := strings.ToLower(strings.TrimSpace(body.Email))
	// Sem nome fica vazio: a UI mostra o nome padrão no idioma ativo.
	if key, args := validAccount(email, body.Password); key != "" {
		writeError(w, r, http.StatusBadRequest, key, args...)
		return
	}
	u, err := a.createSuperuser(name, email, body.Password)
	if errors.Is(err, errSuperuserExists) {
		writeError(w, r, http.StatusConflict, "err.superuserExists")
		return
	}
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	// O idioma escolhido na tela de setup vira a preferência da instalação.
	if a.prefs != nil && validLang(body.Lang) {
		if err := a.prefs.setLang(body.Lang); err != nil {
			log.Printf("prefs: %v", err)
		}
	}
	a.startSession(w, r, u)
	writeJSON(w, http.StatusOK, userJSON(u))
}

// failDelay atrasa a resposta de uma senha ou código errado.
var failDelay = 400 * time.Millisecond

// dummySalt iguala o tempo do login de um e-mail que não existe.
var dummySalt = randomBytes(16)

func (a *auth) login(w http.ResponseWriter, r *http.Request) {
	if !a.hasUsers() {
		writeJSON(w, http.StatusConflict, map[string]any{"error": msg(r, "err.setupRequired"), "setup": true, "lang": a.prefs.lang()})
		return
	}
	ip := clientIP(r)
	if !a.limiter.allow(ip) {
		writeError(w, r, http.StatusTooManyRequests, "err.tooManyAttempts")
		return
	}
	var body struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
	u := a.byEmail(strings.ToLower(strings.TrimSpace(body.Email)))
	salt, hash := dummySalt, []byte(nil)
	if u != nil {
		salt, hash = u.Salt, u.Hash
	}
	if subtle.ConstantTimeCompare(hashPassword(body.Password, salt), hash) != 1 || u == nil {
		a.limiter.fail(ip)
		time.Sleep(failDelay)
		writeError(w, r, http.StatusUnauthorized, "err.badCredentials")
		return
	}
	a.finishLogin(w, r, u)
}

// finishLogin roda com a senha já conferida. Quem tem 2FA NÃO ganha sessão
// aqui: recebe um desafio curto e só o segundo passo (twofactor.go) chama
// startSession. A senha certa também não zera o limitador nesse caso: as
// falhas do segundo passo seguem contando, por IP e por usuário.
func (a *auth) finishLogin(w http.ResponseWriter, r *http.Request, u *user) {
	w.Header().Set("Cache-Control", "no-store")
	if u.has2FA() {
		methods := []string{"totp", "recovery"}
		if _, rpid, ok := relyingParty(r); ok && len((waUser{u, rpid}).WebAuthnCredentials()) > 0 {
			methods = append(methods, "webauthn")
		}
		writeJSON(w, http.StatusOK, map[string]any{"twoFactor": true, "challenge": a.signChallenge(u), "methods": methods})
		return
	}
	a.limiter.reset(clientIP(r))
	a.startSession(w, r, u)
	writeJSON(w, http.StatusOK, userJSON(u))
}

func (a *auth) logout(w http.ResponseWriter, r *http.Request) {
	a.setCookie(w, r, "", -1)
	writeJSON(w, http.StatusOK, map[string]string{})
}

// session diz quem está logado; sem usuário nenhum, avisa que é a primeira
// execução (setup: true) para a UI mostrar o formulário de criação. Toda
// resposta leva o idioma salvo ("lang", "" = não escolhido).
func (a *auth) session(w http.ResponseWriter, r *http.Request) {
	lang := a.prefs.lang()
	if !a.hasUsers() {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": msg(r, "err.setupRequired"), "setup": true, "lang": lang})
		return
	}
	u := a.identify(r)
	if u == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": msg(r, "err.unauthenticated"), "lang": lang})
		return
	}
	body := userJSON(u)
	body["lang"] = lang
	// 2FA: se tem, com quais fatores, e se a inscrição é obrigatória (a
	// sessão então só serve para se inscrever).
	factors := []string{}
	if u.has2FA() {
		factors = append(factors, "totp")
	}
	if len(u.Keys) > 0 {
		factors = append(factors, "webauthn")
	}
	body["twoFactor"], body["factors"], body["mustEnroll"] = u.has2FA(), factors, a.mustEnroll(u)
	if u.admin() {
		if ip := proxyWarning(); ip != "" {
			body["proxyWarning"] = ip
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, body)
}

// loginLimiter: no máximo 8 tentativas erradas por chave (IP, ou
// "user:<id>" no segundo fator) a cada 15 minutos. As contagens ficam no
// dokk.db: um restart não as zera. Erro do banco conta como bloqueado.
type loginLimiter struct{ st *store.DB }

const (
	maxLoginFails = 8
	loginWindow   = 15 * time.Minute
)

func (l *loginLimiter) allow(key string) bool {
	n, err := l.st.Fails(key, time.Now().Add(-loginWindow))
	if err != nil {
		log.Printf("limite de tentativas: %v", err)
		return false
	}
	return n < maxLoginFails
}

// fail conta uma tentativa errada e devolve quantas há na janela.
func (l *loginLimiter) fail(key string) int {
	now := time.Now()
	n, err := l.st.Fail(key, now, now.Add(-loginWindow))
	if err != nil {
		log.Printf("limite de tentativas: %v", err)
		return maxLoginFails
	}
	return n
}

func (l *loginLimiter) reset(key string) {
	if err := l.st.ResetFails(key); err != nil {
		log.Printf("limite de tentativas: %v", err)
	}
}
