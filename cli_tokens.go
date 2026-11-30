package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"dokk/client"
)

// splitList lê "a,b c" como lista (vazio = nil).
func splitList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' })
}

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

// token: tokens manuais (CI). Criar exige um `dokk login` (sessão do OAuth):
// com DOKK_TOKEN o painel recusa (um token não cria outro).
func (c *cli) token(ctx context.Context, args []string) int {
	fs := c.flags("token")
	asJSON := fs.Bool("json", false, "")
	scope := fs.String("scope", "", "")
	apps := fs.String("apps", "", "")
	days := fs.Int("days", 0, "")
	pos, _, err := parse(fs, args, 2)
	if err != nil || len(pos) == 0 || !knownSub("token", pos[0]) {
		return c.usage("token", err)
	}
	switch {
	case pos[0] == "list" && len(pos) != 1,
		pos[0] != "list" && len(pos) != 2:
		return c.usage("token", nil)
	case pos[0] == "create" && (*scope == "" || *days == 0):
		return c.usage("token", errors.New("--scope e --days são obrigatórios"))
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
	case "create":
		sc := client.TokenScope{Levels: splitList(*scope), Apps: splitList(*apps)}
		t, err := cl.CreateToken(ctx, pos[1], sc, *days)
		if err != nil {
			return c.fail("Não consegui criar o token", err)
		}
		if *asJSON {
			return c.printJSON(t)
		}
		c.ui().Success("token %s criado (%s), expira em %s; guarde agora, ele não aparece de novo:", c.err.bold(t.Name),
			scopeText(t.Scope), t.ExpiresAt.Local().Format("02/01/2006 15:04"))
		fmt.Fprintln(c.stdout, t.Token)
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
	pos, _, err := parse(fs, args, 3)
	if err != nil || len(pos) != 3 || !knownSub("github", pos[0]) {
		return c.usage("github", err)
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	l, err := cl.LinkGitHub(ctx, pos[1], pos[2])
	if err != nil {
		return c.fail("Não consegui vincular "+pos[1]+" a "+pos[2], err)
	}
	if *asJSON {
		return c.printJSON(l)
	}
	c.ui().Success("%s vinculada a %s", c.err.bold(pos[1]), c.err.bold(l.Repo))
	return 0
}
