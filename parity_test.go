package main

import (
	"regexp"
	"strings"
	"testing"
)

// Paridade CLI ↔ MCP: tudo que a CLI faz, um agente faz por uma tool (o MCP
// pode ter mais). Os comandos saem da tabela real da CLI (commands); quem
// criar um comando, subcomando ou flag sem tool correspondente quebra este
// teste. Subir o painel (`dokk` sem comando) não é um comando da tabela.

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
	"start":              {"start_app", nil},
	"stop":               {"stop_app", nil},
	"restart":            {"restart_app", nil},
	"exec":               {"exec", nil},
	"releases":           {"list_releases", nil},
	"versions":           {"list_versions", nil},
	"install":            {"install_release", []string{"dir"}},
	"rollback":           {"rollback_release", []string{"version_id", "dir"}},
	"release":            {"create_release", []string{"dir", "notes", "prerelease", "builder", "image", "platform", "skip_hooks"}},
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
	"mounts set":         {"set_mounts", nil},
	"certs set":          {"set_cert", nil},
	"certs remove":       {"remove_cert", nil},
	"certs show":         {"show_cert", nil},
	"config get":         {"config", []string{"action"}},
	"config set":         {"config", []string{"action"}},
	"config unset":       {"config", []string{"action"}},
	"build-log":          {"build_log", nil},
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
	"<rede>": "network", "<tag>": "tag", "<id>": "id", "<porta>": "port", "<cmd…>": "command",
	"[versão]": "version", "[domínio…]": "domains", "[host:container[:ro]…]": "mounts", "[url]": "url",
	"builder": "key", "[valor]": "value",
	"-n": "lines", "--run": "mode", "--process": "process", "--no-hooks": "skip_hooks",
	"--version": "version", "--bump": "bump", "--install": "install", "--yes": "confirm",
	"--cert": "cert_file", "--key": "key_file",
	"--json": "", // formato de saída do terminal
	"--data": "", // diretório de dados do servidor: só existe no modo local do dokk certs
}

var (
	cliSub = regexp.MustCompile(`^[a-z]+(\|[a-z]+)*$`)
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
			if !strings.HasPrefix(tok, "-") && !strings.HasPrefix(tok, "<") && strings.Contains(use, tok) {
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
}
