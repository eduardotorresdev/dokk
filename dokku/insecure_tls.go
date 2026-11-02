package dokku

import (
	"crypto/tls"
	"net/http"
	"strings"
	"sync/atomic"
)

// TLS sem verificação, opt-in e só para um host (ex.: GitLab self-managed
// com certificado vencido, -gitlab-insecure-tls). Todo o resto continua
// verificando o certificado normalmente.

var insecureHost atomic.Pointer[func() string]

// SetInsecureTLSHost liga o bypass para o host que fn devolve (lido a cada
// requisição, pois a URL do GitLab pode mudar pela UI). nil desliga.
func SetInsecureTLSHost(fn func() string) {
	if fn == nil {
		insecureHost.Store(nil)
		return
	}
	insecureHost.Store(&fn)
}

// InsecureTLSFor diz se a verificação de TLS é pulada para o hostname: o
// próprio host configurado ou um subdomínio dele (registry.gitlab.x), em
// qualquer porta.
func InsecureTLSFor(hostname string) bool {
	p := insecureHost.Load()
	if p == nil {
		return false
	}
	h := strings.ToLower(strings.TrimSuffix((*p)(), "."))
	hostname = strings.ToLower(strings.TrimSuffix(hostname, "."))
	return h != "" && (hostname == h || strings.HasSuffix(hostname, "."+h))
}

var insecureTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // opt-in, só para o host configurado
	return t
}()

// TLSTransport usa o transporte padrão, menos para o host liberado em
// SetInsecureTLSHost.
var TLSTransport http.RoundTripper = selectiveTransport{}

type selectiveTransport struct{}

func (selectiveTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme == "https" && InsecureTLSFor(r.URL.Hostname()) {
		return insecureTransport.RoundTrip(r)
	}
	return http.DefaultTransport.RoundTrip(r)
}
