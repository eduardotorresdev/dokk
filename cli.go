package main

// CLI cliente do dokk: camada fina sobre o pacote client (parse de args +
// formatação). Cada comando chama uma função do client; as mesmas funções
// servem as tools do MCP (mcp.go).

import (
	"bufio"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"dokk/client"
	"dokk/swarm"
)

// cli guarda os destinos e dependências injetáveis (para testes).
type cli struct {
	stdout, stderr io.Writer
	stdin          io.Reader
	out, err       term // perfis de stdout e stderr
	open           func(string) error
	runner         client.Runner
	poll           time.Duration
	newClient      func() (*client.Client, error)
	hooks          client.HookRunner // nil = sh -c de verdade
	env            string            // --env: ambiente da app ("" = prod)
	swarmRunner    swarm.Runner      // dokk certs; nil = docker de verdade
	fs             *flag.FlagSet     // o FlagSet do comando em execução (o teste de paridade lê as flags reais)
	cl             *client.Client    // o cliente do comando (para o aviso do token antigo)
}

type command struct {
	name, args, help string
	run              func(c *cli, ctx context.Context, args []string) int
}

var commands []command

// subcommands é a tabela dos subcomandos. O despacho de cada comando passa
// por knownSub e o teste de paridade compara esta tabela com o texto de uso:
// um case novo num switch que não entre aqui nunca é alcançado.
var subcommands = map[string][]string{
	"env":        {"list", "create", "remove"},
	"network":    {"list", "create", "remove", "connect", "disconnect"},
	"domains":    {"set"},
	"port":       {"set", "timeout"},
	"mounts":     {"set"},
	"certs":      {"set", "remove", "show"},
	"mtls":       {"set", "remove", "show"},
	"user":       {"reset-password", "reset-2fa"},
	"proxy":      {"show", "set", "body-limit", "access-log"},
	"github":     {"link"},
	"token":      {"list", "revoke"},
	"rate-limit": {"show", "set"},
	"config":     {"get", "set", "unset", "list"},
	"logs":       {"policy show", "policy set", "policy reset"},
}

func knownSub(cmd, sub string) bool { return slices.Contains(subcommands[cmd], sub) }

func init() {
	commands = []command{
		{"login", "[url]", "entra num painel pelo navegador e grava a credencial", (*cli).login},
		{"logout", "[url]", "remove a credencial gravada", (*cli).logout},
		{"whoami", "[--json]", "mostra o painel e o usuário em uso", (*cli).whoami},
		{"apps", "[--json]", "lista as apps com status, imagem e URL", (*cli).apps},
		{"status", "<app> [--env <amb>] [--json]", "detalhe da app: imagem, versão, commit, processos, checks", (*cli).status},
		{"logs", "<app> [--env <amb>] [-n N] [--before <cursor>] [--access [--path <caminho>…]] [--json]", "últimas linhas do log persistido da app (de todas as versões, com horário, imagem e task); --before <cursor> pagina para trás; --access mostra o log de acesso do proxy (ver `dokk proxy access-log`), só dos --path dados", (*cli).logs},
		{"logs policy", "show [app] [--json] · set [app] [--max-age <idade>] [--max-size <tamanho>] · reset [app]   [--env <amb>] [--data <dir>]", "retenção dos logs (padrão 14d e 200MB por ambiente, o que estourar primeiro); sem app, o padrão global. Roda NO SERVIDOR. De fora: GET/PUT/DELETE /api/logs/policy e /api/apps/<app>/logs/policy ou as tools logs_policy_show/set/reset do MCP", nil},
		{"start", "<app> [--env <amb>]", "inicia a app e espera ficar healthy", actionCmd("start")},
		{"stop", "<app> [--env <amb>]", "para a app", actionCmd("stop")},
		{"restart", "<app> [--env <amb>]", "reinicia a app e espera ficar healthy (sem volume, sem downtime: a cópia nova é testada antes; com volume, alguns segundos fora do ar)", actionCmd("restart")},
		{"exec", "<app> [--env <amb>] [--run] [--process web] [--json] -- <cmd…>", "roda um comando dentro do container da app", (*cli).exec},
		{"releases", "<app> [--env <amb>] [--json]", "releases do repositório da app (GitHub ou GitLab)", (*cli).releases},
		{"versions", "<app> [--env <amb>] [--json]", "histórico de deploys do ambiente, com o id que o rollback --version recebe", (*cli).versions},
		{"install", "<app> <tag> [--env <amb>] [--dir <repo>] [--no-hooks [--yes]] [--json]", "instala uma tag da imagem (com os hooks do dokk.yml) e espera ficar healthy; sem volume, a versão nova é testada ao lado da atual (uns 30 s) e só assume se ficar de pé; com volume, para antes (alguns segundos fora do ar)", (*cli).install},
		{"rollback", "<app> [versão] [--version <id>] [--env <amb>] [--dir <repo>] [--no-hooks [--yes]] [--json]", "volta para a versão pedida, para o deploy <id> do histórico (dokk versions) ou para a maior anterior à atual", (*cli).rollback},
		{"release", "--app <app> [--env <amb>] [--bump …|--version …] [--install] [--dir <repo>] [--notes <txt>] [--prerelease] [--image <repo>] [--platform <p>] [--builder <b>] [--no-hooks [--yes]] [--json]", "build + push + tag e release no repositório (+ install); fora da main, versão por hash", (*cli).release},
		{"env", "list <app> [--json] · create <app> <amb> · remove <app> <amb> [--yes]", "ambientes da app (prod é o padrão); remove apaga o ambiente (os volumes nomeados ficam) e pede confirmação", (*cli).envCmd},
		{"network", "list [--json] · create|remove <rede> · connect|disconnect <rede> <app> [--env <amb>]", "redes entre apps: só se alcançam (pelo nome <app>-<amb>) as que estão na mesma rede", (*cli).network},
		{"domains", "set <app> [domínio…] [--env <amb>]", "troca os domínios do ambiente (HTTPS automático pelo Caddy); sem domínio, tira todos", setCmd("domains")},
		{"port", "set <app> <porta> · timeout <app> <duração>   [--env <amb>]", "porta do container que recebe o tráfego (sem ela, com domínio, é a 80, e o deploy exige que ela abra); timeout é o prazo para ela abrir num deploy (padrão 30s, de 5s a 300s, ex. 90s para uma JVM)", setCmd("port")},
		{"mounts", "set <app> [host:container[:ro]…] [--env <amb>]", "troca os volumes do ambiente (recria o container); sem volume, tira todos. App com volume atualiza parando antes: alguns segundos fora do ar a cada deploy", setCmd("mounts")},
		{"certs", "set <app> --cert <arq> --key <arq> · remove <app> · show <app> [--json]   [--env <amb>] [--data <dir>]", "certificado próprio do ambiente; roda NO SERVIDOR (lê os arquivos e fala com o Docker local). De fora: PUT/DELETE/GET /api/apps/<app>/cert ou as tools set_cert/remove_cert/show_cert do MCP", (*cli).certs},
		{"mtls", "set <app> --ca <arq> [--path <caminho>…] [--cn <nome> | --subject <dn>] · remove <app> · show <app> [--json]   [--env <amb>] [--data <dir>]", "mTLS por caminho do ambiente (certificado de cliente opcional no site inteiro; os --path exigem um válido, com filtro opcional de CN exato ou de subject): sem certificado o acesso segue (X-Client-Verify: NONE); com um válido da CA, SUCCESS e o subject em X-Client-S-DN; certificado inválido derruba o handshake (FAILED nunca chega à app); caminho protegido sem certificado bom: 403 do proxy. A CA (PEM, uma ou mais, com cadeia) é validada inteira, sem \"verify depth\". Só admin; roda NO SERVIDOR. De fora: GET/PUT/DELETE /api/apps/<app>/mtls ou as tools set_mtls/remove_mtls/show_mtls do MCP", (*cli).mtls},
		{"user", "reset-password|reset-2fa <email> [--data <dir>]", "reset-password redefine a senha de um usuário e mostra uma senha temporária; reset-2fa apaga o 2FA dele (TOTP, chaves de segurança e códigos de recuperação). Os dois encerram as sessões e os tokens do usuário e rodam NO SERVIDOR, com o mesmo usuário do sistema que roda o painel (não existem pela API nem pelo MCP)", (*cli).user},
		{"proxy", "show [--json] · set [ip|cidr…] · body-limit <app> <tamanho> | show <app> | remove <app> [--json] [--env <amb>] · access-log <app> on [--path <caminho>…] | off | show [--json] [--env <amb>]", "show/set: proxies reversos em que o painel confia (só admin): só de um destes endereços os cabeçalhos X-Forwarded-For/-Host/-Proto valem (IP do cliente, endereço público, cookie Secure); sem nenhum, o painel usa o endereço da conexão e o Host. set troca a lista inteira; sem endereço, não confia em nenhum. body-limit: limite do corpo das requisições de uma app (ex. 50MB, unidades binárias; precisa de operar a app): acima dele o proxy responde 413 e a app não recebe; sem limite configurado o Caddy não impõe nenhum; show mostra, remove volta ao padrão. access-log: log de acesso do proxy da app (hora, IP, método, caminho sem query, status, duração, bytes, X-Client-Verify e subject; nunca corpo, cabeçalhos nem query), opcional e só dos --path dados (sem --path, a app toda); guardado no logs.db com a retenção dos logs; leitura com `dokk logs <app> --access`; precisa de operar a app", (*cli).proxy},
		{"github", "link <app> <repo> [--force] [--json]", "vincula a app a um repositório (owner/repo) que a GitHub App já enxerga; precisa só de operar a app. Um repositório que já é de outra app é recusado (409); --force, só de admin, vincula mesmo assim. Se a App não está instalada nele, o erro traz o endereço para instalá-la ou adicionar o repositório. No navegador, o botão \"Conectar GitHub\" da app faz o caminho todo", (*cli).github},
		{"token", "list [--json] · revoke <id>", "tokens de API para CI (use em DOKK_TOKEN): lista e revoga. Criar é só no painel, em Configurações → Tokens de API (sessão do navegador); `dokk token create` mostra o endereço", (*cli).token},
		{"rate-limit", "show [--json] · set <n>", "requisições por minuto por token de API ou sessão do `dokk login` (só admin; padrão 300); acima, HTTP 429 com Retry-After", (*cli).rateLimit},
		{"config", "get|set|unset builder [valor] · list [--json]", "config desta máquina (~/.config/dokk/config.json): builder = auto|docker|podman|caminho", (*cli).config},
		{"build-log", "<app> <id> [--env <amb>] [--json]", "log de um build", (*cli).buildLog},
		{"mcp", "", "servidor MCP por stdio (para agentes)", nil},
		{"version", "", "versão deste binário", (*cli).version},
		{"help", "", "esta ajuda", (*cli).help},
	}
}

// isCLICommand diz se os.Args[1] é um subcomando cliente.
func isCLICommand(name string) bool {
	if name == "-h" || name == "--help" {
		return true
	}
	for _, c := range commands {
		if c.name == name {
			return true
		}
	}
	return false
}

func runCLI(args []string) int {
	if len(args) > 0 && args[0] == "mcp" {
		return runMCP(args[1:])
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	c := &cli{
		stdout: os.Stdout, stderr: os.Stderr, stdin: os.Stdin,
		out: detectTerm(os.Stdout, os.Getenv), err: detectTerm(os.Stderr, os.Getenv),
		open: openBrowser, newClient: client.FromEnv,
	}
	return c.main(ctx, args)
}

func (c *cli) main(ctx context.Context, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		return c.help(ctx, nil)
	}
	for _, cmd := range commands {
		if cmd.name == args[0] && cmd.run != nil {
			code := cmd.run(c, ctx, args[1:])
			if c.cl != nil {
				if w := c.cl.Warning(); w != "" {
					c.ui().Warn("Token antigo", w)
				}
			}
			return code
		}
	}
	c.ui().Error("Comando desconhecido", fmt.Errorf("%q não é um comando do dokk", args[0]))
	return 2
}

func (c *cli) version(_ context.Context, _ []string) int {
	fmt.Fprintln(c.stdout, "dokk", version)
	return 0
}

func (c *cli) ui() *ui { return newUIWith(c.stderr, c.err) }

func (c *cli) help(_ context.Context, _ []string) int {
	t := c.out
	fmt.Fprintf(c.stdout, "\n %s  %s\n\n", t.S().Fg(cAccent).Bold().Render("◆ dokk"), t.muted("cliente do painel dokk · "+version))
	fmt.Fprintf(c.stdout, " %s\n", t.muted("USO"))
	fmt.Fprintf(c.stdout, "   dokk <comando> [args]      %s\n\n", t.muted("(sem comando: servidor do painel; dokk -h para as flags)"))
	rows := make([][]cell, 0, len(commands))
	for _, cmd := range commands {
		rows = append(rows, []cell{{text: cmd.name, style: t.accent}, {text: cmd.args, style: t.muted}, plain(cmd.help)})
	}
	t.table(c.stdout, []string{"comando", "args", ""}, rows)
	fmt.Fprintf(c.stdout, "\n %s\n", t.muted("AMBIENTES"))
	fmt.Fprintf(c.stdout, "   --env <amb> escolhe o ambiente da app; sem a flag, prod.\n")
	fmt.Fprintf(c.stdout, "\n %s\n", t.muted("AUTENTICAÇÃO"))
	fmt.Fprintf(c.stdout, "   dokk login <url> grava a credencial; em CI use DOKK_URL e DOKK_TOKEN.\n\n")
	return 0
}

// flags cria um FlagSet que escreve erros no stderr. Todo comando aceita
// --env (os que não têm app ignoram).
func (c *cli) flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("dokk "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&c.env, "env", "", "")
	c.fs = fs
	return fs
}

// parse aceita flags antes e depois dos posicionais. Depois de maxPos
// posicionais (ou de "--"), o resto vai cru em rest.
func parse(fs *flag.FlagSet, args []string, maxPos int) (pos, rest []string, err error) {
	var tail []string
	for i, a := range args {
		if a == "--" {
			args, tail = args[:i], args[i+1:]
			break
		}
	}
	for {
		if err := fs.Parse(args); err != nil {
			return nil, nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			break
		}
		if maxPos >= 0 && len(pos) == maxPos {
			rest = append(rest, args...)
			break
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
	return pos, append(rest, tail...), nil
}

// usage imprime o erro de uso do comando.
func (c *cli) usage(name string, err error) int {
	for _, cmd := range commands {
		if cmd.name == name {
			msg := "uso: dokk " + name + " " + cmd.args
			if err != nil && !errors.Is(err, flag.ErrHelp) {
				msg = err.Error() + "\n   " + msg
			}
			if errors.Is(err, flag.ErrHelp) {
				fmt.Fprintf(c.stderr, "%s\n  %s\n", msg, cmd.help)
				return 0
			}
			c.ui().Error("Uso incorreto", errors.New(msg))
			return 2
		}
	}
	return 2
}

// connect devolve o client autenticado ou imprime o erro.
func (c *cli) connect() (*client.Client, bool) {
	cl, err := c.newClient()
	if err != nil {
		c.ui().Error("Sem login", err)
		return nil, false
	}
	c.cl = cl.WithEnv(c.env)
	return c.cl, true
}

// target é a app como aparece nos títulos: com o ambiente quando não é prod.
func (c *cli) target(app string) string {
	if c.env == "" || c.env == swarm.DefaultEnv {
		return app
	}
	return app + "/" + c.env
}

func (c *cli) fail(title string, err error) int {
	c.ui().Error(title, err)
	return 1
}

func (c *cli) printJSON(v any) int {
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Fprintln(c.stdout, string(b))
	return 0
}

// ---- comandos ----

func openBrowser(u string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	return cmd.Start()
}

func (c *cli) login(ctx context.Context, args []string) int {
	fs := c.flags("login")
	pos, _, err := parse(fs, args, 1)
	if err != nil {
		return c.usage("login", err)
	}
	u := c.ui()
	url := ""
	if len(pos) > 0 {
		url = pos[0]
	} else {
		fmt.Fprintf(c.stderr, " %s URL do painel: ", c.err.accent("?"))
		line, _ := bufio.NewReader(c.stdin).ReadString('\n')
		url = strings.TrimSpace(line)
	}
	if url == "" {
		return c.usage("login", errors.New("URL obrigatória"))
	}
	u.Header("login", client.NormalizeURL(url))
	cl, err := client.LoginAndSave(ctx, client.LoginOptions{URL: url, Notify: func(s string) {
		if err := c.open(s); err != nil {
			u.Info("Não consegui abrir o navegador; abra este link:")
		} else {
			u.Info("Abrindo o navegador. Se não abrir, use este link:")
		}
		fmt.Fprintf(c.stderr, "   %s\n", c.err.muted(s))
		u.Info("Esperando a autorização %s", c.err.muted("(até 5 min)"))
	}})
	if err != nil {
		return c.fail("Login falhou", err)
	}
	who := ""
	if s, err := cl.Session(ctx); err == nil && s.Email != "" {
		who = " como " + c.err.accent(s.Email)
	}
	u.Success("Logado em %s%s", c.err.accent(cl.URL), who)
	return 0
}

func (c *cli) logout(_ context.Context, args []string) int {
	pos, _, err := parse(c.flags("logout"), args, 1)
	if err != nil {
		return c.usage("logout", err)
	}
	target := ""
	if len(pos) > 0 {
		target = pos[0]
	}
	removed, err := client.Logout(target)
	if err != nil {
		return c.fail("Logout falhou", err)
	}
	if removed == "" {
		c.ui().Info("Nenhuma credencial para remover.")
		return 0
	}
	c.ui().Success("Credencial de %s removida", c.err.accent(removed))
	return 0
}

func (c *cli) whoami(ctx context.Context, args []string) int {
	fs := c.flags("whoami")
	asJSON := fs.Bool("json", false, "")
	if _, _, err := parse(fs, args, 0); err != nil {
		return c.usage("whoami", err)
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	s, err := cl.Session(ctx)
	if err != nil {
		return c.fail("Não consegui confirmar o login em "+cl.URL, err)
	}
	if *asJSON {
		return c.printJSON(s)
	}
	t := c.out
	who := s.Email
	if who == "" {
		who = "(sem e-mail)"
	}
	fmt.Fprintf(c.stdout, " %s %s %s %s\n", t.accent("●"), t.bold(who), t.muted("em"), t.accent(s.URL))
	return 0
}

func (c *cli) apps(ctx context.Context, args []string) int {
	fs := c.flags("apps")
	asJSON := fs.Bool("json", false, "")
	if _, _, err := parse(fs, args, 0); err != nil {
		return c.usage("apps", err)
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	apps, err := cl.Apps(ctx)
	if err != nil {
		return c.fail("Não consegui listar as apps", err)
	}
	if *asJSON {
		return c.printJSON(apps)
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].Name < apps[j].Name })
	if len(apps) == 0 {
		fmt.Fprintln(c.stdout, c.out.muted(" nenhuma app"))
		return 0
	}
	c.out.table(c.stdout, []string{"app", "status", "imagem", "url"}, appRows(c.out, apps))
	return 0
}

// appRows é a tabela de apps (CLI colorida e MCP em texto puro).
func appRows(t term, apps []client.App) [][]cell {
	rows := make([][]cell, 0, len(apps))
	for _, a := range apps {
		st := a.Checks.Status
		if a.Action != "" {
			st = a.Action + "…"
		}
		img := a.Image()
		if img == "" {
			img = "—"
		}
		u := a.URL()
		if u == "" {
			u = "—"
		}
		rows = append(rows, []cell{{text: a.Name, style: t.bold}, t.statusCell(st), {text: img, style: t.muted}, {text: u, style: t.accent}})
	}
	return rows
}

// statusRows é o conteúdo do card de status.
func statusRows(t term, s client.Status) [][2]string {
	a := s.App
	dash := func(v string) string {
		if v == "" {
			return t.muted("—")
		}
		return v
	}
	st := a.Checks.Status
	if st == "" {
		st = "unknown"
	}
	checks := t.statusMark(st) + " " + st
	if a.Checks.LastCheckAt != nil {
		checks += t.muted(" · " + a.Checks.LastCheckAt.Local().Format("02/01 15:04:05"))
	}
	var procs []string
	names := make([]string, 0, len(a.Processes))
	for n := range a.Processes {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		p := a.Processes[n]
		mark := "running"
		switch {
		case p.Total == 0:
			mark = "stopped"
		case p.Running < p.Total:
			mark = "degraded"
		}
		procs = append(procs, fmt.Sprintf("%s %s %d/%d", t.statusMark(mark), n, p.Running, p.Total))
	}
	commit := s.Commit
	if len(commit) > 12 {
		commit = commit[:12]
	}
	u := a.URL()
	if u != "" {
		u = t.accent(u)
	}
	rows := [][2]string{
		{"status", checks},
		{"imagem", dash(a.Image())},
		{"versão", dash(s.Version)},
		{"commit", dash(commit)},
		{"url", dash(u)},
		{"processos", dash(strings.Join(procs, "  "))},
		{"prazo da porta", dash(s.PortTimeout)},
	}
	if s.Release != "" {
		rows = append(rows, [2]string{"release", s.Release})
	}
	if s.Action != nil && s.Action.Running {
		rows = append(rows, [2]string{"ação", t.statusMark("starting") + " " + s.Action.Name + "…"})
	} else if s.Action != nil && s.Action.Error != "" {
		rows = append(rows, [2]string{"última ação", t.bad("✗ " + s.Action.Name + ": " + s.Action.Error)})
	}
	if a.LastDeployAt != nil {
		rows = append(rows, [2]string{"deploy", a.LastDeployAt.Local().Format("02/01/2006 15:04")})
	}
	return rows
}

func (c *cli) status(ctx context.Context, args []string) int {
	fs := c.flags("status")
	asJSON := fs.Bool("json", false, "")
	pos, _, err := parse(fs, args, 1)
	if err != nil || len(pos) != 1 {
		return c.usage("status", err)
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	s, err := cl.Status(ctx, pos[0])
	if err != nil {
		return c.fail("Não consegui ler "+pos[0], err)
	}
	if *asJSON {
		return c.printJSON(s)
	}
	c.out.box(c.stdout, s.App.Name, statusRows(c.out, s))
	return 0
}

// logsTruncated: o aviso de que a leitura chegou ao começo do que a
// retenção deixou (CLI e MCP).
func logsTruncated(cut string) string {
	return "as linhas anteriores (até " + cut + ") foram apagadas pela retenção (dokk logs policy show)"
}

func (c *cli) logs(ctx context.Context, args []string) int {
	// `dokk logs policy show|set|reset`; `dokk logs policy` sozinho ainda é
	// o log de uma app chamada policy.
	if len(args) > 1 && args[0] == "policy" && !strings.HasPrefix(args[1], "-") {
		if !knownSub("logs", "policy "+args[1]) {
			return c.usage("logs policy", fmt.Errorf("subcomando desconhecido: %s", args[1]))
		}
		return c.logsPolicy(ctx, args[1:])
	}
	fs := c.flags("logs")
	n := fs.Int("n", 200, "")
	before := fs.String("before", "", "")
	asJSON := fs.Bool("json", false, "")
	access := fs.Bool("access", false, "")
	var paths []string
	fs.Func("path", "", func(v string) error { paths = append(paths, v); return nil })
	pos, _, err := parse(fs, args, 1)
	if err != nil || len(pos) != 1 || (len(paths) > 0 && !*access) {
		return c.usage("logs", err)
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	if *access {
		return c.accessLines(ctx, cl, pos[0], paths, *n, *before, *asJSON)
	}
	view, err := cl.Logs(ctx, pos[0], *n, *before)
	if err != nil {
		return c.fail("Não consegui ler os logs de "+pos[0], err)
	}
	if *asJSON {
		return c.printJSON(struct {
			App string `json:"app"`
			swarm.LogView
		}{pos[0], view})
	}
	fmt.Fprint(c.stdout, client.FormatLogs(view.Lines))
	if view.Before != "" {
		fmt.Fprintf(c.stderr, "%s\n", c.err.muted("mais antigas: dokk logs "+pos[0]+" --before "+view.Before))
	} else if view.Truncated != "" {
		fmt.Fprintf(c.stderr, "%s\n", c.err.muted(logsTruncated(view.Truncated)))
	}
	return 0
}

// accessLines: `dokk logs <app> --access [--path P…]`.
func (c *cli) accessLines(ctx context.Context, cl *client.Client, app string, paths []string, n int, before string, asJSON bool) int {
	view, err := cl.AccessLogs(ctx, app, paths, n, before)
	if err != nil {
		return c.fail("Não consegui ler o log de acesso de "+app, err)
	}
	if asJSON {
		return c.printJSON(struct {
			App string `json:"app"`
			swarm.AccessView
		}{app, view})
	}
	fmt.Fprint(c.stdout, client.FormatAccess(view.Lines))
	if view.Before != "" {
		fmt.Fprintf(c.stderr, "%s\n", c.err.muted("mais antigas: dokk logs "+app+" --access --before "+view.Before))
	}
	return 0
}

// logsPolicy roda NO SERVIDOR, como o certs: lê e grava a política direto no
// diretório de dados (com a mesma trava do painel, que a relê a cada
// limpeza). De fora, a mesma política é alcançada pela API e pelo MCP.
func (c *cli) logsPolicy(ctx context.Context, args []string) int {
	const name = "logs policy"
	fs := c.flags(name)
	data := fs.String("data", defaultDataDir, "")
	maxAge := fs.String("max-age", "", "")
	maxSize := fs.String("max-size", "", "")
	asJSON := fs.Bool("json", false, "")
	pos, rest, err := parse(fs, args, 2)
	if err != nil || len(pos) < 1 || len(rest) > 0 {
		return c.usage(name, err)
	}
	run := c.swarmRunner
	if run == nil {
		run = swarm.LocalRunner{}
	}
	sc := swarm.NewClient(run, *data)
	fail := func(title string, err error) int { return c.fail(title, errors.New(errMsg(langPT, err))) }
	var ref swarm.Ref // zero = o padrão global
	scope := "padrão global"
	if len(pos) == 2 {
		ref = swarm.Ref{App: pos[1], Env: cmp.Or(c.env, swarm.DefaultEnv)}
		if !ref.Valid() {
			return c.usage(name, errors.New("app ou ambiente inválido"))
		}
		scope = ref.App + "/" + ref.Env
		envs, err := sc.Envs(ctx, ref.App)
		if err == nil && !slices.Contains(envs, ref.Env) {
			err = &swarm.EnvNotFoundError{App: ref.App, Env: ref.Env, Available: envs}
		}
		if err != nil {
			return fail("Não consegui achar "+scope, err)
		}
	} else if c.env != "" {
		return c.usage(name, errors.New("--env só vale com a app"))
	}
	var info swarm.LogPolicyInfo
	switch pos[0] {
	case "set":
		var p swarm.LogPolicy
		if *maxAge != "" {
			p.MaxAgeSeconds, err = swarm.ParseLogAge(*maxAge)
		}
		if err == nil && *maxSize != "" {
			p.MaxSizeBytes, err = swarm.ParseLogSize(*maxSize)
		}
		if err == nil {
			info, err = sc.SetLogPolicy(ref, p)
		}
		if err != nil {
			return fail("Política de logs recusada", err)
		}
		c.ui().Success("Retenção dos logs (%s): %s ou %s, o que estourar primeiro", c.err.bold(scope), info.MaxAge, info.MaxSize)
	case "reset":
		if info, err = sc.ResetLogPolicy(ref); err != nil {
			return fail("Não consegui redefinir a política de logs", err)
		}
		c.ui().Success("Retenção dos logs (%s) de volta ao padrão: %s ou %s", c.err.bold(scope), info.MaxAge, info.MaxSize)
	case "show":
		if info, err = sc.LogPolicy(ref); err != nil {
			return fail("Não consegui ler a política de logs", err)
		}
		if *asJSON {
			return c.printJSON(info)
		}
		c.out.box(c.stdout, "logs · "+scope, logPolicyRows(info, ref == swarm.Ref{}))
	default:
		return c.usage(name, nil)
	}
	return 0
}

// logPolicyRows: a política como a CLI e o MCP mostram.
func logPolicyRows(p swarm.LogPolicyInfo, global bool) [][2]string {
	origin := map[[2]bool]string{{true, true}: "definida aqui", {true, false}: "padrão de fábrica", {false, true}: "própria do ambiente", {false, false}: "padrão global"}
	return [][2]string{{"idade máxima", p.MaxAge}, {"tamanho máximo", p.MaxSize}, {"origem", origin[[2]bool{global, p.Override}]}}
}

var actionTitles = map[string]string{"start": "Iniciando", "stop": "Parando", "restart": "Reiniciando"}

func actionCmd(name string) func(*cli, context.Context, []string) int {
	return func(c *cli, ctx context.Context, args []string) int {
		pos, _, err := parse(c.flags(name), args, 1)
		if err != nil || len(pos) != 1 {
			return c.usage(name, err)
		}
		cl, ok := c.connect()
		if !ok {
			return 1
		}
		app := pos[0]
		u := c.ui()
		u.Header(name, c.target(app)+" · "+cl.URL)
		u.Step(actionTitles[name] + " " + app)
		err = cl.AppAction(ctx, app, name, c.poll, u.Note)
		final := "healthy"
		if name == "stop" {
			final = "stopped"
		}
		u.Done(final, err)
		if err != nil {
			return c.fail(actionTitles[name]+" "+app+" falhou", err)
		}
		fmt.Fprintf(c.stderr, "\n %s %s %s\n\n", c.err.statusMark(final), c.err.bold(app), final)
		return 0
	}
}

func (c *cli) exec(ctx context.Context, args []string) int {
	fs := c.flags("exec")
	run := fs.Bool("run", false, "")
	process := fs.String("process", "", "")
	asJSON := fs.Bool("json", false, "")
	pos, rest, err := parse(fs, args, 1)
	if err != nil || len(pos) != 1 || len(rest) == 0 {
		if err == nil {
			err = errors.New("informe a app e o comando")
		}
		return c.usage("exec", err)
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	mode := "enter"
	if *run {
		mode = "run"
	}
	res, err := cl.Exec(ctx, pos[0], client.ExecRequest{Cmd: rest, Mode: mode, Process: *process})
	if err != nil {
		return c.fail("exec em "+pos[0]+" falhou", err)
	}
	if *asJSON {
		c.printJSON(res)
	} else {
		fmt.Fprint(c.stdout, res.Output)
	}
	return min(res.ExitCode, 255)
}

func (c *cli) releases(ctx context.Context, args []string) int {
	fs := c.flags("releases")
	asJSON := fs.Bool("json", false, "")
	pos, _, err := parse(fs, args, 1)
	if err != nil || len(pos) != 1 {
		return c.usage("releases", err)
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	l, err := cl.Releases(ctx, pos[0])
	if err != nil {
		return c.fail("Não consegui listar as releases de "+pos[0], err)
	}
	if *asJSON {
		return c.printJSON(l)
	}
	if len(l.Releases) == 0 {
		fmt.Fprintln(c.stdout, c.out.muted(" nenhuma release"))
		return 0
	}
	c.out.table(c.stdout, []string{"", "tag", "data", "commit", "url"}, releaseRows(c.out, l))
	return 0
}

func releaseRows(t term, l client.ReleaseList) [][]cell {
	rows := make([][]cell, 0, len(l.Releases))
	for _, r := range l.Releases {
		mark := cell{text: " "}
		if r.Tag == l.Current || client.ImageTag(r.Tag) == l.Current {
			mark = cell{pre: t.statusMark("running"), text: ""}
		}
		tag := cell{text: r.Tag, style: t.bold}
		if r.Prerelease {
			tag.text += " (pre)"
		}
		date := r.CreatedAt
		if tm, err := time.Parse(time.RFC3339, r.CreatedAt); err == nil {
			date = tm.Local().Format("02/01/2006 15:04")
		}
		sha := r.SHA
		if len(sha) > 7 {
			sha = sha[:7]
		}
		rows = append(rows, []cell{mark, tag, {text: date, style: t.muted}, plain(sha), {text: r.URL, style: t.accent}})
	}
	return rows
}

// hookFlags são as flags comuns a todo install.
type hookFlags struct {
	dir     *string
	noHooks *bool
	yes     *bool
}

func addHookFlags(fs *flag.FlagSet) hookFlags {
	return hookFlags{fs.String("dir", ".", ""), fs.Bool("no-hooks", false, ""), fs.Bool("yes", false, "")}
}

// installOptions lê o dokk.yml (subindo de --dir) e confirma o --no-hooks:
// pular os hooks exige --yes ou digitar o nome da app.
func (c *cli) installOptions(app string, f hookFlags) (client.InstallOptions, bool) {
	o := client.InstallOptions{App: app, Hooks: c.hooks, PollInterval: c.poll}
	cfg, err := client.FindConfig(*f.dir)
	if err != nil {
		c.fail("dokk.yml inválido", err)
		return o, false
	}
	o.Config = cfg
	h := cfg.App(app).Hooks
	if *f.noHooks && (h.PreInstall != "" || h.PostInstall != "") {
		if !*f.yes {
			fmt.Fprintf(c.stderr, "\n %s --no-hooks pula os hooks de %s (pre-install: %q, post-install: %q).\n Digite o nome da app para confirmar: ",
				c.err.bad("!"), c.err.bold(app), h.PreInstall, h.PostInstall)
			line, _ := bufio.NewReader(c.stdin).ReadString('\n')
			if strings.TrimSpace(line) != app {
				fmt.Fprintln(c.stderr)
				c.fail("Install cancelado", errors.New("--no-hooks não confirmado (sem terminal, passe --yes junto)"))
				return o, false
			}
		}
		o.SkipHooks = true
	}
	return o, true
}

func (c *cli) installSummary(r client.InstallResult) {
	from := r.FromVersion
	if from == "" {
		from = r.FromImage
	}
	hooks := ""
	if r.HooksRun {
		hooks = " " + c.err.muted("· hooks ok")
	}
	fmt.Fprintf(c.stderr, "\n %s %s %s %s%s\n\n", c.err.statusMark("healthy"), c.err.bold(r.App),
		c.err.muted(from+" →"), c.err.accent(r.Image), hooks)
}

func (c *cli) install(ctx context.Context, args []string) int {
	fs := c.flags("install")
	asJSON := fs.Bool("json", false, "")
	hf := addHookFlags(fs)
	pos, _, err := parse(fs, args, 2)
	if err != nil || len(pos) != 2 {
		return c.usage("install", err)
	}
	app, tag := pos[0], pos[1]
	o, ok := c.installOptions(app, hf)
	if !ok {
		return 1
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	u := c.ui()
	u.Header("install", c.target(app)+" · "+cl.URL)
	o.Reporter = u
	r, err := cl.InstallTag(ctx, tag, o)
	if err != nil {
		return c.fail("Install de "+tag+" falhou", err)
	}
	if *asJSON {
		return c.printJSON(r)
	}
	c.installSummary(r)
	return 0
}

func (c *cli) rollback(ctx context.Context, args []string) int {
	fs := c.flags("rollback")
	asJSON := fs.Bool("json", false, "")
	id := fs.String("version", "", "")
	hf := addHookFlags(fs)
	pos, _, err := parse(fs, args, 2)
	if err != nil || len(pos) < 1 || len(pos) > 2 || len(pos) == 2 && *id != "" {
		return c.usage("rollback", err)
	}
	app, version := pos[0], ""
	if len(pos) == 2 {
		version = pos[1]
	}
	o, ok := c.installOptions(app, hf)
	if !ok {
		return 1
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	u := c.ui()
	u.Header("rollback", c.target(app)+" · "+cl.URL)
	o.Reporter = u
	var r client.InstallResult
	if *id != "" {
		r, err = cl.RollbackVersion(ctx, *id, o)
	} else {
		r, err = cl.Rollback(ctx, version, o)
	}
	if err != nil {
		return c.fail("Rollback de "+app+" falhou", err)
	}
	if *asJSON {
		return c.printJSON(r)
	}
	c.installSummary(r)
	return 0
}

func (c *cli) versions(ctx context.Context, args []string) int {
	fs := c.flags("versions")
	asJSON := fs.Bool("json", false, "")
	pos, _, err := parse(fs, args, 1)
	if err != nil || len(pos) != 1 {
		return c.usage("versions", err)
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	l, err := cl.Versions(ctx, pos[0])
	if err != nil {
		return c.fail("Não consegui listar as versões de "+c.target(pos[0]), err)
	}
	if *asJSON {
		return c.printJSON(l)
	}
	if len(l) == 0 {
		fmt.Fprintln(c.stdout, c.out.muted(" nenhuma versão no histórico"))
		return 0
	}
	c.out.table(c.stdout, []string{"", "id", "imagem", "data", "por"}, versionRows(c.out, l))
	return 0
}

// versionRows é a tabela do histórico (CLI e MCP).
func versionRows(t term, l []swarm.Version) [][]cell {
	rows := make([][]cell, 0, len(l))
	for _, v := range l {
		mark := cell{text: " "}
		if v.Current {
			mark = cell{pre: t.statusMark("running"), text: ""}
		}
		rows = append(rows, []cell{mark, {text: v.ID, style: t.bold}, plain(v.Image), {text: v.Date.Local().Format("02/01/2006 15:04"), style: t.muted}, plain(v.Author)})
	}
	return rows
}

func (c *cli) envCmd(ctx context.Context, args []string) int {
	fs := c.flags("env")
	asJSON := fs.Bool("json", false, "")
	yes := fs.Bool("yes", false, "")
	pos, _, err := parse(fs, args, 3)
	if err != nil || len(pos) < 2 {
		return c.usage("env", err)
	}
	action, app := pos[0], pos[1]
	if (action == "list") != (len(pos) == 2) || !knownSub("env", action) {
		return c.usage("env", nil)
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	if action == "list" {
		envs, err := cl.Envs(ctx, app)
		if err != nil {
			return c.fail("Não consegui listar os ambientes de "+app, err)
		}
		if *asJSON {
			return c.printJSON(envs)
		}
		fmt.Fprintln(c.stdout, strings.Join(envs, "\n"))
		return 0
	}
	env := pos[2]
	if action == "create" {
		if err := cl.CreateEnv(ctx, app, env); err != nil {
			return c.fail("Não consegui criar o ambiente "+env+" em "+app, err)
		}
		c.ui().Success("Ambiente %s criado em %s %s", c.err.accent(env), c.err.bold(app), c.err.muted("(sem deploy; use --env "+env+")"))
		return 0
	}
	// Mesma confirmação da API: o nome do serviço, <app>-<amb>.
	if service := app + "-" + env; !*yes {
		fmt.Fprintf(c.stderr, "\n %s Isto apaga o ambiente %s de %s (container, variáveis, histórico e logs guardados).\n Os volumes nomeados e a pasta <dados>/storage/<app> ficam no servidor, com os dados; para apagar: docker volume rm <nome> e rm -r /var/lib/dokk/storage/<app>, no servidor.\n Digite %s para confirmar: ",
			c.err.bad("!"), c.err.bold(env), c.err.bold(app), service)
		line, _ := bufio.NewReader(c.stdin).ReadString('\n')
		if strings.TrimSpace(line) != service {
			fmt.Fprintln(c.stderr)
			return c.fail("Remoção cancelada", errors.New("não confirmado (sem terminal, passe --yes)"))
		}
	}
	if err := cl.RemoveEnv(ctx, app, env); err != nil {
		return c.fail("Não consegui remover o ambiente "+env+" de "+app, err)
	}
	c.ui().Success("Remoção do ambiente %s de %s iniciada %s", c.err.accent(env), c.err.bold(app), c.err.muted("(os volumes nomeados e <dados>/storage/<app> ficam: docker volume rm <nome> / rm -r no servidor)"))
	return 0
}

func (c *cli) network(ctx context.Context, args []string) int {
	fs := c.flags("network")
	asJSON := fs.Bool("json", false, "")
	pos, _, err := parse(fs, args, 3)
	if err != nil || len(pos) == 0 {
		return c.usage("network", err)
	}
	want, known := map[string]int{"list": 1, "create": 2, "remove": 2, "connect": 3, "disconnect": 3}[pos[0]]
	if !known || !knownSub("network", pos[0]) || len(pos) != want {
		return c.usage("network", nil)
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	u := c.ui()
	switch pos[0] {
	case "list":
		l, err := cl.Networks(ctx)
		if err != nil {
			return c.fail("Não consegui listar as redes", err)
		}
		if *asJSON {
			return c.printJSON(l)
		}
		if len(l) == 0 {
			fmt.Fprintln(c.stdout, c.out.muted(" nenhuma rede"))
			return 0
		}
		c.out.table(c.stdout, []string{"rede", "apps"}, networkRows(c.out, l))
		return 0
	case "create":
		if err := cl.CreateNetwork(ctx, pos[1]); err != nil {
			return c.fail("Não consegui criar a rede "+pos[1], err)
		}
		u.Success("Rede %s criada", c.err.accent(pos[1]))
	case "remove":
		if err := cl.RemoveNetwork(ctx, pos[1]); err != nil {
			return c.fail("Não consegui remover a rede "+pos[1], err)
		}
		u.Success("Rede %s removida", c.err.accent(pos[1]))
	default:
		connect := pos[0] == "connect"
		if err := cl.NetworkAttach(ctx, pos[1], pos[2], connect); err != nil {
			return c.fail(pos[0]+" de "+c.target(pos[2])+" em "+pos[1]+" falhou", err)
		}
		verb := "ligada à"
		if !connect {
			verb = "desligada da"
		}
		u.Success("%s %s rede %s", c.err.bold(c.target(pos[2])), verb, c.err.accent(pos[1]))
	}
	return 0
}

// networkRows é a tabela de redes (CLI e MCP); cada app aparece como
// <app>-<amb>, o nome que as outras usam para alcançá-la.
func networkRows(t term, l []swarm.Network) [][]cell {
	rows := make([][]cell, 0, len(l))
	for _, n := range l {
		apps := make([]string, len(n.Apps))
		for i, a := range n.Apps {
			apps[i] = a.App + "-" + a.Env
		}
		who := strings.Join(apps, ", ")
		if who == "" {
			who = "—"
		}
		rows = append(rows, []cell{{text: n.Name, style: t.bold}, plain(who)})
	}
	return rows
}

// parseMount lê host:container[:ro].
func parseMount(s string) (swarm.Mount, error) {
	p := strings.Split(s, ":")
	if len(p) < 2 || len(p) > 3 || p[0] == "" || !strings.HasPrefix(p[1], "/") || len(p) == 3 && p[2] != "ro" {
		return swarm.Mount{}, fmt.Errorf("volume inválido %q (host:/caminho/no/container[:ro])", s)
	}
	return swarm.Mount{Host: p[0], Container: p[1], Readonly: len(p) == 3}, nil
}

// setCmd são os `dokk domains|port|mounts set <app> …`.
func setCmd(name string) func(*cli, context.Context, []string) int {
	return func(c *cli, ctx context.Context, args []string) int {
		pos, _, err := parse(c.flags(name), args, -1)
		if err != nil || len(pos) < 2 || !knownSub(name, pos[0]) {
			return c.usage(name, err)
		}
		app, vals := pos[1], pos[2:]
		port := 0
		var mounts []swarm.Mount
		switch name {
		case "port":
			if pos[0] == "timeout" {
				if len(vals) != 1 {
					return c.usage(name, errors.New("informe o prazo (ex. 90s)"))
				}
				if _, err := swarm.ParseProbeWindow(vals[0]); err != nil {
					return c.usage(name, errors.New("prazo inválido: segundos inteiros de 5s a 300s (ex. 90s, 2m)"))
				}
				break
			}
			if len(vals) == 1 {
				port, err = strconv.Atoi(vals[0])
			}
			if err != nil || port < 1 || port > 65535 {
				return c.usage(name, errors.New("porta inválida (1 a 65535)"))
			}
		case "mounts":
			for _, v := range vals {
				m, err := parseMount(v)
				if err != nil {
					return c.usage(name, err)
				}
				mounts = append(mounts, m)
			}
		}
		cl, ok := c.connect()
		if !ok {
			return 1
		}
		switch name {
		case "domains":
			err = cl.SetDomains(ctx, app, vals)
		case "port":
			if pos[0] == "timeout" {
				err = cl.SetPortTimeout(ctx, app, vals[0])
				name = "prazo da porta"
			} else {
				err = cl.SetPort(ctx, app, port)
			}
		case "mounts":
			err = cl.SetMounts(ctx, app, mounts)
		}
		if err != nil {
			return c.fail("Não consegui gravar "+name+" de "+c.target(app), err)
		}
		what := strings.Join(vals, " ")
		if what == "" {
			what = "(nenhum)"
		}
		c.ui().Success("%s de %s: %s", name, c.err.bold(c.target(app)), c.err.accent(what))
		return 0
	}
}

// certs roda NO SERVIDOR: lê os arquivos e fala direto com o swarm local,
// sem connect(). De fora, o mesmo SetCert/RemoveCert/ShowCert é alcançado
// pela API (/api/apps/{name}/cert) e pelas tools do MCP.
func (c *cli) certs(ctx context.Context, args []string) int {
	fs := c.flags("certs")
	data := fs.String("data", defaultDataDir, "")
	certFile := fs.String("cert", "", "")
	keyFile := fs.String("key", "", "")
	asJSON := fs.Bool("json", false, "")
	pos, _, err := parse(fs, args, 2)
	if err != nil || len(pos) != 2 || !knownSub("certs", pos[0]) {
		return c.usage("certs", err)
	}
	ref := swarm.Ref{App: pos[1], Env: cmp.Or(c.env, swarm.DefaultEnv)}
	if !ref.Valid() {
		return c.usage("certs", errors.New("app ou ambiente inválido"))
	}
	run := c.swarmRunner
	if run == nil {
		run = swarm.LocalRunner{}
	}
	sc := swarm.NewClient(run, *data)
	// Os erros tipados do swarm (par trocado, domínio não coberto, vencido,
	// ambiente inexistente) saem com a mensagem do catálogo.
	fail := func(title string, err error) int { return c.fail(title, errors.New(errMsg(langPT, err))) }
	switch pos[0] {
	case "set":
		if *certFile == "" || *keyFile == "" {
			return c.usage("certs", errors.New("informe --cert e --key"))
		}
		crt, err := os.ReadFile(*certFile)
		if err != nil {
			return c.fail("Não consegui ler o certificado", err)
		}
		key, err := os.ReadFile(*keyFile)
		if err != nil {
			return c.fail("Não consegui ler a chave", err)
		}
		if err := sc.SetCert(ctx, ref, crt, key); err != nil {
			return fail("Certificado de "+ref.Service()+" recusado", err)
		}
		c.ui().Success("Certificado próprio instalado em %s", c.err.bold(ref.Service()))
	case "remove":
		if err := sc.RemoveCert(ctx, ref); err != nil {
			return fail("Não consegui remover o certificado de "+ref.Service(), err)
		}
		c.ui().Success("%s voltou ao certificado automático", c.err.bold(ref.Service()))
	case "show":
		ssl, err := sc.ShowCert(ctx, ref)
		if err != nil {
			return fail("Não consegui ler o certificado de "+ref.Service(), err)
		}
		if *asJSON {
			return c.printJSON(ssl)
		}
		dash := func(v string) string { return cmp.Or(v, "—") }
		c.out.box(c.stdout, ref.Service(), [][2]string{
			{"tipo", ssl.Kind}, {"domínios", dash(strings.Join(ssl.Hostnames, " "))},
			{"emissor", dash(ssl.Issuer)}, {"vence", dash(ssl.ExpiresAt)},
		})
	default:
		return c.usage("certs", nil)
	}
	return 0
}

// mtls roda NO SERVIDOR, como o certs. De fora, o mesmo SetMTLS/RemoveMTLS/
// ShowMTLS é alcançado pela API (/api/apps/{name}/mtls) e pelas tools do MCP.
func (c *cli) mtls(ctx context.Context, args []string) int {
	fs := c.flags("mtls")
	data := fs.String("data", defaultDataDir, "")
	caFile := fs.String("ca", "", "")
	cn := fs.String("cn", "", "")
	subject := fs.String("subject", "", "")
	asJSON := fs.Bool("json", false, "")
	var paths []string
	fs.Func("path", "", func(v string) error { paths = append(paths, v); return nil })
	pos, _, err := parse(fs, args, 2)
	if err != nil || len(pos) != 2 || !knownSub("mtls", pos[0]) {
		return c.usage("mtls", err)
	}
	ref := swarm.Ref{App: pos[1], Env: cmp.Or(c.env, swarm.DefaultEnv)}
	if !ref.Valid() {
		return c.usage("mtls", errors.New("app ou ambiente inválido"))
	}
	run := c.swarmRunner
	if run == nil {
		run = swarm.LocalRunner{}
	}
	sc := swarm.NewClient(run, *data)
	fail := func(title string, err error) int { return c.fail(title, errors.New(errMsg(langPT, err))) }
	var info swarm.MTLSInfo
	switch pos[0] {
	case "set":
		if *caFile == "" {
			return c.usage("mtls", errors.New("informe --ca"))
		}
		ca, err := os.ReadFile(*caFile)
		if err != nil {
			return c.fail("Não consegui ler a CA", err)
		}
		if info, err = sc.SetMTLS(ctx, ref, ca, paths, *cn, *subject); err != nil {
			return fail("mTLS de "+ref.Service()+" recusado", err)
		}
		c.ui().Success("mTLS ligado em %s", c.err.bold(ref.Service()))
	case "remove":
		if info, err = sc.RemoveMTLS(ctx, ref); err != nil {
			return fail("Não consegui remover o mTLS de "+ref.Service(), err)
		}
		c.ui().Success("%s sem mTLS", c.err.bold(ref.Service()))
	default:
		if info, err = sc.ShowMTLS(ctx, ref); err != nil {
			return fail("Não consegui ler o mTLS de "+ref.Service(), err)
		}
	}
	if *asJSON {
		return c.printJSON(info)
	}
	if pos[0] == "remove" {
		return 0
	}
	c.out.box(c.stdout, ref.Service(), mtlsRows(info))
	return 0
}

// mtlsRows: as linhas do `dokk mtls show` (também usadas pelo MCP).
func mtlsRows(info swarm.MTLSInfo) [][2]string {
	dash := func(v string) string { return cmp.Or(v, "—") }
	if !info.Enabled {
		return [][2]string{{"mtls", "desligado"}}
	}
	filter := "qualquer certificado válido da CA"
	switch {
	case info.CN != "":
		filter = "CN=" + info.CN
	case info.Subject != "":
		filter = "subject " + info.Subject
	}
	rows := [][2]string{{"mtls", "ligado"}, {"caminhos", dash(strings.Join(info.Paths, " "))}, {"filtro", filter}, {"X-Client-Verify", strings.Join(info.Verify, " | ")}}
	for _, ca := range info.CAs {
		rows = append(rows, [2]string{"CA", ca.Subject + " (vence " + ca.ExpiresAt + ")"})
	}
	return rows
}

// user roda NO SERVIDOR, direto no dokk.db: redefinir a senha ou o 2FA de
// alguém é fronteira de segurança e não existe pela API. O painel em
// execução vê a versão nova dos usuários (os dois lados gravam em transação),
// e as sessões e os tokens do usuário caem na hora.
func (c *cli) user(_ context.Context, args []string) int {
	fs := c.flags("user")
	data := fs.String("data", defaultDataDir, "")
	pos, _, err := parse(fs, args, 2)
	if err != nil || len(pos) != 2 || !knownSub("user", pos[0]) {
		return c.usage("user", err)
	}
	a, err := newAuth(*data)
	if err != nil {
		return c.fail("Não consegui ler os usuários de "+*data, err)
	}
	u := a.byEmail(strings.ToLower(strings.TrimSpace(pos[1])))
	if u == nil {
		return c.fail("Usuário não encontrado", fmt.Errorf("ninguém com o e-mail %s em %s", pos[1], *data))
	}
	// Os tokens antigos deixam de valer (a chave do usuário muda) e saem do arquivo.
	if a.tokens, err = loadTokens(*data); err != nil {
		return c.fail("Não consegui ler os tokens de "+*data, err)
	}
	if pos[0] == "reset-2fa" {
		if err := a.reset2FA(u.ID); err != nil {
			return c.fail("Não consegui gravar o usuário", err)
		}
		c.ui().Success("2FA de %s removido (TOTP, chaves de segurança e códigos de recuperação); sessões e tokens dele foram encerrados", c.err.bold(u.Email))
		return 0
	}
	temp := base64.RawURLEncoding.EncodeToString(randomBytes(12))
	if _, err := a.setPassword(u.ID, temp); err != nil {
		return c.fail("Não consegui gravar a senha nova", err)
	}
	c.ui().Success("Senha de %s redefinida; sessões e tokens dele foram encerrados", c.err.bold(u.Email))
	fmt.Fprintln(c.stderr, "   senha temporária (troque em Configurações depois de entrar):")
	fmt.Fprintln(c.stdout, temp)
	return 0
}

// proxy mostra ou troca a lista de proxies confiáveis do painel.
func (c *cli) proxy(ctx context.Context, args []string) int {
	fs := c.flags("proxy")
	asJSON := fs.Bool("json", false, "")
	var paths []string
	fs.Func("path", "", func(v string) error { paths = append(paths, v); return nil })
	pos, _, err := parse(fs, args, -1)
	if err != nil || len(pos) < 1 || !knownSub("proxy", pos[0]) || (pos[0] == "show" && len(pos) != 1) {
		return c.usage("proxy", err)
	}
	if pos[0] == "body-limit" {
		return c.bodyLimit(ctx, pos[1:], *asJSON)
	}
	if pos[0] == "access-log" {
		return c.accessLogCmd(ctx, pos[1:], paths, *asJSON)
	}
	if len(paths) > 0 {
		return c.usage("proxy", errors.New("--path só vale em access-log"))
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	var list []string
	if pos[0] == "set" {
		list, err = cl.SetTrustedProxies(ctx, pos[1:])
	} else {
		list, err = cl.TrustedProxies(ctx)
	}
	if err != nil {
		return c.fail("Não consegui "+map[string]string{"show": "ler", "set": "gravar"}[pos[0]]+" os proxies confiáveis", err)
	}
	if *asJSON {
		return c.printJSON(map[string][]string{"trusted": list})
	}
	what := strings.Join(list, " ")
	if what == "" {
		what = "(nenhum: X-Forwarded-* ignorados)"
	}
	if pos[0] == "set" {
		c.ui().Success("proxies confiáveis: %s", c.err.accent(what))
	} else {
		fmt.Fprintln(c.stdout, what)
	}
	return 0
}

// bodyLimit: `dokk proxy body-limit <app> <tamanho> | show <app> | remove <app>`.
func (c *cli) bodyLimit(ctx context.Context, pos []string, asJSON bool) int {
	verb, app, size := "set", "", ""
	switch {
	case len(pos) == 2 && (pos[0] == "show" || pos[0] == "remove"):
		verb, app = pos[0], pos[1]
	case len(pos) == 2:
		app, size = pos[0], pos[1]
	case len(pos) == 3 && pos[0] == "set":
		app, size = pos[1], pos[2]
	default:
		return c.usage("proxy", errors.New("body-limit <app> <tamanho> | show <app> | remove <app>"))
	}
	ref := swarm.Ref{App: app, Env: cmp.Or(c.env, swarm.DefaultEnv)}
	if !ref.Valid() {
		return c.usage("proxy", errors.New("app ou ambiente inválido"))
	}
	if verb == "set" {
		if _, err := swarm.ParseBodySize(size); err != nil {
			return c.usage("proxy", errors.New("tamanho inválido: de 1KB a 1TB, ex. 50MB"))
		}
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	var info swarm.BodyLimitInfo
	var err error
	switch verb {
	case "set":
		info, err = cl.SetBodyLimit(ctx, app, size)
	case "remove":
		info, err = cl.RemoveBodyLimit(ctx, app)
	default:
		info, err = cl.ShowBodyLimit(ctx, app)
	}
	if err != nil {
		return c.fail("Não consegui "+map[string]string{"set": "gravar", "remove": "remover", "show": "ler"}[verb]+" o limite de corpo de "+c.target(app), err)
	}
	if asJSON {
		return c.printJSON(info)
	}
	what := "sem limite (padrão do Caddy)"
	if info.Enabled {
		what = info.Size + " (" + strconv.FormatInt(info.Bytes, 10) + " bytes); acima disso, 413"
	}
	if verb == "show" {
		fmt.Fprintln(c.stdout, what)
	} else {
		c.ui().Success("limite de corpo de %s: %s", c.err.bold(c.target(app)), c.err.accent(what))
	}
	return 0
}

// accessLogCmd: `dokk proxy access-log <app> on [--path P…] | off | show`.
func (c *cli) accessLogCmd(ctx context.Context, pos, paths []string, asJSON bool) int {
	if len(pos) != 2 || (pos[1] != "on" && pos[1] != "off" && pos[1] != "show") || (pos[1] != "on" && len(paths) > 0) {
		return c.usage("proxy", errors.New("access-log <app> on [--path <caminho>…] | off | show"))
	}
	app, verb := pos[0], pos[1]
	if !(swarm.Ref{App: app, Env: cmp.Or(c.env, swarm.DefaultEnv)}).Valid() {
		return c.usage("proxy", errors.New("app ou ambiente inválido"))
	}
	for _, p := range paths {
		if !swarm.ValidMTLSPath(p) {
			return c.usage("proxy", fmt.Errorf("caminho inválido %q: comece com / (sem *, %%, espaço)", p))
		}
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	var info swarm.AccessLogInfo
	var err error
	switch verb {
	case "on":
		info, err = cl.SetAccessLog(ctx, app, paths)
	case "off":
		info, err = cl.RemoveAccessLog(ctx, app)
	default:
		info, err = cl.ShowAccessLog(ctx, app)
	}
	if err != nil {
		return c.fail("Não consegui mexer no log de acesso de "+c.target(app), err)
	}
	if asJSON {
		return c.printJSON(info)
	}
	fmt.Fprintln(c.stdout, accessLogText(info))
	return 0
}

// accessLogText: o estado do log de acesso em uma linha (CLI e MCP).
func accessLogText(info swarm.AccessLogInfo) string {
	switch {
	case !info.Enabled:
		return "log de acesso: desligado"
	case len(info.Paths) == 0:
		return "log de acesso: ligado (a app toda)"
	}
	return "log de acesso: ligado em " + strings.Join(info.Paths, " ")
}

// config lê e grava a config desta máquina. O builder efetivo segue
// --builder > DOKK_BUILDER > config.json > auto.
func (c *cli) config(ctx context.Context, args []string) int {
	fs := c.flags("config")
	asJSON := fs.Bool("json", false, "")
	pos, _, err := parse(fs, args, 3)
	if err != nil || len(pos) == 0 || !knownSub("config", pos[0]) {
		return c.usage("config", err)
	}
	uc, err := client.LoadUserConfig()
	if err != nil {
		return c.fail("Não consegui ler a config", err)
	}
	switch action := pos[0]; {
	case action == "list" && len(pos) == 1:
		value, source, err := client.BuilderSetting("")
		if err != nil {
			return c.fail("Não consegui ler a config", err)
		}
		b, derr := client.ResolveBuilder(ctx, c.runnerOrExec(), "")
		eff := b.Kind
		if derr != nil {
			eff = "nenhum (" + derr.Error() + ")"
		} else if b.Bin != b.Kind {
			eff += " (" + b.Bin + ")"
		}
		if *asJSON {
			return c.printJSON(map[string]any{"builder": map[string]string{"value": value, "source": source, "effective": eff}})
		}
		c.out.table(c.stdout, []string{"chave", "valor", "origem", "efetivo"}, [][]cell{{plain("builder"), {text: value, style: c.out.bold}, {text: source, style: c.out.muted}, plain(eff)}})
		return 0
	case action == "get" && len(pos) == 2:
		v, err := uc.Get(pos[1])
		if err != nil {
			return c.fail("Chave inválida", err)
		}
		if *asJSON {
			return c.printJSON(map[string]string{pos[1]: v})
		}
		fmt.Fprintln(c.stdout, v)
		return 0
	case action == "set" && len(pos) == 3:
		if err := uc.Set(pos[1], pos[2]); err != nil {
			return c.fail("Valor inválido", err)
		}
	case action == "unset" && len(pos) == 2:
		if err := uc.Set(pos[1], ""); err != nil {
			return c.fail("Chave inválida", err)
		}
	default:
		return c.usage("config", nil)
	}
	if err := client.SaveUserConfig(uc); err != nil {
		return c.fail("Não consegui gravar a config", err)
	}
	p, _ := client.UserConfigPath()
	fmt.Fprintf(c.stderr, " %s %s %s\n", c.err.statusMark("healthy"), pos[1], c.err.muted("gravado em "+p))
	return 0
}

func (c *cli) runnerOrExec() client.Runner {
	if c.runner != nil {
		return c.runner
	}
	return client.ExecRunner{}
}

func (c *cli) buildLog(ctx context.Context, args []string) int {
	fs := c.flags("build-log")
	asJSON := fs.Bool("json", false, "")
	pos, _, err := parse(fs, args, 2)
	if err != nil || len(pos) != 2 {
		return c.usage("build-log", err)
	}
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	log, err := cl.BuildLog(ctx, pos[0], pos[1])
	if err != nil {
		return c.fail("Não consegui ler o log do build "+pos[1], err)
	}
	if *asJSON {
		return c.printJSON(map[string]string{"app": pos[0], "id": pos[1], "log": log})
	}
	fmt.Fprint(c.stdout, log)
	return 0
}

func (c *cli) release(ctx context.Context, args []string) int {
	fs := c.flags("release")
	var o client.ReleaseOptions
	fs.StringVar(&o.App, "app", "", "")
	fs.StringVar(&o.Bump, "bump", "", "")
	fs.StringVar(&o.Version, "version", "", "")
	fs.StringVar(&o.Notes, "notes", "", "")
	fs.BoolVar(&o.Install, "install", false, "")
	fs.BoolVar(&o.Prerelease, "prerelease", false, "")
	fs.StringVar(&o.Image, "image", "", "")
	fs.StringVar(&o.Platform, "platform", "linux/amd64", "")
	fs.StringVar(&o.Builder, "builder", "", "")
	asJSON := fs.Bool("json", false, "")
	hf := addHookFlags(fs)
	pos, _, err := parse(fs, args, 1)
	if err == nil && o.App == "" && len(pos) == 1 {
		o.App, pos = pos[0], nil
	}
	if err != nil || o.App == "" || len(pos) > 0 {
		return c.usage("release", err)
	}
	o.Dir = *hf.dir
	iopts, ok := c.installOptions(o.App, hf)
	if !ok {
		return 1
	}
	o.Config, o.SkipHooks, o.Hooks = iopts.Config, iopts.SkipHooks, c.hooks
	cl, ok := c.connect()
	if !ok {
		return 1
	}
	u := c.ui()
	u.Header("release", c.target(o.App)+" · "+cl.URL)
	o.Reporter, o.Runner, o.PollInterval = u, c.runner, c.poll
	res, err := cl.Release(ctx, o)
	if res.Tag != "" {
		status := c.err.muted("○") + " release criada (sem install)"
		switch {
		case err != nil:
			status = c.err.bad("✗ falhou")
		case res.Installed:
			status = c.err.statusMark("healthy") + " instalada · healthy"
		}
		rows := [][2]string{{"app", o.App}, {"versão", c.err.bold(res.Tag)}, {"imagem", res.Image}}
		if res.SHA != "" {
			rows = append(rows, [2]string{"commit", res.SHA})
		}
		if res.URL != "" {
			rows = append(rows, [2]string{"release", c.err.accent(res.URL)})
		}
		rows = append(rows, [2]string{"status", status})
		fmt.Fprintln(c.stderr)
		c.err.box(c.stderr, "release "+res.Tag, rows)
	}
	if err != nil {
		return c.fail("Release falhou", err)
	}
	if *asJSON {
		c.printJSON(res)
	}
	fmt.Fprintln(c.stderr)
	return 0
}
