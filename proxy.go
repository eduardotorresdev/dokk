package main

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dokk/store"
)

// Proxies confiáveis: só uma requisição que chega de um destes endereços
// (IP ou CIDR, gravados no dokk.db pelo admin) tem os cabeçalhos
// X-Forwarded-For, X-Forwarded-Host e X-Forwarded-Proto (e X-Real-IP)
// lidos. Sem nenhum, o painel usa só RemoteAddr, Host e o TLS da conexão:
// exposto direto, qualquer cliente forjaria o RP ID do WebAuthn, os links, o
// cookie Secure e o IP do limite de tentativas.
var trusted atomic.Pointer[[]netip.Prefix]

const maxTrustedProxies = 64

type proxyConfig struct {
	st *store.DB
	mu sync.Mutex
}

type proxyFile struct {
	Trusted []string `json:"trusted"`
}

// parseTrusted aceita IP ("10.0.0.5") ou CIDR ("10.0.0.0/8"), v4 ou v6, e
// devolve a forma canônica.
func parseTrusted(list []string) ([]netip.Prefix, []string, bool) {
	if len(list) > maxTrustedProxies {
		return nil, nil, false
	}
	pfx := make([]netip.Prefix, 0, len(list))
	out := make([]string, 0, len(list))
	for _, s := range list {
		s = strings.TrimSpace(s)
		p, err := netip.ParsePrefix(s)
		if err != nil {
			a, aerr := netip.ParseAddr(s)
			if aerr != nil || a.Zone() != "" {
				return nil, nil, false
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		p = p.Masked()
		pfx = append(pfx, p)
		out = append(out, p.String())
	}
	return pfx, out, true
}

// loadProxyConfig lê a lista (ausente = nenhum proxy) e já aplica.
func loadProxyConfig(dir string) (*proxyConfig, error) {
	st, err := store.Data(dir)
	if err != nil {
		return nil, err
	}
	c := &proxyConfig{st: st}
	var f proxyFile
	if _, err := st.Get("proxy", &f); err != nil {
		return nil, err
	}
	pfx, _, ok := parseTrusted(f.Trusted)
	if !ok {
		return nil, fmt.Errorf("proxy: endereço inválido em trusted")
	}
	trusted.Store(&pfx)
	return c, nil
}

func (c *proxyConfig) list() []string {
	out := []string{}
	if p := trusted.Load(); p != nil {
		for _, x := range *p {
			out = append(out, x.String())
		}
	}
	return out
}

// set troca a lista inteira, gravando antes de valer.
func (c *proxyConfig) set(list []string) ([]string, bool, error) {
	pfx, canon, ok := parseTrusted(list)
	if !ok {
		return nil, false, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.st.Put("proxy", proxyFile{Trusted: canon}); err != nil {
		return nil, true, err
	}
	trusted.Store(&pfx)
	return canon, true, nil
}

// Proxy não configurado: X-Forwarded-* chegando de fora da lista vira um
// aviso no log (no máximo um a cada proxyWarnEvery) e, enquanto a lista
// estiver vazia e esses cabeçalhos continuarem chegando de um par local ou
// privado, um banner para o admin (proxyWarning).
const proxyWarnEvery = 10 * time.Minute

var proxyWarn struct {
	sync.Mutex
	seen, logged time.Time
	from         string
}

func hasForwarded(r *http.Request) bool {
	for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
		if r.Header.Get(h) != "" {
			return true
		}
	}
	return false
}

func noteForwarded(r *http.Request) {
	ip := remoteIP(r)
	if !hasForwarded(r) || isTrustedProxy(ip) {
		return
	}
	now := time.Now()
	proxyWarn.Lock()
	defer proxyWarn.Unlock()
	// O banner só para par de rede local ou privada (o caso de um proxy
	// reverso de verdade; inclui as redes padrão do Docker): de um endereço
	// público, qualquer cliente faria o admin ver "dokk proxy set <ele>".
	if a, err := netip.ParseAddr(ip); err == nil && (a.Unmap().IsLoopback() || a.Unmap().IsPrivate()) {
		proxyWarn.seen, proxyWarn.from = now, ip
	}
	if now.Sub(proxyWarn.logged) >= proxyWarnEvery {
		proxyWarn.logged = now
		log.Printf("proxy: cabeçalhos X-Forwarded-* vindos de %s, fora da lista de proxies confiáveis, foram ignorados; se o painel está atrás deste proxy: dokk proxy set %s", ip, ip)
	}
}

// proxyWarning é o endereço que mandou X-Forwarded-* nos últimos
// proxyWarnEvery, enquanto nenhum proxy está configurado; senão "".
func proxyWarning() string {
	if p := trusted.Load(); p != nil && len(*p) > 0 {
		return ""
	}
	proxyWarn.Lock()
	defer proxyWarn.Unlock()
	if proxyWarn.from == "" || time.Since(proxyWarn.seen) >= proxyWarnEvery {
		return ""
	}
	return proxyWarn.from
}

func isTrustedProxy(ip string) bool {
	a, err := netip.ParseAddr(ip)
	p := trusted.Load()
	if err != nil || p == nil {
		return false
	}
	a = a.Unmap()
	for _, x := range *p {
		if x.Contains(a) {
			return true
		}
	}
	return false
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// forwarded devolve o primeiro valor de um cabeçalho X-Forwarded-* quando a
// conexão vem de um proxy confiável; senão "".
func forwarded(r *http.Request, name string) string {
	if !isTrustedProxy(remoteIP(r)) {
		return ""
	}
	v, _, _ := strings.Cut(r.Header.Get(name), ",")
	return strings.TrimSpace(v)
}

// clientIP é o endereço da conexão; vindo de um proxy confiável, o primeiro
// endereço não confiável do X-Forwarded-For lido da direita (o que o último
// proxy viu), ou o X-Real-IP.
func clientIP(r *http.Request) string {
	ip := remoteIP(r)
	if !isTrustedProxy(ip) {
		return ip
	}
	xff := strings.TrimSpace(strings.Join(r.Header.Values("X-Forwarded-For"), ","))
	if xff == "" {
		if a, err := netip.ParseAddr(strings.TrimSpace(r.Header.Get("X-Real-IP"))); err == nil {
			return a.String()
		}
		return ip
	}
	hops := strings.Split(xff, ",")
	for i := len(hops) - 1; i >= 0; i-- {
		h := strings.TrimSpace(hops[i])
		if _, err := netip.ParseAddr(h); err != nil {
			break // valor inválido: o que vem antes dele não é confiável
		}
		if ip = h; !isTrustedProxy(h) {
			return h
		}
	}
	return ip
}

func proxyRoutes(mux *http.ServeMux, c *proxyConfig) {
	mux.HandleFunc("GET /api/proxy", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, proxyFile{Trusted: c.list()})
	})
	mux.HandleFunc("PUT /api/proxy", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Trusted *[]string `json:"trusted"`
		}
		if err := decodeBody(r, 16<<10, &body); err != nil {
			badBody(w, r, err)
			return
		}
		if body.Trusted == nil {
			writeError(w, r, http.StatusBadRequest, "err.invalidProxy")
			return
		}
		list, ok, err := c.set(*body.Trusted)
		switch {
		case !ok:
			writeError(w, r, http.StatusBadRequest, "err.invalidProxy")
		case err != nil:
			writeErr(w, r, err)
		default:
			writeJSON(w, http.StatusOK, proxyFile{Trusted: list})
		}
	})
}
