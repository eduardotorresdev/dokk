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
	"net"
	"net/http"
	"net/mail"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Login por e-mail e senha com sessão em cookie assinado (HMAC), sem estado
// de sessão no servidor. Os usuários ficam em <data>/users.json (ver
// users.go); enquanto não houver nenhum, o site só mostra o formulário de
// primeira execução, que cria o primeiro admin.
const (
	sessionCookie = "dokk_session"
	sessionTTL    = 30 * 24 * time.Hour
	pbkdf2Iter    = 600_000
	minPassword   = 10
)

type auth struct {
	legacy  string // auth.json de antes dos múltiplos usuários (migrado na carga)
	path    string // users.json
	mu      sync.Mutex
	db      usersFile
	stamp   fileStamp // users.json como foi lido: outro processo (dokk user) pode regravar
	limiter *loginLimiter
	waMu    sync.Mutex
	wa      map[string]ceremony // cerimônias WebAuthn em andamento (twofactor.go)
	prefs   *prefs              // idioma salvo; main.go liga depois do newAuth
	tokens  *tokenStore         // tokens de API (Bearer); main.go liga depois do newAuth
	now     func() time.Time
}

var errSuperuserExists = errors.New("o superusuário já foi criado")

// newAuth recebe o caminho do auth.json antigo; o users.json fica ao lado.
func newAuth(path string) (*auth, error) {
	a := &auth{legacy: path, path: filepath.Join(filepath.Dir(path), "users.json"), limiter: &loginLimiter{fails: map[string][]time.Time{}}, now: time.Now}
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

// identify: com Authorization, só o token de API conta (o cookie é ignorado);
// sem ele, vale o cookie de sessão. O token vale enquanto o dono existir e
// não trocar a senha (a marca da chave é a de quando o token foi criado), e
// tem as permissões que o dono tiver agora.
func (a *auth) identify(r *http.Request) *user {
	if tok, has := bearer(r); has {
		t, ok := a.tokens.check(tok)
		if !ok {
			return nil
		}
		// Com 2FA exigido, o token de quem ainda não se inscreveu não vale.
		if u := a.byID(t.Owner); u != nil && t.Key == keyPrint(u) && !a.mustEnroll(u) {
			return u
		}
		return nil
	}
	return a.cookieOwner(r)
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
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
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
	if !u.admin() {
		for k, v := range u.Grants {
			apps[k] = v
		}
	}
	return map[string]any{"id": u.ID, "name": u.Name, "email": u.Email, "role": u.Role, "apps": apps}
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
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, body)
}

// clientIP usa o X-Real-IP do nginx quando a conexão vem do próprio host.
func clientIP(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if real := r.Header.Get("X-Real-IP"); real != "" {
			return real
		}
	}
	return host
}

// loginLimiter: no máximo 8 tentativas erradas por IP a cada 15 minutos.
type loginLimiter struct {
	mu    sync.Mutex
	fails map[string][]time.Time
}

const (
	maxLoginFails = 8
	loginWindow   = 15 * time.Minute
)

func (l *loginLimiter) recent(ip string) []time.Time {
	var keep []time.Time
	for _, t := range l.fails[ip] {
		if time.Since(t) < loginWindow {
			keep = append(keep, t)
		}
	}
	if keep == nil {
		delete(l.fails, ip)
	} else {
		l.fails[ip] = keep
	}
	return keep
}

func (l *loginLimiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recent(ip)) < maxLoginFails
}

func (l *loginLimiter) fail(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fails[ip] = append(l.recent(ip), time.Now())
}

func (l *loginLimiter) reset(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.fails, ip)
}
