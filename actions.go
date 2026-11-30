package main

import (
	"context"
	"sync"
	"time"

	"dokk/swarm"
)

// Action é a última ação disparada num ambiente de uma app (restart, stop,
// config…).
type Action struct {
	Name    string `json:"name"`
	Running bool   `json:"running"`
	Error   string `json:"error,omitempty"`
	// Note é um aviso de uma ação que deu certo (ex.: variável gravada numa
	// app parada, sem ser testada).
	Note string `json:"note,omitempty"`
	// Step é a etapa em que a ação está (swarm.StepPort...); vazio = a etapa
	// principal. Some quando a ação termina.
	Step       string    `json:"step,omitempty"`
	StartedAt  time.Time `json:"started-at"`
	FinishedAt time.Time `json:"finished-at,omitzero"`

	cancel context.CancelFunc // o desligamento do painel interrompe por aqui
}

type actionLog struct {
	mu     sync.Mutex
	last   map[swarm.Ref]*Action
	closed bool // painel desligando: nenhuma ação nova
}

func newActions() *actionLog { return &actionLog{last: map[swarm.Ref]*Action{}} }

// start registra a ação e a devolve (para o finish); nil se já houver outra
// rodando no mesmo ambiente.
func (l *actionLog) start(app swarm.Ref, name string, cancel context.CancelFunc) *Action {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.last[app]; l.closed || a != nil && a.Running {
		return nil
	}
	a := &Action{Name: name, Running: true, StartedAt: time.Now(), cancel: cancel}
	l.last[app] = a
	return a
}

func (l *actionLog) closing() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

// removing diz se a app (ou, com env, o ambiente) está sendo removida.
func (l *actionLog) removing(app, env string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for r, a := range l.last {
		if r.App == app && (env == "" || r.Env == env) && a.Running && a.Name == "destroy" {
			return true
		}
	}
	return false
}

// drain é o desligamento: recusa ações novas, interrompe já as que ainda
// testam o candidato (nada mudou nelas; o candidato sai), espera as outras
// até wait e interrompe as que sobrarem, dando a elas grace para gravar o
// histórico. Uma troca interrompida fica com o Swarm (ver ReconcileHistory).
func (l *actionLog) drain(wait, grace time.Duration) {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	l.cancelRunning(func(a *Action) bool { return a.Step == swarm.StepCandidate })
	until := func(d time.Duration) {
		for end := time.Now().Add(d); l.running() > 0 && time.Now().Before(end); {
			time.Sleep(100 * time.Millisecond)
		}
	}
	until(wait)
	l.cancelRunning(func(*Action) bool { return true })
	until(grace)
}

func (l *actionLog) cancelRunning(match func(*Action) bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, a := range l.last {
		if a.Running && a.cancel != nil && match(a) {
			a.cancel()
		}
	}
}

func (l *actionLog) running() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, a := range l.last {
		if a.Running {
			n++
		}
	}
	return n
}

// busy diz se algum ambiente da app tem ação rodando.
func (l *actionLog) busy(app string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for r, a := range l.last {
		if r.App == app && a.Running {
			return true
		}
	}
	return false
}

// finish encerra a ação que start devolveu, e só ela: se o ambiente foi
// removido e recriado no meio, a ação nova no mesmo nome não é tocada.
func (l *actionLog) finish(a *Action, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a.Running = false
	a.Step = ""
	a.FinishedAt = time.Now()
	if err != nil {
		a.Error = err.Error()
	}
}

// alias faz a ação de from valer também para to (rename: quem consulta pelo
// nome novo acompanha a mesma ação); drop esquece a de um nome que sumiu.
func (l *actionLog) alias(from, to swarm.Ref) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.last[from]; a != nil {
		l.last[to] = a
	}
}

func (l *actionLog) drop(app swarm.Ref) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.last, app)
}

// dropApp esquece as ações de todos os ambientes da app (removida ou
// renomeada): outra app que venha a usar o nome não as herda.
func (l *actionLog) dropApp(app string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for r := range l.last {
		if r.App == app {
			delete(l.last, r)
		}
	}
}

func (l *actionLog) step(app swarm.Ref, step string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.last[app]; a != nil && a.Running {
		a.Step = step
	}
}

func (l *actionLog) note(app swarm.Ref, text string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.last[app]; a != nil {
		a.Note = text
	}
}

func (l *actionLog) get(app swarm.Ref) *Action {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.last[app]; a != nil {
		c := *a
		return &c
	}
	return nil
}

// releaseCache guarda as tags do registry por repositório: consultar o
// registry leva centenas de ms, então a rota responde do cache e atualiza
// em segundo plano quando ele envelhece.
type releaseCache struct {
	client *swarm.Client
	mu     sync.Mutex
	items  map[string]*releaseEntry
}

type releaseEntry struct {
	list       []swarm.Release
	err        error
	at         time.Time
	refreshing bool
	ready      chan struct{}
}

const releasesMaxAge = 2 * time.Minute

func newReleaseCache(c *swarm.Client) *releaseCache {
	return &releaseCache{client: c, items: map[string]*releaseEntry{}}
}

func (rc *releaseCache) get(ctx context.Context, ref swarm.ImageRef) ([]swarm.Release, error) {
	key := ref.Name()
	rc.mu.Lock()
	e := rc.items[key]
	if e == nil {
		e = &releaseEntry{ready: make(chan struct{})}
		rc.items[key] = e
		rc.refresh(e, ref)
	} else if time.Since(e.at) > releasesMaxAge {
		rc.refresh(e, ref)
	}
	rc.mu.Unlock()
	select {
	case <-e.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return e.list, e.err
}

// refresh busca em segundo plano; chamado com rc.mu travado.
func (rc *releaseCache) refresh(e *releaseEntry, ref swarm.ImageRef) {
	if e.refreshing {
		return
	}
	e.refreshing = true
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		list, err := rc.client.Releases(ctx, ref)
		rc.mu.Lock()
		defer rc.mu.Unlock()
		e.refreshing = false
		e.at = time.Now()
		// Falha com lista antiga em mãos: mantém a antiga.
		if err == nil || e.list == nil {
			e.list, e.err = list, err
		}
		select {
		case <-e.ready:
		default:
			close(e.ready)
		}
	}()
}

// warm busca de antemão as tags das imagens de todas as apps.
func (rc *releaseCache) warm(ctx context.Context, apps []swarm.AppWithHistory) {
	for _, a := range apps {
		if ref, ok := swarm.ParseImage(a.GitSHA); ok && a.DeploySource == "docker-image" {
			go rc.get(ctx, ref)
		}
	}
}

// digestTagCache lembra a tag de cada digest (repo@sha256 → tag). Um digest
// não muda de conteúdo; só a falta de resposta é tentada de novo.
type digestTagCache struct {
	mu sync.Mutex
	m  map[string]string
}

func (d *digestTagCache) resolve(ctx context.Context, c *swarm.Client, ref swarm.ImageRef, tags []swarm.Release) string {
	key := ref.Name() + "@" + ref.Digest
	d.mu.Lock()
	tag, ok := d.m[key]
	d.mu.Unlock()
	if ok {
		return tag
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tag, err := c.TagForDigest(ctx, ref, tags, 15)
	if err != nil || tag == "" {
		return ""
	}
	d.mu.Lock()
	d.m[key] = tag
	d.mu.Unlock()
	return tag
}
