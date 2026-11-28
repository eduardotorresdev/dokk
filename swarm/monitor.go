package swarm

import (
	"cmp"
	"context"
	"log"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// HistorySize é quantas verificações ficam guardadas por app.
const HistorySize = 24

// AppWithHistory é a App acrescida do histórico de checks, como a UI espera.
type AppWithHistory struct {
	App
	Checks ChecksWithHistory `json:"checks"`
	Usage  *Usage            `json:"usage,omitempty"`
	// Action é a ação em andamento na app (ex.: "destroy"), para a home
	// mostrar o estado sem esperar a próxima coleta.
	Action string `json:"action,omitempty"`
	// Envs são todos os ambientes da app (o de cima, inclusive); os campos
	// de cima são os do ambiente pedido (prod, ou o primeiro).
	Envs []EnvApp `json:"envs,omitempty"`
}

// EnvApp é um ambiente na lista envs: Name é o nome do ambiente.
type EnvApp struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	AppWithHistory
}

// Usage é quanto da máquina os containers da app consomem, em % (CPU sobre
// todos os núcleos; memória sobre a RAM total, que é o limite padrão do
// docker stats quando a app não define um).
type Usage struct {
	CPU float64 `json:"cpu"`
	Mem float64 `json:"mem"`
}

type ChecksWithHistory struct {
	Checks
	History []string `json:"history"`
}

// Monitor consulta o Swarm periodicamente, guarda o último estado de cada
// ambiente e o histórico dos últimos HistorySize status (em memória). O que
// é guardado de um serviço é conferido pelo ID dele no Swarm, nunca só pelo
// nome (<app>-<env>): uma app removida e recriada (ou renomeada) reaproveita
// o nome, e não pode herdar variáveis, histórico nem marcas da anterior.
type Monitor struct {
	Client   *Client
	Interval time.Duration

	// refreshing põe as coletas em fila: uma que começou antes de um create
	// não pode terminar depois da coleta dele e apagar a app nova do snapshot.
	refreshing sync.Mutex
	mu         sync.RWMutex
	apps       []App
	history    map[string][]string
	lastErr    error
	refreshed  chan struct{}
	// changed é fechado e substituído a cada coleta, acordando quem espera.
	changed chan struct{}
	poke    chan struct{}
	// busy guarda a ação rodando em cada ambiente (ver SetAction).
	busy map[string]string
	// removed guarda os ambientes tirados por Remove: uma coleta que começou
	// antes do remove ainda os traria de volta. Ficam escondidos até o Swarm
	// confirmar ou o prazo acabar.
	removed map[string]removedMark

	// Cache da página interna, atualizado em segundo plano depois de cada
	// coleta (ver DetailSource).
	details      *DetailSource
	detailsReady chan struct{}
	collecting   atomic.Bool
	force        atomic.Bool // próxima coleta de detalhes ignora o intervalo
	detailsAt    time.Time
	// patches são os serviços relidos pelo RefreshConfig: uma coleta que
	// começou antes deles traria as variáveis antigas de volta.
	patches []servicePatch
}

type removedMark struct {
	at time.Time
	id string // ID do serviço removido: outro serviço com o mesmo nome aparece
}

// histKey é a chave do histórico de status: o ID do serviço.
func histKey(a App) string { return cmp.Or(a.ServiceID, a.Ref().Service()) }

type servicePatch struct {
	s  service
	at time.Time
}

// storeDetailsLocked guarda a coleta, reaplicando por cima os serviços
// relidos depois que ela começou. Exige m.mu.
func (m *Monitor) storeDetailsLocked(src *DetailSource) {
	keep := m.patches[:0]
	for _, p := range m.patches {
		if p.at.After(src.at) {
			src = src.withService(p.s)
			keep = append(keep, p)
		}
	}
	m.patches = keep
	m.details = src
	m.detailsAt = time.Now()
}

// DetailsEvery é o intervalo mínimo entre coletas dos detalhes (docker stats
// leva ~2s e não precisa rodar a cada coleta da home).
const DetailsEvery = 15 * time.Second

func NewMonitor(c *Client, interval time.Duration) *Monitor {
	return &Monitor{Client: c, Interval: interval, history: map[string][]string{}, busy: map[string]string{}, removed: map[string]removedMark{}, refreshed: make(chan struct{}), changed: make(chan struct{}), poke: make(chan struct{}, 1), detailsReady: make(chan struct{})}
}

// Run faz a primeira coleta e repete a cada Interval até o contexto acabar.
func (m *Monitor) Run(ctx context.Context) {
	m.refresh(ctx)
	close(m.refreshed)
	go m.refreshDetails(ctx)
	t := time.NewTicker(m.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.refresh(ctx)
		case <-m.poke:
			m.refresh(ctx)
			t.Reset(m.Interval)
		}
		go m.refreshDetails(ctx)
	}
}

func (m *Monitor) refresh(ctx context.Context) {
	m.refreshing.Lock()
	defer m.refreshing.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	apps, err := m.Client.ListApps(ctx)

	m.mu.Lock()
	defer m.mu.Unlock()
	defer m.notifyLocked()
	m.lastErr = err
	if err != nil {
		log.Printf("swarm: falha ao listar apps: %v", err)
		return
	}
	apps = m.dropRemovedLocked(apps)
	seen := map[string]bool{}
	for _, a := range apps {
		k := histKey(a)
		seen[k] = true
		h := append(m.history[k], a.Checks.Status)
		if len(h) > HistorySize {
			h = h[len(h)-HistorySize:]
		}
		m.history[k] = h
	}
	for name := range m.history {
		if !seen[name] {
			delete(m.history, name)
		}
	}
	m.apps = apps
}

// RemovedTTL é por quanto tempo um ambiente removido fica escondido mesmo
// que a coleta ainda o liste.
const RemovedTTL = 2 * ReportsMaxAge

// dropRemovedLocked tira da coleta os ambientes removidos há pouco. A marca
// cai quando o Swarm já não lista o serviço ou quando o prazo acaba. Exige m.mu.
func (m *Monitor) dropRemovedLocked(apps []App) []App {
	if len(m.removed) == 0 {
		return apps
	}
	listed := map[string]bool{}
	out := make([]App, 0, len(apps))
	for _, a := range apps {
		k := a.Ref().Service()
		listed[k] = true
		if r, ok := m.removed[k]; ok && time.Since(r.at) < RemovedTTL && r.id == a.ServiceID {
			continue
		}
		out = append(out, a)
	}
	for name, r := range m.removed {
		if !listed[name] || time.Since(r.at) >= RemovedTTL {
			delete(m.removed, name)
		}
	}
	return out
}

// notifyLocked acorda quem espera em Changed. Exige m.mu travado.
func (m *Monitor) notifyLocked() {
	close(m.changed)
	m.changed = make(chan struct{})
}

// SetAction marca (ou, com label vazio, desmarca) a ação em andamento no
// ambiente e avisa os assinantes na hora.
func (m *Monitor) SetAction(r Ref, label string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if label == "" {
		delete(m.busy, r.Service())
	} else {
		m.busy[r.Service()] = label
	}
	m.notifyLocked()
}

// remove tira do snapshot, na hora, os ambientes para os quais drop
// devolve true (depois de um remove bem sucedido) e avisa os assinantes. O
// cache dos detalhes (variáveis com valor) e os patches saem juntos.
func (m *Monitor) remove(drop func(App) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	apps := make([]App, 0, len(m.apps))
	gone := map[Ref]bool{}
	for _, a := range m.apps {
		if !drop(a) {
			apps = append(apps, a)
			continue
		}
		k := a.Ref().Service()
		gone[a.Ref()] = true
		delete(m.history, histKey(a))
		delete(m.busy, k)
		m.removed[k] = removedMark{time.Now(), a.ServiceID}
	}
	if m.apps != nil {
		m.apps = apps
	}
	if m.details != nil {
		m.details = m.details.without(gone)
	}
	m.patches = slices.DeleteFunc(m.patches, func(p servicePatch) bool { return gone[p.s.ref()] })
	m.notifyLocked()
}

// Remove tira os ambientes da app que eram os serviços ids (os que a ação
// removeu): um serviço novo com o mesmo nome, criado no meio, não é escondido.
func (m *Monitor) Remove(app string, ids ...string) {
	m.remove(func(a App) bool { return a.Name == app && slices.Contains(ids, a.ServiceID) })
}

// RemoveEnv tira um ambiente, se ainda for o serviço id.
func (m *Monitor) RemoveEnv(r Ref, id string) {
	m.remove(func(a App) bool { return a.Ref() == r && a.ServiceID == id })
}

// Added desfaz a marca de Remove: um ambiente com o mesmo nome foi criado e
// deve aparecer na próxima coleta.
func (m *Monitor) Added(r Ref) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.removed, r.Service())
}

// Poke pede uma coleta fora do intervalo (depois de uma ação na app).
func (m *Monitor) Poke() {
	m.Client.Invalidate()
	m.force.Store(true)
	select {
	case m.poke <- struct{}{}:
	default:
	}
}

// Refresh coleta agora e só volta com o snapshot novo: quem acabou de criar
// um ambiente já o encontra na requisição seguinte (o Poke é assíncrono).
func (m *Monitor) Refresh(ctx context.Context) {
	m.refresh(ctx)
	m.Poke()
}

// Apps devolve o último snapshot, uma entrada por app com os ambientes em
// envs. Bloqueia até a primeira coleta terminar.
func (m *Monitor) Apps(ctx context.Context) ([]AppWithHistory, error) {
	flat, err := m.envs(ctx)
	if err != nil {
		return nil, err
	}
	out := []AppWithHistory{}
	for i := 0; i < len(flat); {
		j := i
		for j < len(flat) && flat[j].Name == flat[i].Name {
			j++
		}
		out = append(out, group(flat[i:j], 0))
		i = j
	}
	return out, nil
}

// group monta a app com os campos do ambiente top e a lista envs.
func group(envs []AppWithHistory, top int) AppWithHistory {
	a := envs[top]
	a.Envs = make([]EnvApp, len(envs))
	for i, e := range envs {
		a.Envs[i] = EnvApp{Name: e.Env, Status: e.Checks.Status, AppWithHistory: e}
	}
	return a
}

// envs devolve um AppWithHistory por ambiente, na ordem do ListApps.
func (m *Monitor) envs(ctx context.Context) ([]AppWithHistory, error) {
	select {
	case <-m.refreshed:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.apps == nil && m.lastErr != nil {
		return nil, m.lastErr
	}
	out := make([]AppWithHistory, len(m.apps))
	for i, a := range m.apps {
		k := a.Ref().Service()
		out[i] = AppWithHistory{App: a, Checks: ChecksWithHistory{
			Checks:  a.Checks,
			History: append([]string(nil), m.history[histKey(a)]...),
		}}
		out[i].Action = m.busy[k]
		if m.details != nil {
			out[i].Usage = appUsage(m.details.stats, k)
		}
	}
	return out, nil
}

// Changed devolve um canal que fecha na próxima coleta.
func (m *Monitor) Changed() <-chan struct{} {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.changed
}

// App devolve o ambiente env da app (campos de cima) com todos os
// ambientes em envs. ok=false se a app não existe; ambiente que não existe
// numa app que existe vira EnvNotFoundError com os disponíveis.
func (m *Monitor) App(ctx context.Context, name, env string) (AppWithHistory, bool, error) {
	flat, err := m.envs(ctx)
	if err != nil {
		return AppWithHistory{}, false, err
	}
	var mine []AppWithHistory
	top := -1
	for _, a := range flat {
		if a.Name == name {
			if a.Env == env {
				top = len(mine)
			}
			mine = append(mine, a)
		}
	}
	if len(mine) == 0 {
		return AppWithHistory{}, false, nil
	}
	if top < 0 {
		avail := make([]string, len(mine))
		for i, a := range mine {
			avail[i] = a.Env
		}
		return AppWithHistory{}, true, &EnvNotFoundError{App: name, Env: env, Available: avail}
	}
	return group(mine, top), true, nil
}

// refreshDetails recoleta o cache da página interna; se uma coleta ainda
// estiver rodando, esta é pulada.
func (m *Monitor) refreshDetails(ctx context.Context) {
	if !m.collecting.CompareAndSwap(false, true) {
		return
	}
	defer m.collecting.Store(false)
	m.mu.RLock()
	recent := time.Since(m.detailsAt) < DetailsEvery
	m.mu.RUnlock()
	if recent && !m.force.Swap(false) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	src, err := m.Client.CollectDetails(ctx)
	if err != nil {
		log.Printf("swarm: falha ao coletar detalhes: %v", err)
		return
	}
	m.mu.Lock()
	first := m.details == nil
	m.storeDetailsLocked(src)
	m.mu.Unlock()
	if first {
		close(m.detailsReady)
	}
}

// Detail monta os detalhes de um ambiente a partir do cache. Só a primeira
// chamada depois de subir o servidor espera a coleta inicial.
func (m *Monitor) Detail(ctx context.Context, r Ref) (Detail, error) {
	select {
	case <-m.detailsReady:
	case <-ctx.Done():
		return Detail{}, ctx.Err()
	}
	return m.Client.BuildDetail(m.source(ctx, r), r), nil
}

// source devolve a coleta com o serviço que o ambiente tem AGORA. Se o
// serviço guardado não é o que a home lista (outro ID: app removida e
// recriada com o mesmo nome, ou renomeada), relê na hora: o cache nunca
// responde com as variáveis de um serviço que já não existe.
func (m *Monitor) source(ctx context.Context, r Ref) *DetailSource {
	m.mu.RLock()
	src, id := m.details, ""
	for _, a := range m.apps {
		if a.Ref() == r {
			id = a.ServiceID
		}
	}
	m.mu.RUnlock()
	if s, ok := src.find(r); ok && s.ID == id {
		return src
	}
	s, err := m.Client.get(ctx, r)
	if err != nil {
		return src.without(map[Ref]bool{r: true})
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.patches = append(m.patches, servicePatch{s, time.Now()})
	m.details = m.details.withService(s)
	return m.details
}

// RefreshConfig relê o serviço para o cache (depois de mudar variáveis),
// sem esperar a próxima coleta completa.
func (m *Monitor) RefreshConfig(ctx context.Context, r Ref) {
	s, err := m.Client.get(ctx, r)
	if err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.patches = append(m.patches, servicePatch{s, time.Now()})
	if m.details != nil {
		m.details = m.details.withService(s)
	}
}

// Config devolve as variáveis de um ambiente (com valores) do cache.
func (m *Monitor) Config(ctx context.Context, r Ref) (map[string]string, error) {
	select {
	case <-m.detailsReady:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s, _ := m.source(ctx, r).find(r)
	return s.env(), nil
}

// appUsage soma o docker stats dos containers das tasks (<serviço>.<slot>.<id>,
// inclusive os que ainda estão saindo, que também pesam na máquina).
func appUsage(stats map[string]containerStats, svc string) *Usage {
	var u Usage
	found := false
	for name, s := range stats {
		if !strings.HasPrefix(name, svc+".") {
			continue
		}
		found = true
		u.CPU += parsePerc(s.CPUPerc)
		u.Mem += parsePerc(s.MemPerc)
	}
	if !found {
		return nil
	}
	u.CPU /= float64(runtime.NumCPU())
	return &u
}

func parsePerc(s string) float64 {
	v, _ := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(s), "%"), 64)
	return v
}
