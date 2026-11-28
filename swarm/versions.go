package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"time"
)

// Version é uma imagem que já esteve no ar num ambiente (histórico em
// <data>/deploys.json). SHA é a própria imagem: é o que o rollback instala.
type Version struct {
	ID      string    `json:"id,omitempty"` // Deploy.ID: o que o Rollback recebe
	SHA     string    `json:"sha"`
	Date    time.Time `json:"date"`
	Author  string    `json:"author"`
	Message string    `json:"message"`
	Image   string    `json:"image,omitempty"`
	Current bool      `json:"current"`
}

// Deploy é um registro do histórico (um por install/rebuild).
type Deploy struct {
	ID         string    `json:"id"`
	Image      string    `json:"image"`
	Kind       string    `json:"kind"`
	Status     string    `json:"status"`
	StartedAt  time.Time `json:"started-at"`
	FinishedAt time.Time `json:"finished-at"`
	Log        string    `json:"log,omitempty"`
	By         string    `json:"by,omitempty"` // quem pediu (WithActor)
}

type actorKey struct{}

// WithActor marca no contexto quem pediu o deploy; vai para Deploy.By.
func WithActor(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, actorKey{}, name)
}

func actor(ctx context.Context) string {
	s, _ := ctx.Value(actorKey{}).(string)
	return s
}

const (
	maxVersions = 30
	maxDeploys  = 100 // por ambiente
)

func (c *Client) historyPath() string { return filepath.Join(c.DataDir, "deploys.json") }

// loadHistory exige histMu. Arquivo ausente é histórico vazio; ilegível ou
// corrompido é erro (e nada é gravado por cima).
func (c *Client) loadHistory() (map[string][]Deploy, error) {
	h := map[string][]Deploy{}
	b, err := os.ReadFile(c.historyPath())
	if errors.Is(err, fs.ErrNotExist) {
		return h, nil
	}
	if err != nil {
		return nil, err
	}
	return h, json.Unmarshal(b, &h)
}

func (c *Client) editHistory(fn func(h map[string][]Deploy)) {
	if c.DataDir == "" {
		return
	}
	c.histMu.Lock()
	defer c.histMu.Unlock()
	h, err := c.loadHistory()
	if err != nil {
		return
	}
	fn(h)
	writeJSON(c.historyPath(), h)
}

func (c *Client) record(r Ref, d Deploy) {
	d.ID = strconv.FormatInt(d.StartedAt.UnixNano(), 36)
	c.editHistory(func(h map[string][]Deploy) {
		list := append(h[r.Service()], d)
		if len(list) > maxDeploys {
			list = list[len(list)-maxDeploys:]
		}
		h[r.Service()] = list
	})
}

func (c *Client) dropHistory(r Ref) {
	c.editHistory(func(h map[string][]Deploy) { delete(h, r.Service()) })
}

func (c *Client) renameHistory(from, to Ref) {
	c.editHistory(func(h map[string][]Deploy) {
		if list, ok := h[from.Service()]; ok {
			h[to.Service()] = list
			delete(h, from.Service())
		}
	})
}

func (c *Client) deploys(r Ref) []Deploy {
	list, _ := c.history(r)
	return list
}

func (c *Client) history(r Ref) ([]Deploy, error) {
	if c.DataDir == "" {
		return nil, nil
	}
	c.histMu.Lock()
	defer c.histMu.Unlock()
	h, err := c.loadHistory()
	return h[r.Service()], err
}

// Versions lista as imagens que subiram com sucesso, da mais nova para a
// mais velha, sem repetir; current é a imagem no ar agora.
func (c *Client) Versions(r Ref, current string) []Version {
	return versionsOf(c.deploys(r), current)
}

// VersionsErr é o Versions que não esconde um histórico ilegível.
func (c *Client) VersionsErr(r Ref, current string) ([]Version, error) {
	list, err := c.history(r)
	return versionsOf(list, current), err
}

func versionsOf(list []Deploy, current string) []Version {
	out := []Version{}
	seen := map[string]bool{}
	for i := len(list) - 1; i >= 0 && len(out) < maxVersions; i-- {
		d := list[i]
		if d.Status != "succeeded" || d.Image == "" || seen[d.Image] {
			continue
		}
		seen[d.Image] = true
		author := d.By
		if author == "" {
			author = "dokk"
		}
		out = append(out, Version{ID: d.ID, SHA: d.Image, Date: d.FinishedAt, Author: author, Message: d.Kind + " " + d.Image, Image: d.Image, Current: d.Image == current})
	}
	return out
}

// Build é um registro de deploy como a página interna mostra.
type Build struct {
	ID         string     `json:"id"`
	Kind       string     `json:"kind"`
	Status     string     `json:"status"`
	Source     string     `json:"source"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	ExitCode   *int       `json:"exit_code"`
	By         string     `json:"by,omitempty"`
}

const maxBuilds = 20

func buildsOf(list []Deploy) []Build {
	out := []Build{}
	for i := len(list) - 1; i >= 0 && len(out) < maxBuilds; i-- {
		d := list[i]
		code := 0
		if d.Status != "succeeded" {
			code = 1
		}
		out = append(out, Build{ID: d.ID, Kind: d.Kind, Status: d.Status, Source: d.Image, StartedAt: &d.StartedAt, FinishedAt: &d.FinishedAt, ExitCode: &code, By: d.By})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartedAt.After(*out[j].StartedAt) })
	return out
}

var buildID = regexp.MustCompile(`^[a-z0-9]+$`)

// BuildLog devolve o log de um deploy do histórico.
func (c *Client) BuildLog(r Ref, id string) (string, error) {
	if !buildID.MatchString(id) {
		return "", os.ErrNotExist
	}
	for _, d := range c.deploys(r) {
		if d.ID == id {
			log := d.Kind + " " + d.Image + ": " + d.Status
			if d.Log != "" {
				log += "\n" + d.Log
			}
			return log + "\n", nil
		}
	}
	return "", os.ErrNotExist
}
