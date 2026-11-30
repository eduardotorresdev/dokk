package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	// Pending: o painel desligou no meio da troca e o Swarm a terminou
	// sozinho; ReconcileHistory grava o resultado real na subida seguinte.
	Pending bool `json:"pending,omitempty"`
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

// record grava o registro; um com o mesmo ID (o rascunho pendente gravado
// na troca, ver withDraft) é substituído.
func (c *Client) record(r Ref, d Deploy) {
	d.ID = strconv.FormatInt(d.StartedAt.UnixNano(), 36)
	c.editHistory(func(h map[string][]Deploy) {
		list := slices.DeleteFunc(h[r.Service()], func(x Deploy) bool { return x.ID == d.ID })
		list = append(list, d)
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

// interrupted: a troca ficou com o Swarm quando o painel desligou.
func interrupted(err error) bool {
	var ie *InterruptedError
	return errors.As(err, &ie) && ie.Swapping
}

// ReconcileHistory acerta, na subida, os registros de trocas que o painel
// deixou com o Swarm ao desligar (Pending): espera cada rollout terminar e
// grava o resultado real. Uma troca que deu certo some do histórico quando é
// de um tipo que só registra falha (config, start, restart).
func (c *Client) ReconcileHistory(ctx context.Context) {
	if c.DataDir == "" {
		return
	}
	c.histMu.Lock()
	h, err := c.loadHistory()
	c.histMu.Unlock()
	if err != nil {
		return
	}
	for svc, list := range h {
		for _, d := range list {
			if d.Pending {
				go c.settlePending(ctx, svc, d)
			}
		}
	}
}

func (c *Client) settlePending(ctx context.Context, svc string, d Deploy) {
	ok, note := false, "the switch never reached the Swarm; nothing changed"
	deadline := time.Now().Add(deployTimeout)
	for {
		s, found, err := c.inspect(ctx, svc)
		if err == nil {
			u := s.UpdateStatus
			if !found {
				note = "the environment no longer exists"
				break
			}
			if u == nil || u.StartedAt == nil || u.StartedAt.Before(d.StartedAt) {
				break
			}
			if u.State == "completed" {
				ok = true
				break
			}
			if u.State != "updating" && u.State != "rollback_started" {
				note = "the Swarm rolled back: " + u.Message
				break
			}
		}
		if time.Now().After(deadline) {
			note = "the Swarm had not finished the switch"
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(waitPoll):
		}
	}
	c.editHistory(func(h map[string][]Deploy) {
		list := h[svc]
		for i := range list {
			if list[i].ID != d.ID {
				continue
			}
			switch {
			case ok && (d.Kind == "config" || d.Kind == "start" || d.Kind == "restart"):
				h[svc] = slices.Delete(list, i, i+1)
			case ok:
				list[i].Status, list[i].Log, list[i].Pending = "succeeded", "", false
			default:
				list[i].Log, list[i].Pending = list[i].Log+"; "+note, false
			}
			return
		}
	})
}

type draftKey struct{}

// withDraft guarda no contexto o registro que a ação vai gravar ao fim. O
// update o grava como pendente antes de começar: um painel morto no meio
// (kill -9, no candidato ou na troca) não a deixa fora do histórico, e a próxima
// subida grava o resultado real (ReconcileHistory). O registro final o
// substitui; uma ação que só registra falha o esquece (forget).
func withDraft(ctx context.Context, d Deploy) context.Context {
	return context.WithValue(ctx, draftKey{}, d)
}

func (c *Client) recordDraft(ctx context.Context, r Ref) {
	if d, ok := ctx.Value(draftKey{}).(Deploy); ok {
		msg := "interrupted: the panel stopped during this action; the result is checked when it comes back"
		if d.Log != "" {
			msg = d.Log + ": " + msg // config: os nomes das variáveis
		}
		d.Status, d.Pending, d.Log = "failed", true, msg
		c.record(r, d)
	}
}

// forget tira o rascunho de uma ação que deu certo e não fica no histórico.
func (c *Client) forget(r Ref, started time.Time) {
	id := strconv.FormatInt(started.UnixNano(), 36)
	c.editHistory(func(h map[string][]Deploy) {
		if list, ok := h[r.Service()]; ok {
			h[r.Service()] = slices.DeleteFunc(list, func(x Deploy) bool { return x.ID == id })
		}
	})
}
