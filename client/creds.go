package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Credentials é o arquivo ~/.config/dokk/credentials.json gravado por
// `dokk login`.
type Credentials struct {
	Current string                `json:"current"`
	Servers map[string]ServerCred `json:"servers"`
}

// ServerCred é a credencial de um painel: o access token e, de um `dokk
// login`, o refresh (uso único) e a validade do access. O arquivo é 0600 e
// o refresh nunca sai dele (só no corpo do POST /oauth/token).
type ServerCred struct {
	Token   string    `json:"token"`
	Refresh string    `json:"refresh,omitempty"`
	Expires time.Time `json:"expires,omitzero"`
}

// NormalizeURL tira espaços e a barra final; sem esquema, assume https.
func NormalizeURL(u string) string {
	u = strings.TrimRight(strings.TrimSpace(u), "/")
	if u != "" && !strings.Contains(u, "://") {
		u = "https://" + u
	}
	return u
}

// CredentialsPath é $XDG_CONFIG_HOME/dokk/credentials.json ou
// ~/.config/dokk/credentials.json.
func CredentialsPath() (string, error) {
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "dokk", "credentials.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "dokk", "credentials.json"), nil
}

// LoadCredentials lê o arquivo; inexistente vira credencial vazia.
func LoadCredentials(path string) (*Credentials, error) {
	c := &Credentials{Servers: map[string]ServerCred{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.Servers == nil {
		c.Servers = map[string]ServerCred{}
	}
	return c, nil
}

// Save grava com permissão 0600 (diretório 0700), de forma atômica.
func (c *Credentials) Save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Set grava a credencial do servidor e o torna o atual.
func (c *Credentials) Set(url string, cred ServerCred) {
	url = NormalizeURL(url)
	c.Servers[url] = cred
	c.Current = url
}

// Update relê, muda e grava o arquivo sob a trava (a CLI e o `dokk mcp`
// podem estar renovando a sessão ao mesmo tempo).
func Update(path string, fn func(*Credentials)) error {
	unlock, err := lockFile(path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	c, err := LoadCredentials(path)
	if err != nil {
		return err
	}
	fn(c)
	return c.Save(path)
}

// Remove apaga o servidor (o atual, se url vazio). Devolve o removido.
func (c *Credentials) Remove(url string) string {
	if url == "" {
		url = c.Current
	}
	url = NormalizeURL(url)
	if _, ok := c.Servers[url]; !ok {
		return ""
	}
	delete(c.Servers, url)
	if c.Current == url {
		c.Current = ""
		for u := range c.Servers {
			c.Current = u
			break
		}
	}
	return url
}

// newSessionClient: credencial gravada; com refresh, renova sozinha.
func newSessionClient(path, u string, s ServerCred) *Client {
	c := &Client{URL: u, Token: s.Token, warn: &warning{}}
	if s.Refresh != "" {
		c.sess = &session{path: path, url: u, token: s.Token, expires: s.Expires}
	}
	return c
}

// ErrNotLoggedIn indica que não há DOKK_TOKEN nem credencial gravada.
var ErrNotLoggedIn = errors.New("sem credencial do dokk: rode `dokk login <url>` ou defina DOKK_URL e DOKK_TOKEN")

// FromEnv monta o cliente: DOKK_URL + DOKK_TOKEN quando ambos existem; senão
// a credencial gravada (a de DOKK_URL, se definido, ou a atual).
func FromEnv() (*Client, error) {
	u := NormalizeURL(os.Getenv("DOKK_URL"))
	if t := os.Getenv("DOKK_TOKEN"); u != "" && t != "" {
		return &Client{URL: u, Token: t, warn: &warning{}}, nil
	}
	path, err := CredentialsPath()
	if err != nil {
		return nil, ErrNotLoggedIn
	}
	creds, err := LoadCredentials(path)
	if err != nil {
		return nil, err
	}
	if u == "" {
		u = creds.Current
	}
	if s, ok := creds.Servers[u]; ok && s.Token != "" {
		return newSessionClient(path, u, s), nil
	}
	return nil, ErrNotLoggedIn
}
