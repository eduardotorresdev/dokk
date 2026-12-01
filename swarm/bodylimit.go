package swarm

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"regexp"
	"strconv"
	"strings"

	"dokk/store"
)

// Limite de corpo por ambiente: `request_body { max_size N }` no site do
// Caddy. Sem configuração o Caddy não impõe limite nenhum (medido: um POST de
// 300 MB passa). Acima do limite o proxy responde 413 e, quando o tamanho vem
// no Content-Length, a app nem chega a ver o pedido; num envio em pedaços
// (chunked) o Caddy só descobre ao ler, então a app recebe os primeiros N
// bytes antes de o pedido ser cortado (o cliente recebe 413).
//
// A config fica no doc "body-limit" do dokk.db, chave "<app>/<env>" → bytes.

const (
	MinBodyLimit int64 = 1 << 10 // 1KB
	MaxBodyLimit int64 = 1 << 40 // 1TB
)

// BodyLimitError: tamanho recusado.
type BodyLimitError struct{ Value string }

func (e *BodyLimitError) Error() string { return "invalid body limit: " + e.Value }

var bodySizeRe = regexp.MustCompile(`^(\d{1,13})\s*([KMGT]?)I?B?$`)

// ParseBodySize lê "50MB", "512KB", "2GB" ou bytes. As unidades são binárias
// (50MB = 52428800 bytes, como o `50m` do nginx).
func ParseBodySize(s string) (int64, error) {
	bad := &BodyLimitError{Value: s}
	m := bodySizeRe.FindStringSubmatch(strings.ToUpper(strings.TrimSpace(s)))
	if m == nil {
		return 0, bad
	}
	n, _ := strconv.ParseInt(m[1], 10, 64)
	shift := 10 * uint(strings.Index(" KMGT", cmp.Or(m[2], " ")))
	if n > MaxBodyLimit>>shift {
		return 0, bad
	}
	if n <<= shift; n < MinBodyLimit || n > MaxBodyLimit {
		return 0, bad
	}
	return n, nil
}

// BodyLimitInfo é o limite como a API, a CLI e o MCP mostram.
type BodyLimitInfo struct {
	Enabled bool   `json:"enabled"`
	Size    string `json:"size,omitempty"`
	Bytes   int64  `json:"bytes,omitempty"`
	// Default: o que vale sem configuração.
	Default string `json:"default"`
}

const defaultBodyLimit = "none (Caddy default: no limit)"

func bodyLimitInfo(b int64) BodyLimitInfo {
	if b <= 0 {
		return BodyLimitInfo{Default: defaultBodyLimit}
	}
	return BodyLimitInfo{Enabled: true, Size: FormatLogSize(b), Bytes: b, Default: defaultBodyLimit}
}

// docMap lê um doc "<app>/<env>" → valor. Ilegível é erro: ler como "sem
// configuração" tiraria um limite sem ninguém pedir.
func docMap[T any](c *Client, doc string) (map[string]T, error) {
	all := map[string]T{}
	db, err := c.data()
	if err != nil {
		return nil, err
	}
	if _, err := db.Get(doc, &all); err != nil {
		return nil, err
	}
	if all == nil {
		all = map[string]T{}
	}
	return all, nil
}

// editDocMap lê, muda e grava o doc numa transação do dokk.db.
func editDocMap[T any](c *Client, doc string, fn func(map[string]T)) error {
	db, err := c.data()
	if err != nil {
		return err
	}
	all := map[string]T{}
	return db.Edit(doc, &all, func() error {
		if all == nil {
			all = map[string]T{}
		}
		fn(all)
		return nil
	})
}

// ShowBodyLimit devolve o limite do ambiente.
func (c *Client) ShowBodyLimit(ctx context.Context, r Ref) (BodyLimitInfo, error) {
	if _, err := c.get(ctx, r); err != nil {
		return BodyLimitInfo{}, err
	}
	all, err := docMap[int64](c, "body-limit")
	if err != nil {
		return BodyLimitInfo{}, err
	}
	return bodyLimitInfo(all[mtlsKey(r)]), nil
}

// SetBodyLimit grava o limite (size como "50MB") e recarrega o Caddy; se ele
// recusar, o anterior volta.
func (c *Client) SetBodyLimit(ctx context.Context, r Ref, size string) (BodyLimitInfo, error) {
	if _, err := c.get(ctx, r); err != nil {
		return BodyLimitInfo{}, err
	}
	n, err := ParseBodySize(size)
	if err != nil {
		return BodyLimitInfo{}, err
	}
	return c.swapBodyLimit(ctx, r, n)
}

// RemoveBodyLimit volta ao padrão do Caddy (sem limite).
func (c *Client) RemoveBodyLimit(ctx context.Context, r Ref) (BodyLimitInfo, error) {
	if _, err := c.get(ctx, r); err != nil {
		return BodyLimitInfo{}, err
	}
	return c.swapBodyLimit(ctx, r, 0)
}

func (c *Client) swapBodyLimit(ctx context.Context, r Ref, n int64) (BodyLimitInfo, error) {
	unlock, err := c.lockProxy()
	if err != nil {
		return BodyLimitInfo{}, err
	}
	defer unlock()
	key := mtlsKey(r)
	var old int64
	set := func(v int64) error {
		return editDocMap(c, "body-limit", func(all map[string]int64) {
			old = all[key]
			if v <= 0 {
				delete(all, key)
			} else {
				all[key] = v
			}
		})
	}
	if err := set(n); err != nil {
		return BodyLimitInfo{}, err
	}
	prev := old
	if err := c.syncProxyLocked(ctx, false); err != nil {
		set(prev)
		return BodyLimitInfo{}, err
	}
	return bodyLimitInfo(n), nil
}

// proxyDocs são os docs de config de proxy por ambiente, editados juntos: uma
// transação do dokk.db (fsync e checkpoint) por rename ou remoção, e só o que
// mudou é gravado.
type proxyDocs struct {
	MTLS   map[string]MTLS
	Limits map[string]int64
	Access map[string]AccessLogConfig
}

func (c *Client) editProxyDocs(fn func(*proxyDocs)) error {
	db, err := c.data()
	if err != nil {
		return err
	}
	return db.Tx(func(tx *sql.Tx) error {
		var d proxyDocs
		var before [3][]byte
		read := func(i int, name string, v any) error {
			b, _, err := store.TxDoc(tx, name)
			if err != nil {
				return err
			}
			if b != nil {
				if err := json.Unmarshal(b, v); err != nil {
					return err
				}
			}
			before[i], _ = json.Marshal(v)
			return nil
		}
		if err := read(0, "mtls", &d.MTLS); err != nil {
			return err
		}
		if err := read(1, "body-limit", &d.Limits); err != nil {
			return err
		}
		if err := read(2, "access-log", &d.Access); err != nil {
			return err
		}
		if d.MTLS == nil {
			d.MTLS = map[string]MTLS{}
		}
		if d.Limits == nil {
			d.Limits = map[string]int64{}
		}
		if d.Access == nil {
			d.Access = map[string]AccessLogConfig{}
		}
		fn(&d)
		for i, w := range []struct {
			name string
			v    any
		}{{"mtls", d.MTLS}, {"body-limit", d.Limits}, {"access-log", d.Access}} {
			out, err := json.Marshal(w.v)
			if err != nil {
				return err
			}
			if bytes.Equal(out, before[i]) {
				continue
			}
			if err := store.PutDoc(tx, w.name, out); err != nil {
				return err
			}
		}
		return nil
	})
}

// copyProxyConf e dropProxyConf: a config de proxy do ambiente (mTLS, limite
// de corpo, log de acesso) acompanha o rename e some com o ambiente.
func (c *Client) copyProxyConf(from, to Ref) {
	c.editProxyDocs(func(d *proxyDocs) {
		k, t := mtlsKey(from), mtlsKey(to)
		if v, ok := d.MTLS[k]; ok {
			d.MTLS[t] = v
		}
		if v, ok := d.Limits[k]; ok {
			d.Limits[t] = v
		}
		if v, ok := d.Access[k]; ok {
			// Geração nova: renomear de volta para um nome que a app já teve
			// reabriria um caminho que o Caddy ainda segura (ver AccessLogConfig.Gen).
			v.Gen = newAccessGen()
			d.Access[t] = v
		}
	})
	c.accessCache.Store(nil)
}

func (c *Client) dropProxyConf(r Ref) {
	k := mtlsKey(r)
	c.editProxyDocs(func(d *proxyDocs) {
		delete(d.MTLS, k)
		delete(d.Limits, k)
		delete(d.Access, k)
	})
	os.Remove(c.mtlsCAPath(r))
	removeAccessTree(c.accessBase(r))
	c.accessCache.Store(nil)
}
