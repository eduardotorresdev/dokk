package main

import (
	"encoding/json"
	"io"
	"net/http"
	"sync"

	"dokk/store"
)

// prefs guarda as preferências da instalação (por ora só o idioma da UI) em
// dokk.db (doc "prefs"). Lang vazio = ainda não escolhido (a UI usa o navegador).
type prefs struct {
	st   *store.DB
	mu   sync.Mutex
	Lang string `json:"lang"`
}

func loadPrefs(dir string) (*prefs, error) {
	st, err := store.Data(dir)
	if err != nil {
		return nil, err
	}
	p := &prefs{st: st}
	if _, err := st.Get("prefs", p); err != nil {
		return nil, err
	}
	p.Lang = normalizeLang(p.Lang)
	return p, nil
}

func (p *prefs) lang() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.Lang
}

func (p *prefs) setLang(l string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.st.Put("prefs", map[string]string{"lang": l}); err != nil {
		return err
	}
	p.Lang = l
	return nil
}

// validLang aceita só os códigos exatos que a UI manda.
func validLang(l string) bool {
	for _, x := range langs {
		if l == x {
			return true
		}
	}
	return false
}

func prefsRoutes(mux *http.ServeMux, p *prefs) {
	mux.HandleFunc("PUT /api/prefs", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Lang string `json:"lang"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&body); err != nil || !validLang(body.Lang) {
			writeError(w, r, http.StatusBadRequest, "err.invalidLang")
			return
		}
		if err := p.setLang(body.Lang); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"lang": body.Lang})
	})
}
