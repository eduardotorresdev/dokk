package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"dokk/client"
)

func scopeText(s *client.TokenScope) string {
	if s == nil {
		return "sem escopo (token antigo)"
	}
	apps := "todas as apps"
	if len(s.Apps) > 0 {
		apps = strings.Join(s.Apps, ", ")
	}
	return strings.Join(s.Levels, "+") + " · " + apps
}

// token: tokens manuais (CI). Listar e revogar vêm pela API; criar é só do
// navegador (Configurações → Tokens de API), então `create` só mostra onde.
func (c *cli) token(ctx context.Context, args []string) int {
	if len(args) > 0 && args[0] == "create" { // com as flags de antes, sem reclamar delas
		return c.tokenCreateHint()
	}
	fs := c.flags("token")
	asJSON := fs.Bool("json", false, "")
	pos, _, err := parse(fs, args, 2)
	if err != nil || len(pos) == 0 || !knownSub("token", pos[0]) {
		return c.usage("token", err)
	}
	if pos[0] == "list" && len(pos) != 1 || pos[0] != "list" && len(pos) != 2 {
		return c.usage("token", nil)
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	switch pos[0] {
	case "list":
		l, err := cl.Tokens(ctx)
		if err != nil {
			return c.fail("Não consegui listar os tokens", err)
		}
		if *asJSON {
			return c.printJSON(l)
		}
		rows := make([][]cell, 0, len(l))
		for _, t := range l {
			exp := t.ExpiresAt.Local().Format("02/01/2006 15:04")
			rows = append(rows, []cell{{text: t.ID, style: c.out.bold}, plain(t.Name), plain(scopeText(t.Scope)), {text: exp, style: c.out.muted}})
		}
		c.out.table(c.stdout, []string{"id", "nome", "escopo", "expira"}, rows)
	case "revoke":
		if err := cl.RevokeToken(ctx, pos[1]); err != nil {
			return c.fail("Não consegui revogar o token", err)
		}
		c.ui().Success("token %s revogado", c.err.bold(pos[1]))
	}
	return 0
}

// rateLimit: requisições por minuto por token (só admin, pela API).
func (c *cli) rateLimit(ctx context.Context, args []string) int {
	fs := c.flags("rate-limit")
	asJSON := fs.Bool("json", false, "")
	pos, _, err := parse(fs, args, 2)
	if err != nil || len(pos) == 0 || !knownSub("rate-limit", pos[0]) || (pos[0] == "show") != (len(pos) == 1) {
		return c.usage("rate-limit", err)
	}
	var n int
	if pos[0] == "set" {
		if n, err = strconv.Atoi(pos[1]); err != nil {
			return c.usage("rate-limit", errors.New("o limite é um número de requisições por minuto"))
		}
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	if pos[0] == "set" {
		n, err = cl.SetRateLimit(ctx, n)
	} else {
		n, err = cl.RateLimit(ctx)
	}
	if err != nil {
		return c.fail("Não consegui "+map[string]string{"show": "ler", "set": "gravar"}[pos[0]]+" o limite de requisições", err)
	}
	if *asJSON {
		return c.printJSON(map[string]int{"perMinute": n})
	}
	if pos[0] == "set" {
		c.ui().Success("limite: %s requisições por minuto por token", c.err.accent(strconv.Itoa(n)))
	} else {
		fmt.Fprintln(c.stdout, n)
	}
	return 0
}

// github link: vincula a app a um repo que a GitHub App enxerga (sem navegador).
func (c *cli) github(ctx context.Context, args []string) int {
	fs := c.flags("github")
	asJSON := fs.Bool("json", false, "")
	force := fs.Bool("force", false, "")
	pos, _, err := parse(fs, args, 3)
	if err != nil || len(pos) != 3 || !knownSub("github", pos[0]) {
		return c.usage("github", err)
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	l, err := cl.LinkGitHub(ctx, pos[1], pos[2], *force)
	if err != nil {
		return c.fail("Não consegui vincular "+pos[1]+" a "+pos[2], err)
	}
	if *asJSON {
		return c.printJSON(l)
	}
	c.ui().Success("%s vinculada a %s", c.err.bold(pos[1]), c.err.bold(l.Repo))
	return 0
}

// tokenCreateHint: um token manual não nasce de uma sessão do OAuth nem de
// DOKK_TOKEN (um access de 1 h vazado viraria uma credencial de 90 dias).
func (c *cli) tokenCreateHint() int {
	where := "o painel, em Configurações → Tokens de API"
	if cl, ok := c.connect(); ok && cl.URL != "" {
		where = strings.TrimRight(cl.URL, "/") + "/settings (Tokens de API)"
	}
	fmt.Fprintf(c.stderr, "Tokens de API são criados no navegador: abra %s, escolha escopo e validade e copie o valor (ele aparece uma vez).\n", where)
	return 1
}
