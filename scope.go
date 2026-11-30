package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"dokk/swarm"
)

// Escopo de um token (sessão do OAuth ou token manual): os níveis (read ⊂
// operate; admin à parte) e as apps (nil = todas). A permissão efetiva é o
// escopo ∩ as permissões do dono AGORA (user.level e user.admin), então o
// token perde o que o dono perder.
type tokenScope struct {
	Read, Operate, Admin bool
	Apps                 []string // nil = todas
}

var errInvalidScope = errors.New("escopo inválido")

const (
	scopeRead    = "read"
	scopeOperate = "operate"
	scopeAdmin   = "admin"
)

type scopeJSON struct {
	Levels []string `json:"levels"`
	Apps   []string `json:"apps,omitempty"`
}

// levels na ordem canônica.
func (s tokenScope) levels() []string {
	out := []string{}
	for _, l := range []struct {
		on   bool
		name string
	}{{s.Read, scopeRead}, {s.Operate, scopeOperate}, {s.Admin, scopeAdmin}} {
		if l.on {
			out = append(out, l.name)
		}
	}
	return out
}

func (s tokenScope) MarshalJSON() ([]byte, error) {
	return json.Marshal(scopeJSON{s.levels(), s.Apps})
}

func (s *tokenScope) UnmarshalJSON(b []byte) error {
	var j scopeJSON
	if err := json.Unmarshal(b, &j); err != nil {
		return err
	}
	p, ok := newScope(j.Levels, j.Apps)
	if !ok {
		return errInvalidScope
	}
	*s = p
	return nil
}

// newScope valida níveis e apps; operate implica read. Sem nível nenhum ou
// com lista de apps vazia, é inválido.
func newScope(levels, apps []string) (tokenScope, bool) {
	var s tokenScope
	for _, l := range levels {
		switch l {
		case scopeRead:
			s.Read = true
		case scopeOperate:
			s.Read, s.Operate = true, true
		case scopeAdmin:
			s.Admin = true
		default:
			return s, false
		}
	}
	if !s.Read && !s.Admin {
		return s, false
	}
	if apps != nil {
		if len(apps) == 0 || len(apps) > 200 {
			return s, false
		}
		for _, a := range apps {
			if !swarm.ValidAppName(a) {
				return s, false
			}
		}
		s.Apps = slices.Compact(slices.Sorted(slices.Values(apps)))
	}
	return s, true
}

// parseOAuthScope lê o scope do OAuth: "read operate admin" e "app:<nome>"
// (sem nenhum app:, todas). Vazio = read operate.
func parseOAuthScope(raw string) (tokenScope, bool) {
	var levels, apps []string
	for _, w := range strings.Fields(raw) {
		if a, ok := strings.CutPrefix(w, "app:"); ok {
			apps = append(apps, a)
		} else {
			levels = append(levels, w)
		}
	}
	if len(levels) == 0 {
		levels = []string{scopeRead, scopeOperate}
	}
	return newScope(levels, apps)
}

// oauthString é o scope no formato do OAuth (a resposta do /oauth/token).
func (s tokenScope) oauthString() string {
	out := s.levels()
	for _, a := range s.Apps {
		out = append(out, "app:"+a)
	}
	return strings.Join(out, " ")
}

func (s tokenScope) hasApp(app string) bool { return s.Apps == nil || slices.Contains(s.Apps, app) }

// within: s não passa de o (níveis e apps).
func (s tokenScope) within(o tokenScope) bool {
	if (s.Read && !o.Read) || (s.Operate && !o.Operate) || (s.Admin && !o.Admin) {
		return false
	}
	if o.Apps == nil {
		return true
	}
	return s.Apps != nil && !slices.ContainsFunc(s.Apps, func(a string) bool { return !o.hasApp(a) })
}

// grantable: o usuário (com o escopo que tiver agora) pode dar s a um token
// ou sessão. Admin só para quem é admin; apps, só as que ele enxerga.
func grantable(u *user, s tokenScope) bool {
	if s.Admin && !u.admin() {
		return false
	}
	if u.scope != nil && !s.within(*u.scope) {
		return false
	}
	if s.Apps == nil {
		return true // todas: as que o dono enxergar a cada requisição
	}
	return !slices.ContainsFunc(s.Apps, func(a string) bool { return u.level(a) == "" })
}

func scopeString(s tokenScope) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// parseStoredScope lê o escopo gravado; "" (token antigo) devolve nil.
func parseStoredScope(raw string) (*tokenScope, error) {
	if raw == "" {
		return nil, nil
	}
	var s tokenScope
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return nil, err
	}
	return &s, nil
}
