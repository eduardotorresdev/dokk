package main

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
)

// basePath é o sub-caminho em que o painel é servido ("" = raiz; "/panel"
// quando o nginx encaminha https://host/panel/... sem tirar o prefixo).
// Definido uma vez em main() a partir de -base-path / DOKK_BASE_PATH; os
// handlers continuam registrando rotas sem prefixo (withBasePath tira o
// prefixo antes do mux) e só quem monta URL para fora (redirects, OAuth,
// callbacks, index.html) usa panelPath/panelURL.
var basePath string

// normalizeBasePath aceita "panel", "/panel", "/panel/" e devolve "/panel";
// "" e "/" viram "" (raiz).
func normalizeBasePath(s string) (string, error) {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "/")
	if s == "" {
		return "", nil
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("base path inválido: %q", s)
		}
	}
	if strings.ContainsAny(s, "?#%\\ \t\"'<>") {
		return "", fmt.Errorf("base path inválido: %q", s)
	}
	return "/" + s, nil
}

// panelPath prefixa um caminho do painel ("/settings" -> "/panel/settings").
func panelPath(p string) string { return basePath + p }

// panelURL é a URL pública do painel como o cliente vê (origem + prefixo).
func panelURL(r *http.Request) string { return publicOrigin(r) + basePath }

// withBasePath monta o handler sob o prefixo: "/panel/x" chega como "/x",
// "/panel" redireciona para "/panel/" e qualquer coisa fora dá 404.
func withBasePath(base string, next http.Handler) http.Handler {
	if base == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == base {
			target := base + "/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusMovedPermanently)
			return
		}
		rest, ok := strings.CutPrefix(r.URL.Path, base+"/")
		if !ok {
			http.NotFound(w, r)
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/" + rest
		if r.URL.RawPath != "" {
			if raw, ok := strings.CutPrefix(r.URL.RawPath, base+"/"); ok {
				r2.URL.RawPath = "/" + raw
			} else {
				r2.URL.RawPath = ""
			}
		}
		next.ServeHTTP(w, r2)
	})
}

// withBaseHTML prefixa as referências absolutas do index.html (href="/...",
// src="/...", o importmap) e injeta <meta name="dokk-base">, que a UI lê em
// ui/src/base.js. Sem prefixo devolve o HTML intacto.
func withBaseHTML(index []byte, base string) []byte {
	if base == "" {
		return index
	}
	out := bytes.ReplaceAll(index, []byte(`href="/`), []byte(`href="`+base+`/`))
	out = bytes.ReplaceAll(out, []byte(`src="/`), []byte(`src="`+base+`/`))
	out = bytes.ReplaceAll(out, []byte(`": "/`), []byte(`": "`+base+`/`)) // importmap
	meta := []byte(`<meta charset="utf-8">`)
	return bytes.Replace(out, meta, append(append([]byte{}, meta...), []byte("\n    <meta name=\"dokk-base\" content=\""+base+"\">")...), 1)
}

// withBaseManifest prefixa os caminhos do manifest.webmanifest (start_url,
// scope, ícones): todo valor JSON que começa com "/" é caminho do painel.
func withBaseManifest(m []byte, base string) []byte {
	if base == "" {
		return m
	}
	return bytes.ReplaceAll(m, []byte(`": "/`), []byte(`": "`+base+`/`))
}
