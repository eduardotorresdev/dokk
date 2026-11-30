package main

import (
	"context"
	"database/sql"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"dokk/store"
)

// Limite de requisições por credencial de API (token manual, token antigo
// ou sessão do OAuth): requisições num minuto do relógio; acima, 429 com
// Retry-After. O cookie do navegador fica fora. Os contadores vivem em
// memória e vão para o dokk.db (tabela rate) a cada rateFlush e no
// desligamento: gravar a cada requisição custaria uma escrita síncrona por
// chamada da API. Uma queda do painel perde no máximo rateFlush de contagem.
const (
	defaultRateLimit = 300
	minRateLimit     = 10
	maxRateLimit     = 100_000
	rateFlush        = 5 * time.Second
)

type rateConfig struct {
	PerMinute int `json:"perMinute"`
}

type rateLimiter struct {
	st     *store.DB
	now    func() time.Time
	mu     sync.Mutex
	limit  int
	minute int64
	counts map[string]int
	dirty  map[string]bool
}

func newRateLimiter(st *store.DB) (*rateLimiter, error) {
	l := &rateLimiter{st: st, now: time.Now, counts: map[string]int{}, dirty: map[string]bool{}}
	var c rateConfig
	if _, err := st.Get("rate-limit", &c); err != nil {
		return nil, err
	}
	l.limit = c.PerMinute
	if l.limit == 0 {
		l.limit = defaultRateLimit
	}
	// O minuto em curso continua de onde parou (reinício no meio dele).
	l.minute = l.now().Unix() / 60
	rows, err := st.R.Query(`SELECT key, n FROM rate WHERE minute = ?`, l.minute)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		l.counts[k] = n
	}
	return l, rows.Err()
}

// allow conta a requisição de key; recusada, diz em quantos segundos o
// minuto vira.
func (l *rateLimiter) allow(key string) (bool, int) {
	now := l.now()
	m := now.Unix() / 60
	l.mu.Lock()
	defer l.mu.Unlock()
	if m != l.minute {
		l.minute, l.counts, l.dirty = m, map[string]int{}, map[string]bool{}
	}
	if l.counts[key] >= l.limit {
		return false, int(60 - now.Unix()%60)
	}
	l.counts[key]++
	l.dirty[key] = true
	return true, 0
}

func (l *rateLimiter) get() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limit
}

func (l *rateLimiter) set(n int) error {
	if err := l.st.Put("rate-limit", rateConfig{n}); err != nil {
		return err
	}
	l.mu.Lock()
	l.limit = n
	l.mu.Unlock()
	return nil
}

// flush grava os contadores mudados do minuto e apaga os de minutos velhos.
func (l *rateLimiter) flush() error {
	l.mu.Lock()
	m, rows := l.minute, map[string]int{}
	for k := range l.dirty {
		rows[k] = l.counts[k]
	}
	l.dirty = map[string]bool{}
	l.mu.Unlock()
	return l.st.Tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM rate WHERE minute < ?`, m); err != nil {
			return err
		}
		for k, n := range rows {
			if _, err := tx.Exec(`INSERT INTO rate (key, minute, n) VALUES (?, ?, ?) ON CONFLICT (key, minute) DO UPDATE SET n = max(n, excluded.n)`, k, m, n); err != nil {
				return err
			}
		}
		return nil
	})
}

// run grava a cada rateFlush até ctx acabar, e uma última vez no fim.
func (l *rateLimiter) run(ctx context.Context) {
	t := time.NewTicker(rateFlush)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			if err := l.flush(); err != nil {
				log.Printf("limite de requisições: %v", err)
			}
			return
		case <-t.C:
			if err := l.flush(); err != nil {
				log.Printf("limite de requisições: %v", err)
			}
		}
	}
}

func rateRoutes(mux *http.ServeMux, l *rateLimiter) {
	mux.HandleFunc("GET /api/rate-limit", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, rateConfig{l.get()})
	})
	mux.HandleFunc("PUT /api/rate-limit", func(w http.ResponseWriter, r *http.Request) {
		var body rateConfig
		if err := decodeBody(r, 4<<10, &body); err != nil {
			badBody(w, r, err)
			return
		}
		if body.PerMinute < minRateLimit || body.PerMinute > maxRateLimit {
			writeError(w, r, http.StatusBadRequest, "err.invalidRateLimit", minRateLimit, maxRateLimit)
			return
		}
		if err := l.set(body.PerMinute); err != nil {
			writeErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, body)
	})
}

// limitAPI aplica o limite e o aviso do token antigo a quem chegou com um
// Bearer válido. Devolve false se já respondeu (429).
func limitAPI(w http.ResponseWriter, r *http.Request, l *rateLimiter, u *user) bool {
	if u == nil || u.cred == nil {
		return true
	}
	if u.cred.legacy {
		// Percent-encoded: o texto traduzido tem acentos, e cabeçalho é ASCII.
		w.Header().Set("Dokk-Warning", url.PathEscape(msg(r, "warn.legacyToken", u.cred.expires.UTC().Format("2006-01-02 15:04 UTC"))))
	}
	if l == nil {
		return true
	}
	ok, retry := l.allow(u.cred.id)
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeError(w, r, http.StatusTooManyRequests, "err.rateLimited", l.get())
		return false
	}
	return true
}
