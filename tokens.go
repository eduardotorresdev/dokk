package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"dokk/store"
)

// Tokens de API para clientes fora do navegador (CLI, MCP): mandados como
// "Authorization: Bearer dokk_…". No dokk.db (tabela tokens) fica só o
// sha256 do token; o valor em claro aparece uma única vez, na criação.
const (
	tokenPrefix      = "dokk_"
	maxTokens        = 50
	maxTokenName     = 64
	lastUsedInterval = time.Minute // não grava a cada requisição
)

type apiToken struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Hash string `json:"hash"` // hex(sha256(token))
	// Owner é o id do usuário dono; Key, a marca da chave dele na criação
	// (keyPrint): o token cai quando o dono some ou troca a senha.
	Owner      string     `json:"owner,omitempty"`
	Key        string     `json:"key,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
}

// tokenStore: os tokens ficam na tabela tokens do dokk.db, sem cópia em
// memória (a CLI local pode apagá-los ao lado do painel).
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

func tokenOf(t store.Token) apiToken { return apiToken(t) }

// create devolve o token novo e o valor em claro (só agora).
func (s *tokenStore) create(name string, owner *user) (apiToken, string, error) {
	raw := tokenPrefix + base64.RawURLEncoding.EncodeToString(randomBytes(32))
	t := apiToken{ID: hex.EncodeToString(randomBytes(8)), Name: name, Hash: hashToken(raw), Owner: owner.ID, Key: keyPrint(owner), CreatedAt: s.now().UTC()}
	if err := s.st.Tx(func(tx *sql.Tx) error { return store.PutToken(tx, store.Token(t)) }); err != nil {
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
	out := make([]apiToken, 0, len(ts))
	for _, t := range ts {
		out = append(out, tokenOf(t))
	}
	return out
}

// all devolve os tokens vivos do usuário (os de antes de uma troca de senha
// não contam).
func (s *tokenStore) all(owner *user) []apiToken {
	out := []apiToken{}
	for _, t := range s.list(&owner.ID) {
		if t.Key == keyPrint(owner) {
			out = append(out, t)
		}
	}
	return out
}

func (s *tokenStore) count(owner *user) int { return len(s.all(owner)) }

// removeOwner apaga os tokens de um usuário (removido ou de senha trocada).
func (s *tokenStore) removeOwner(id string) {
	if s == nil {
		return
	}
	if _, err := s.exec(`DELETE FROM tokens WHERE owner = ?`, id); err != nil {
		log.Printf("tokens: %v", err)
	}
}

// prune apaga os tokens mortos (dono removido ou de chave trocada por fora,
// ex.: `dokk user reset-password`). Token sem dono fica: é o adopt que cuida
// dele.
func (s *tokenStore) prune(alive func(apiToken) bool) {
	for _, t := range s.list(nil) {
		if t.Owner != "" && !alive(t) {
			if _, err := s.exec(`DELETE FROM tokens WHERE id = ?`, t.ID); err != nil {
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

// check acha o token pelo sha256 (índice único: comparar o hash de um
// segredo de 256 bits não vaza nada útil pelo tempo) e atualiza o
// lastUsedAt, no máximo uma vez por lastUsedInterval. Quem chama confere o
// dono (auth.identify).
func (s *tokenStore) check(raw string) (apiToken, bool) {
	if s == nil || !strings.HasPrefix(raw, tokenPrefix) {
		return apiToken{}, false
	}
	st, ok, err := s.st.TokenByHash(hashToken(raw))
	if err != nil {
		log.Printf("tokens: %v", err)
	}
	if !ok {
		return apiToken{}, false
	}
	t := tokenOf(st)
	now := s.now().UTC()
	if t.LastUsedAt == nil || now.Sub(*t.LastUsedAt) >= lastUsedInterval {
		t.LastUsedAt = &now
		if err := s.st.TouchToken(t.ID, now); err != nil {
			log.Printf("tokens: %v", err)
		}
	}
	return t, true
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

type tokenJSON struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
}

func tokenRoutes(mux *http.ServeMux, a *auth, s *tokenStore) {
	// Criar e apagar exigem a sessão do navegador: um token não cria outro.
	// Cada usuário só vê e apaga os próprios tokens.
	cookieOnly := func(w http.ResponseWriter, r *http.Request) bool {
		_, ok := a.cookieOnly(w, r)
		return ok
	}

	mux.HandleFunc("GET /api/tokens", func(w http.ResponseWriter, r *http.Request) {
		a.pruneTokens()
		out := []tokenJSON{}
		for _, t := range s.all(userOf(r)) {
			out = append(out, tokenJSON{t.ID, t.Name, t.CreatedAt, t.LastUsedAt})
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("POST /api/tokens", func(w http.ResponseWriter, r *http.Request) {
		if !cookieOnly(w, r) {
			return
		}
		var body struct {
			Name string `json:"name"`
		}
		json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
		name := strings.TrimSpace(body.Name)
		if name == "" || len(name) > maxTokenName {
			writeError(w, r, http.StatusBadRequest, "err.invalidTokenName")
			return
		}
		if s.count(userOf(r)) >= maxTokens {
			writeError(w, r, http.StatusConflict, "err.tooManyTokens", maxTokens)
			return
		}
		t, raw, err := s.create(name, userOf(r))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]string{"id": t.ID, "name": t.Name, "token": raw})
	})

	mux.HandleFunc("DELETE /api/tokens/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !cookieOnly(w, r) {
			return
		}
		ok, err := s.remove(r.PathValue("id"), userOf(r))
		switch {
		case err != nil:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		case !ok:
			writeError(w, r, http.StatusNotFound, "err.tokenNotFound")
		default:
			writeJSON(w, http.StatusOK, map[string]string{})
		}
	})
}

// idOf devolve o id do token (sem mexer no lastUsedAt); "" se não existir.
func (s *tokenStore) idOf(raw string) string {
	if s == nil {
		return ""
	}
	t, _, err := s.st.TokenByHash(hashToken(raw))
	if err != nil {
		log.Printf("tokens: %v", err)
	}
	return t.ID
}
