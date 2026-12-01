package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"

	"dokk/client"
	"dokk/swarm"
)

// `dokk mcp`: servidor MCP por stdio (JSON-RPC 2.0, uma mensagem por linha)
// que expõe a API do dokk como tools. stdout é só do protocolo: logs e o
// output do build vão para stderr e, quando o cliente manda progressToken,
// também como notifications/progress.

const mcpProtocolVersion = "2025-06-18"

func runMCP(args []string) int {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "-help") {
		fmt.Fprintln(os.Stderr, "uso: dokk mcp   (servidor MCP por stdio; usa `dokk login` ou DOKK_URL/DOKK_TOKEN)")
		return 0
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	c, err := client.FromEnv()
	if err != nil {
		fmt.Fprintln(os.Stderr, "dokk mcp:", err)
	}
	s := &mcpServer{client: c, clientErr: err, out: os.Stdout, log: os.Stderr, open: openBrowser}
	if err := s.serve(ctx, os.Stdin); err != nil {
		fmt.Fprintln(os.Stderr, "dokk mcp:", err)
		return 1
	}
	return 0
}

type mcpServer struct {
	client    *client.Client
	clientErr error
	runner    client.Runner     // nil = comandos reais
	hooks     client.HookRunner // nil = sh -c de verdade
	open      func(string) error
	out       io.Writer
	log       io.Writer

	mu  sync.Mutex // serializa escritas em out
	cmu sync.Mutex // protege client/clientErr (a tool login troca)
	wg  sync.WaitGroup
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (s *mcpServer) send(v any) {
	b, _ := json.Marshal(v)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out.Write(append(b, '\n'))
}

func (s *mcpServer) reply(id json.RawMessage, result any, err *rpcError) {
	m := map[string]any{"jsonrpc": "2.0", "id": id}
	if err != nil {
		m["error"] = err
	} else {
		m["result"] = result
	}
	s.send(m)
}

func (s *mcpServer) serve(ctx context.Context, in io.Reader) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64*1024), 16<<20)
	defer s.wg.Wait()
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			s.reply(json.RawMessage("null"), nil, &rpcError{-32700, "parse error"})
			continue
		}
		isNotification := len(req.ID) == 0
		switch req.Method {
		case "initialize":
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			json.Unmarshal(req.Params, &p)
			pv := p.ProtocolVersion
			if pv == "" {
				pv = mcpProtocolVersion
			}
			s.reply(req.ID, map[string]any{
				"protocolVersion": pv,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "dokk", "version": version},
				"instructions":    mcpInstructions,
			}, nil)
		case "ping":
			s.reply(req.ID, map[string]any{}, nil)
		case "tools/list":
			s.reply(req.ID, map[string]any{"tools": mcpTools}, nil)
		case "tools/call":
			// Em paralelo: um build longo não trava ping nem outras chamadas.
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				s.reply(req.ID, s.call(ctx, req.Params), nil)
			}()
		default:
			if !isNotification {
				s.reply(req.ID, nil, &rpcError{-32601, "method not found: " + req.Method})
			}
		}
	}
	return sc.Err()
}

func schema(props map[string]any, required ...string) map[string]any {
	m := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		m["required"] = required
	}
	return m
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

// mcpInstructions vai no initialize: o agente recebe o fluxo sem precisar
// ler o README (mesmo conteúdo de site/llms.txt, resumido).
const mcpInstructions = `dokk: painel de apps em Docker Swarm (um nó) com Caddy. Estas ferramentas falam com um painel remoto; o build roda NESTA máquina.

Antes de tudo: sem credencial, as ferramentas pedem login. Chame login {url} (abre o navegador; o usuário autoriza) ou peça ao usuário para rodar "dokk login <url>".

Conceitos:
- Tudo é uma app: um site, uma API, um worker. Um banco de dados também é uma app, com volume e sem domínio. create_app {name, image?, port?, env?, variables?} cria. Toda app e todo ambiente nascem SEM domínio (nada exposto, Caddy fora da rede); quem precisa de endereço ganha um depois, com set_domains. Um banco ou worker simplesmente nunca recebe domínio.
- Ambientes: cada app tem um ou mais ambientes (prod, qa, staging...). Toda tool de app aceita env; sem ele vale prod. Um ambiente tem imagem, variáveis, domínios e histórico próprios. list_envs / create_env / remove_env. Se o ambiente não existe, o erro lista os que a app tem.
- Redes: apps só se alcançam quando estão numa mesma rede (list_networks, create_network, connect_network {network, app, env?}). Dentro da rede, o nome DNS de cada uma é <app>-<env>, ex. db-prod.
- HTTPS: automático, pelo Caddy, para todo domínio da app (set_domains). Certificado próprio (wildcard, CA interna): set_cert {app, env?, cert_file, key_file} instala, show_cert mostra tipo, domínios, emissor e validade, remove_cert volta ao automático; é o mesmo que "dokk certs" rodado no servidor. O par é validado (chave do certificado, cobre os domínios do ambiente, não venceu) e a chave nunca é devolvida. Prefira cert_file/key_file (caminhos nesta máquina) a colar a chave na conversa.
- Logs: o painel guarda em disco o log de cada ambiente, com horário, imagem e task de cada linha, então app_logs mostra também as versões anteriores (antes de um deploy, rollback, restart ou troca de variável); before pagina para trás. A retenção é por ambiente: 14d e 200MB por padrão, o que estourar primeiro (logs_policy_show / logs_policy_set {app?, env?, max_age?, max_size?} / logs_policy_reset; sem app é o padrão global; é o mesmo que "dokk logs policy" rodado no servidor). Renomear a app leva os logs; remover a app ou o ambiente apaga os dele.
- Deploy sem downtime: numa app no ar e SEM volume, toda mudança que recria o container (install, rollback, restart, variável, rede) primeiro sobe a versão nova como uma cópia temporária ao lado da atual (duas instâncias durante o teste e a troca). Ela precisa ficar de pé 30 s e, com domínio, abrir a porta; se falha, sai e a versão no ar NÃO é tocada (o erro e o histórico dizem o motivo; o log dela aparece em app_logs com slot "candidate"). Se passa e há domínio, o Caddy manda o tráfego para ela enquanto o serviço troca para a mesma imagem e volta quando a task nova escuta a porta (medido: 0 requisições perdidas, GET e POST); uma conexão longa (download, WebSocket, SSE) aberta nela ainda aberta 5 s depois da volta cai quando ela sai. Sem domínio, a troca é direta. Fora da troca, uma app caída dá 502 depois de 5 s.
- Volumes: set_mounts {app, env?, mounts:["host:/caminho[:ro]"]} troca a lista inteira e recria o container. App COM volume não tem cópia de teste: atualiza parando antes (dois processos nunca escrevem o mesmo dado), com alguns segundos fora do ar a cada deploy, restart ou troca de variável.
- Variáveis: o painel espera o rollout de toda mudança. App no ar que não sobe com o valor novo: erro, o valor NÃO fica e a versão no ar não é tocada. App que já estava caída: o valor fica gravado mesmo que ela continue caída (dá para consertar uma variável por vez). App parada: o valor fica gravado sem ser testado e vale no próximo start.
- Paridade: tudo que a CLI dokk faz tem tool aqui (as exceções são só o que é desta máquina: logout/whoami, version, help; e "dokk user reset-password" e "dokk user reset-2fa", que só rodam no servidor).
- Parâmetro desconhecido é erro (ex.: environment no lugar de env): nada é aplicado. Toda resposta de escrita diz o ambiente em que agiu.
- Proxy reverso: o painel só lê X-Forwarded-For/-Host/-Proto de requisições vindas de um proxy listado (proxy_show / proxy_set {trusted:[ip|cidr]}, só admin; é o mesmo que "dokk proxy"). Sem nenhum, usa o endereço da conexão e o Host. Liste só o proxy, nunca uma faixa de clientes, e só com pedido explícito do usuário.
- Log de acesso do proxy (opcional, por ambiente): set_access_log {app, env?, paths?} (operar a app) liga, remove_access_log desliga, show_access_log mostra, app_access_log {app, env?, paths?, lines?, before?} lê (ver a app; também app_logs com access:true). Cada linha: hora do FIM da resposta, IP da conexão, método, caminho SEM query, status, ms, bytes, X-Client-Verify e subject (com mTLS); nunca corpo, cabeçalhos nem query. Os 403 do mTLS e os 413 do limite de corpo entram; handshake TLS que falha não. Entrega de melhor esforço (o Caddy escreve num arquivo com rotação de 10 MiB e guarda 4 rodados, e o painel o lê: painel parado não atrasa o site e as linhas esperam nos arquivos, só o que o Caddy apagou antes de o painel ler se perde, uns 50 MB); mesma retenção dos logs da app (muito acesso empurra as linhas de log da app para fora mais cedo). Só com pedido do usuário.
- Limite de corpo (set_body_limit {app, env?, size}, show_body_limit, remove_body_limit; é o \"dokk proxy body-limit\"; precisa de operar a app): acima do limite o proxy responde 413. Só com pedido do usuário.\n- mTLS por caminho (certificado de cliente, só admin): set_mtls {app, env?, ca_file, paths?, cn?, subject?}, show_mtls, remove_mtls; é o mesmo que "dokk mtls" rodado no servidor. O ambiente passa a aceitar certificado de cliente de forma opcional; os paths exigem um válido da CA (e o CN ou subject dado), senão o proxy responde 403 e nada chega à app. A app recebe X-Client-Verify (SUCCESS ou NONE; FAILED nunca chega, porque um certificado inválido derruba o handshake) e X-Client-S-DN, só do proxy: em TODA app o proxy apaga esses cabeçalhos do cliente. Sem pedido do usuário, não ligue nem mude.
- Permissões: as tools agem como o usuário dono do token. Admin pode tudo; membro só enxerga as apps liberadas para ele, em ver (status, logs, versões) ou operar (também deploy, start/stop/restart, exec, domínios, porta). "app not found" (404) pode ser uma app que existe mas não foi liberada para este usuário; 403 é permissão insuficiente (ou tool só de admin: criar/remover app, ambiente, rede, volume, certificado, política de logs, proxies confiáveis). Não insista: diga ao usuário qual permissão falta. O token também tem um escopo (níveis read/operate/admin e apps), escolhido no login: o efetivo é escopo ∩ permissões do dono, com os mesmos 404/403. 429 = limite de requisições por minuto: espere o Retry-After. Uma linha AVISO no resultado (token antigo que vai expirar) deve ser repassada ao usuário, com a data. Tokens de API manuais (para CI) não podem ser criados por aqui nem pela CLI: só o usuário os cria no painel, em Configurações → Tokens de API (exceção de propósito à paridade); se ele pedir um, diga onde. Listar e revogar tokens vale pelas tools token_list/token_revoke. GET /api/session mostra o escopo e o papel já cortados por ele.

Fluxo de release:
1. list_apps / app_status para achar a app e ver a imagem atual.
2. list_releases para ver as versões (a instalada vem marcada).
3. create_release {app, dir, bump?|version?, install?}: dir é o caminho absoluto do repositório. O commit precisa estar no remoto (faça push antes). Na branch padrão a versão é estável (bump, padrão patch); em outra branch é uma versão por hash, publicada como prerelease, e bump é recusado.
4. install_release {app, tag, dir} ou rollback_release {app, version?|version_id?, dir} para trocar a versão instalada. Esperam até healthy. version é uma tag do registry; version_id é um deploy do histórico do ambiente (list_versions).

Regras:
- Não crie release, não instale, não mude domínios, porta, volumes, certificado, mTLS, redes, ambientes nem a retenção dos logs sem o usuário pedir. Prefira confirmar app, ambiente e versão antes de mexer em prod.
- remove_env apaga o ambiente inteiro: só com pedido explícito do usuário, e confirm precisa ser "<app>-<env>". Os volumes nomeados e a pasta <dados>/storage/<app> (bind-mounts) FICAM no servidor (os dados não são apagados); para apagar: docker volume rm <nome> e rm -r /var/lib/dokk/storage/<app>, no servidor.
- skip_hooks: NUNCA use sem o usuário pedir explicitamente, e só vale com confirm igual ao nome da app. Os hooks do dokk.yml (ex. backup antes do install) rodam nesta máquina, nunca no servidor.
- exec roda DENTRO do container da app, não no host. mode "run" sobe um container descartável.
- Builder (docker buildx, podman ou auto) é desta máquina: config {action:get|set|unset, key:"builder"}. Login no registry é da máquina (docker login / podman login); o erro diz o comando.
- Erros dizem o próximo passo; leia antes de tentar de novo.

Referência completa: https://eduardotorresdev.github.io/dokk/llms.txt`

// envProp entra em toda tool de app.
var envProp = str("ambiente da app (padrão prod)")

// appSchema é o schema das tools de app: app + env + extras; app é sempre
// obrigatório.
func appSchema(extra map[string]any, required ...string) map[string]any {
	props := map[string]any{"app": str("nome da app"), "env": envProp}
	for k, v := range extra {
		props[k] = v
	}
	return schema(props, append([]string{"app"}, required...)...)
}

// logPolicyProps: nas tools de política a app é opcional (sem ela, o global).
func logPolicyProps(extra map[string]any) map[string]any {
	props := map[string]any{"app": str("nome da app (vazio: o padrão global)"), "env": envProp}
	for k, v := range extra {
		props[k] = v
	}
	return props
}

var skipHooksProp = map[string]any{"type": "boolean", "description": "NUNCA use sem o usuário pedir explicitamente: pula os hooks pre-install/post-install do dokk.yml (ex. o backup antes do install). Exige confirm com o nome da app."}

// skipConfirmProp é a confirmação do skip_hooks (o --yes da CLI).
var skipConfirmProp = str("só com skip_hooks: precisa ser exatamente o nome da app, depois de o usuário pedir para pular os hooks")

var hooksDirProp = str("diretório do repositório, para achar o dokk.yml com os hooks (absoluto; padrão: o cwd do servidor MCP)")

var mcpTools = []map[string]any{
	{"name": "list_apps", "description": "Lista as apps com status dos checks.", "inputSchema": schema(map[string]any{})},
	{"name": "create_app", "description": "Cria uma app (ambiente env, padrão prod). Com image o painel já dispara o primeiro deploy em segundo plano (acompanhe com app_status); sem image a app nasce parada. As variáveis são gravadas antes do deploy, sem serem testadas. Nasce sem domínio (sem site no Caddy, Caddy fora da rede dela): para expor, chame set_domains depois; banco e worker ficam assim.", "inputSchema": schema(map[string]any{
		"name":      str("nome da app: minúsculas, dígitos e hífen"),
		"image":     str("imagem do primeiro deploy, ex. postgres:17 (opcional)"),
		"port":      map[string]any{"type": "integer", "description": "porta do container (1 a 65535; opcional)"},
		"env":       str("ambiente a criar (padrão: prod)"),
		"variables": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "variáveis de ambiente, ex. {\"POSTGRES_PASSWORD\": \"...\"}"},
	}, "name")},
	{"name": "app_status", "description": "Detalhe de um ambiente da app: imagem atual, checks, processos e a ação em andamento.", "inputSchema": appSchema(nil)},
	{"name": "list_releases", "description": "Releases do repositório vinculado à app, no GitHub ou no GitLab (maior versão primeiro).", "inputSchema": appSchema(nil)},
	{"name": "list_versions", "description": "Histórico de deploys do ambiente (o atual vem marcado). O id de cada linha é o version_id do rollback_release.", "inputSchema": appSchema(nil)},
	{"name": "create_release", "description": "Calcula a versão (máximo entre as tags git e as do registry; fora da branch padrão, versão por hash e prerelease), confere que o commit está no remoto, faz build+push da imagem (linux/amd64, build do dokk.yml), cria a tag e a release no repositório vinculado (GitHub ou GitLab) e opcionalmente instala até ficar healthy, com os hooks do dokk.yml.", "inputSchema": appSchema(map[string]any{
		"bump":       map[string]any{"type": "string", "enum": []string{"patch", "minor", "major"}, "description": "incremento semver (padrão patch)"},
		"version":    str("versão explícita, ex. 1.4.0 (ganha de bump)"),
		"dir":        str("diretório do repositório com o Dockerfile (absoluto)"),
		"notes":      str("notas da release"),
		"install":    map[string]any{"type": "boolean", "description": "instalar no ambiente (env) e esperar healthy"},
		"prerelease": map[string]any{"type": "boolean"},
		"builder":    str("builder desta vez: docker, podman, auto ou caminho do binário (padrão: DOKK_BUILDER > config da máquina > auto)"),
		"skip_hooks": skipHooksProp,
		"confirm":    skipConfirmProp,
		"image":      str("repositório da imagem, sem tag (padrão: o da imagem atual da app)"),
		"platform":   str("plataforma do build (padrão linux/amd64)"),
	}, "dir")},
	{"name": "install_release", "description": "Instala uma tag da imagem da app e espera ficar healthy. Roda os hooks do dokk.yml (pre-install/post-install) nesta máquina; um pre-install com erro aborta sem tocar na app.", "inputSchema": appSchema(map[string]any{"tag": str("tag da release ou da imagem, ex. v1.4.0, back@1.17.1 ou 1.17.1"), "dir": hooksDirProp, "skip_hooks": skipHooksProp, "confirm": skipConfirmProp}, "tag")},
	{"name": "rollback_release", "description": "Volta o ambiente para uma versão anterior: version (tag do registry), version_id (um deploy do histórico, de list_versions) ou, sem nenhum dos dois, a maior versão estável do registry menor que a atual. Passa pelos hooks do dokk.yml com ACTION=rollback.", "inputSchema": appSchema(map[string]any{"version": str("versão/tag de destino (opcional)"), "version_id": str("id de um deploy do histórico do ambiente, de list_versions (opcional; não combine com version)"), "dir": hooksDirProp, "skip_hooks": skipHooksProp, "confirm": skipConfirmProp})},
	{"name": "build_log", "description": "Log de um build/deploy da app.", "inputSchema": appSchema(map[string]any{"id": str("id do build")}, "id")},
	{"name": "app_logs", "description": "Últimas linhas do log de runtime do ambiente. O log é persistido pelo painel: inclui as versões anteriores da app (antes de um deploy, rollback, restart ou troca de variável). Cada linha traz horário, imagem e task ([imagem slot.task]) de quem a escreveu. Para ver mais para trás, repita com before = o cursor devolvido no fim.", "inputSchema": appSchema(map[string]any{"lines": map[string]any{"type": "integer", "description": "quantas linhas (padrão 200)"}, "before": str("cursor devolvido pela chamada anterior: traz as linhas mais antigas que ele"), "access": map[string]any{"type": "boolean", "description": "true: o log de ACESSO do proxy (uma linha por requisição) em vez do log da app; o mesmo que app_access_log"}, "paths": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "com access: só os caminhos que começam por um destes prefixos"}})},
	{"name": "logs_policy_show", "description": "Política de retenção dos logs persistidos: idade e tamanho máximos por ambiente (o que estourar primeiro; padrão 14d e 200MB). Sem app, o padrão global; com app (+env), a política em vigor naquele ambiente.", "inputSchema": schema(logPolicyProps(nil))},
	{"name": "logs_policy_set", "description": "Muda a retenção dos logs: sem app, o padrão global; com app (+env), só daquele ambiente. Passe max_age, max_size ou os dois; o que não vier fica como está. Linhas além do limite são apagadas na limpeza seguinte. Só com pedido explícito do usuário.", "inputSchema": schema(logPolicyProps(map[string]any{"max_age": str("idade máxima, ex. 14d, 36h, 90m (mínimo 1m)"), "max_size": str("tamanho máximo por ambiente, ex. 200MB, 1GB (mínimo 1MB)")}))},
	{"name": "logs_policy_reset", "description": "Tira a política própria do ambiente (volta a seguir o padrão global) ou, sem app, volta o padrão global para 14d e 200MB. Só com pedido explícito do usuário.", "inputSchema": schema(logPolicyProps(nil))},
	{"name": "start_app", "description": "Inicia a app e espera ficar healthy.", "inputSchema": appSchema(nil)},
	{"name": "stop_app", "description": "Para a app e espera a ação terminar.", "inputSchema": appSchema(nil)},
	{"name": "restart_app", "description": "Reinicia a app e espera ficar healthy.", "inputSchema": appSchema(nil)},
	{"name": "exec", "description": "Roda um comando DENTRO DO CONTAINER da app (não no servidor/host). mode \"enter\" (padrão) entra num container em execução; \"run\" sobe um container novo e descartável da imagem da app. Uma string é executada com sh -c; uma lista vira o argv direto.", "inputSchema": appSchema(map[string]any{
		"command": map[string]any{"description": "comando: string (via sh -c) ou lista de argumentos", "anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}},
		"mode":    map[string]any{"type": "string", "enum": []string{"enter", "run"}, "description": "enter (padrão) ou run"},
		"process": str("tipo de processo, ex. web (padrão: o do servidor)"),
	}, "command")},
	{"name": "proxy_show", "description": "Proxies reversos em que o painel confia (só admin): IPs/CIDRs de onde os cabeçalhos X-Forwarded-For/-Host/-Proto valem. Vazio = o painel ignora esses cabeçalhos e usa o endereço da conexão e o Host.", "inputSchema": schema(nil)},
	{"name": "proxy_set", "description": "Troca a lista inteira de proxies confiáveis (só admin; lista vazia = nenhum). Ponha só o endereço do proxy reverso que fica na frente do painel: de um endereço na lista, qualquer um forja o IP do cliente, o endereço público (links, WebAuthn) e o cookie Secure. Só com pedido explícito do usuário.", "inputSchema": schema(map[string]any{"trusted": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "todos os IPs ou CIDRs confiáveis, ex. [\"172.18.0.0/16\"]"}}, "trusted")},
	{"name": "token_list", "description": "Lista os tokens de API do usuário (para CI, usados em DOKK_TOKEN): id, nome, escopo e validade. Token sem escopo é de antes da atualização e para de valer 7 dias depois dela.", "inputSchema": schema(nil)},
	{"name": "token_revoke", "description": "Revoga (apaga) um token de API do usuário pelo id (token_list). Vale na hora. Só com pedido explícito do usuário.", "inputSchema": schema(map[string]any{"id": str("id do token")}, "id")},
	{"name": "github_link", "description": "Vincula a app a um repositório do GitHub (owner/repo) que a GitHub App já enxerga (basta operar a app). Um repositório que já é de outra app dá 409 (só admin força, force:true). Se a App não está instalada nele, o erro traz o endereço para instalá-la ou adicionar o repositório: peça ao usuário para abri-lo (ou para usar o botão \"Conectar GitHub\" da app no painel) e tente de novo.", "inputSchema": appSchema(map[string]any{"repo": str("owner/repo"), "force": map[string]any{"type": "boolean", "description": "só admin: vincular mesmo que o repositório já seja de outra app (sem isso, 409)"}}, "repo")},
	{"name": "rate_limit_show", "description": "Limite de requisições por minuto por token de API ou sessão do login (só admin; padrão 300). Acima dele a API responde 429 com Retry-After.", "inputSchema": schema(nil)},
	{"name": "rate_limit_set", "description": "Troca o limite de requisições por minuto por token (só admin; de 10 a 100000). Só com pedido explícito do usuário.", "inputSchema": schema(map[string]any{"per_minute": map[string]any{"type": "integer", "description": "requisições por minuto por token"}}, "per_minute")},
	{"name": "app_access_log", "description": "Log de ACESSO do proxy do ambiente (uma linha por requisição: hora do fim da resposta, IP da conexão, método, caminho sem query, status, duração, bytes da resposta, X-Client-Verify e subject do certificado de cliente). Só existe se foi ligado com set_access_log. Inclui os 403 do mTLS e os 413 do limite de corpo; não inclui handshake TLS que falhou (não há requisição HTTP). Para ver mais para trás, repita com before = o cursor devolvido no fim.", "inputSchema": appSchema(map[string]any{"lines": map[string]any{"type": "integer", "description": "quantas linhas (padrão 200, no máximo 1000)"}, "before": str("cursor devolvido pela chamada anterior"), "paths": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "só os caminhos que começam por um destes prefixos, ex. [\"/api/pagamentos/\"]"}})},
	{"name": "set_access_log", "description": "Liga o log de acesso do proxy no ambiente (precisa de operar a app). Com paths, só registra os caminhos que começam por um deles; sem paths, a app toda. Nunca grava corpo, cabeçalhos (Authorization, Cookie…) nem a query string. Fica no logs.db com a mesma retenção dos logs (muito tráfego empurra as linhas de log da app para fora mais cedo). Entrega de melhor esforço (arquivos com rotação lidos pelo painel; só o que o Caddy apagou antes de o painel ler se perde). Só com pedido do usuário.", "inputSchema": appSchema(map[string]any{"paths": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "prefixos de caminho a registrar (vazio: a app toda)"}})},
	{"name": "show_access_log", "description": "Se o log de acesso do ambiente está ligado e em quais caminhos.", "inputSchema": appSchema(nil)},
	{"name": "remove_access_log", "description": "Desliga o log de acesso (o Caddyfile deixa de ter a diretiva de log; as linhas já gravadas ficam até a retenção).", "inputSchema": appSchema(nil)},
	{"name": "set_body_limit", "description": "Define o limite de corpo das requisições do ambiente (precisa de operar a app): acima dele o proxy responde 413 e, quando o tamanho vem no Content-Length, a app nem recebe o pedido (num envio em pedaços a app recebe os primeiros bytes antes do corte). Unidades binárias: 50MB = 52428800 bytes; de 1KB a 1TB. Sem limite configurado o Caddy não impõe nenhum. Não mude sem o usuário pedir.", "inputSchema": appSchema(map[string]any{"size": str("tamanho, ex. \"50MB\", \"512KB\", \"2GB\"")}, "size")},
	{"name": "show_body_limit", "description": "Limite de corpo das requisições do ambiente (e o padrão sem configuração: nenhum limite).", "inputSchema": appSchema(nil)},
	{"name": "remove_body_limit", "description": "Remove o limite de corpo do ambiente: volta ao padrão do Caddy (sem limite).", "inputSchema": appSchema(nil)},
	{"name": "set_domains", "description": "Troca a lista de domínios do ambiente (lista vazia tira todos). O HTTPS de cada domínio é automático, pelo Caddy; o DNS precisa apontar para o servidor.", "inputSchema": appSchema(map[string]any{"domains": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "todos os domínios do ambiente, ex. [\"app.example.com\"]"}}, "domains")},
	{"name": "set_port_timeout", "description": "Define o prazo que a porta do ambiente tem para abrir num deploy (padrão 30s; segundos inteiros de 5s a 300s, ex. 90s para uma JVM que demora a subir). Só o prazo: nada é reiniciado.", "inputSchema": appSchema(map[string]any{"timeout": str("prazo, ex. \"90s\" ou \"2m\"")}, "timeout")},
	{"name": "set_port", "description": "Define a porta do container que recebe o tráfego dos domínios. Sem porta configurada, uma app com domínio recebe na 80 e o deploy reprova uma versão que não escuta nela.", "inputSchema": appSchema(map[string]any{"port": map[string]any{"type": "integer", "description": "porta do container (1 a 65535)"}}, "port")},
	{"name": "set_mounts", "description": "Troca a lista de volumes do ambiente (lista vazia tira todos) e espera o container ser recriado. Cada item é host:/caminho/no/container[:ro]; host é um caminho absoluto no servidor ou o nome de um volume Docker.", "inputSchema": appSchema(map[string]any{"mounts": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "todos os volumes do ambiente, ex. [\"pgdata:/var/lib/postgresql/data\", \"/srv/conf:/etc/app:ro\"]"}}, "mounts")},
	{"name": "set_cert", "description": "Instala um certificado próprio no ambiente (no lugar do automático do Caddy). O painel recusa par trocado, certificado que não cobre os domínios do ambiente, que ainda não vale ou vencido. Use cert_file e key_file (caminhos dos arquivos PEM nesta máquina): assim a chave privada não passa pela conversa. cert/key com o conteúdo existem só para quando não há arquivo, e a chave colada fica no histórico do agente. A chave vai só no corpo da requisição e nunca é devolvida.", "inputSchema": appSchema(map[string]any{
		"cert_file": str("caminho absoluto do certificado PEM (cadeia completa) nesta máquina"),
		"key_file":  str("caminho absoluto da chave privada PEM nesta máquina"),
		"cert":      str("conteúdo PEM do certificado (em vez de cert_file)"),
		"key":       str("conteúdo PEM da chave privada (evite: prefira key_file, que não expõe a chave na conversa)"),
	})},
	{"name": "remove_cert", "description": "Remove o certificado próprio: o ambiente volta ao certificado automático do Caddy (o DNS dos domínios precisa apontar para o servidor).", "inputSchema": appSchema(nil)},
	{"name": "show_cert", "description": "Certificado do ambiente: tipo (auto ou custom), domínios, emissor e validade. Nunca mostra a chave.", "inputSchema": appSchema(nil)},
	{"name": "set_mtls", "description": "Liga o mTLS por caminho no ambiente (só admin): o site passa a aceitar certificado de cliente de forma OPCIONAL (quem não manda continua acessando), e os caminhos em paths exigem um certificado válido da CA, com filtro opcional de CN exato (cn) ou de subject (subject, forma RFC 2253 como X-Client-S-DN, ex. CN=api.webhook.bb.com.br,O=Banco do Brasil). Sem certificado bom num caminho de paths: 403 do proxy e nada chega à app. A app recebe X-Client-Verify (SUCCESS ou NONE) e X-Client-S-DN (subject), definidos só pelo proxy (o que o cliente mandar nesses cabeçalhos é apagado em toda app). Um certificado inválido derruba o handshake TLS: FAILED nunca chega. A CA (PEM com uma ou mais CAs, cadeia intermediária aceita; validada inteira, sem verify depth) vai só no corpo, nunca na URL; prefira ca_file (caminho nesta máquina). Chave privada no arquivo é recusada.", "inputSchema": appSchema(map[string]any{
		"ca_file": str("caminho absoluto do PEM da CA de cliente nesta máquina"),
		"ca":      str("conteúdo PEM da CA de cliente (em vez de ca_file)"),
		"paths":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "prefixos de caminho que exigem certificado, ex. [\"/api/pagamentos/\"] (prefixo de texto, como o location do nginx; sem *, % ou espaço)"},
		"cn":      str("só aceita este CN exato nos caminhos (alternativa a subject)"),
		"subject": str("só aceita este subject exato nos caminhos, forma RFC 2253 (alternativa a cn)"),
	})},
	{"name": "remove_mtls", "description": "Desliga o mTLS do ambiente (só admin): o site volta a não pedir certificado de cliente. Os cabeçalhos X-Client-* do cliente continuam sendo apagados.", "inputSchema": appSchema(nil)},
	{"name": "show_mtls", "description": "Config de mTLS do ambiente: caminhos, filtro, CAs (assunto e validade) e os valores que a app pode receber em X-Client-Verify.", "inputSchema": appSchema(nil)},
	{"name": "list_envs", "description": "Lista os ambientes da app.", "inputSchema": schema(map[string]any{"app": str("nome da app")}, "app")},
	{"name": "create_env", "description": "Cria um ambiente na app (sem deploy: instale uma versão nele depois, com env; sem domínio: set_domains depois, se precisar).", "inputSchema": schema(map[string]any{"app": str("nome da app"), "env": str("nome do ambiente novo: minúsculas e dígitos, até 16")}, "app", "env")},
	{"name": "remove_env", "description": "APAGA um ambiente da app (container, variáveis, histórico e logs guardados). Os volumes nomeados e a pasta <dados>/storage/<app> ficam no servidor, com os dados; para apagar, docker volume rm <nome> e rm -r /var/lib/dokk/storage/<app> no servidor. Só com pedido explícito do usuário.", "inputSchema": schema(map[string]any{"app": str("nome da app"), "env": str("ambiente a apagar"), "confirm": str("precisa ser exatamente <app>-<env>, ex. web-qa")}, "app", "env", "confirm")},
	{"name": "list_networks", "description": "Lista as redes e os ambientes ligados a cada uma (como <app>-<env>, o nome DNS dentro da rede).", "inputSchema": schema(map[string]any{})},
	{"name": "create_network", "description": "Cria uma rede para apps se alcançarem.", "inputSchema": schema(map[string]any{"network": str("nome da rede")}, "network")},
	{"name": "remove_network", "description": "Remove uma rede sem apps ligadas (em uso, o erro diz quem está nela).", "inputSchema": schema(map[string]any{"network": str("nome da rede")}, "network")},
	{"name": "connect_network", "description": "Liga um ambiente da app a uma rede: ele passa a alcançar (e ser alcançado por) os outros da rede pelo nome <app>-<env>.", "inputSchema": schema(map[string]any{"network": str("nome da rede"), "app": str("nome da app"), "env": envProp}, "network", "app")},
	{"name": "disconnect_network", "description": "Desliga um ambiente da app de uma rede.", "inputSchema": schema(map[string]any{"network": str("nome da rede"), "app": str("nome da app"), "env": envProp}, "network", "app")},
	{"name": "config", "description": "Lê ou grava a config desta máquina (~/.config/dokk/config.json, a mesma do `dokk config`). Hoje só a chave builder: auto (docker com buildx, senão podman), docker, podman ou o caminho de um binário.", "inputSchema": schema(map[string]any{
		"action": map[string]any{"type": "string", "enum": []string{"get", "set", "unset"}},
		"key":    map[string]any{"type": "string", "enum": []string{"builder"}},
		"value":  str("valor para set"),
	}, "action", "key")},
	{"name": "login", "description": "Faz login num painel dokk pelo navegador (OAuth) e grava a credencial em ~/.config/dokk/credentials.json. Necessário antes das outras tools quando não há DOKK_TOKEN.", "inputSchema": schema(map[string]any{"url": str("URL do painel, ex. https://dokk.example.com")}, "url")},
}

type toolArgs struct {
	App        string          `json:"app"`
	Bump       string          `json:"bump"`
	Version    string          `json:"version"`
	Dir        string          `json:"dir"`
	Notes      string          `json:"notes"`
	Install    bool            `json:"install"`
	Prerelease bool            `json:"prerelease"`
	Tag        string          `json:"tag"`
	ID         string          `json:"id"`
	URL        string          `json:"url"`
	Lines      int             `json:"lines"`
	Command    json.RawMessage `json:"command"`
	Mode       string          `json:"mode"`
	Process    string          `json:"process"`
	SkipHooks  bool            `json:"skip_hooks"`
	Builder    string          `json:"builder"`
	Action     string          `json:"action"`
	Key        string          `json:"key"`
	Value      string          `json:"value"`
	Env        string          `json:"env"`
	VersionID  string          `json:"version_id"`
	Confirm    string          `json:"confirm"`
	Network    string          `json:"network"`
	Domains    *[]string       `json:"domains"` // nil = não veio (lista vazia é válida)
	Port       int             `json:"port"`
	Timeout    string          `json:"timeout"`
	Mounts     *[]string       `json:"mounts"`
	Trusted    *[]string       `json:"trusted"`
	Cert       string          `json:"cert"`
	CertFile   string          `json:"cert_file"`
	CAFile     string          `json:"ca_file"`
	CA         string          `json:"ca"`
	Paths      []string        `json:"paths"`
	CN         string          `json:"cn"`
	Subject    string          `json:"subject"`
	Size       string          `json:"size"`
	Access     bool            `json:"access"`
	KeyFile    string          `json:"key_file"`
	Image      string          `json:"image"`
	Platform   string          `json:"platform"`

	Name      string            `json:"name"`
	Variables map[string]string `json:"variables"`
	Before    string            `json:"before"`
	MaxAge    string            `json:"max_age"`
	MaxSize   string            `json:"max_size"`
	PerMinute int               `json:"per_minute"`
	Repo      string            `json:"repo"`
	Force     bool              `json:"force"`
}

// commandArgv aceita "ls -la" (via sh -c) ou ["ls","-la"].
func commandArgv(raw json.RawMessage) ([]string, error) {
	var list []string
	if json.Unmarshal(raw, &list) == nil && len(list) > 0 {
		return list, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
		return []string{"sh", "-c", s}, nil
	}
	return nil, fmt.Errorf("parâmetro obrigatório: command (string ou lista)")
}

// toolText é a resposta da tool: sempre texto limpo, sem ANSI.
func toolText(text string, isErr bool) map[string]any {
	return map[string]any{"content": []map[string]any{{"type": "text", "text": client.StripANSI(text)}}, "isError": isErr}
}

// toolErr: uma frase com o erro e o que fazer a seguir.
func toolErr(what string, err error) map[string]any {
	msg := client.StripANSI(err.Error())
	if what != "" {
		msg = what + ": " + msg
	}
	msg = strings.TrimSuffix(msg, ".") + "."
	if h := mcpHint(err); h != "" {
		msg += " " + h
	}
	return toolText(msg, true)
}

func mcpHint(err error) string {
	switch client.Advise(err) {
	case client.AdviceLogin:
		return "Chame a tool login com a url do painel."
	case client.AdviceBadToken:
		return "O token foi recusado: chame a tool login de novo."
	case client.AdviceAppNotFound:
		return "Confira o nome da app com list_apps."
	case client.AdviceBusy:
		return "Já há uma ação em andamento; acompanhe com app_status e tente depois."
	case client.AdviceTagExists:
		return "Use outra versão (version) ou outro bump."
	case client.AdvicePush:
		return "Faça git push do commit e chame create_release de novo."
	case client.AdviceLinkRepo:
		return "Peça ao usuário para vincular o repositório (GitHub ou GitLab) à app no painel e conferir a conexão em Configurações."
	case client.AdviceImage:
		return "Essa app não faz deploy por imagem; não dá para criar release por aqui."
	case client.AdviceUnreachable:
		return "O painel não respondeu; confira a URL ou se ele está no ar."
	case client.AdviceEnvNotFound:
		return "Ambientes disponíveis: " + strings.Join(client.AvailableEnvs(err), ", ") + ". Passe um deles em env."
	}
	return ""
}

// progressWriter repassa cada linha (sem ANSI) para stderr e, com token,
// como notifications/progress.
type progressWriter struct {
	s     *mcpServer
	token json.RawMessage
	mu    sync.Mutex
	n     int
	buf   []byte
}

func (w *progressWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := strings.IndexByte(string(w.buf), '\n')
		if i < 0 {
			break
		}
		line := strings.TrimSpace(client.StripANSI(string(w.buf[:i])))
		w.buf = w.buf[i+1:]
		if line == "" {
			continue
		}
		fmt.Fprintln(w.s.log, line)
		if len(w.token) == 0 {
			continue
		}
		w.n++
		w.s.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/progress", "params": map[string]any{
			"progressToken": w.token, "progress": w.n, "message": line,
		}})
	}
	return len(p), nil
}

func (w *progressWriter) note(msg string) { fmt.Fprintln(w, msg) }

// plainTerm: as mesmas tabelas da CLI, sem cor nem limite de largura.
var plainTerm = term{}

func (s *mcpServer) call(ctx context.Context, raw json.RawMessage) (res map[string]any) {
	// Token antigo (sem escopo): o aviso do painel vai junto do resultado.
	var used *client.Client
	defer func() {
		if used == nil || res == nil {
			return
		}
		if w := used.Warning(); w != "" {
			if c, ok := res["content"].([]map[string]any); ok {
				res["content"] = append(c, map[string]any{"type": "text", "text": "AVISO: " + w})
			}
		}
	}()
	var p struct {
		Name      string                     `json:"name"`
		Arguments map[string]json.RawMessage `json:"arguments"`
		Meta      struct {
			ProgressToken json.RawMessage `json:"progressToken"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return toolText("Argumentos inválidos: "+err.Error()+".", true)
	}
	// Parâmetro que a tool não tem é erro, nunca ignorado: "environment" no
	// lugar de "env" mudaria prod calado.
	if known := toolProps(p.Name); known != nil {
		for k := range p.Arguments {
			if _, ok := known[k]; !ok {
				names := make([]string, 0, len(known))
				for n := range known {
					names = append(names, n)
				}
				sort.Strings(names)
				return toolText(fmt.Sprintf("Parâmetro desconhecido em %s: %q. Nada foi feito. Parâmetros aceitos: %s.", p.Name, k, strings.Join(names, ", ")), true)
			}
		}
	}
	var a toolArgs
	if b, _ := json.Marshal(p.Arguments); len(p.Arguments) > 0 {
		if err := json.Unmarshal(b, &a); err != nil {
			return toolText("Argumentos inválidos: "+err.Error()+".", true)
		}
	}
	pw := &progressWriter{s: s, token: p.Meta.ProgressToken}
	if p.Name == "login" {
		return s.login(ctx, a.URL, pw)
	}
	if p.Name == "config" {
		return s.config(ctx, a)
	}
	s.cmu.Lock()
	c, cerr := s.client, s.clientErr
	s.cmu.Unlock()
	used = c
	if c == nil {
		if cerr == nil {
			cerr = client.ErrNotLoggedIn
		}
		return toolErr("", cerr)
	}
	need := func(fields ...string) map[string]any {
		vals := map[string]string{"app": a.App, "dir": a.Dir, "tag": a.Tag, "id": a.ID, "env": a.Env, "network": a.Network}
		for _, f := range fields {
			if vals[f] == "" {
				return toolText("Parâmetro obrigatório: "+f+".", true)
			}
		}
		return nil
	}
	// As tools de app falam com o ambiente pedido; c.WithEnv("") é a app.
	c = c.WithEnv(a.Env)
	// on é onde a tool agiu: toda resposta de escrita diz o ambiente.
	on := a.App + "/" + cmp.Or(a.Env, swarm.DefaultEnv)
	var b strings.Builder
	switch p.Name {
	case "list_apps":
		apps, err := c.Apps(ctx)
		if err != nil {
			return toolErr("não consegui listar as apps", err)
		}
		if len(apps) == 0 {
			return toolText("Nenhuma app.", false)
		}
		sort.Slice(apps, func(i, j int) bool { return apps[i].Name < apps[j].Name })
		plainTerm.table(&b, []string{"app", "status", "imagem", "url"}, appRows(plainTerm, apps))
		return toolText(b.String(), false)
	case "create_app":
		if a.Name == "" {
			return toolText("Parâmetro obrigatório: name.", true)
		}
		if err := c.CreateApp(ctx, a.Env, client.NewApp{Name: a.Name, Image: a.Image, Port: a.Port, Variables: a.Variables}); err != nil {
			return toolErr("não consegui criar a app "+a.Name, err)
		}
		msg := fmt.Sprintf("App %s criada no ambiente %s, sem domínio (set_domains para expor)", a.Name, cmp.Or(a.Env, "prod"))
		if a.Image != "" {
			return toolText(msg+". Primeiro deploy de "+a.Image+" disparado: acompanhe com app_status.", false)
		}
		return toolText(msg+" (sem deploy).", false)
	case "app_status":
		if r := need("app"); r != nil {
			return r
		}
		st, err := c.Status(ctx, a.App)
		if err != nil {
			return toolErr("não consegui ler "+a.App, err)
		}
		fmt.Fprintf(&b, "app: %s\n", st.App.Name)
		for _, r := range statusRows(plainTerm, st) {
			fmt.Fprintf(&b, "%s: %s\n", r[0], r[1])
		}
		return toolText(b.String(), false)
	case "list_releases":
		if r := need("app"); r != nil {
			return r
		}
		l, err := c.Releases(ctx, a.App)
		if err != nil {
			return toolErr("não consegui listar as releases de "+a.App, err)
		}
		if len(l.Releases) == 0 {
			return toolText("Nenhuma release de "+a.App+".", false)
		}
		plainTerm.table(&b, []string{"", "tag", "data", "commit", "url"}, releaseRows(plainTerm, l))
		if l.Current != "" {
			fmt.Fprintf(&b, "\n● = instalada (%s)\n", l.Current)
		}
		return toolText(b.String(), false)
	case "create_release":
		if r := need("app", "dir"); r != nil {
			return r
		}
		cfg, err := client.FindConfig(a.Dir)
		if err != nil {
			return toolErr("dokk.yml inválido", err)
		}
		if err := skipHooksConfirmed(a, cfg); err != nil {
			return toolErr("", err)
		}
		res, err := c.Release(ctx, client.ReleaseOptions{
			App: a.App, Bump: a.Bump, Version: a.Version, Dir: a.Dir, Notes: a.Notes,
			Install: a.Install, Prerelease: a.Prerelease, Reporter: client.PlainReporter{W: pw}, Runner: s.runner,
			Config: cfg, SkipHooks: a.SkipHooks, Hooks: s.hooks, Builder: a.Builder, Image: a.Image, Platform: a.Platform,
		})
		if err != nil {
			return toolErr("release falhou", err)
		}
		fmt.Fprintf(&b, "Release %s criada.\nimagem: %s\ncommit: %s\nurl: %s\n", res.Tag, res.Image, res.SHA, res.URL)
		if res.Installed {
			fmt.Fprintf(&b, "Instalada em %s e healthy.\n", on)
		}
		return toolText(b.String(), false)
	case "install_release":
		if r := need("app", "tag"); r != nil {
			return r
		}
		o, err := s.installOptions(a, pw)
		if err != nil {
			return toolErr("dokk.yml inválido", err)
		}
		if err := skipHooksConfirmed(a, o.Config); err != nil {
			return toolErr("", err)
		}
		r, err := c.InstallTag(ctx, a.Tag, o)
		if err != nil {
			return toolErr("install em "+on+" falhou", err)
		}
		return toolText(installText(r, on), false)
	case "rollback_release":
		if r := need("app"); r != nil {
			return r
		}
		o, err := s.installOptions(a, pw)
		if err != nil {
			return toolErr("dokk.yml inválido", err)
		}
		if err := skipHooksConfirmed(a, o.Config); err != nil {
			return toolErr("", err)
		}
		if a.Version != "" && a.VersionID != "" {
			return toolText("Passe version ou version_id, não os dois.", true)
		}
		var r client.InstallResult
		if a.VersionID != "" {
			r, err = c.RollbackVersion(ctx, a.VersionID, o)
		} else {
			r, err = c.Rollback(ctx, a.Version, o)
		}
		if err != nil {
			return toolErr("rollback em "+on+" falhou", err)
		}
		return toolText(installText(r, on), false)
	case "build_log":
		if r := need("app", "id"); r != nil {
			return r
		}
		log, err := c.BuildLog(ctx, a.App, a.ID)
		if err != nil {
			return toolErr("não consegui ler o log do build "+a.ID, err)
		}
		return toolText(log, false)
	case "app_logs":
		if r := need("app"); r != nil {
			return r
		}
		if a.Access {
			return mcpAccessLog(ctx, c, a.App, a.Paths, a.Lines, a.Before)
		}
		view, err := c.Logs(ctx, a.App, a.Lines, a.Before)
		if err != nil {
			return toolErr("não consegui ler os logs de "+a.App, err)
		}
		if len(view.Lines) == 0 && view.Truncated == "" {
			return toolText("Sem linhas de log.", false)
		}
		text := client.FormatLogs(view.Lines)
		if view.Before != "" {
			text += "\nHá linhas mais antigas: repita com before=" + view.Before + "\n"
		} else if view.Truncated != "" {
			text += "\n" + logsTruncated(view.Truncated) + "\n"
		}
		return toolText(text, false)
	case "app_access_log":
		if r := need("app"); r != nil {
			return r
		}
		return mcpAccessLog(ctx, c, a.App, a.Paths, a.Lines, a.Before)
	case "set_access_log", "show_access_log", "remove_access_log":
		if r := need("app"); r != nil {
			return r
		}
		var info swarm.AccessLogInfo
		var err error
		switch p.Name {
		case "set_access_log":
			info, err = c.SetAccessLog(ctx, a.App, a.Paths)
		case "remove_access_log":
			info, err = c.RemoveAccessLog(ctx, a.App)
		default:
			info, err = c.ShowAccessLog(ctx, a.App)
		}
		if err != nil {
			return toolErr("log de acesso de "+on+" falhou", err)
		}
		return toolText(accessLogText(info)+"\n", false)
	case "logs_policy_show", "logs_policy_set", "logs_policy_reset":
		if a.App == "" && a.Env != "" {
			return toolText("env só vale com app.", true)
		}
		var info swarm.LogPolicyInfo
		var err error
		switch p.Name {
		case "logs_policy_set":
			if a.MaxAge == "" && a.MaxSize == "" {
				return toolText("Parâmetros obrigatórios: max_age, max_size ou os dois.", true)
			}
			info, err = c.SetLogPolicy(ctx, a.App, a.MaxAge, a.MaxSize)
		case "logs_policy_reset":
			info, err = c.ResetLogPolicy(ctx, a.App)
		default:
			info, err = c.LogPolicy(ctx, a.App)
		}
		scope := "padrão global"
		if a.App != "" {
			scope = a.App + "/" + cmp.Or(a.Env, "prod")
		}
		if err != nil {
			return toolErr("política de logs ("+scope+")", err)
		}
		fmt.Fprintf(&b, "retenção dos logs · %s\n", scope)
		for _, row := range logPolicyRows(info, a.App == "") {
			fmt.Fprintf(&b, "%s: %s\n", row[0], row[1])
		}
		return toolText(b.String(), false)
	case "start_app", "stop_app", "restart_app":
		if r := need("app"); r != nil {
			return r
		}
		action := strings.TrimSuffix(p.Name, "_app")
		if err := c.AppAction(ctx, a.App, action, 0, pw.note); err != nil {
			return toolErr(action+" de "+on+" falhou", err)
		}
		final := "healthy"
		if action == "stop" {
			final = "parada"
		}
		return toolText(fmt.Sprintf("%s de %s concluído (%s).", action, on, final), false)
	case "exec":
		if r := need("app"); r != nil {
			return r
		}
		argv, err := commandArgv(a.Command)
		if err != nil {
			return toolText(err.Error()+".", true)
		}
		res, err := c.Exec(ctx, a.App, client.ExecRequest{Cmd: argv, Mode: a.Mode, Process: a.Process})
		if err != nil {
			return toolErr("exec em "+on+" falhou", err)
		}
		return toolText(fmt.Sprintf("%s: exit code %d\n%s", on, res.ExitCode, res.Output), false)
	case "list_versions":
		if r := need("app"); r != nil {
			return r
		}
		l, err := c.Versions(ctx, a.App)
		if err != nil {
			return toolErr("não consegui listar as versões de "+a.App, err)
		}
		if len(l) == 0 {
			return toolText("Nenhuma versão no histórico de "+a.App+".", false)
		}
		plainTerm.table(&b, []string{"", "id", "imagem", "data", "por"}, versionRows(plainTerm, l))
		b.WriteString("\n● = atual\n")
		return toolText(b.String(), false)
	case "token_list":
		l, err := c.Tokens(ctx)
		if err != nil {
			return toolErr("tokens", err)
		}
		if len(l) == 0 {
			return toolText("Nenhum token de API.\n", false)
		}
		var b strings.Builder
		for _, t := range l {
			fmt.Fprintf(&b, "%s  %s  %s  expira %s\n", t.ID, t.Name, scopeText(t.Scope), t.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC"))
		}
		return toolText(b.String(), false)
	case "token_revoke":
		if a.ID == "" {
			return toolText("Parâmetro obrigatório: id.", true)
		}
		if err := c.RevokeToken(ctx, a.ID); err != nil {
			return toolErr("revogando o token", err)
		}
		return toolText("Token "+a.ID+" revogado.\n", false)
	case "github_link":
		if a.App == "" || a.Repo == "" {
			return toolText("Parâmetros obrigatórios: app e repo.", true)
		}
		l, err := c.LinkGitHub(ctx, a.App, a.Repo, a.Force)
		if err != nil {
			return toolErr("vinculando o repositório", err)
		}
		return toolText(fmt.Sprintf("%s vinculada a %s (GitHub).\n", a.App, l.Repo), false)
	case "rate_limit_show", "rate_limit_set":
		var n int
		var err error
		if p.Name == "rate_limit_set" {
			if a.PerMinute == 0 {
				return toolText("Parâmetro obrigatório: per_minute.", true)
			}
			n, err = c.SetRateLimit(ctx, a.PerMinute)
		} else {
			n, err = c.RateLimit(ctx)
		}
		if err != nil {
			return toolErr("limite de requisições", err)
		}
		return toolText(fmt.Sprintf("limite: %d requisições por minuto por token\n", n), false)
	case "proxy_show", "proxy_set":
		var list []string
		var err error
		if p.Name == "proxy_set" {
			if a.Trusted == nil {
				return toolText("Parâmetro obrigatório: trusted.", true)
			}
			list, err = c.SetTrustedProxies(ctx, *a.Trusted)
		} else {
			list, err = c.TrustedProxies(ctx)
		}
		if err != nil {
			return toolErr("proxies confiáveis", err)
		}
		if len(list) == 0 {
			return toolText("proxies confiáveis: nenhum (X-Forwarded-* ignorados)\n", false)
		}
		return toolText("proxies confiáveis: "+strings.Join(list, " ")+"\n", false)
	case "set_body_limit", "show_body_limit", "remove_body_limit":
		if r := need("app"); r != nil {
			return r
		}
		var info swarm.BodyLimitInfo
		var err error
		switch p.Name {
		case "set_body_limit":
			if a.Size == "" {
				return toolText("Parâmetro obrigatório: size.", true)
			}
			info, err = c.SetBodyLimit(ctx, a.App, a.Size)
		case "remove_body_limit":
			info, err = c.RemoveBodyLimit(ctx, a.App)
		default:
			info, err = c.ShowBodyLimit(ctx, a.App)
		}
		if err != nil {
			return toolErr("limite de corpo de "+on+" falhou", err)
		}
		if !info.Enabled {
			return toolText(fmt.Sprintf("limite de corpo de %s-%s: nenhum (padrão do Caddy)\n", a.App, cmp.Or(a.Env, "prod")), false)
		}
		return toolText(fmt.Sprintf("limite de corpo de %s-%s: %s (%d bytes); acima disso, 413\n", a.App, cmp.Or(a.Env, "prod"), info.Size, info.Bytes), false)
	case "set_domains":
		if r := need("app"); r != nil {
			return r
		}
		if a.Domains == nil {
			return toolText("Parâmetro obrigatório: domains.", true)
		}
		if err := c.SetDomains(ctx, a.App, *a.Domains); err != nil {
			return toolErr("não consegui gravar os domínios de "+on, err)
		}
		return toolText(fmt.Sprintf("Domínios de %s: %s.", on, cmp.Or(strings.Join(*a.Domains, ", "), "nenhum")), false)
	case "set_port_timeout":
		if r := need("app"); r != nil {
			return r
		}
		if _, err := swarm.ParseProbeWindow(a.Timeout); err != nil {
			return toolText("Parâmetro timeout inválido: segundos inteiros de 5s a 300s (ex. 90s, 2m). Nada foi feito.", true)
		}
		if err := c.SetPortTimeout(ctx, a.App, a.Timeout); err != nil {
			return toolErr("não consegui gravar o prazo da porta de "+on, err)
		}
		return toolText(fmt.Sprintf("Prazo da porta de %s: %s.", on, a.Timeout), false)
	case "set_port":
		if r := need("app"); r != nil {
			return r
		}
		if a.Port < 1 || a.Port > 65535 {
			return toolText("Parâmetro obrigatório: port (1 a 65535).", true)
		}
		if err := c.SetPort(ctx, a.App, a.Port); err != nil {
			return toolErr("não consegui gravar a porta de "+on, err)
		}
		return toolText(fmt.Sprintf("Porta de %s: %d.", on, a.Port), false)
	case "set_mounts":
		if r := need("app"); r != nil {
			return r
		}
		if a.Mounts == nil {
			return toolText("Parâmetro obrigatório: mounts.", true)
		}
		var mounts []swarm.Mount
		for _, v := range *a.Mounts {
			m, err := parseMount(v)
			if err != nil {
				return toolText(err.Error()+".", true)
			}
			mounts = append(mounts, m)
		}
		if err := c.SetMounts(ctx, a.App, mounts); err != nil {
			return toolErr("não consegui gravar os volumes de "+on, err)
		}
		return toolText(fmt.Sprintf("Volumes de %s: %s.", on, cmp.Or(strings.Join(*a.Mounts, ", "), "nenhum")), false)
	case "set_cert", "remove_cert", "show_cert":
		if r := need("app"); r != nil {
			return r
		}
		var ssl swarm.SSL
		var err error
		switch p.Name {
		case "set_cert":
			// A chave nunca entra em texto de resposta: os erros daqui só
			// citam o caminho; os do painel, o motivo.
			crt, key := []byte(a.Cert), []byte(a.Key)
			if a.CertFile != "" {
				if crt, err = os.ReadFile(a.CertFile); err != nil {
					return toolErr("não consegui ler o certificado", err)
				}
			}
			if a.KeyFile != "" {
				if key, err = os.ReadFile(a.KeyFile); err != nil {
					return toolErr("não consegui ler a chave", err)
				}
			}
			if len(crt) == 0 || len(key) == 0 {
				return toolText("Parâmetros obrigatórios: cert_file e key_file (ou cert e key).", true)
			}
			ssl, err = c.SetCert(ctx, a.App, crt, key)
		case "remove_cert":
			ssl, err = c.RemoveCert(ctx, a.App)
		default:
			ssl, err = c.ShowCert(ctx, a.App)
		}
		if err != nil {
			return toolErr(strings.TrimSuffix(p.Name, "_cert")+" do certificado de "+on+" falhou", err)
		}
		dash := func(v string) string { return cmp.Or(v, "—") }
		return toolText(fmt.Sprintf("certificado de %s-%s\ntipo: %s\ndomínios: %s\nemissor: %s\nvence: %s\n", a.App, cmp.Or(a.Env, "prod"), ssl.Kind, dash(strings.Join(ssl.Hostnames, " ")), dash(ssl.Issuer), dash(ssl.ExpiresAt)), false)
	case "set_mtls", "remove_mtls", "show_mtls":
		if r := need("app"); r != nil {
			return r
		}
		var info swarm.MTLSInfo
		var err error
		switch p.Name {
		case "set_mtls":
			ca := []byte(a.CA)
			if a.CAFile != "" {
				if ca, err = os.ReadFile(a.CAFile); err != nil {
					return toolErr("não consegui ler a CA", err)
				}
			}
			if len(ca) == 0 {
				return toolText("Parâmetro obrigatório: ca_file (ou ca).", true)
			}
			info, err = c.SetMTLS(ctx, a.App, string(ca), a.Paths, a.CN, a.Subject)
		case "remove_mtls":
			info, err = c.RemoveMTLS(ctx, a.App)
		default:
			info, err = c.ShowMTLS(ctx, a.App)
		}
		if err != nil {
			return toolErr(strings.TrimSuffix(p.Name, "_mtls")+" do mTLS de "+on+" falhou", err)
		}
		var rows strings.Builder
		for _, r := range mtlsRows(info) {
			fmt.Fprintf(&rows, "%s: %s\n", r[0], r[1])
		}
		return toolText(fmt.Sprintf("mTLS de %s-%s\n%s", a.App, cmp.Or(a.Env, "prod"), rows.String()), false)
	case "list_envs":
		if r := need("app"); r != nil {
			return r
		}
		envs, err := c.Envs(ctx, a.App)
		if err != nil {
			return toolErr("não consegui listar os ambientes de "+a.App, err)
		}
		return toolText("Ambientes de "+a.App+": "+strings.Join(envs, ", ")+".", false)
	case "create_env":
		if r := need("app", "env"); r != nil {
			return r
		}
		if err := c.CreateEnv(ctx, a.App, a.Env); err != nil {
			return toolErr("não consegui criar o ambiente "+a.Env, err)
		}
		return toolText(fmt.Sprintf("Ambiente %s criado em %s (sem deploy).", a.Env, a.App), false)
	case "remove_env":
		if r := need("app", "env"); r != nil {
			return r
		}
		if a.Confirm != a.App+"-"+a.Env {
			return toolText(fmt.Sprintf("confirm precisa ser %q. Só apague um ambiente com pedido explícito do usuário.", a.App+"-"+a.Env), true)
		}
		if err := c.RemoveEnv(ctx, a.App, a.Env); err != nil {
			return toolErr("não consegui remover o ambiente "+a.Env, err)
		}
		return toolText(fmt.Sprintf("Remoção do ambiente %s de %s iniciada. Os volumes nomeados e a pasta <dados>/storage/<app> ficam no servidor (docker volume rm <nome> e rm -r /var/lib/dokk/storage/<app> para apagar os dados).", a.Env, a.App), false)
	case "list_networks":
		l, err := c.Networks(ctx)
		if err != nil {
			return toolErr("não consegui listar as redes", err)
		}
		if len(l) == 0 {
			return toolText("Nenhuma rede.", false)
		}
		plainTerm.table(&b, []string{"rede", "apps"}, networkRows(plainTerm, l))
		return toolText(b.String(), false)
	case "create_network", "remove_network":
		if r := need("network"); r != nil {
			return r
		}
		do, done := c.CreateNetwork, "criada"
		if p.Name == "remove_network" {
			do, done = c.RemoveNetwork, "removida"
		}
		if err := do(ctx, a.Network); err != nil {
			return toolErr("rede "+a.Network, err)
		}
		return toolText(fmt.Sprintf("Rede %s %s.", a.Network, done), false)
	case "connect_network", "disconnect_network":
		if r := need("network", "app"); r != nil {
			return r
		}
		connect := p.Name == "connect_network"
		if err := c.NetworkAttach(ctx, a.Network, a.App, connect); err != nil {
			return toolErr(strings.TrimSuffix(p.Name, "_network")+" de "+on+" em "+a.Network+" falhou", err)
		}
		verb := "ligada à"
		if !connect {
			verb = "desligada da"
		}
		return toolText(fmt.Sprintf("%s-%s %s rede %s.", a.App, cmp.Or(a.Env, "prod"), verb, a.Network), false)
	}
	return toolText("Tool desconhecida: "+p.Name+". Veja tools/list.", true)
}

func (s *mcpServer) login(ctx context.Context, url string, pw *progressWriter) map[string]any {
	if url == "" {
		return toolText("Parâmetro obrigatório: url.", true)
	}
	c, err := client.LoginAndSave(ctx, client.LoginOptions{URL: url, Notify: func(u string) {
		fmt.Fprintf(pw, "Abra no navegador para autorizar: %s\n", u)
		if s.open != nil {
			s.open(u)
		}
	}})
	if err != nil {
		return toolErr("login falhou", err)
	}
	s.cmu.Lock()
	s.client, s.clientErr = c, nil
	s.cmu.Unlock()
	return toolText("Logado em "+c.URL+".", false)
}

// toolProps devolve os parâmetros do schema da tool (nil: tool desconhecida).
func toolProps(name string) map[string]any {
	for _, tl := range mcpTools {
		if tl["name"] == name {
			return tl["inputSchema"].(map[string]any)["properties"].(map[string]any)
		}
	}
	return nil
}

// skipHooksConfirmed é a mesma regra do --no-hooks da CLI: pular hooks que
// existem exige confirmação (aqui, confirm igual ao nome da app).
func skipHooksConfirmed(a toolArgs, cfg *client.Config) error {
	h := cfg.App(a.App).Hooks
	if a.SkipHooks && (h.PreInstall != "" || h.PostInstall != "") && a.Confirm != a.App {
		return fmt.Errorf("skip_hooks pularia os hooks de %s (pre-install: %q, post-install: %q): só com pedido explícito do usuário e confirm igual a %q", a.App, h.PreInstall, h.PostInstall, a.App)
	}
	return nil
}

// installOptions monta o install com os hooks do dokk.yml de a.Dir.
func (s *mcpServer) installOptions(a toolArgs, pw *progressWriter) (client.InstallOptions, error) {
	cfg, err := client.FindConfig(a.Dir)
	return client.InstallOptions{
		App: a.App, Config: cfg, SkipHooks: a.SkipHooks, Hooks: s.hooks,
		Reporter: client.PlainReporter{W: pw},
	}, err
}

func installText(r client.InstallResult, on string) string {
	from := r.FromVersion
	if from == "" {
		from = r.FromImage
	}
	t := fmt.Sprintf("%s: %s → %s, healthy.", on, from, r.Image)
	if r.Action == "rollback" {
		t = "Rollback de " + t
	}
	if r.HooksRun {
		t += " Hooks do dokk.yml ok."
	}
	return t
}

// config é a tool de config local (não precisa de login).
func (s *mcpServer) config(ctx context.Context, a toolArgs) map[string]any {
	uc, err := client.LoadUserConfig()
	if err != nil {
		return toolText("Não consegui ler a config: "+err.Error()+".", true)
	}
	if a.Key == "" {
		a.Key = "builder"
	}
	switch a.Action {
	case "get":
		if _, err := uc.Get(a.Key); err != nil {
			return toolText(err.Error()+".", true)
		}
		value, source, err := client.BuilderSetting("")
		if err != nil {
			return toolText(err.Error()+".", true)
		}
		run := s.runner
		if run == nil {
			run = client.ExecRunner{}
		}
		eff := "nenhum"
		if b, err := client.ResolveBuilder(ctx, run, ""); err == nil {
			eff = b.Kind + " (" + b.Bin + ")"
		}
		return toolText(fmt.Sprintf("builder: %s (origem: %s; efetivo: %s)", value, source, eff), false)
	case "set":
		if a.Value == "" {
			return toolText("Parâmetro obrigatório: value.", true)
		}
		if err := uc.Set(a.Key, a.Value); err != nil {
			return toolText(err.Error()+".", true)
		}
	case "unset":
		if err := uc.Set(a.Key, ""); err != nil {
			return toolText(err.Error()+".", true)
		}
	default:
		return toolText("action deve ser get, set ou unset.", true)
	}
	if err := client.SaveUserConfig(uc); err != nil {
		return toolText("Não consegui gravar a config: "+err.Error()+".", true)
	}
	p, _ := client.UserConfigPath()
	return toolText(fmt.Sprintf("%s gravado em %s.", a.Key, p), false)
}

// mcpAccessLog devolve as linhas do log de acesso como texto.
func mcpAccessLog(ctx context.Context, c *client.Client, app string, paths []string, lines int, before string) map[string]any {
	view, err := c.AccessLogs(ctx, app, paths, lines, before)
	if err != nil {
		return toolErr("não consegui ler o log de acesso de "+app, err)
	}
	if len(view.Lines) == 0 {
		return toolText("Sem linhas de log de acesso (o log está desligado, ou ainda não houve requisição).", false)
	}
	text := client.FormatAccess(view.Lines)
	if view.Before != "" {
		text += "\nHá linhas mais antigas: repita com before=" + view.Before + "\n"
	}
	return toolText(text, false)
}
