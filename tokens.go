package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"dokk/store"
)

// Credenciais de API para clientes fora do navegador (CLI, MCP, CI), sempre
// mandadas como "Authorization: Bearer …". No dokk.db fica só o sha256 de
// cada uma; o valor em claro aparece uma única vez, na criação.
//
//   - Token manual (dokk_…): criado só em Configurações (sessão do navegador),
//     com escopo e validade (7, 30 ou 90 dias) obrigatórios.
//   - Sessão do OAuth (um `dokk login`): access token de 1 h (dokk_at_…) e
//     refresh rotativo de uso único (dokk_rt_…). A sessão vale no máximo
//     sessionMaxAge desde o login e cai com sessionIdle sem uso.
//   - Token antigo (de antes dos escopos): tokens sem escopo, que valem com as
//     permissões do dono até LegacyTokenGrace depois da atualização.
//
// Tudo é conferido no banco a cada requisição: revogar vale na hora.
const (
	tokenPrefix      = "dokk_"
	accessPrefix     = "dokk_at_"
	refreshPrefix    = "dokk_rt_"
	maxTokens        = 50
	maxSessions      = 50
	maxTokenName     = 64
	lastUsedInterval = time.Minute // não grava a cada requisição

	accessTTL     = time.Hour
	sessionMaxAge = 30 * 24 * time.Hour
	sessionIdle   = 7 * 24 * time.Hour
	// refreshGrace: o refresh recém-trocado, apresentado de novo neste
	// intervalo, devolve o MESMO par (o cliente caiu antes de gravar, ou dois
	// processos renovaram juntos). Depois disso, reuso revoga a sessão.
	refreshGrace = 30 * time.Second
	// expiredKeep: um token vencido fica no banco este tempo, para a recusa
	// dizer que ele venceu (e não só "não autenticado").
	expiredKeep = 30 * 24 * time.Hour
)

var tokenDays = []int{7, 30, 90}

type apiToken = store.Token

// credential é o que um Bearer válido identifica.
type credential struct {
	id      string // do token ou da sessão: a chave do limite de requisições
	session bool   // sessão do OAuth (um login com senha e 2FA)
	legacy  bool   // token de antes dos escopos
	expires time.Time
}

// tokenStore: tokens e sessões ficam no dokk.db, sem cópia em memória (a
// CLI local pode apagá-los ao lado do painel).
type tokenStore struct {
	st  *store.DB
	now func() time.Time
}

func loadTokens(dir string) (*tokenStore, error) {
	st, err := store.Data(dir)
	if err != nil {
		return nil, err
	}
	return &tokenStore{st: st, now: time.Now}, nil
}

func hashToken(raw string) string {
	h := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(h[:])
}

func fmtTime(t time.Time) string { return t.UTC().Format(store.TimeFmt) }

func parseTime(s string) time.Time {
	t, _ := time.Parse(store.TimeFmt, s)
	return t
}

func newSecret(prefix string) string {
	return prefix + base64.RawURLEncoding.EncodeToString(randomBytes(32))
}

// ---------- tokens manuais ----------

// create devolve o token novo e o valor em claro (só agora).
func (s *tokenStore) create(name string, owner *user, scope tokenScope, days int) (apiToken, string, error) {
	raw := newSecret(tokenPrefix)
	now := s.now().UTC()
	t := apiToken{ID: hex.EncodeToString(randomBytes(8)), Name: name, Hash: hashToken(raw), Owner: owner.ID, Key: keyPrint(owner),
		CreatedAt: now, Scope: scopeString(scope), ExpiresAt: now.Add(time.Duration(days) * 24 * time.Hour)}
	if err := s.st.Tx(func(tx *sql.Tx) error { return store.PutToken(tx, t) }); err != nil {
		return apiToken{}, "", err
	}
	return t, raw, nil
}

func (s *tokenStore) exec(q string, args ...any) (n int64, err error) {
	err = s.st.Tx(func(tx *sql.Tx) error {
		res, err := tx.Exec(q, args...)
		if err == nil {
			n, err = res.RowsAffected()
		}
		return err
	})
	return n, err
}

func (s *tokenStore) remove(id string, owner *user) (bool, error) {
	n, err := s.exec(`DELETE FROM tokens WHERE id = ? AND owner = ?`, id, owner.ID)
	return n > 0, err
}

func (s *tokenStore) list(owner *string) []apiToken {
	ts, err := s.st.Tokens(owner)
	if err != nil {
		log.Printf("tokens: %v", err)
	}
	return ts
}

// all devolve os tokens do usuário (os de antes de uma troca de senha não
// contam), vencidos inclusive.
func (s *tokenStore) all(owner *user) []apiToken {
	out := []apiToken{}
	for _, t := range s.list(&owner.ID) {
		if t.Key == keyPrint(owner) {
			out = append(out, t)
		}
	}
	return out
}

func (s *tokenStore) count(owner *user) int {
	now := s.now()
	n := 0
	for _, t := range s.all(owner) {
		if now.Before(t.ExpiresAt) {
			n++
		}
	}
	return n
}

// removeOwner apaga tokens e sessões de um usuário (removido, senha trocada
// ou 2FA resetado): o access já emitido cai na requisição seguinte.
func (s *tokenStore) removeOwner(id string) {
	if s == nil {
		return
	}
	err := s.st.Tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM tokens WHERE owner = ?`, id); err != nil {
			return err
		}
		return deleteSessions(tx, `owner = ?`, id)
	})
	if err != nil {
		log.Printf("tokens: %v", err)
	}
}

// prune apaga tokens e sessões mortos: dono removido ou de chave trocada
// por fora (ex.: `dokk user reset-password`), ou vencidos há expiredKeep.
// Token sem dono fica: é o adopt que cuida dele.
func (s *tokenStore) prune(alive func(owner, key string) bool) {
	old := s.now().Add(-expiredKeep)
	for _, t := range s.list(nil) {
		if (t.Owner != "" && !alive(t.Owner, t.Key)) || t.ExpiresAt.Before(old) {
			if _, err := s.exec(`DELETE FROM tokens WHERE id = ?`, t.ID); err != nil {
				log.Printf("tokens: %v", err)
			}
		}
	}
	for _, se := range s.sessions(nil) {
		if !alive(se.Owner, se.Key) || !se.alive(s.now()) {
			if err := s.revokeSession(se.ID, ""); err != nil {
				log.Printf("tokens: %v", err)
			}
		}
	}
}

// adopt dá dono aos tokens que não têm (os de antes dos múltiplos usuários).
func (s *tokenStore) adopt(owner, key string) error {
	_, err := s.exec(`UPDATE tokens SET owner = ?, key = ? WHERE owner = ''`, owner, key)
	return err
}

// ---------- sessões do OAuth ----------

type session struct {
	ID, Owner, Key, Client string
	Scope                  tokenScope
	CreatedAt, ExpiresAt   time.Time // ExpiresAt: o teto absoluto (login + sessionMaxAge)
	LastUsedAt             time.Time
}

// until é quando a sessão cai: o teto ou sessionIdle depois do último uso.
func (se session) until() time.Time {
	return earliest(se.ExpiresAt, se.LastUsedAt.Add(sessionIdle))
}

func earliest(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// withExtra lê colunas a mais depois das que o scan de origem espera.
type withExtra struct {
	sc    interface{ Scan(...any) error }
	extra []any
}

func (x withExtra) Scan(d ...any) error { return x.sc.Scan(append(d, x.extra...)...) }

func (se session) alive(now time.Time) bool { return now.Before(se.until()) }

const sessionCols = `id, owner, key, client, scope, created_at, expires_at, last_used_at`

func scanSession(sc interface{ Scan(...any) error }) (session, error) {
	var se session
	var scope, created, exp, last string
	if err := sc.Scan(&se.ID, &se.Owner, &se.Key, &se.Client, &scope, &created, &exp, &last); err != nil {
		return se, err
	}
	if p, err := parseStoredScope(scope); err != nil || p == nil {
		return se, errors.New("sessão com escopo inválido")
	} else {
		se.Scope = *p
	}
	se.CreatedAt, se.ExpiresAt, se.LastUsedAt = parseTime(created), parseTime(exp), parseTime(last)
	return se, nil
}

// sessions lista as sessões (todas, ou as do dono), mais novas primeiro.
func (s *tokenStore) sessions(owner *string) []session {
	q, args := `SELECT `+sessionCols+` FROM sessions ORDER BY created_at DESC`, []any{}
	if owner != nil {
		q, args = `SELECT `+sessionCols+` FROM sessions WHERE owner = ? ORDER BY created_at DESC`, []any{*owner}
	}
	rows, err := s.st.R.Query(q, args...)
	if err != nil {
		log.Printf("tokens: %v", err)
		return nil
	}
	defer rows.Close()
	var out []session
	for rows.Next() {
		se, err := scanSession(rows)
		if err != nil {
			log.Printf("tokens: %v", err)
			continue
		}
		out = append(out, se)
	}
	return out
}

func deleteSessions(tx *sql.Tx, where string, args ...any) error {
	if _, err := tx.Exec(`DELETE FROM session_tokens WHERE session IN (SELECT id FROM sessions WHERE `+where+`)`, args...); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM sessions WHERE `+where, args...)
	return err
}

// revokeSession apaga a sessão e os tokens dela (owner "" = de qualquer um).
func (s *tokenStore) revokeSession(id, owner string) error {
	return s.st.Tx(func(tx *sql.Tx) error {
		if owner == "" {
			return deleteSessions(tx, `id = ?`, id)
		}
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM sessions WHERE id = ? AND owner = ?`, id, owner).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return errSessionNotFound
		}
		return deleteSessions(tx, `id = ?`, id)
	})
}

var (
	errSessionNotFound = errors.New("sessão não encontrada")
	errTooManySessions = errors.New("limite de sessões atingido; revogue alguma em Configurações")
	errRefreshInvalid  = errors.New("refresh token inválido ou expirado: rode `dokk login` de novo")
	errRefreshReused   = errors.New("refresh token já usado: a sessão foi revogada por segurança; rode `dokk login` de novo")
)

type tokenPair struct {
	Access, Refresh string
	ExpiresIn       int
	Scope           string
}

// oauthSecret é a chave (no dokk.db) que deriva o par seguinte de um
// refresh: apresentar o mesmo refresh dentro de refreshGrace refaz o mesmo
// par sem guardar nenhum token em claro.
func oauthSecret(tx *sql.Tx) ([]byte, error) {
	var v string
	err := tx.QueryRow(`SELECT value FROM meta WHERE key = 'oauth-secret'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		v = base64.RawURLEncoding.EncodeToString(randomBytes(32))
		_, err = tx.Exec(`INSERT INTO meta (key, value) VALUES ('oauth-secret', ?)`, v)
	}
	if err != nil {
		return nil, err
	}
	return base64.RawURLEncoding.DecodeString(v)
}

func derive(secret []byte, prefix, label, raw string) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(label + ":" + raw))
	return prefix + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func insertPair(tx *sql.Tx, se session, access, refresh string, now time.Time) error {
	if _, err := tx.Exec(`INSERT INTO session_tokens (hash, session, kind, expires_at) VALUES (?, ?, 'access', ?)`,
		hashToken(access), se.ID, fmtTime(earliest(now.Add(accessTTL), se.ExpiresAt))); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO session_tokens (hash, session, kind, expires_at) VALUES (?, ?, 'refresh', ?)`,
		hashToken(refresh), se.ID, fmtTime(se.ExpiresAt))
	return err
}

func (se session) pair(access, refresh string, now time.Time) tokenPair {
	exp := earliest(now.Add(accessTTL), se.ExpiresAt)
	return tokenPair{access, refresh, int(exp.Sub(now).Seconds()), se.Scope.oauthString()}
}

// newSession abre a sessão de um login (code do OAuth trocado) e devolve o
// primeiro par.
func (s *tokenStore) newSession(owner *user, client string, scope tokenScope) (tokenPair, error) {
	now := s.now().UTC()
	se := session{ID: hex.EncodeToString(randomBytes(8)), Owner: owner.ID, Key: keyPrint(owner), Client: client, Scope: scope,
		CreatedAt: now, ExpiresAt: now.Add(sessionMaxAge), LastUsedAt: now}
	var p tokenPair
	err := s.st.Tx(func(tx *sql.Tx) error {
		if err := deleteSessions(tx, `owner = ? AND (expires_at <= ? OR last_used_at <= ?)`, owner.ID, fmtTime(now), fmtTime(now.Add(-sessionIdle))); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM sessions WHERE owner = ?`, owner.ID).Scan(&n); err != nil {
			return err
		}
		if n >= maxSessions {
			return errTooManySessions
		}
		if _, err := tx.Exec(`INSERT INTO sessions (`+sessionCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, se.ID, se.Owner, se.Key, se.Client,
			scopeString(se.Scope), fmtTime(se.CreatedAt), fmtTime(se.ExpiresAt), fmtTime(se.LastUsedAt)); err != nil {
			return err
		}
		access, refresh := newSecret(accessPrefix), newSecret(refreshPrefix)
		p = se.pair(access, refresh, now)
		return insertPair(tx, se, access, refresh, now)
	})
	return p, err
}

// refresh troca o refresh pelo par seguinte (uso único). valid confere o
// dono da sessão (existe, mesma chave, sem inscrição pendente no 2FA).
func (s *tokenStore) refresh(raw, client string, valid func(session) bool) (tokenPair, error) {
	now := s.now().UTC()
	var p tokenPair
	var reused bool
	err := s.st.Tx(func(tx *sql.Tx) error {
		var sid, used, child string
		err := tx.QueryRow(`SELECT session, used_at, child FROM session_tokens WHERE hash = ? AND kind = 'refresh'`, hashToken(raw)).Scan(&sid, &used, &child)
		if errors.Is(err, sql.ErrNoRows) || !strings.HasPrefix(raw, refreshPrefix) {
			return errRefreshInvalid
		}
		if err != nil {
			return err
		}
		se, err := scanSession(tx.QueryRow(`SELECT `+sessionCols+` FROM sessions WHERE id = ?`, sid))
		if errors.Is(err, sql.ErrNoRows) {
			return errRefreshInvalid
		}
		if err != nil {
			return err
		}
		if se.Client != client || !se.alive(now) || !valid(se) {
			return errRefreshInvalid
		}
		secret, err := oauthSecret(tx)
		if err != nil {
			return err
		}
		access, next := derive(secret, accessPrefix, "access", raw), derive(secret, refreshPrefix, "refresh", raw)
		if used != "" {
			// Já trocado: dentro da janela, e com o filho ainda sem uso, o
			// mesmo par de novo; fora dela, alguém tem um refresh velho.
			var childUsed string
			err := tx.QueryRow(`SELECT used_at FROM session_tokens WHERE hash = ?`, child).Scan(&childUsed)
			if err == nil && childUsed == "" && child == hashToken(next) && now.Sub(parseTime(used)) <= refreshGrace {
				p = se.pair(access, next, parseTime(used))
				p.ExpiresIn = max(0, int(earliest(parseTime(used).Add(accessTTL), se.ExpiresAt).Sub(now).Seconds()))
				return nil
			}
			reused = true
			return deleteSessions(tx, `id = ?`, se.ID)
		}
		if _, err := tx.Exec(`UPDATE session_tokens SET used_at = ?, child = ? WHERE hash = ?`, fmtTime(now), hashToken(next), hashToken(raw)); err != nil {
			return err
		}
		// O access anterior morre com a troca.
		if _, err := tx.Exec(`DELETE FROM session_tokens WHERE session = ? AND kind = 'access'`, se.ID); err != nil {
			return err
		}
		// Os refresh já usados ficam até a sessão acabar: apresentar qualquer
		// um deles de novo (fora da janela) é reuso e revoga a família.
		if _, err := tx.Exec(`UPDATE sessions SET last_used_at = ? WHERE id = ?`, fmtTime(now), se.ID); err != nil {
			return err
		}
		p = se.pair(access, next, now)
		return insertPair(tx, se, access, next, now)
	})
	if err == nil && reused {
		log.Printf("oauth: refresh reutilizado fora da janela; sessão revogada")
		err = errRefreshReused
	}
	return p, err
}

// ---------- identificação ----------

// lookup acha a credencial de um Bearer. key é a mensagem da recusa quando
// a credencial existe mas não vale mais ("" = desconhecida).
func (s *tokenStore) lookup(raw string) (owner, ownerKey string, scope *tokenScope, c credential, key string, ok bool) {
	if s == nil || !strings.HasPrefix(raw, tokenPrefix) {
		return
	}
	now := s.now().UTC()
	if strings.HasPrefix(raw, accessPrefix) {
		var exp string
		se, err := scanSession(withExtra{s.st.R.QueryRow(`SELECT s.id, s.owner, s.key, s.client, s.scope, s.created_at, s.expires_at, s.last_used_at, t.expires_at
			FROM session_tokens t JOIN sessions s ON s.id = t.session WHERE t.hash = ? AND t.kind = 'access'`, hashToken(raw)), []any{&exp}})
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				log.Printf("tokens: %v", err)
			}
			return
		}
		if !now.Before(parseTime(exp)) {
			return "", "", nil, credential{}, "err.accessExpired", false
		}
		if !se.alive(now) {
			return "", "", nil, credential{}, "err.sessionExpired", false
		}
		if now.Sub(se.LastUsedAt) >= lastUsedInterval {
			if _, err := s.st.W.Exec(`UPDATE sessions SET last_used_at = ? WHERE id = ?`, fmtTime(now), se.ID); err != nil {
				log.Printf("tokens: %v", err)
			}
		}
		sc := se.Scope
		return se.Owner, se.Key, &sc, credential{id: "s:" + se.ID, session: true, expires: se.until()}, "", true
	}
	t, found, err := s.st.TokenByHash(hashToken(raw))
	if err != nil {
		log.Printf("tokens: %v", err)
	}
	if !found {
		return
	}
	sc, err := parseStoredScope(t.Scope)
	if err != nil {
		log.Printf("tokens: %v", err)
		return
	}
	if !now.Before(t.ExpiresAt) {
		if sc == nil {
			return "", "", nil, credential{}, "err.legacyTokenExpired", false
		}
		return "", "", nil, credential{}, "err.tokenExpired", false
	}
	if t.LastUsedAt == nil || now.Sub(*t.LastUsedAt) >= lastUsedInterval {
		if err := s.st.TouchToken(t.ID, now); err != nil {
			log.Printf("tokens: %v", err)
		}
	}
	return t.Owner, t.Key, sc, credential{id: "t:" + t.ID, legacy: sc == nil, expires: t.ExpiresAt}, "", true
}

// bearer extrai o token do cabeçalho Authorization ("" se não houver).
func bearer(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if h == "" {
		return "", false
	}
	scheme, tok, _ := strings.Cut(h, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return "", true
	}
	return strings.TrimSpace(tok), true
}

// ---------- rotas ----------

type tokenJSON struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	CreatedAt  time.Time   `json:"createdAt"`
	LastUsedAt *time.Time  `json:"lastUsedAt"`
	ExpiresAt  time.Time   `json:"expiresAt"`
	Scope      *tokenScope `json:"scope"` // null = token antigo, sem escopo
	Legacy     bool        `json:"legacy,omitempty"`
}

type sessionJSON struct {
	ID         string     `json:"id"`
	Client     string     `json:"client"`
	Scope      tokenScope `json:"scope"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt time.Time  `json:"lastUsedAt"`
	ExpiresAt  time.Time  `json:"expiresAt"`
	Current    bool       `json:"current,omitempty"` // a sessão desta requisição
}

func tokenView(t apiToken) tokenJSON {
	sc, _ := parseStoredScope(t.Scope)
	return tokenJSON{t.ID, t.Name, t.CreatedAt, t.LastUsedAt, t.ExpiresAt, sc, sc == nil}
}

// canMint: tokens e sessões são revogados pela sessão do navegador ou por um
// login do OAuth, nunca por um token manual: um token de CI não derruba as
// credenciais do dono. Criar é só do navegador (POST /api/tokens): um access
// token de 1 h vazado não pode virar uma credencial de 90 dias.
func canMint(u *user) bool { return u.cred == nil || u.cred.session }

func tokenRoutes(mux *http.ServeMux, a *auth, s *tokenStore) {
	mux.HandleFunc("GET /api/tokens", func(w http.ResponseWriter, r *http.Request) {
		a.pruneTokens()
		out := []tokenJSON{}
		for _, t := range s.all(userOf(r)) {
			out = append(out, tokenView(t))
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("POST /api/tokens", func(w http.ResponseWriter, r *http.Request) {
		u := userOf(r)
		if u.cred != nil { // qualquer Bearer: sessão do dokk login, MCP ou DOKK_TOKEN
			writeError(w, r, http.StatusForbidden, "err.tokenCreateBrowser")
			return
		}
		var body struct {
			Name  string      `json:"name"`
			Scope *tokenScope `json:"scope"`
			Days  int         `json:"days"`
		}
		if err := decodeBody(r, 16<<10, &body); err != nil {
			if errors.Is(err, errInvalidScope) {
				writeError(w, r, http.StatusBadRequest, "err.invalidScope")
				return
			}
			badBody(w, r, err)
			return
		}
		name := strings.TrimSpace(body.Name)
		switch {
		case name == "" || len(name) > maxTokenName:
			writeError(w, r, http.StatusBadRequest, "err.invalidTokenName")
			return
		case body.Scope == nil:
			writeError(w, r, http.StatusBadRequest, "err.invalidScope")
			return
		case !slices.Contains(tokenDays, body.Days):
			writeError(w, r, http.StatusBadRequest, "err.invalidTokenDays")
			return
		case !grantable(u, *body.Scope):
			writeError(w, r, http.StatusForbidden, "err.scopeTooWide")
			return
		case s.count(u) >= maxTokens:
			writeError(w, r, http.StatusConflict, "err.tooManyTokens", maxTokens)
			return
		}
		t, raw, err := s.create(name, u, *body.Scope, body.Days)
		if err != nil {
			writeErr(w, r, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		out := map[string]any{"token": raw}
		v := tokenView(t)
		out["id"], out["name"], out["scope"], out["expiresAt"] = v.ID, v.Name, v.Scope, v.ExpiresAt
		writeJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("DELETE /api/tokens/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !canMint(userOf(r)) {
			writeError(w, r, http.StatusForbidden, "err.tokenMint")
			return
		}
		ok, err := s.remove(r.PathValue("id"), userOf(r))
		switch {
		case err != nil:
			writeErr(w, r, err)
		case !ok:
			writeError(w, r, http.StatusNotFound, "err.tokenNotFound")
		default:
			writeJSON(w, http.StatusOK, map[string]string{})
		}
	})

	mux.HandleFunc("GET /api/sessions", func(w http.ResponseWriter, r *http.Request) {
		u := userOf(r)
		out := []sessionJSON{}
		now := s.now()
		for _, se := range s.sessions(&u.ID) {
			if se.Key != keyPrint(u) || !se.alive(now) {
				continue
			}
			out = append(out, sessionJSON{se.ID, se.Client, se.Scope, se.CreatedAt, se.LastUsedAt, se.until(), u.cred != nil && u.cred.id == "s:"+se.ID})
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("DELETE /api/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !canMint(userOf(r)) {
			writeError(w, r, http.StatusForbidden, "err.tokenMint")
			return
		}
		err := s.revokeSession(r.PathValue("id"), userOf(r).ID)
		switch {
		case errors.Is(err, errSessionNotFound):
			writeError(w, r, http.StatusNotFound, "err.sessionNotFound")
		case err != nil:
			writeErr(w, r, err)
		default:
			writeJSON(w, http.StatusOK, map[string]string{})
		}
	})
}
