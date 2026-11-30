package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"regexp"
	"sort"
	"strings"
	"testing"

	"dokk/client"
)

// Paridade CLI ↔ MCP: tudo que a CLI faz, um agente faz por uma tool (o MCP
// pode ter mais). O que este teste confere, e de onde lê:
//   - comandos: da tabela real da CLI (commands). Comando novo sem tool (nem
//     exceção em cliOnly) quebra.
//   - subcomandos: da tabela subcommands, a mesma que o despacho de cada
//     comando consulta (knownSub); ela tem de bater com o texto de uso.
//     Subcomando novo sem tool quebra; um case posto só num switch, fora da
//     tabela, nunca é alcançado.
//   - flags: do FlagSet real de cada handler (rodado com -h). Flag que não
//     está no texto de uso quebra; e toda flag ou posicional do texto de uso
//     precisa de tradução em cliArgParam e do parâmetro na tool.
// O que NÃO confere: que a tool faça o mesmo que o comando (isso é dos testes
// de cada tool), nem posicional lido pelo handler sem aparecer no texto de
// uso. Subir o painel (`dokk` sem comando) não é um comando da tabela.

// cliTools: "comando [subcomando]" → tool, com os parâmetros que a flag ou o
// posicional da CLI não deixam deduzir.
var cliTools = map[string]struct {
	tool   string
	params []string
}{
	"login":              {"login", nil},
	"apps":               {"list_apps", nil},
	"status":             {"app_status", nil},
	"logs":               {"app_logs", nil},
	"logs policy show":   {"logs_policy_show", nil},
	"logs policy set":    {"logs_policy_set", nil},
	"logs policy reset":  {"logs_policy_reset", nil},
	"start":              {"start_app", nil},
	"stop":               {"stop_app", nil},
	"restart":            {"restart_app", nil},
	"exec":               {"exec", nil},
	"releases":           {"list_releases", nil},
	"versions":           {"list_versions", nil},
	"install":            {"install_release", nil},
	"rollback":           {"rollback_release", []string{"version_id"}},
	"release":            {"create_release", nil},
	"env list":           {"list_envs", nil},
	"env create":         {"create_env", nil},
	"env remove":         {"remove_env", nil},
	"network list":       {"list_networks", nil},
	"network create":     {"create_network", nil},
	"network remove":     {"remove_network", nil},
	"network connect":    {"connect_network", nil},
	"network disconnect": {"disconnect_network", nil},
	"domains set":        {"set_domains", nil},
	"port set":           {"set_port", nil},
	"port timeout":       {"set_port_timeout", nil},
	"mounts set":         {"set_mounts", nil},
	"certs set":          {"set_cert", nil},
	"certs remove":       {"remove_cert", nil},
	"certs show":         {"show_cert", nil},
	"mtls set":           {"set_mtls", nil},
	"mtls remove":        {"remove_mtls", nil},
	"mtls show":          {"show_mtls", nil},
	"config get":         {"config", []string{"action"}},
	"config set":         {"config", []string{"action"}},
	"config unset":       {"config", []string{"action"}},
	"build-log":          {"build_log", nil},
	"proxy show":         {"proxy_show", nil},
	"proxy set":          {"proxy_set", nil},
	"proxy body-limit":   {"set_body_limit", nil},
	"proxy access-log":   {"set_access_log", nil},
	"token list":         {"token_list", nil},
	"token revoke":       {"token_revoke", nil},
	"github link":        {"github_link", nil},
	"rate-limit show":    {"rate_limit_show", nil},
	"rate-limit set":     {"rate_limit_set", nil},
}

// cliOnly: o que não faz sentido para um agente remoto, com o motivo. Só
// entra aqui o que é desta máquina ou fronteira de segurança.
var cliOnly = map[string]string{
	"version":     "versão do binário local; o initialize do MCP já devolve serverInfo.version",
	"help":        "ajuda de terminal; o agente tem tools/list e as instructions",
	"mcp":         "é o próprio servidor MCP",
	"logout":      "apaga a credencial desta máquina: decisão do usuário no terminal",
	"whoami":      "identidade da sessão local da CLI",
	"config list": "config local da máquina; a tool config {action:get} já devolve valor, origem e efetivo",
	// Reservados para a fase de usuários: nunca por agente.
	"user reset-2fa":      "fronteira de segurança",
	"user reset-password": "fronteira de segurança",
}

// cliArgParam traduz cada flag e posicional do texto de uso para o parâmetro
// da tool ("" = não se aplica a um agente, com o motivo ao lado).
var cliArgParam = map[string]string{
	"<app>": "app", "--app": "app", "--env": "env", "<amb>": "env",
	"<rede>": "network", "<tag>": "tag", "<id>": "id", "<porta>": "port", "<duração>": "timeout", "<cmd…>": "command",
	"[versão]": "version", "[domínio…]": "domains", "[host:container[:ro]…]": "mounts", "[url]": "url", "[ip|cidr…]": "trusted",
	"builder": "key", "[valor]": "value",
	"-n": "lines", "--run": "mode", "--process": "process", "--no-hooks": "skip_hooks",
	"--version": "version", "--bump": "bump", "--install": "install", "--yes": "confirm",
	"--dir": "dir", "--notes": "notes", "--prerelease": "prerelease", "--image": "image", "--platform": "platform", "--builder": "builder",
	"<tamanho>": "size", "--cert": "cert_file", "--key": "key_file",
	"--ca": "ca_file", "--path": "paths", "--access": "access", "--cn": "cn", "--subject": "subject",
	"[app]": "app", "--before": "before", "--max-age": "max_age", "--max-size": "max_size",
	"<nome>": "name", "<repo>": "repo", "--force": "force", "<n>": "per_minute",
	"--json": "", // formato de saída do terminal
	"--data": "", // diretório de dados do servidor: só existe no modo local (dokk certs, dokk logs policy)
}

var (
	cliSub = regexp.MustCompile(`^[a-z]+(-[a-z0-9]+)*(\|[a-z]+(-[a-z0-9]+)*)*$`)
	// Uma flag (com o <valor> dela, que não conta) ou um posicional.
	cliToken = regexp.MustCompile(`(--?[a-z][a-z0-9-]*)(?: <[^>]+>)?|<[^>]+>`)
)

// cliUses lista "comando [subcomando]" → texto de uso, a partir de commands.
// Subcomandos vêm separados por " · " (alternativas por "|"); o que vem
// depois de três espaços vale para todos.
func cliUses() map[string]string {
	out := map[string]string{}
	for _, cmd := range commands {
		args, common, _ := strings.Cut(cmd.args, "   ")
		for _, seg := range strings.Split(args, " · ") {
			first, rest, _ := strings.Cut(strings.TrimSpace(seg), " ")
			if !cliSub.MatchString(first) {
				out[cmd.name] = cmd.args
				continue
			}
			for _, sub := range strings.Split(first, "|") {
				out[cmd.name+" "+sub] = rest + " " + common
			}
		}
	}
	return out
}

func TestCLIParityWithMCP(t *testing.T) {
	props := map[string]map[string]any{}
	for _, tl := range mcpTools {
		props[tl["name"].(string)] = tl["inputSchema"].(map[string]any)["properties"].(map[string]any)
	}
	uses := cliUses()
	if len(uses) < 30 || uses["network disconnect"] == "" || uses["certs set"] == "" || uses["status"] == "" {
		t.Fatalf("a leitura da tabela da CLI quebrou: %v", uses)
	}
	for cmd, use := range uses {
		if cliOnly[cmd] != "" {
			continue
		}
		m, ok := cliTools[cmd]
		if !ok {
			t.Errorf("dokk %s não tem tool no MCP (nem exceção justificada em cliOnly)", cmd)
			continue
		}
		schema, ok := props[m.tool]
		if !ok {
			t.Errorf("dokk %s → %s: a tool não existe", cmd, m.tool)
			continue
		}
		want := append([]string{}, m.params...)
		for _, m := range cliToken.FindAllStringSubmatch(use, -1) {
			tok := m[1]
			if tok == "" {
				tok = m[0]
			}
			p, known := cliArgParam[tok]
			if !known {
				t.Errorf("dokk %s: %s não tem tradução em cliArgParam", cmd, tok)
			}
			want = append(want, p)
		}
		for tok, p := range cliArgParam {
			if !strings.HasPrefix(tok, "-") && !strings.HasPrefix(tok, "<") && strings.Contains(" "+use, " "+tok) {
				want = append(want, p)
			}
		}
		for _, p := range want {
			if _, ok := schema[p]; p != "" && !ok {
				t.Errorf("dokk %s → %s: falta o parâmetro %s", cmd, m.tool, p)
			}
		}
	}
	for cmd := range cliTools {
		if uses[cmd] == "" {
			t.Errorf("cliTools cita dokk %s, que não está na tabela da CLI", cmd)
		}
	}

	// Subcomandos: a tabela do despacho e o texto de uso dizem o mesmo.
	fromUse := map[string][]string{}
	for use := range uses {
		if cmd, sub, ok := strings.Cut(use, " "); ok {
			fromUse[cmd] = append(fromUse[cmd], sub)
		}
	}
	for cmd, subs := range subcommands {
		got := fromUse[cmd]
		sort.Strings(got)
		want := append([]string{}, subs...)
		sort.Strings(want)
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("dokk %s: o despacho aceita %v e o texto de uso lista %v", cmd, want, got)
		}
		delete(fromUse, cmd)
	}
	for cmd, subs := range fromUse {
		t.Errorf("dokk %s tem subcomandos no texto de uso (%v) e não na tabela subcommands", cmd, subs)
	}

	// Flags: as que o handler registra de verdade estão no texto de uso (e
	// por ele chegam à conferência dos parâmetros acima). --env é de todo
	// comando e está na ajuda geral.
	for _, cmd := range commands {
		if cmd.run == nil {
			continue
		}
		c := &cli{stdout: io.Discard, stderr: io.Discard, stdin: strings.NewReader("")}
		cmd.run(c, context.Background(), []string{"-h"})
		if c.fs == nil {
			continue
		}
		c.fs.VisitAll(func(f *flag.Flag) {
			tok := "--" + f.Name
			if len(f.Name) == 1 {
				tok = "-" + f.Name
			}
			if f.Name != "env" && !strings.Contains(cmd.args, tok) {
				t.Errorf("dokk %s aceita %s, que não está no texto de uso (nem passa pela conferência com a tool)", cmd.name, tok)
			}
		})
	}
}

// Subcomando fora da tabela é recusado antes de qualquer rede.
func TestUnknownSubcommandRefused(t *testing.T) {
	for cmd := range subcommands {
		c := &cli{stdout: io.Discard, stderr: io.Discard, stdin: strings.NewReader(""), newClient: func() (*client.Client, error) {
			t.Errorf("dokk %s nope chegou a montar o cliente", cmd)
			return nil, errors.New("x")
		}}
		// `logs policy show`: o subcomando fica sob um prefixo (dokk logs <app>
		// continua sendo o log de uma app).
		argv := []string{cmd}
		if pre, _, ok := strings.Cut(subcommands[cmd][0], " "); ok {
			argv = append(argv, pre)
		}
		argv = append(argv, "nope", "a", "b")
		if code := c.main(context.Background(), argv); code != 2 {
			t.Errorf("dokk %s = %d", strings.Join(argv, " "), code)
		}
	}
}
