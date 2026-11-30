package main

import (
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"dokk/store"
	"dokk/swarm"
)

// Usuários e convites no dokk.db (doc "users", gravado inteiro numa transação). Dois
// papéis: admin (tudo) e membro, que só enxerga as apps liberadas para ele,
// cada uma em um nível (vale para todos os ambientes da app): ver ou operar.
// A regra de quem pode o quê fica em access.go.
const (
	roleAdmin    = "admin"
	roleMember   = "member"
	levelView    = "view"
	levelOperate = "operate"

	inviteTTL    = 7 * 24 * time.Hour
	invitePrefix = "dokkinv_"
	maxInvites   = 50
)

type user struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
	Role  string `json:"role"`
	Salt  []byte `json:"salt"`
	Hash  []byte `json:"hash"` // PBKDF2-SHA256 da senha
	// SessionKey assina os cookies deste usuário e marca os tokens dele: é
	// trocada junto com a senha, o que derruba sessões e tokens.
	SessionKey []byte            `json:"session-key"`
	Grants     map[string]string `json:"grants,omitempty"` // app → view|operate (só membro)
	CreatedAt  time.Time         `json:"created-at"`

	// 2FA (twofactor.go). Ter 2FA é ter o TOTP ligado; as chaves de segurança
	// e os códigos de recuperação só existem junto com ele. Estes campos são
	// sempre trocados por inteiro, nunca alterados no lugar (snapshot).
	TOTPSecret  []byte        `json:"totp-secret,omitempty"`
	TOTPStep    int64         `json:"totp-step,omitempty"`    // último passo aceito: código repetido é recusado
	TOTPPending []byte        `json:"totp-pending,omitempty"` // segredo esperando o primeiro código
	Recovery    []string      `json:"recovery,omitempty"`     // sha256 dos códigos de recuperação não usados
	Keys        []securityKey `json:"security-keys,omitempty"`

	// scope: o escopo do token que fez a requisição (nil = cookie ou token
	// antigo, com as permissões inteiras do dono). Nunca gravado.
	scope *tokenScope
	cred  *credential // o Bearer da requisição (nil = cookie)
}

// invite: do link só o sha256 fica no disco; vale uma vez, por inviteTTL.
type invite struct {
	ID        string            `json:"id"`
	Hash      string            `json:"hash"`
	Role      string            `json:"role"`
	Grants    map[string]string `json:"grants,omitempty"`
	CreatedAt time.Time         `json:"created-at"`
	ExpiresAt time.Time         `json:"expires-at"`
}

type usersFile struct {
	Users   []user   `json:"users"`
	Invites []invite `json:"invites,omitempty"`
	// Require2FA: o admin exige 2FA de todos; quem não tem só consegue se inscrever.
	Require2FA bool `json:"require-2fa,omitempty"`
}

var (
	errLastAdmin     = errors.New("último admin")
	errUserNotFound  = errors.New("usuário não encontrado")
	errInviteInvalid = errors.New("convite inválido")
	errEmailTaken    = errors.New("e-mail em uso")
)

// admin: o papel do dono e, vindo de um token, o escopo admin.
func (u *user) admin() bool {
	return u != nil && u.Role == roleAdmin && (u.scope == nil || u.scope.Admin)
}

// level é o nível do usuário na app: "" (invisível), view ou operate. Vindo
// de um token, a app tem de estar no escopo, e sem o nível operate no escopo
// o máximo é view.
func (u *user) level(app string) string {
	if u == nil {
		return ""
	}
	l := u.Grants[app]
	if u.Role == roleAdmin {
		l = levelOperate
	}
	if s := u.scope; s != nil && l != "" {
		if !s.Read || !s.hasApp(app) {
			return ""
		}
		if !s.Operate {
			l = levelView
		}
	}
	return l
}

// keyPrint marca um token com a chave do dono no momento da criação.
func keyPrint(u *user) string { return hashToken(string(u.SessionKey))[:16] }

func newUser(name, email, password, role string, grants map[string]string, now time.Time) user {
	salt := randomBytes(16)
	return user{ID: hex.EncodeToString(randomBytes(8)), Name: name, Email: email, Role: role, Salt: salt, Hash: hashPassword(password, salt),
		SessionKey: randomBytes(32), Grants: grants, CreatedAt: now.UTC()}
}

// load lê os usuários do dokk.db; sem eles, converte o superusuário do
// formato de antes dos múltiplos usuários (o doc "auth", importado do
// auth.json). Chamar com mu travado (ou antes de o auth ser compartilhado).
func (a *auth) load() error {
	b, v, err := a.st.Doc("users")
	if err != nil {
		return err
	}
	if b == nil {
		a.db, a.ver = usersFile{}, 0
		return a.migrate()
	}
	var db usersFile
	if err := json.Unmarshal(b, &db); err != nil {
		return err
	}
	a.db, a.ver = db, v
	return nil
}

// migrate: o superusuário do auth.json vira o primeiro admin, com o mesmo
// hash de senha e a mesma chave de sessão (as sessões abertas continuam
// valendo).
func (a *auth) migrate() error {
	b, _, err := a.st.Doc("auth")
	if err != nil || b == nil {
		return err
	}
	var u user
	if err := json.Unmarshal(b, &u); err != nil {
		return err
	}
	u.ID, u.Role = hex.EncodeToString(randomBytes(8)), roleAdmin
	return a.update(func(db *usersFile) error {
		if len(db.Users) == 0 {
			db.Users = []user{u}
		}
		return nil
	})
}

// sync relê os usuários se outro processo os gravou (`dokk user
// reset-password` e `reset-2fa` rodam fora do servidor). Chamar com mu travado.
func (a *auth) sync() {
	if v, err := a.st.DocVersion("users"); err != nil {
		log.Printf("users: %v", err)
	} else if v != a.ver && v != 0 {
		if err := a.load(); err != nil {
			log.Printf("users: %v", err)
		}
	}
}

// snapshot é uma cópia para leitura (os mapas de grants nunca são alterados
// no lugar, só trocados).
func (a *auth) snapshot() usersFile {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sync()
	return a.db.clone()
}

func (db usersFile) clone() usersFile {
	db.Users, db.Invites = slices.Clone(db.Users), slices.Clone(db.Invites)
	return db
}

func admins(db usersFile) (n int) {
	for _, u := range db.Users {
		if u.admin() {
			n++
		}
	}
	return n
}

// update aplica fn e grava; erro de fn ou do banco desfaz. É o único caminho
// de escrita, e é aqui que o último admin é protegido: nenhuma mudança pode
// deixar a instalação sem admin. Tudo numa transação do dokk.db (BEGIN
// IMMEDIATE): fn sempre vê a última versão, mesmo que a CLI local tenha
// gravado no meio.
func (a *auth) update(fn func(db *usersFile) error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	var next usersFile
	var ver int64
	err := a.st.Tx(func(tx *sql.Tx) error {
		b, v, err := store.TxDoc(tx, "users")
		if err != nil {
			return err
		}
		cur := usersFile{}
		if b != nil {
			if err := json.Unmarshal(b, &cur); err != nil {
				return err
			}
		}
		next = cur.clone()
		if err := fn(&next); err != nil {
			return err
		}
		if len(cur.Users) > 0 && admins(next) == 0 {
			return errLastAdmin
		}
		out, err := json.Marshal(next)
		if err != nil {
			return err
		}
		ver = v + 1
		if b == nil {
			ver = 1
		}
		if err := store.DeleteDoc(tx, "auth"); err != nil {
			return err
		}
		return store.PutDoc(tx, "users", out)
	})
	if err == nil {
		a.db, a.ver = next, ver
	}
	return err
}

func (a *auth) hasUsers() bool { return len(a.snapshot().Users) > 0 }

func (a *auth) find(match func(user) bool) *user {
	for _, u := range a.snapshot().Users {
		if match(u) {
			return &u
		}
	}
	return nil
}

func (a *auth) byID(id string) *user { return a.find(func(u user) bool { return u.ID == id }) }

func (a *auth) byEmail(email string) *user {
	return a.find(func(u user) bool { return u.Email == email })
}

// setPassword troca a senha e a chave: sessões e tokens do usuário caem.
func (a *auth) setPassword(id, password string) (*user, error) {
	salt := randomBytes(16)
	hash := hashPassword(password, salt)
	var out user
	err := a.update(func(db *usersFile) error {
		i := slices.IndexFunc(db.Users, func(u user) bool { return u.ID == id })
		if i < 0 {
			return errUserNotFound
		}
		db.Users[i].Salt, db.Users[i].Hash, db.Users[i].SessionKey = salt, hash, randomBytes(32)
		out = db.Users[i]
		return nil
	})
	if err != nil {
		return nil, err
	}
	a.tokens.removeOwner(id)
	return &out, nil
}

// regrant reescreve os grants de usuários e convites (rename e remoção de app).
func (a *auth) regrant(app string, fn func(g map[string]string)) {
	uses := func(g map[string]string) bool { _, ok := g[app]; return ok }
	db := a.snapshot()
	if !slices.ContainsFunc(db.Users, func(u user) bool { return uses(u.Grants) }) && !slices.ContainsFunc(db.Invites, func(i invite) bool { return uses(i.Grants) }) {
		return
	}
	err := a.update(func(db *usersFile) error {
		for i := range db.Users {
			if uses(db.Users[i].Grants) {
				db.Users[i].Grants = maps.Clone(db.Users[i].Grants)
				fn(db.Users[i].Grants)
			}
		}
		for i := range db.Invites {
			if uses(db.Invites[i].Grants) {
				db.Invites[i].Grants = maps.Clone(db.Invites[i].Grants)
				fn(db.Invites[i].Grants)
			}
		}
		return nil
	})
	if err != nil {
		log.Printf("users: grants de %s: %v", app, err)
	}
}

// appRenamed leva os grants para o nome novo; appRemoved apaga (uma app nova
// com o mesmo nome não herda acesso de ninguém).
func (a *auth) appRenamed(from, to string) {
	a.regrant(from, func(g map[string]string) { g[to] = g[from]; delete(g, from) })
}

func (a *auth) appRemoved(app string) {
	a.regrant(app, func(g map[string]string) { delete(g, app) })
}

// actor é quem assina o deploy no histórico.
func (a *auth) actor(r *http.Request) string {
	if u := userOf(r); u != nil {
		if u.Name != "" {
			return u.Name
		}
		return u.Email
	}
	return ""
}

// adoptTokens: tokens de antes dos múltiplos usuários não têm dono; passam
// ao admin mais antigo (o superusuário migrado) e continuam valendo.
func (a *auth) adoptTokens() error {
	var first *user
	for _, u := range a.snapshot().Users {
		if u.admin() && (first == nil || u.CreatedAt.Before(first.CreatedAt)) {
			first = &u
		}
	}
	if first == nil {
		return nil
	}
	return a.tokens.adopt(first.ID, keyPrint(first))
}

// pruneTokens roda na carga e a cada listagem: token cujo dono sumiu ou
// trocou de chave não fica como entrada morta no banco.
func (a *auth) pruneTokens() {
	keys := map[string]string{}
	for _, u := range a.snapshot().Users {
		keys[u.ID] = keyPrint(&u)
	}
	a.tokens.prune(func(owner, key string) bool { return keys[owner] == key })
}

// validAccess normaliza papel + grants vindos da API; admin não guarda grants.
func validAccess(role string, grants map[string]string) (map[string]string, bool) {
	switch role {
	case roleAdmin:
		return nil, true
	case roleMember:
	default:
		return nil, false
	}
	out := map[string]string{}
	for app, level := range grants {
		if !swarm.ValidAppName(app) || (level != levelView && level != levelOperate) {
			return nil, false
		}
		out[app] = level
	}
	return out, len(out) <= 500
}

type userOut struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Email     string            `json:"email"`
	Role      string            `json:"role"`
	Grants    map[string]string `json:"grants"`
	CreatedAt time.Time         `json:"createdAt"`
	TwoFactor bool              `json:"twoFactor"`
}

type inviteOut struct {
	ID        string            `json:"id"`
	Role      string            `json:"role"`
	Grants    map[string]string `json:"grants"`
	CreatedAt time.Time         `json:"createdAt"`
	ExpiresAt time.Time         `json:"expiresAt"`
}

func grantsOut(g map[string]string) map[string]string {
	if g == nil {
		return map[string]string{}
	}
	return g
}

// findInvite acha o convite ainda válido do link (-1 se não houver).
func findInvite(db usersFile, raw string, now time.Time) int {
	if !strings.HasPrefix(raw, invitePrefix) {
		return -1
	}
	h := []byte(hashToken(raw))
	found := -1
	for i, inv := range db.Invites {
		if subtle.ConstantTimeCompare(h, []byte(inv.Hash)) == 1 && now.Before(inv.ExpiresAt) {
			found = i
		}
	}
	return found
}

// userRoutes: gestão de usuários e convites (admin, pela sessão do
// navegador), aceite do convite (público, quem tem o link) e troca da
// própria senha. Redefinir a senha ou o 2FA de outro usuário não existe na
// API: só `dokk user reset-password` e `dokk user reset-2fa`, no servidor.
func userRoutes(mux *http.ServeMux, a *auth) {
	fail := func(w http.ResponseWriter, r *http.Request, err error) {
		switch {
		case errors.Is(err, errLastAdmin):
			writeError(w, r, http.StatusConflict, "err.lastAdmin")
		case errors.Is(err, errUserNotFound):
			writeError(w, r, http.StatusNotFound, "err.userNotFound")
		case errors.Is(err, errInviteInvalid):
			writeError(w, r, http.StatusNotFound, "err.inviteInvalid")
		case errors.Is(err, errEmailTaken):
			writeError(w, r, http.StatusConflict, "err.emailTaken")
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
	}
	type accessBody struct {
		Role   string            `json:"role"`
		Grants map[string]string `json:"grants"`
	}

	mux.HandleFunc("GET /api/users", func(w http.ResponseWriter, r *http.Request) {
		db := a.snapshot()
		users, invites := []userOut{}, []inviteOut{}
		for _, u := range db.Users {
			users = append(users, userOut{u.ID, u.Name, u.Email, u.Role, grantsOut(u.Grants), u.CreatedAt, u.has2FA()})
		}
		for _, i := range db.Invites {
			if a.now().Before(i.ExpiresAt) {
				invites = append(invites, inviteOut{i.ID, i.Role, grantsOut(i.Grants), i.CreatedAt, i.ExpiresAt})
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"users": users, "invites": invites, "require2fa": db.Require2FA})
	})

	mux.HandleFunc("PUT /api/users/{id}", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := a.cookieOnly(w, r); !ok {
			return
		}
		var body accessBody
		json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body)
		grants, ok := validAccess(body.Role, body.Grants)
		if !ok {
			writeError(w, r, http.StatusBadRequest, "err.invalidAccess")
			return
		}
		err := a.update(func(db *usersFile) error {
			i := slices.IndexFunc(db.Users, func(u user) bool { return u.ID == r.PathValue("id") })
			if i < 0 {
				return errUserNotFound
			}
			db.Users[i].Role, db.Users[i].Grants = body.Role, grants
			return nil
		})
		if err != nil {
			fail(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{})
	})

	mux.HandleFunc("DELETE /api/users/{id}", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := a.cookieOnly(w, r); !ok {
			return
		}
		id := r.PathValue("id")
		err := a.update(func(db *usersFile) error {
			i := slices.IndexFunc(db.Users, func(u user) bool { return u.ID == id })
			if i < 0 {
				return errUserNotFound
			}
			db.Users = slices.Delete(db.Users, i, i+1)
			return nil
		})
		if err != nil {
			fail(w, r, err)
			return
		}
		// Sem o dono os tokens já não valem; aqui só saem do arquivo.
		a.tokens.removeOwner(id)
		writeJSON(w, http.StatusOK, map[string]string{})
	})

	mux.HandleFunc("POST /api/invites", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := a.cookieOnly(w, r); !ok {
			return
		}
		var body accessBody
		json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body)
		grants, ok := validAccess(body.Role, body.Grants)
		if !ok {
			writeError(w, r, http.StatusBadRequest, "err.invalidAccess")
			return
		}
		raw := invitePrefix + base64.RawURLEncoding.EncodeToString(randomBytes(32))
		now := a.now().UTC()
		inv := invite{ID: hex.EncodeToString(randomBytes(8)), Hash: hashToken(raw), Role: body.Role, Grants: grants, CreatedAt: now, ExpiresAt: now.Add(inviteTTL)}
		tooMany := errors.New("limite")
		err := a.update(func(db *usersFile) error {
			db.Invites = slices.DeleteFunc(db.Invites, func(i invite) bool { return !now.Before(i.ExpiresAt) })
			if len(db.Invites) >= maxInvites {
				return tooMany
			}
			db.Invites = append(db.Invites, inv)
			return nil
		})
		if err == tooMany {
			writeError(w, r, http.StatusConflict, "err.tooManyInvites", maxInvites)
			return
		}
		if err != nil {
			fail(w, r, err)
			return
		}
		// O link aparece só agora. O segredo vai no fragmento: não chega a
		// log de proxy nem ao servidor quando a página abre.
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"id": inv.ID, "url": panelURL(r) + "/invite#" + raw, "expiresAt": inv.ExpiresAt})
	})

	mux.HandleFunc("DELETE /api/invites/{id}", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := a.cookieOnly(w, r); !ok {
			return
		}
		err := a.update(func(db *usersFile) error {
			n := len(db.Invites)
			db.Invites = slices.DeleteFunc(db.Invites, func(i invite) bool { return i.ID == r.PathValue("id") })
			if len(db.Invites) == n {
				return errInviteInvalid
			}
			return nil
		})
		if err != nil {
			fail(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{})
	})

	// Convite: usado, vencido ou inexistente dão o mesmo erro.
	type inviteBody struct {
		Token    string `json:"token"`
		Name     string `json:"name"`
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	mux.HandleFunc("POST /api/invite/check", func(w http.ResponseWriter, r *http.Request) {
		var body inviteBody
		json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
		db := a.snapshot()
		i := findInvite(db, body.Token, a.now())
		if i < 0 {
			fail(w, r, errInviteInvalid)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"role": db.Invites[i].Role})
	})

	mux.HandleFunc("POST /api/invite/accept", func(w http.ResponseWriter, r *http.Request) {
		var body inviteBody
		json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
		// Só quem tem um convite válido chega ao hash da senha (caro).
		if findInvite(a.snapshot(), body.Token, a.now()) < 0 {
			fail(w, r, errInviteInvalid)
			return
		}
		email := strings.ToLower(strings.TrimSpace(body.Email))
		if key, args := validAccount(email, body.Password); key != "" {
			writeError(w, r, http.StatusBadRequest, key, args...)
			return
		}
		u := newUser(strings.TrimSpace(body.Name), email, body.Password, "", nil, a.now())
		err := a.update(func(db *usersFile) error {
			i := findInvite(*db, body.Token, a.now())
			if i < 0 {
				return errInviteInvalid
			}
			if slices.ContainsFunc(db.Users, func(x user) bool { return x.Email == email }) {
				return errEmailTaken
			}
			u.Role, u.Grants = db.Invites[i].Role, db.Invites[i].Grants
			db.Invites = slices.Delete(db.Invites, i, i+1)
			db.Users = append(db.Users, u)
			return nil
		})
		if err != nil {
			fail(w, r, err)
			return
		}
		a.finishLogin(w, r, &u)
	})

	// Troca da própria senha: pede a atual; as outras sessões e os tokens do
	// usuário caem, esta sessão recebe um cookie novo.
	mux.HandleFunc("PUT /api/password", func(w http.ResponseWriter, r *http.Request) {
		u, ok := a.cookieOnly(w, r)
		if !ok {
			return
		}
		ip := clientIP(r)
		if !a.limiter.allow(ip) {
			writeError(w, r, http.StatusTooManyRequests, "err.tooManyAttempts")
			return
		}
		var body struct {
			Current    string          `json:"current"`
			Password   string          `json:"password"`
			Code       string          `json:"code"`       // com 2FA: TOTP ou código de recuperação
			Credential json.RawMessage `json:"credential"` // ou a asserção de uma chave
		}
		json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
		if len(body.Password) < minPassword {
			writeError(w, r, http.StatusBadRequest, "err.passwordTooShort", minPassword)
			return
		}
		if subtle.ConstantTimeCompare(hashPassword(body.Current, u.Salt), u.Hash) != 1 {
			a.limiter.fail(ip)
			writeError(w, r, http.StatusForbidden, "err.wrongPassword")
			return
		}
		if !a.passwordSecondFactor(w, r, u, body.Code, body.Credential) {
			return
		}
		nu, err := a.setPassword(u.ID, body.Password)
		if err != nil {
			fail(w, r, err)
			return
		}
		a.startSession(w, r, nu)
		writeJSON(w, http.StatusOK, map[string]string{})
	})
}
