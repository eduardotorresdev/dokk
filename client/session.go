package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Sessão do `dokk login`: o access token vale 1 h e o refresh é de uso único
// (cada troca devolve um par novo). A CLI e o `dokk mcp` usam o mesmo
// credentials.json e podem renovar ao mesmo tempo: a renovação trava o
// arquivo, relê e só vai ao servidor se ninguém renovou antes. Assim nenhum
// processo apresenta um refresh já trocado, o que o painel trataria como
// roubo e revogaria a sessão.

// ErrSessionExpired: o refresh foi recusado (sessão vencida ou revogada).
var ErrSessionExpired = errors.New("a sessão do dokk expirou ou foi revogada: rode `dokk login` de novo")

// renewBefore: renova o access que vence dentro deste intervalo.
const renewBefore = time.Minute

// session é o estado de renovação de um Client vindo do credentials.json
// (compartilhado pelas cópias do Client).
type session struct {
	path, url string
	mu        sync.Mutex
	token     string
	expires   time.Time
	endpoint  string // token_endpoint, lido do metadata na primeira renovação
}

// TokenResponse é a resposta do /oauth/token.
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
	Description  string `json:"error_description"`
}

func (t TokenResponse) cred(now time.Time) ServerCred {
	return ServerCred{Token: t.AccessToken, Refresh: t.RefreshToken, Expires: now.Add(time.Duration(t.ExpiresIn) * time.Second).UTC()}
}

// postToken manda o formulário ao token_endpoint. O refresh vai só no corpo:
// nunca em URL, log ou mensagem de erro.
func postToken(ctx context.Context, hc *http.Client, endpoint string, form url.Values) (TokenResponse, int, error) {
	var tok TokenResponse
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return tok, 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return tok, 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	json.Unmarshal(body, &tok)
	if resp.StatusCode != http.StatusOK || tok.AccessToken == "" {
		m := tok.Error
		if tok.Description != "" {
			m += ": " + tok.Description
		}
		if m == "" {
			m = strings.TrimSpace(string(body))
		}
		return tok, resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, m)
	}
	return tok, resp.StatusCode, nil
}

// current é o access token a usar agora.
func (c *Client) current() string {
	if c.sess == nil {
		return c.Token
	}
	c.sess.mu.Lock()
	defer c.sess.mu.Unlock()
	return c.sess.token
}

// expiring diz se o access vence logo (renovar antes de mandar).
func (c *Client) expiring() bool {
	if c.sess == nil {
		return false
	}
	c.sess.mu.Lock()
	defer c.sess.mu.Unlock()
	return !c.sess.expires.IsZero() && time.Until(c.sess.expires) < renewBefore
}

// Renew troca o access token stale por um novo, sob a trava do
// credentials.json: se outro processo já renovou, usa o par dele.
func (c *Client) Renew(ctx context.Context, stale string) error {
	s := c.sess
	if s == nil {
		return ErrSessionExpired
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != stale && time.Until(s.expires) >= renewBefore {
		return nil // outra goroutine deste processo já renovou
	}
	unlock, err := lockFile(s.path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	creds, err := LoadCredentials(s.path)
	if err != nil {
		return err
	}
	cur, ok := creds.Servers[s.url]
	if !ok || cur.Refresh == "" {
		return ErrSessionExpired // `dokk logout` no meio, ou credencial antiga sem refresh
	}
	if cur.Token != stale && time.Until(cur.Expires) >= renewBefore {
		s.token, s.expires = cur.Token, cur.Expires // outro processo renovou
		return nil
	}
	hc := c.httpClient()
	if s.endpoint == "" {
		m, err := fetchMetadata(ctx, hc, s.url)
		if err != nil {
			return err
		}
		s.endpoint = m.TokenEndpoint
	}
	now := time.Now()
	tok, status, err := postToken(ctx, hc, s.endpoint, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {cur.Refresh}, "client_id": {ClientID},
	})
	if status == http.StatusBadRequest && tok.Error == "invalid_grant" {
		return ErrSessionExpired
	}
	if err != nil {
		return fmt.Errorf("renovando a sessão do dokk: %w", err)
	}
	next := tok.cred(now)
	creds.Servers[s.url] = next
	if err := creds.Save(s.path); err != nil {
		return err
	}
	s.token, s.expires = next.Token, next.Expires
	return nil
}
