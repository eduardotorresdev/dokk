package swarm

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Certificados próprios: pela CLI no servidor, pela API ou pelo MCP, sempre
// por SetCert/RemoveCert/ShowCert. Os arquivos ficam em <data>/caddy/certs
// (montada só-leitura no Caddy) com 0600; nada vai para labels e a chave
// nunca sai daqui.

func (c *Client) certPaths(r Ref) (crt, key string) {
	base := filepath.Join(c.caddyDir(), "certs", r.Service())
	return base + ".crt", base + ".key"
}

// ValidateCertPair confere que a chave é do certificado, que ele cobre
// todos os domínios, que já vale e que não venceu.
func ValidateCertPair(certPEM, keyPEM []byte, domains []string, now time.Time) error {
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		// Sem Detail: o erro do pacote tls repete o tipo dos blocos PEM, que
		// é texto de quem mandou.
		if strings.Contains(err.Error(), "does not match") {
			return &CertError{Reason: "mismatch"}
		}
		return &CertError{Reason: "parse"}
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return &CertError{Reason: "parse", Detail: err.Error()}
	}
	if now.Before(leaf.NotBefore) {
		return &CertError{Reason: "not-yet-valid", Detail: leaf.NotBefore.UTC().Format(time.RFC3339)}
	}
	if now.After(leaf.NotAfter) {
		return &CertError{Reason: "expired", Detail: leaf.NotAfter.UTC().Format(time.RFC3339)}
	}
	if len(domains) == 0 {
		return &CertError{Reason: "not-covering", Detail: "no domains"}
	}
	for _, d := range domains {
		if leaf.VerifyHostname(d) != nil {
			return &CertError{Reason: "not-covering", Detail: d}
		}
	}
	return nil
}

// certCovers recusa uma lista de domínios que o cert próprio do ambiente não
// cobre (o Caddy serviria o cert errado): troque ou remova o cert antes.
// Sem cert próprio, ou sem domínios, não há o que conferir.
func (c *Client) certCovers(r Ref, domains []string) error {
	crt, _ := c.certPaths(r)
	b, err := os.ReadFile(crt)
	if err != nil {
		return nil
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return &CertError{Reason: "parse", Detail: crt}
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return &CertError{Reason: "parse", Detail: err.Error()}
	}
	for _, d := range domains {
		if leaf.VerifyHostname(d) != nil {
			return &CertError{Reason: "domains-not-covered", Detail: d}
		}
	}
	return nil
}

// SetCert valida e instala o par; se o Caddy recusar, os arquivos
// anteriores voltam.
func (c *Client) SetCert(ctx context.Context, r Ref, certPEM, keyPEM []byte) error {
	s, err := c.get(ctx, r)
	if err != nil {
		return err
	}
	if err := ValidateCertPair(certPEM, keyPEM, s.domains(), time.Now()); err != nil {
		return err
	}
	return c.swapCert(ctx, r, certPEM, keyPEM)
}

// RemoveCert volta o ambiente para o certificado automático.
func (c *Client) RemoveCert(ctx context.Context, r Ref) error {
	if _, err := c.get(ctx, r); err != nil {
		return err
	}
	return c.swapCert(ctx, r, nil, nil)
}

func (c *Client) swapCert(ctx context.Context, r Ref, certPEM, keyPEM []byte) error {
	unlock, err := c.lockProxy()
	if err != nil {
		return err
	}
	defer unlock()
	crt, key := c.certPaths(r)
	oldCrt, errC := os.ReadFile(crt)
	oldKey, errK := os.ReadFile(key)
	put := func(cb, kb []byte) error {
		if cb == nil {
			os.Remove(crt)
			os.Remove(key)
			return nil
		}
		if err := writeFile(key, kb); err != nil {
			return err
		}
		return writeFile(crt, cb)
	}
	// restore: a chave nova nunca fica ao lado do cert antigo (ou sozinha).
	restore := func() {
		if errC == nil && errK == nil {
			put(oldCrt, oldKey)
		} else {
			put(nil, nil)
		}
	}
	if err := put(certPEM, keyPEM); err != nil {
		restore()
		return err
	}
	if err := c.syncProxyLocked(ctx, true); err != nil {
		restore()
		return err
	}
	return nil
}

// ShowCert devolve o SSL do ambiente (sem a chave).
func (c *Client) ShowCert(ctx context.Context, r Ref) (SSL, error) {
	s, err := c.get(ctx, r)
	if err != nil {
		return SSL{}, err
	}
	return c.sslInfo(r, s.domains()), nil
}

func (c *Client) removeCertFiles(r Ref) {
	crt, key := c.certPaths(r)
	os.Remove(crt)
	os.Remove(key)
}

// copyCertFiles duplica o cert próprio para o ambiente novo de um rename. A
// cópia vem ANTES de o serviço novo existir: qualquer sincronização do proxy
// depois disso já o serve com o cert (e as regras de mTLS), em vez de cair no
// ACME; os do antigo saem só depois de ele sair.
func (c *Client) copyCertFiles(from, to Ref) {
	fc, fk := c.certPaths(from)
	tc, tk := c.certPaths(to)
	cb, errC := os.ReadFile(fc)
	kb, errK := os.ReadFile(fk)
	if errC != nil || errK != nil {
		return
	}
	if writeFile(tk, kb) == nil {
		writeFile(tc, cb)
	}
}
