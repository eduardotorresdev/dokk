package swarm

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// mTLS por caminho: o ambiente aceita certificado de cliente de forma
// opcional (client_auth verify_if_given, com uma CA de cliente própria do
// ambiente) e os caminhos listados exigem um certificado válido, com filtro
// opcional de CN ou de subject. O que a app recebe em X-Client-Verify e
// X-Client-S-DN vem só do proxy (ver proxyHeaders).
//
// A config fica no doc "mtls" do dokk.db (chave "<app>/<env>"); o arquivo da
// CA para o Caddy é derivado dela a cada sincronização, em
// <data>/caddy/certs/<serviço>.ca.pem (0600; a pasta é montada só-leitura no
// Caddy). Nada disso é segredo (é a CA pública), mas a CA nunca viaja em URL.

const (
	MaxMTLSCA    = 256 << 10 // bytes de PEM aceitos
	MaxMTLSCerts = 20
	MaxMTLSPaths = 32
)

// MTLS é a config gravada de um ambiente.
type MTLS struct {
	CA      string   `json:"ca"` // PEM normalizado: só CERTIFICATE
	Paths   []string `json:"paths,omitempty"`
	CN      string   `json:"cn,omitempty"`
	Subject string   `json:"subject,omitempty"`
}

// MTLSCert resume um certificado da CA (o que `show` mostra no lugar do PEM).
type MTLSCert struct {
	Subject   string `json:"subject"`
	Issuer    string `json:"issuer"`
	ExpiresAt string `json:"expires-at"`
	Root      bool   `json:"root"` // autoassinado
}

// MTLSInfo é a config como a API, a CLI e o MCP mostram.
type MTLSInfo struct {
	Enabled bool       `json:"enabled"`
	Paths   []string   `json:"paths"`
	CN      string     `json:"cn,omitempty"`
	Subject string     `json:"subject,omitempty"`
	CAs     []MTLSCert `json:"cas"`
	// Verify: os valores que a app pode receber em X-Client-Verify. FAILED
	// nunca chega: com verify_if_given o Caddy derruba o handshake de um
	// certificado inválido, sem resposta HTTP.
	Verify []string `json:"verify"`
}

// MTLSError: a config foi recusada. Reason: "empty", "parse", "key",
// "not-ca", "expired", "not-yet-valid", "too-big", "too-many", "path",
// "paths-count", "cn", "subject", "filter", "filter-both".
type MTLSError struct{ Reason, Detail string }

func (e *MTLSError) Error() string { return "mtls " + e.Reason + ": " + e.Detail }

// ParseClientCA valida o PEM da CA de cliente e o devolve normalizado (só os
// certificados, sem cabeçalhos nem lixo entre eles). Todo certificado precisa
// ser de CA e estar no prazo; uma chave privada no meio é recusada (e nunca
// citada na resposta); a cadeia pode ter raiz e intermediárias. now zero
// pula a conferência de prazo.
func ParseClientCA(in []byte, now time.Time) (string, []MTLSCert, error) {
	if len(in) > MaxMTLSCA {
		return "", nil, &MTLSError{Reason: "too-big"}
	}
	var out strings.Builder
	var certs []MTLSCert
	seen := map[string]bool{}
	rest := in
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if strings.Contains(block.Type, "PRIVATE KEY") {
			return "", nil, &MTLSError{Reason: "key"}
		}
		if block.Type != "CERTIFICATE" {
			return "", nil, &MTLSError{Reason: "parse"}
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return "", nil, &MTLSError{Reason: "parse"}
		}
		if !c.BasicConstraintsValid || !c.IsCA || (c.KeyUsage != 0 && c.KeyUsage&x509.KeyUsageCertSign == 0) {
			return "", nil, &MTLSError{Reason: "not-ca", Detail: c.Subject.String()}
		}
		if !now.IsZero() && now.Before(c.NotBefore) {
			return "", nil, &MTLSError{Reason: "not-yet-valid", Detail: c.Subject.String() + " " + c.NotBefore.UTC().Format(time.RFC3339)}
		}
		if !now.IsZero() && now.After(c.NotAfter) {
			return "", nil, &MTLSError{Reason: "expired", Detail: c.Subject.String() + " " + c.NotAfter.UTC().Format(time.RFC3339)}
		}
		if seen[string(c.Raw)] {
			continue
		}
		seen[string(c.Raw)] = true
		if len(certs) == MaxMTLSCerts {
			return "", nil, &MTLSError{Reason: "too-many"}
		}
		certs = append(certs, MTLSCert{Subject: c.Subject.String(), Issuer: c.Issuer.String(), ExpiresAt: c.NotAfter.UTC().Format(time.RFC3339), Root: c.CheckSignatureFrom(c) == nil && string(c.RawSubject) == string(c.RawIssuer)})
		out.Write(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: block.Bytes}))
	}
	// Texto solto entre ou depois dos blocos é ignorado (o arquivo vira só os
	// certificados); um bloco BEGIN que não decodificou é PEM quebrado.
	if len(certs) == 0 {
		if strings.TrimSpace(string(in)) == "" {
			return "", nil, &MTLSError{Reason: "empty"}
		}
		return "", nil, &MTLSError{Reason: "parse"}
	}
	if strings.Contains(string(rest), "-----BEGIN") {
		return "", nil, &MTLSError{Reason: "parse"}
	}
	return out.String(), certs, nil
}

// Os valores vão para o Caddyfile: só o que é seguro lá dentro.
var (
	mtlsPathRe = regexp.MustCompile(`^/[A-Za-z0-9._~:@+,=/-]{0,199}$`)
	mtlsCNRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._@-]{0,63}$`)
)

// ValidMTLSPath: prefixo de caminho. Sem "%" nem "*" (o matcher do Caddy os
// interpreta), sem "." e ".." como segmento nem "//".
func ValidMTLSPath(p string) bool {
	if !mtlsPathRe.MatchString(p) || strings.Contains(p, "//") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func validMTLSSubject(s string) bool {
	if len(s) == 0 || len(s) > 512 || !utf8.ValidString(s) || !strings.Contains(s, "=") {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '`' || r == '{' || r == '}' {
			return false
		}
	}
	return true
}

// buildMTLS valida a entrada e monta a config a gravar.
func buildMTLS(ca []byte, paths []string, cn, subject string, now time.Time) (MTLS, []MTLSCert, error) {
	pemOut, certs, err := ParseClientCA(ca, now)
	if err != nil {
		return MTLS{}, nil, err
	}
	if len(paths) > MaxMTLSPaths {
		return MTLS{}, nil, &MTLSError{Reason: "paths-count"}
	}
	seen := map[string]bool{}
	var ps []string
	for _, p := range paths {
		if !ValidMTLSPath(p) {
			return MTLS{}, nil, &MTLSError{Reason: "path", Detail: p}
		}
		if !seen[p] {
			seen[p] = true
			ps = append(ps, p)
		}
	}
	sort.Strings(ps)
	cn, subject = strings.TrimSpace(cn), strings.TrimSpace(subject)
	switch {
	case cn != "" && subject != "":
		return MTLS{}, nil, &MTLSError{Reason: "filter-both"}
	case cn != "" && !mtlsCNRe.MatchString(cn):
		return MTLS{}, nil, &MTLSError{Reason: "cn", Detail: cn}
	case subject != "" && !validMTLSSubject(subject):
		return MTLS{}, nil, &MTLSError{Reason: "subject"}
	case (cn != "" || subject != "") && len(ps) == 0:
		return MTLS{}, nil, &MTLSError{Reason: "filter"}
	}
	return MTLS{CA: pemOut, Paths: ps, CN: cn, Subject: subject}, certs, nil
}

func mtlsKey(r Ref) string { return r.App + "/" + r.Env }

func (c *Client) mtlsCAPath(r Ref) string {
	return filepath.Join(c.caddyDir(), "certs", r.Service()+".ca.pem")
}

// mtlsAll lê o doc. Ilegível é erro (e o Caddyfile não é gerado): ler como
// "sem mTLS" abriria um caminho protegido.
func (c *Client) mtlsAll() (map[string]MTLS, error) {
	all := map[string]MTLS{}
	db, err := c.data()
	if err != nil {
		return nil, err
	}
	if _, err := db.Get("mtls", &all); err != nil {
		return nil, err
	}
	if all == nil {
		all = map[string]MTLS{}
	}
	return all, nil
}

// editMTLS lê, muda e grava o doc numa transação do dokk.db (o `dokk mtls`
// roda ao lado do painel).
func (c *Client) editMTLS(fn func(map[string]MTLS)) error {
	db, err := c.data()
	if err != nil {
		return err
	}
	all := map[string]MTLS{}
	return db.Edit("mtls", &all, func() error {
		if all == nil {
			all = map[string]MTLS{}
		}
		fn(all)
		return nil
	})
}

func mtlsInfo(m *MTLS) MTLSInfo {
	info := MTLSInfo{Paths: []string{}, CAs: []MTLSCert{}, Verify: []string{}}
	if m == nil {
		return info
	}
	info.Enabled, info.Verify = true, []string{"SUCCESS", "NONE"}
	info.Paths, info.CN, info.Subject = append(info.Paths, m.Paths...), m.CN, m.Subject
	// now zero: só descreve (um CA que venceu depois de gravado continua listado).
	if _, certs, err := ParseClientCA([]byte(m.CA), time.Time{}); err == nil {
		info.CAs = certs
	}
	return info
}

// ShowMTLS devolve a config do ambiente (sem o PEM).
func (c *Client) ShowMTLS(ctx context.Context, r Ref) (MTLSInfo, error) {
	if _, err := c.get(ctx, r); err != nil {
		return MTLSInfo{}, err
	}
	all, err := c.mtlsAll()
	if err != nil {
		return MTLSInfo{}, err
	}
	if m, ok := all[mtlsKey(r)]; ok {
		return mtlsInfo(&m), nil
	}
	return mtlsInfo(nil), nil
}

// SetMTLS valida e liga o mTLS do ambiente; se o Caddy recusar a config, a
// anterior volta (doc e arquivo).
func (c *Client) SetMTLS(ctx context.Context, r Ref, ca []byte, paths []string, cn, subject string) (MTLSInfo, error) {
	if _, err := c.get(ctx, r); err != nil {
		return MTLSInfo{}, err
	}
	m, _, err := buildMTLS(ca, paths, cn, subject, time.Now())
	if err != nil {
		return MTLSInfo{}, err
	}
	return c.swapMTLS(ctx, r, &m)
}

// RemoveMTLS desliga o mTLS do ambiente (sem config, é um no-op).
func (c *Client) RemoveMTLS(ctx context.Context, r Ref) (MTLSInfo, error) {
	if _, err := c.get(ctx, r); err != nil {
		return MTLSInfo{}, err
	}
	return c.swapMTLS(ctx, r, nil)
}

func (c *Client) swapMTLS(ctx context.Context, r Ref, m *MTLS) (MTLSInfo, error) {
	unlock, err := c.lockProxy()
	if err != nil {
		return MTLSInfo{}, err
	}
	defer unlock()
	key := mtlsKey(r)
	var old MTLS
	var had bool
	set := func(v *MTLS) error {
		return c.editMTLS(func(all map[string]MTLS) {
			old, had = all[key]
			if v == nil {
				delete(all, key)
			} else {
				all[key] = *v
			}
		})
	}
	if err := set(m); err != nil {
		return MTLSInfo{}, err
	}
	prev, prevHad := old, had
	if err := c.syncProxyLocked(ctx, true); err != nil {
		// O doc e o arquivo voltam; o Caddy no ar nunca saiu da config anterior.
		if prevHad {
			set(&prev)
			writeFile(c.mtlsCAPath(r), []byte(prev.CA))
		} else {
			set(nil)
			os.Remove(c.mtlsCAPath(r))
		}
		return MTLSInfo{}, err
	}
	return mtlsInfo(m), nil
}

// dropMTLS apaga a config e o arquivo da CA do ambiente (removido ou recriado).
func (c *Client) dropMTLS(r Ref) {
	c.editMTLS(func(all map[string]MTLS) { delete(all, mtlsKey(r)) })
	os.Remove(c.mtlsCAPath(r))
}

// copyMTLS duplica a config para o ambiente novo de um rename: a antiga só
// sai (dropMTLS) quando o serviço antigo já saiu, para o domínio nunca ficar
// sem as regras.
func (c *Client) copyMTLS(from, to Ref) {
	c.editMTLS(func(all map[string]MTLS) {
		if m, ok := all[mtlsKey(from)]; ok {
			all[mtlsKey(to)] = m
		}
	})
}

// writeMTLSFiles grava o arquivo da CA de cada site com mTLS (só se mudou) e
// apaga os de quem deixou de ter. Vem antes do `caddy validate`, que lê o
// arquivo.
func (c *Client) writeMTLSFiles(sites []site) error {
	want := map[string]bool{}
	for _, s := range sites {
		if s.MTLS == nil {
			continue
		}
		path := filepath.Join(c.caddyDir(), "certs", s.Service+".ca.pem")
		want[filepath.Base(path)] = true
		if b, err := os.ReadFile(path); err == nil && string(b) == s.MTLS.CA {
			continue
		}
		if err := writeFile(path, []byte(s.MTLS.CA)); err != nil {
			return err
		}
	}
	entries, _ := os.ReadDir(filepath.Join(c.caddyDir(), "certs"))
	for _, e := range entries {
		if n := e.Name(); strings.HasSuffix(n, ".ca.pem") && !want[n] {
			os.Remove(filepath.Join(c.caddyDir(), "certs", n))
		}
	}
	return nil
}

// ---- Caddyfile ----

// proxyHeaders: os cabeçalhos que só o proxy define. O Caddy os apaga da
// requisição em TODO site (com ou sem mTLS), antes do reverse_proxy, nas
// duas grafias: servidores que viram "_" em "-" (CGI, WSGI) leriam
// "X_Client_Verify" como "X-Client-Verify".
var proxyHeaders = []string{"X-Client-Verify", "X-Client-S-DN", "X_Client_Verify", "X_Client_S_DN"}

// caddyPathPattern: prefixo de string, como o `location` do nginx
// ("/api/pagamentos/" cobre o que está abaixo; "/api/pagamentos", também
// "/api/pagamentosX"). O matcher do Caddy compara sem diferenciar maiúsculas
// e já normaliza "//", "/./", "/../" e %-escapes antes de comparar.
func caddyPathPattern(p string) string { return p + "*" }

// rawPathRe (RE2, dentro de uma string CEL): ";" , "\\", "%5c" ou um segmento
// "." / ".." (também %2e) no caminho cru, antes do "?".
const rawPathRe = `(?i)^[^?]*(;|%3b|\\\\|%5c)|^([^?]*/)?(\\.|%2e)(\\.|%2e)?(/|\\?|$)`

// writeMTLSRules escreve, dentro do route, o que o proxy define e exige.
func writeMTLSRules(b *strings.Builder, m *MTLS, acc *AccessLogConfig) {
	// O certificado só existe se o Caddy o validou na CA do ambiente (um
	// inválido derruba o handshake): certificado presente = SUCCESS.
	b.WriteString("\t\tmap {http.request.tls.client.certificate_der_base64} {dokk_verify} {\n\t\t\t~^$ NONE\n\t\t\tdefault SUCCESS\n\t\t}\n")
	b.WriteString("\t\trequest_header X-Client-Verify {dokk_verify}\n")
	if acc != nil {
		// Antes de qualquer resposta: o 403 e o 413 também entram no log.
		b.WriteString(accessLogRules(acc, true))
	}
	b.WriteString("\t\t@dokk_cert vars {dokk_verify} SUCCESS\n")
	b.WriteString("\t\trequest_header @dokk_cert X-Client-S-DN {http.request.tls.client.subject}\n")
	if len(m.Paths) == 0 {
		return
	}
	need := "{dokk_verify} SUCCESS"
	switch {
	case m.CN != "":
		b.WriteString("\t\tmap {http.request.tls.client.subject} {dokk_filter} {\n")
		fmt.Fprintf(b, "\t\t\t`~(?:^|[^\\\\],)CN=%s(?:,|$)` yes\n\t\t\tdefault no\n\t\t}\n", regexp.QuoteMeta(m.CN))
		need = "{dokk_filter} yes"
	case m.Subject != "":
		b.WriteString("\t\tmap {http.request.tls.client.subject} {dokk_filter} {\n")
		fmt.Fprintf(b, "\t\t\t`~^%s$` yes\n\t\t\tdefault no\n\t\t}\n", regexp.QuoteMeta(m.Subject))
		need = "{dokk_filter} yes"
	}
	var pats []string
	for _, p := range m.Paths {
		pats = append(pats, caddyPathPattern(p))
	}
	fmt.Fprintf(b, "\t\t@dokk_deny {\n\t\t\tpath %s\n\t\t\tnot vars %s\n\t\t}\n", strings.Join(pats, " "), need)
	b.WriteString("\t\trespond @dokk_deny \"client certificate required\" 403\n")
	// O Caddy normaliza o caminho para casar, mas repassa o cru: um backend
	// que lê ";x" ou "/../" de outro jeito chegaria a um caminho protegido.
	// Sem certificado bom, esse tipo de caminho cru nem passa.
	fmt.Fprintf(b, "\t\t@dokk_raw {\n\t\t\tnot vars %s\n\t\t\texpression `{http.request.uri}.matches('%s')`\n\t\t}\n", need, rawPathRe)
	b.WriteString("\t\trespond @dokk_raw \"client certificate required\" 403\n")
}
