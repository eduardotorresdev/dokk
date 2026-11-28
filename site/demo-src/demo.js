// dokk · demo ao vivo. Roda ANTES do main.js e troca o servidor por uma
// simulação em memória: window.fetch e EventSource respondem a toda rota
// /api/* com o mesmo formato JSON do dokk (main.go, onboarding.go,
// registries.go, prefs.go, auth.go). Nenhuma requisição sai do navegador.
//
// Parâmetros da URL (todos opcionais):
//   view=home|app|onboarding|registries   tela inicial (padrão: home)
//   app=<nome>                            app aberta em view=app (padrão: shop-api)
//   tab=history|versions|logs|vars|settings  aba aberta em view=app
//   lang=en|es|pt-BR                      idioma da UI (padrão: en)
//   autoplay=1                            com view=onboarding: tour automático em loop
(() => {
    "use strict"

    const params = new URLSearchParams(location.search)
    const normLang = (s) => ({ pt: "pt-BR", es: "es", en: "en" })[String(s || "").trim().toLowerCase().split(/[-_]/)[0]] || ""
    let LANG = normLang(params.get("lang")) || "en"
    const VIEW = params.get("view") || "home"
    const START_APP = params.get("app") || "shop-api"
    const START_TAB = params.get("tab") || ""
    const AUTOPLAY = params.get("autoplay") === "1" && (VIEW === "onboarding" || VIEW === "new-app")

    // ---------- endereço ----------

    // Os arquivos são relativos à pasta da demo (/dokk/demo/ no Pages). Um
    // <base> fixo nessa pasta mantém isso depois que a URL do documento vira
    // "/" logo abaixo.
    const dir = location.href.replace(/[?#].*$/, "").replace(/[^/]*$/, "")
    const base = document.createElement("base")
    base.href = dir
    document.head.prepend(base)

    // O router do dokk lê location.pathname ("/", "/apps/x"...). Dentro do
    // iframe a URL passa a ser a rota do app; nada disso vira requisição (a
    // Navigation API intercepta) e ninguém recarrega o iframe.
    const ROUTES = {
        home: "/",
        app: `/apps/${encodeURIComponent(START_APP)}`,
        onboarding: "/onboarding",
        "new-app": "/onboarding",
        registries: "/registries",
    }
    history.replaceState(null, "", ROUTES[VIEW] || "/")

    // ---------- armazenamento ----------

    // Os iframes da landing dividem a mesma origem: cada um guarda as chaves
    // do dokk só em memória, para um idioma não vazar para o outro.
    const mem = new Map([["dokk:lang", LANG], ["dokk:app-count", "6"]])
    try {
        const P = Storage.prototype
        const get = P.getItem, set = P.setItem, del = P.removeItem
        const own = (k) => String(k).startsWith("dokk:")
        P.getItem = function (k) { return own(k) ? (mem.has(k) ? mem.get(k) : null) : get.call(this, k) }
        P.setItem = function (k, v) { return own(k) ? void mem.set(k, String(v)) : set.call(this, k, v) }
        P.removeItem = function (k) { return own(k) ? void mem.delete(k) : del.call(this, k) }
    } catch {}

    // ---------- utilitários ----------

    const SEC = 1000, MIN = 60 * SEC, HOUR = 60 * MIN, DAY = 24 * HOUR
    const GiB = 1024 ** 3
    const now = () => Date.now()
    const iso = (t) => new Date(t).toISOString()
    const rand = (a, b) => a + Math.random() * (b - a)
    const pick = (list) => list[Math.floor(Math.random() * list.length)]
    const clamp = (v, a, b) => Math.max(a, Math.min(b, v))
    const sleep = (ms) => new Promise((r) => setTimeout(r, ms))
    const hex = (n) => Array.from({ length: n }, () => "0123456789abcdef"[Math.floor(Math.random() * 16)]).join("")
    const DOMAIN = "example.com"

    // Mensagens de erro do servidor (i18n.go), no idioma ativo.
    const ERR = {
        en: { appNotFound: "app not found", actionRunning: "another action is already running on this app", invalidAppName: "invalid name: use lowercase letters, numbers and hyphens", invalidImage: "invalid image", appExists: "an app with this name already exists", alreadyDeployed: "the app is already deployed; change the version in the Versions tab", confirmMismatch: "confirmation does not match the app name", registryNotFound: "registry not found", invalidRegistryPassword: "invalid password or token", envNotFound: "environment %s not found (available: %s)", envExists: "the environment %s already exists", invalidEnvName: "invalid environment name: use 1 to 16 lowercase letters or numbers", envConfirmMismatch: "confirmation does not match: type %s", networkInUse: "the network %s is in use by %s", networkNotFound: "network %s not found", invalidNetworkName: "invalid network name: use lowercase letters, numbers and hyphens (no reserved or dokk- names)", versionNotFound: "version %s not found in this environment's history", invalidDomain: "invalid domain", invalidPort: "invalid port" },
        es: { appNotFound: "app no encontrada", actionRunning: "ya hay una acción en curso en esta app", invalidAppName: "nombre inválido: usa letras minúsculas, números y guiones", invalidImage: "imagen inválida", appExists: "ya existe una app con ese nombre", alreadyDeployed: "la app ya tiene un deploy; cambia la versión en la pestaña Versiones", confirmMismatch: "la confirmación no coincide con el nombre de la app", registryNotFound: "registry no encontrado", invalidRegistryPassword: "contraseña o token inválido", envNotFound: "entorno %s no encontrado (disponibles: %s)", envExists: "el entorno %s ya existe", invalidEnvName: "nombre de entorno inválido: usa de 1 a 16 letras minúsculas o números", envConfirmMismatch: "la confirmación no coincide: escribe %s", networkInUse: "la red %s está en uso por %s", networkNotFound: "red %s no encontrada", invalidNetworkName: "nombre de red inválido: usa letras minúsculas, números y guiones (sin nombres reservados ni dokk-)", versionNotFound: "versión %s no encontrada en el historial de este entorno", invalidDomain: "dominio inválido", invalidPort: "puerto inválido" },
        "pt-BR": { appNotFound: "app não encontrada", actionRunning: "já existe uma ação em andamento nesta app", invalidAppName: "nome inválido: use letras minúsculas, números e hífen", invalidImage: "imagem inválida", appExists: "já existe uma app com esse nome", alreadyDeployed: "a app já tem deploy; troque a versão pela aba Versões", confirmMismatch: "confirmação não confere com o nome da app", registryNotFound: "registry não encontrado", invalidRegistryPassword: "senha ou token inválido", envNotFound: "ambiente %s não encontrado (disponíveis: %s)", envExists: "o ambiente %s já existe", invalidEnvName: "nome de ambiente inválido: use de 1 a 16 letras minúsculas ou números", envConfirmMismatch: "confirmação não confere: digite %s", networkInUse: "a rede %s está em uso por %s", networkNotFound: "rede %s não encontrada", invalidNetworkName: "nome de rede inválido: use letras minúsculas, números e hífen (sem nomes reservados nem dokk-)", versionNotFound: "versão %s não encontrada no histórico deste ambiente", invalidDomain: "domínio inválido", invalidPort: "porta inválida" },
    }
    const err = (status, key, ...args) => ({ status, body: { error: ((ERR[LANG] || ERR.en)[key] || key).replace(/%s/g, () => args.shift()) } })

    const APP_NAME = /^[a-z0-9][a-z0-9-]*$/
    const ENV_NAME = /^[a-z0-9]{1,16}$/
    const DOMAIN_NAME = /^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$/
    const IMAGE = /^[a-z0-9][a-z0-9._\-/:@]*$/i
    const validImage = (s) => typeof s === "string" && IMAGE.test(s) && !s.endsWith(":") && !s.endsWith("/")
    const repoOf = (image) => image.split("@")[0].replace(/:[^/:]*$/, "")
    const tagOf = (image) => (image.split("@")[0].match(/:([^/:]+)$/) || [])[1] || "latest"

    // ---------- estado: apps ----------

    // Uma app de exemplo: o que o monitor do dokk montaria a partir dos
    // dados do docker/Swarm.
    const SEED = [
        {
            name: "shop-api", image: "ghcr.io/acme/api:1.8.2", domains: ["api.example.com"], procs: { web: 2 }, port: 5000,
            deployedAgo: 2 * HOUR + 14 * MIN, cpu: 7.5, mem: 6.1, kind: "api",
            env: { DATABASE_URL: "postgres://shop:9f2c7e1a@shop-db.internal:5432/shop", REDIS_URL: "redis://cache.internal:6379/0", JWT_SECRET: "c0ffee-5ecret-7d1a", LOG_LEVEL: "info", SENTRY_DSN: "https://4f1e@o12.ingest.sentry.io/77" },
            versions: ["1.8.2", "1.8.1", "1.8.0", "1.7.4", "1.7.3", "1.7.0", "1.6.2"],
            // Ambiente qa: mesma app, versão mais nova, domínio e variáveis próprios.
            qa: { image: "ghcr.io/acme/api:1.9.0-rc.1", domains: ["api-qa.example.com"], procs: { web: 1 }, deployedAgo: 38 * MIN, cpu: 1.9, mem: 2.4, env: { DATABASE_URL: "postgres://shop:1b7d0c3e@shop-db-qa.internal:5432/shop", LOG_LEVEL: "debug" }, versions: ["1.9.0-rc.1", "1.8.2", "1.8.1"] },
        },
        {
            name: "shop-web", image: "ghcr.io/acme/web:3.4.0", domains: ["store.example.com", "www.store.example.com"], procs: { web: 2 }, port: 3000,
            deployedAgo: 26 * HOUR, cpu: 4.2, mem: 5.3, kind: "web",
            env: { API_URL: "http://shop-api-prod:5000", NEXT_PUBLIC_SITE_URL: "https://store.example.com", NODE_ENV: "production" },
            services: [{ app: "shop-api", env: "prod", vars: ["API_URL"] }],
            versions: ["3.4.0", "3.3.2", "3.3.1", "3.3.0", "3.2.0"],
        },
        {
            name: "shop-worker", image: "ghcr.io/acme/worker:1.8.2", domains: [], procs: { web: 3 }, port: 0, publish: ["9090:9090"],
            deployedAgo: 2 * HOUR + 11 * MIN, cpu: 12.8, mem: 8.4, kind: "worker",
            env: { API_INTERNAL_URL: "http://shop-api-prod:5000", DATABASE_URL: "postgres://shop:9f2c7e1a@shop-db.internal:5432/shop", QUEUE_CONCURRENCY: "8" },
            services: [{ app: "shop-api", env: "prod", vars: ["API_INTERNAL_URL"] }],
            versions: ["1.8.2", "1.8.1", "1.8.0", "1.7.4"],
            blips: ["degraded"],
        },
        {
            name: "docs", image: "ghcr.io/acme/docs:2026.10.1", domains: ["docs.example.com"], procs: { web: 1 }, port: 80,
            deployedAgo: 3 * DAY + 5 * HOUR, cpu: 0.4, mem: 0.9, kind: "static",
            env: { GZIP: "on" },
            versions: ["2026.10.1", "2026.09.3", "2026.09.2", "2026.09.1"],
        },
        {
            name: "status-page", image: "louislam/uptime-kuma:1.23.13", domains: ["status.example.com"], procs: { web: 1 }, port: 3001,
            deployedAgo: 12 * DAY, cpu: 1.6, mem: 2.2, kind: "status",
            env: { UPTIME_KUMA_PORT: "3001", TZ: "UTC" },
            storage: [{ host: "/var/lib/dokk/storage/status-page/data", container: "/app/data", readonly: false }],
            versions: ["1.23.13", "1.23.12", "1.23.11", "1.23.10"],
        },
        {
            name: "grafana", image: "grafana/grafana:11.2.0", domains: ["grafana.example.com"], procs: { web: 1 }, port: 3000,
            deployedAgo: 6 * DAY + 3 * HOUR, cpu: 2.1, mem: 3.4, kind: "grafana",
            env: { GF_SERVER_ROOT_URL: "https://grafana.example.com", GF_SECURITY_ADMIN_PASSWORD: "s3cr3t-gr4f4n4" },
            storage: [{ host: "/var/lib/dokk/storage/grafana/data", container: "/var/lib/grafana", readonly: false }],
            versions: ["11.2.0", "11.1.4", "11.1.3", "11.0.1"],
        },
    ]

    const HISTORY_SIZE = 24
    const apps = new Map() // nome → app (o ambiente do topo: prod, ou o primeiro); os demais ficam em .others
    const envsOf = (a) => [a, ...a.others]
    const allEnvs = () => [...apps.values()].flatMap(envsOf)
    const service = (a) => `${a.name}-${a.envName}` // nome no DNS do Swarm
    // Redes do usuário: quem está na mesma rede se acha por <app>-<env>.
    let networks = [
        { name: "shop", apps: [{ app: "shop-api", env: "prod" }, { app: "shop-web", env: "prod" }, { app: "shop-worker", env: "prod" }] },
        { name: "shop-qa", apps: [{ app: "shop-api", env: "qa" }] },
        { name: "monitoring", apps: [{ app: "grafana", env: "prod" }, { app: "status-page", env: "prod" }] },
    ]
    const actions = new Map() // nome → Action (a última, como o actionLog do servidor)
    let buildSeq = 1000

    function makeApp(s) {
        const deployedAt = now() - s.deployedAgo
        const a = {
            name: s.name,
            envName: s.envName || "prod", // o ambiente; env são as variáveis
            others: [],
            publish: s.publish || [],
            image: s.image,
            deployed: true,
            deployedAt,
            createdAt: deployedAt - rand(5, 40) * DAY,
            domains: s.domains,
            procs: Object.fromEntries(Object.entries(s.procs).map(([k, n]) => [k, { running: n, total: n }])),
            port: s.port,
            status: "healthy",
            history: [],
            lastCheck: now() - rand(1, 9) * SEC,
            usage: { cpu: s.cpu, mem: s.mem, baseCpu: s.cpu, baseMem: s.mem },
            kind: s.kind,
            env: { ...(s.port ? { PORT: String(s.port) } : {}), ...s.env },
            services: s.services || [],
            storage: s.storage || [],
            tags: (s.versions || [tagOf(s.image)]).map((tag, i) => ({ tag, updated: deployedAt - 20 * MIN - i * rand(2, 9) * DAY })),
            builds: [],
            taskIds: {},
            busy: "",
            sslExpires: now() + rand(38, 81) * DAY,
        }
        // Histórico dos checks: quase tudo saudável, com o último deploy
        // aparecendo como reinício e alguns soluços antigos.
        for (let i = 0; i < HISTORY_SIZE; i++) a.history.push("healthy")
        if (s.deployedAgo < 3 * HOUR) a.history.splice(HISTORY_SIZE - 9, 2, "restarting", "starting")
        for (const b of s.blips || []) a.history[Math.floor(rand(3, 12))] = b
        // Deploys antigos: o atual, os de versões anteriores e um rebuild.
        const tagIdx = (a.tags.findIndex((t) => t.tag === tagOf(a.image)) + 1) || 1
        const past = [
            { kind: "install", image: a.image, at: deployedAt },
            ...a.tags.slice(tagIdx, tagIdx + 3).map((t, i) => ({ kind: "install", image: `${repoOf(a.image)}:${t.tag}`, at: t.updated + (i + 1) * 30 * MIN })),
            { kind: "rebuild", image: `${repoOf(a.image)}:${a.tags.at(-1).tag}`, at: deployedAt - rand(15, 30) * DAY },
        ].sort((x, y) => y.at - x.at)
        for (const p of past) {
            const dur = rand(28, 75) * SEC
            a.builds.push(makeBuild(a, p.kind, p.image, p.at - dur, dur))
        }
        if (s.qa) a.others.push(makeApp({ ...s, ...s.qa, env: { ...s.env, ...s.qa.env }, qa: null, envName: "qa" }))
        return a
    }

    // Um registro do histórico de deploys (gravado quando o deploy termina):
    // kind é install | rebuild | rollback e source é a imagem.
    function makeBuild(a, kind, image, startedAt, dur) {
        return {
            id: `${Math.floor(startedAt).toString(36)}${(buildSeq++).toString(36)}`,
            kind, image, status: "succeeded", started_at: startedAt, finished_at: startedAt + dur, exit_code: 0,
            by: "ana@acme.dev",
            log: deployLog(a, image),
        }
    }

    const buildJSON = (b) => ({
        id: b.id, kind: b.kind, status: b.status, source: b.image, by: b.by,
        started_at: iso(b.started_at), finished_at: iso(b.finished_at), exit_code: b.exit_code,
    })

    // Log de um deploy: pull da imagem, serviço atualizado (start-first) e checks.
    function deployLog(a, image) {
        const svc = service(a)
        const layers = Array.from({ length: 5 }, () => hex(12))
        return [
            `${tagOf(image)}: Pulling from ${repoOf(image).replace(/^[^/]*\.[^/]*\//, "")}`,
            ...layers.map((l) => `${l}: Pull complete`),
            `Digest: sha256:${hex(64)}`,
            `Status: Downloaded newer image for ${image}`,
            `${svc}: updating to ${image} (update order: start-first)`,
            ...Array.from({ length: a.procs.web?.total || 1 }, (_, i) => `${svc}.${i + 1}: running, health check passed`),
            ...(a.domains.length ? [`caddy: ${a.domains.join(", ")} → ${svc}:${a.port || 80} (HTTPS)`] : []),
            `${svc}: converged`,
        ].join("\n") + "\n"
    }

    function appJSON(a) {
        const out = {
            name: a.name,
            env: a.envName,
            deployed: a.deployed,
            locked: a.busy === "deploy" || a.busy === "install",
            "deploy-source": a.deployed || a.image ? "docker-image" : "",
            "git-sha": a.deployed ? a.image : "",
            "last-deploy-at": a.deployed ? iso(a.deployedAt) : null,
            "proxy-type": "caddy",
            domains: a.domains,
            ssl: a.domains.length > 0, // HTTPS automático do Caddy sempre que há domínio
            processes: a.deployed ? a.procs : {},
            checks: { status: a.status, "last-check-at": a.deployed ? iso(a.lastCheck) : null, history: a.history },
        }
        if (a.deployed && a.status !== "suspended") out.usage = { cpu: round(a.usage.cpu, 2), mem: round(a.usage.mem, 2) }
        if (a.busy) out.action = a.busy
        return out
    }
    // Na lista, os campos do topo são os do primeiro ambiente e envs traz todos.
    const appListJSON = (a) => ({ ...appJSON(a), envs: envsOf(a).map((e) => ({ ...appJSON(e), name: e.envName, status: e.status })) })
    const round = (v, n) => Math.round(v * 10 ** n) / 10 ** n

    const appsJSON = () => [...apps.values()].map(appListJSON)

    // Página interna: containers, portas, volumes, SSL, variáveis, builds e ligações.
    function detailJSON(a) {
        const containers = []
        if (a.deployed && a.status !== "suspended") {
            for (const [p, v] of Object.entries(a.procs)) {
                for (let i = 1; i <= v.running; i++) {
                    const cpu = Math.max(0.01, a.usage.cpu / v.running * rand(0.8, 1.2) * 4)
                    const memMiB = a.usage.mem / 100 * 7.76 * 1024 / v.running * rand(0.95, 1.05)
                    const starting = a.status === "starting" || a.status === "restarting"
                    containers.push({
                        name: `${service(a)}.${i}.${a.taskIds[i] ??= hex(25)}`,
                        process: "web",
                        state: "running",
                        status: starting ? "Up 2 seconds (health: starting)" : `Up ${upFor(a.deployedAt)}`,
                        image: a.image,
                        created: iso(a.deployedAt),
                        cpu: `${cpu.toFixed(2)}%`,
                        memory: `${memMiB.toFixed(1)}MiB / 7.76GiB`,
                        "mem-perc": `${(memMiB / (7.76 * 1024) * 100).toFixed(2)}%`,
                        retiring: false,
                    })
                }
            }
            // Durante um deploy o container antigo aparece saindo.
            if (a.busy === "deploy" || a.busy === "install" || a.busy === "restart") {
                containers.push({
                    name: `${service(a)}.1.${a.taskIds.old ??= hex(25)}`, process: "web", state: "running", status: "Up 3 hours",
                    image: a.image, created: iso(a.deployedAt - 3 * HOUR), cpu: "0.08%", memory: "61.2MiB / 7.76GiB", "mem-perc": "0.77%", retiring: true,
                })
            }
        }
        const usedBy = allEnvs()
            .filter((o) => o !== a)
            .flatMap((o) => o.services.filter((l) => l.app === a.name && l.env === a.envName).map((l) => ({ app: o.name, env: o.envName, vars: l.vars })))
        const ssl = a.domains.length > 0
        return {
            containers,
            ports: a.publish, // "publicada:alvo[/udp]"
            port: a.port || 80, // para onde o Caddy encaminha
            storage: a.storage,
            ssl: ssl
                ? { enabled: true, "expires-at": iso(a.sslExpires), issuer: "Let's Encrypt R11", hostnames: a.domains, kind: "auto" }
                : { enabled: false, issuer: "", hostnames: [], kind: "auto" },
            "config-keys": Object.keys(a.env).sort(),
            builds: a.builds.slice(0, 20).map(buildJSON),
            services: a.services.filter((l) => apps.has(l.app)),
            "used-by": usedBy,
            networks: networks.filter((n) => n.apps.some((x) => x.app === a.name && x.env === a.envName)).map((n) => n.name),
        }
    }

    function upFor(t) {
        const s = (now() - t) / 1000
        if (s < 60) return `${Math.max(1, Math.round(s))} seconds`
        if (s < 3600) return `${Math.round(s / 60)} minutes`
        if (s < 86400) return `${Math.round(s / 3600)} hours`
        return `${Math.round(s / 86400)} days`
    }

    // ---------- estado: host ----------

    const host = {
        cores: 4,
        per: [22, 14, 31, 9],
        memTotal: 7.76 * GiB,
        memUsed: 3.42 * GiB,
        diskTotal: 77.4 * GiB,
        diskUsed: 31.6 * GiB,
    }
    // Passeio aleatório com volta à média: oscila sem pular.
    function stepHost() {
        const busy = allEnvs().some((a) => a.busy)
        const t = now() / 1000
        host.per = host.per.map((v, i) => {
            const target = 18 + 9 * Math.sin(t / 23 + i * 1.9) + (busy ? 28 * (i === 1 || i === 2 ? 1 : 0.4) : 0)
            return clamp(v + (target - v) * 0.45 + rand(-6, 6), 2, 97)
        })
        const memTarget = 3.4 * GiB + 0.18 * GiB * Math.sin(t / 37) + (busy ? 0.55 * GiB : 0)
        host.memUsed = clamp(host.memUsed + (memTarget - host.memUsed) * 0.4 + rand(-0.03, 0.03) * GiB, 2 * GiB, 7 * GiB)
        host.diskUsed += rand(0, 0.004) * GiB + (busy ? 0.03 * GiB : 0)
    }
    function hostJSON() {
        stepHost()
        const cpu = host.per.reduce((s, v) => s + v, 0) / host.per.length
        return {
            cpu: round(cpu, 2), "per-core": host.per.map((v) => round(v, 2)), cores: host.cores, "cores-used": round(cpu / 100 * host.cores, 2),
            "mem-used": Math.round(host.memUsed), "mem-total": Math.round(host.memTotal),
            "disk-used": Math.round(host.diskUsed), "disk-total": Math.round(host.diskTotal), at: iso(now()),
        }
    }

    // ---------- estado: registries, prefs ----------

    let registries = [
        { server: "docker.io", username: "acmebot" },
        { server: "ghcr.io", username: "ana-acme" },
    ]

    // ---------- eventos (SSE /api/events) ----------

    const listeners = new Set()
    let pushTimer = 0
    // Agrupa mudanças próximas numa só mensagem, como uma coleta do monitor.
    const changed = () => {
        if (pushTimer) return
        pushTimer = setTimeout(() => {
            pushTimer = 0
            const data = JSON.stringify(appsJSON())
            for (const fn of listeners) fn(data)
        }, 60)
    }

    // ---------- ações em segundo plano ----------

    // Mesma vida de uma ação do servidor: registra, roda, termina. O status
    // da app segue o que o monitor veria em cada fase.
    // kind + image: grava um registro no histórico ao terminar. remove: o que
    // um "destroy" tira do ar (a app inteira ou um ambiente).
    function runAction(a, name, { ms = 8000, kind = null, image = null, onDone = null, remove = null } = {}) {
        const cur = actions.get(a.name)
        if (cur?.running) return null
        const startedAt = now()
        const act = { name, running: true, "started-at": iso(startedAt) }
        actions.set(a.name, act)
        a.busy = name
        const restarts = ["restart", "deploy", "install", "config", "rename", "mounts"].includes(name)
        if (restarts && a.deployed) a.status = "restarting"
        if (name === "deploy" && !a.deployed) a.status = "starting"
        if (name === "start") a.status = "starting"
        if (name === "destroy") a.status = "removing"
        changed()
        if (restarts && a.deployed) {
            setTimeout(() => { if (a.busy === name) { a.status = "starting"; changed() } }, ms * 0.72)
        }
        setTimeout(() => {
            if (kind) a.builds.unshift(makeBuild(a, kind, image, startedAt, ms))
            a.busy = ""
            act.running = false
            act["finished-at"] = iso(now())
            if (name === "destroy") {
                remove()
                changed()
                return
            }
            if (name === "stop") {
                a.status = "suspended"
                for (const p of Object.values(a.procs)) p.running = 0
            } else {
                for (const p of Object.values(a.procs)) p.running = p.total
                a.status = "starting"
                setTimeout(() => { if (!a.busy && a.status === "starting") { a.status = "healthy"; changed() } }, 2500)
            }
            a.lastCheck = now()
            onDone?.()
            changed()
        }, ms)
        return { ...act }
    }

    // Um deploy por imagem: troca a versão quando termina.
    function deployImage(a, image, name, ms, kind = "install") {
        return runAction(a, name, {
            ms, kind, image,
            onDone: () => {
                a.image = image
                a.deployed = true
                a.deployedAt = now()
                if (!a.tags.some((t) => t.tag === tagOf(image))) a.tags.unshift({ tag: tagOf(image), updated: now() - 12 * MIN })
            },
        })
    }

    // ---------- monitor: o painel "respira" ----------

    // A cada coleta: uso de CPU/memória de cada app oscila e o histórico de
    // checks anda uma casa.
    let ticks = 0
    setInterval(() => {
        ticks++
        for (const a of allEnvs()) {
            if (!a.deployed) continue
            const u = a.usage
            const boost = a.busy ? 2.2 : 1
            u.cpu = clamp(u.cpu + (u.baseCpu * boost - u.cpu) * 0.35 + rand(-0.25, 0.25) * u.baseCpu, 0.05, 90)
            u.mem = clamp(u.mem + (u.baseMem - u.mem) * 0.3 + rand(-0.04, 0.04) * u.baseMem, 0.1, 60)
            if (a.status === "suspended") continue
            a.lastCheck = now()
            if (ticks % 2 === 0) {
                a.history.push(a.status)
                if (a.history.length > HISTORY_SIZE) a.history.shift()
            }
        }
        changed()
    }, 5000)

    // De tempos em tempos uma app recebe deploy (versão nova) ou reinicia,
    // para a home mostrar a transição ao vivo.
    let lastAuto = ""
    const autoDeploy = () => {
        const candidates = [...apps.values()].filter((a) => a.deployed && !a.busy && a.status === "healthy" && a.name !== lastAuto && a.name !== "shop")
        const a = pick(candidates)
        if (a) {
            lastAuto = a.name
            if (/^ghcr\.io\/acme\//.test(a.image) && Math.random() < 0.6) {
                const tag = tagOf(a.image)
                const next = /^\d+\.\d+\.\d+$/.test(tag) ? tag.replace(/\d+$/, (n) => String(Number(n) + 1)) : tag
                deployImage(a, `${repoOf(a.image)}:${next}`, "deploy", rand(9, 12) * SEC)
            } else {
                runAction(a, "restart", { ms: rand(6, 9) * SEC })
            }
        }
        setTimeout(autoDeploy, rand(22, 34) * SEC)
    }
    setTimeout(autoDeploy, rand(9, 14) * SEC)

    for (const s of SEED) apps.set(s.name, makeApp(s))

    // ---------- API (fetch) ----------

    const ok = (body, status = 200) => ({ status, body })

    function onboardingStatus() {
        return {
            needed: false,
            done: true,
            host: { os: "ubuntu", "os-version": "24.04", arch: "amd64", root: true, "can-install": true },
            engine: { docker: true, version: "27.3.1", swarm: true, proxy: true },
            "global-domains": [DOMAIN],
            "suggested-domain": DOMAIN,
            "acme-email": "ana@acme.dev",
            apps: apps.size,
            registries: registries.length,
            job: null,
        }
    }

    function releasesJSON(a) {
        const repo = repoOf(a.image)
        return {
            image: repo,
            current: a.image,
            releases: a.tags.map((t) => ({ tag: t.tag, image: `${repo}:${t.tag}`, updated: iso(t.updated) })),
        }
    }

    // Imagens que já subiram, da mais nova para a mais velha, sem repetir; o
    // id é o que o rollback recebe.
    function versionsJSON(a) {
        const seen = new Set()
        return a.builds
            .filter((b) => b.status === "succeeded" && !seen.has(b.image) && seen.add(b.image))
            .map((b) => ({ id: b.id, sha: b.image, date: iso(b.finished_at), author: "dokk", message: `${b.kind} ${b.image}`, image: b.image, current: b.image === a.image }))
    }

    // Redes: criar, remover (409 se em uso), conectar e desconectar um ambiente.
    function networkRoute(method, rest, body) {
        if (rest === "") {
            if (method === "GET") return ok(networks)
            const name = String(body?.name || "")
            if (!APP_NAME.test(name) || name.startsWith("dokk-")) return err(400, "invalidNetworkName")
            if (!networks.some((n) => n.name === name)) networks = [...networks, { name, apps: [] }]
            return ok({ name }, 201)
        }
        const [name, op] = rest.split("/").map(decodeURIComponent)
        const net = networks.find((n) => n.name === name)
        if (!net) return err(404, "networkNotFound", name)
        if (!op && method === "DELETE") {
            if (net.apps.length) return err(409, "networkInUse", name, net.apps.map((x) => `${x.app}-${x.env}`).join(", "))
            networks = networks.filter((n) => n !== net)
            return ok({})
        }
        if ((op === "connect" || op === "disconnect") && method === "POST") {
            const ref = { app: String(body?.app || ""), env: body?.env || "prod" }
            if (!envsOf(apps.get(ref.app) || { others: [] }).some((e) => e.envName === ref.env)) return err(404, "appNotFound")
            net.apps = net.apps.filter((x) => x.app !== ref.app || x.env !== ref.env)
            if (op === "connect") net.apps.push(ref)
            return ok({})
        }
        return { status: 404, body: { error: "not found" } }
    }

    let demoUsers = [
        { id: "ana", name: "Ana", email: "ana@acme.dev", role: "admin", grants: {}, createdAt: "2026-01-10T12:00:00Z", twoFactor: false },
        { id: "leo", name: "Leo", email: "leo@acme.dev", role: "member", grants: { [[...apps.keys()][0] || "web"]: "view" }, createdAt: "2026-02-03T12:00:00Z", twoFactor: false },
    ]
    let demoInvites = []
    // 2FA da Ana, só na memória: qualquer código de 6 dígitos serve e não há
    // QR (o demo não tem servidor para gerar a imagem), só a chave em texto.
    const demo2fa = { enabled: false, recovery: 0, required: false }
    const demoCodes = () => Array.from({ length: 10 }, (_, i) => `DEMO-${String(i).repeat(4)}-DEMO-${String(i).repeat(4)}`)

    function handle(method, path, query, body) {
        let m
        if (path === "/api/session" && method === "GET") return ok({ lang: LANG, id: "ana", name: "Ana", email: "ana@acme.dev", role: "admin", apps: {}, twoFactor: demo2fa.enabled, factors: demo2fa.enabled ? ["totp"] : [], mustEnroll: false })
        if (path === "/api/2fa" && method === "GET") return ok({ ...demo2fa, keys: [], webauthn: false })
        if (path === "/api/2fa/totp" && method === "POST") return ok({ secret: "DEMODEMODEMODEMODEMODEMODEMODEMO", account: "ana@acme.dev", issuer: "dokk" })
        if (path === "/api/2fa/totp/qr") return { status: 404, body: { error: "no QR code in the demo" } }
        if (path === "/api/2fa/totp/confirm") {
            if (!/^\d{6}$/.test(body?.code || "")) return { status: 403, body: { error: "invalid or already used code" } }
            Object.assign(demo2fa, { enabled: true, recovery: 10 })
            demoUsers[0].twoFactor = true
            return ok({ recovery: demoCodes() })
        }
        if (path === "/api/2fa/recovery") return ok({ recovery: demoCodes() })
        if (path === "/api/2fa" && method === "DELETE") {
            Object.assign(demo2fa, { enabled: false, recovery: 0 })
            demoUsers[0].twoFactor = false
            return ok({})
        }
        if (path === "/api/2fa/required" && method === "PUT") {
            if (body?.required && !demo2fa.enabled) return { status: 409, body: { error: "turn on your own two-factor authentication before requiring it from everyone" } }
            demo2fa.required = !!body?.required
            return ok({ required: demo2fa.required })
        }
        // Usuários: a Ana (admin) e um membro; convites e edições valem na memória.
        if (path === "/api/users" && method === "GET") return ok({ users: demoUsers, invites: demoInvites, require2fa: demo2fa.required })
        if ((m = path.match(/^\/api\/users\/([^/]+)$/))) {
            const u = demoUsers.find((x) => x.id === m[1])
            if (!u) return { status: 404, body: { error: "user not found" } }
            if (u.id === "ana") return { status: 409, body: { error: "this is the last admin: promote someone else first" } }
            if (method === "DELETE") demoUsers = demoUsers.filter((x) => x !== u)
            else Object.assign(u, { role: body?.role || "member", grants: body?.grants || {} })
            return ok({})
        }
        if (path === "/api/invites" && method === "POST") {
            const inv = { id: `i${Date.now()}`, role: body?.role || "member", grants: body?.grants || {}, createdAt: new Date().toISOString(), expiresAt: new Date(Date.now() + 7 * 864e5).toISOString() }
            demoInvites.push(inv)
            return ok({ id: inv.id, url: `${location.origin}/invite#dokkinv_demo`, expiresAt: inv.expiresAt })
        }
        if ((m = path.match(/^\/api\/invites\/([^/]+)$/)) && method === "DELETE") {
            demoInvites = demoInvites.filter((x) => x.id !== m[1])
            return ok({})
        }
        if (path === "/api/password") return ok({})
        if (path === "/api/prefs" && method === "PUT") {
            if (!normLang(body?.lang)) return { status: 400, body: { error: "invalid language" } }
            LANG = body.lang
            return ok({ lang: LANG })
        }
        if (path === "/api/login" || path === "/api/setup") return ok({ name: "Ana", email: "ana@acme.dev" })
        if (path === "/api/logout") return ok({})
        if (path === "/api/host") return ok(hostJSON())
        if (path === "/api/onboarding" && method === "GET") return ok(onboardingStatus())
        if (path === "/api/onboarding/done") return ok({ done: true })
        if (path === "/api/onboarding/job") return ok({ job: null, lines: [], next: 0, truncated: false })
        if (path.startsWith("/api/onboarding/")) return { status: 409, body: { error: "the server is already set up" } }
        if (path === "/api/github") return ok({})
        if (path === "/api/gitlab") return ok({ url: "https://gitlab.com" })
        if (path === "/api/tokens" && method === "GET") return ok([])
        if ((m = path.match(/^\/api\/networks(?:\/(.*))?$/))) return networkRoute(method, m[1] || "", body)
        if (path === "/api/registries") {
            if (method === "POST") {
                const server = String(body?.server || "").trim().toLowerCase().replace(/^https?:\/\//, "").replace(/\/+$/, "").replace(/^(index\.)?docker\.io$|^registry-1\.docker\.io$|^hub\.docker\.com$/, "docker.io")
                if (!body?.password) return err(400, "invalidRegistryPassword")
                registries = [...registries.filter((r) => r.server !== server), { server, username: String(body.username || "").trim() }]
            }
            if (method === "DELETE") {
                const server = query.get("server")
                if (!registries.some((r) => r.server === server)) return err(404, "registryNotFound")
                registries = registries.filter((r) => r.server !== server)
            }
            return ok({ registries })
        }
        if (path === "/api/apps") {
            if (method === "GET") return ok(appsJSON())
            if (method === "POST") return createApp(body || {})
        }
        if ((m = path.match(/^\/api\/apps\/([^/]+)(?:\/(.*))?$/))) {
            const name = decodeURIComponent(m[1])
            const rest = m[2] || ""
            const root = apps.get(name)
            if (!root) return err(404, "appNotFound")
            if (rest === "envs" || rest.startsWith("envs/")) return envRoute(root, method, rest.slice(5), body)
            // ?env= escolhe o ambiente (padrão: prod); desconhecido é 404 com a lista.
            const env = query.get("env") || "prod"
            const a = envsOf(root).find((e) => e.envName === env)
            if (!a) {
                const envs = envsOf(root).map((e) => e.envName)
                return { status: 404, body: { ...err(404, "envNotFound", env, envs.join(", ")).body, envs } }
            }
            return appRoute(a, root, method, rest, query, body)
        }
        return { status: 404, body: { error: "not found" } }
    }

    // Tira um ambiente da app; se era o do topo, o próximo assume o lugar.
    function removeEnv(root, e) {
        networks.forEach((n) => n.apps = n.apps.filter((x) => x.app !== e.name || x.env !== e.envName))
        if (e !== root) return void (root.others = root.others.filter((o) => o !== e))
        const [next, ...rest] = root.others
        next.others = rest
        apps.set(root.name, next)
    }

    // Um ambiente recém-criado, ainda sem deploy.
    function makeEnv(name, envName, image, port, vars) {
        return {
            name, envName, others: [], publish: [], taskIds: {}, image, deployed: false, deployedAt: 0, createdAt: now(),
            domains: [], // nasce sem domínio; PUT /domains depois
            procs: { web: { running: 1, total: 1 } }, port,
            status: "unknown", history: [], lastCheck: now(),
            usage: { cpu: 0.6, mem: 1.4, baseCpu: rand(1, 4), baseMem: rand(1.5, 4) },
            kind: "api", env: vars,
            services: [], storage: [], tags: [{ tag: tagOf(image || "app:latest"), updated: now() - 9 * MIN }, { tag: "1.9.4", updated: now() - 6 * DAY }, { tag: "1.9.3", updated: now() - 13 * DAY }],
            builds: [], busy: "", sslExpires: now() + 90 * DAY,
        }
    }

    // POST /envs {name} cria; DELETE /envs/{env} {confirm: "<app>-<env>"} remove.
    function envRoute(root, method, rest, body) {
        if (rest === "" && method === "POST") {
            const env = String(body?.name || "")
            if (!ENV_NAME.test(env)) return err(400, "invalidEnvName")
            if (envsOf(root).some((e) => e.envName === env)) return err(409, "envExists", env)
            const e = makeEnv(root.name, env, root.image, root.port, {})
            e.tags = root.tags
            root.others.push(e)
            changed()
            return ok({ name: root.name, env }, 201)
        }
        const e = envsOf(root).find((x) => x.envName === decodeURIComponent(rest))
        if (!e || method !== "DELETE") return err(404, "appNotFound")
        if (body?.confirm !== service(e)) return err(400, "envConfirmMismatch", service(e))
        const last = envsOf(root).length === 1
        const r = runAction(e, "destroy", { ms: 4200, remove: () => last ? apps.delete(root.name) : removeEnv(root, e) })
        return r ? ok(r, 202) : err(409, "actionRunning")
    }

    function createApp(body) {
        const name = String(body.name || "")
        const image = String(body.image || "")
        if (!APP_NAME.test(name) || name.length > 63) return err(400, "invalidAppName")
        if (image && !validImage(image)) return err(400, "invalidImage")
        if (apps.has(name)) return err(409, "appExists")
        const a = makeEnv(name, "prod", image, Number(body.port) || 5000, { ...(body.env || {}), ...(body.port ? { PORT: String(body.port) } : {}) })
        apps.set(name, a)
        changed()
        if (!image) return ok({ name, action: null }, 201)
        const action = runAction(a, "deploy", {
            ms: 13600, kind: "install", image,
            onDone: () => {
                a.deployed = true
                a.deployedAt = now()
            },
        })
        return ok({ name, action }, 202)
    }

    function appRoute(a, root, method, rest, query, body) {
        const run = (r) => r ? ok(r, 202) : err(409, "actionRunning")
        if (rest === "" && method === "GET") return ok({ app: appJSON(a), detail: detailJSON(a), action: actions.get(a.name) ? { ...actions.get(a.name) } : null })
        if (rest === "" && method === "DELETE") {
            if (body?.confirm !== a.name) return err(400, "confirmMismatch")
            return run(runAction(a, "destroy", { ms: 5200, remove: () => apps.delete(a.name) }))
        }
        if (rest === "config" && method === "GET") return ok({ ...a.env })
        let m
        if ((m = rest.match(/^config\/([A-Za-z_][A-Za-z0-9_]*)$/))) {
            const key = m[1]
            if (method === "PUT") a.env[key] = String(body?.value ?? "")
            else if (method === "DELETE") delete a.env[key]
            return run(runAction(a, "config", { ms: 7000 }))
        }
        if (rest === "repo" && method === "GET") return ok({ repo: null, installed: false, provider: null, tagFormat: "v{version}" })
        if (rest === "versions") return ok(versionsJSON(a))
        if (rest === "releases") return ok(releasesJSON(a))
        if (rest === "rollback" && method === "POST") {
            const v = versionsJSON(a).find((x) => x.id === body?.version)
            if (!v) return err(404, "versionNotFound", String(body?.version || ""))
            return run(deployImage(a, v.image, "install", 9000, "rollback"))
        }
        if (rest === "domains" && method === "PUT") {
            const list = Array.isArray(body?.domains) ? body.domains : []
            if (list.some((d) => !DOMAIN_NAME.test(d))) return err(400, "invalidDomain")
            a.domains = list
            changed()
            return ok({ domains: list })
        }
        if (rest === "port" && method === "PUT") {
            const port = Number(body?.port)
            if (!(port >= 1 && port <= 65535)) return err(400, "invalidPort")
            a.port = port
            return ok({ port })
        }
        if (rest === "mounts" && method === "PUT") {
            return run(runAction(a, "mounts", { ms: 7000, onDone: () => a.storage = body?.mounts || [] }))
        }
        if (rest === "install" && method === "POST") {
            const image = String(body?.image || "")
            if (!validImage(image) || repoOf(image) !== repoOf(a.image)) return { status: 400, body: { error: "invalid image" } }
            return run(deployImage(a, image, "install", 10500))
        }
        if (rest === "deploy" && method === "POST") {
            const image = String(body?.image || "")
            if (!validImage(image)) return err(400, "invalidImage")
            if (a.deployed && a.status === "healthy") return err(409, "alreadyDeployed")
            return run(deployImage(a, image, "deploy", 13600))
        }
        if (rest === "rename" && method === "POST") {
            const to = String(body?.to || "")
            if (!APP_NAME.test(to)) return err(400, "invalidAppName")
            if (apps.has(to)) return err(409, "appExists")
            return run(runAction(a, "rename", {
                ms: 6000,
                onDone: () => {
                    apps.delete(root.name)
                    actions.delete(root.name)
                    for (const o of allEnvs()) for (const l of o.services) if (l.app === root.name) l.app = to
                    for (const n of networks) for (const x of n.apps) if (x.app === root.name) x.app = to
                    for (const e of envsOf(root)) e.name = to
                    apps.set(to, root)
                },
            }))
        }
        if (rest === "logs" && method === "GET") {
            const before = Number(String(query.get("before") || "").replace(/^demo:/, "")) || now()
            return ok(logPage(a, before, clamp(Number(query.get("lines")) || 200, 1, 1000)))
        }
        if ((m = rest.match(/^builds\/([^/]+)\/log$/))) {
            const b = a.builds.find((x) => x.id === m[1])
            return b ? { status: 200, text: b.log } : { status: 404, body: { error: "log not found" } }
        }
        if (["start", "stop", "restart"].includes(rest) && method === "POST") {
            const ms = { start: 6500, stop: 4500, restart: 8000 }[rest]
            return run(runAction(a, rest, { ms }))
        }
        return err(404, "appNotFound")
    }

    const realFetch = window.fetch.bind(window)
    window.fetch = async function demoFetch(input, init = {}) {
        const raw = String(input?.url ?? input)
        const url = new URL(raw, location.href)
        const method = String(init.method || input?.method || "GET").toUpperCase()
        if (url.origin === location.origin && url.pathname.startsWith("/api/")) {
            let body = null
            try { body = init.body ? JSON.parse(init.body) : null } catch {}
            // Latência de rede de verdade, curta.
            await sleep(rand(35, 140))
            const res = handle(method, url.pathname, url.searchParams, body)
            if (res.text !== undefined) {
                return new Response(res.text, { status: res.status, headers: { "Content-Type": "text/plain; charset=utf-8" } })
            }
            return new Response(JSON.stringify(res.body ?? {}), { status: res.status, headers: { "Content-Type": "application/json" } })
        }
        // Arquivos da própria demo podem ser lidos; qualquer outra coisa não sai daqui.
        const own = new URL(dir)
        if (url.origin === own.origin && url.pathname.startsWith(own.pathname)) return realFetch(input, init)
        throw new TypeError(`dokk demo: request blocked (${url.href})`)
    }

    // ---------- EventSource ----------

    class DemoEventSource extends EventTarget {
        static CONNECTING = 0
        static OPEN = 1
        static CLOSED = 2
        constructor(url) {
            super()
            const u = new URL(String(url), location.href)
            this.url = u.href
            this.withCredentials = false
            this.readyState = 0
            this.onopen = this.onmessage = this.onerror = null
            this._stop = null
            setTimeout(() => {
                if (this.readyState === 2) return
                const stop = stream(u.pathname, this, u.searchParams.get("env") || "prod")
                if (!stop) {
                    this.readyState = 2
                    this._emit("error")
                    return
                }
                this._stop = stop
            }, rand(80, 180))
        }
        _open() {
            this.readyState = 1
            this._emit("open")
        }
        _emit(type, data) {
            if (this.readyState === 2 && type !== "error") return
            const e = data === undefined ? new Event(type) : new MessageEvent(type, { data, origin: location.origin })
            this.dispatchEvent(e)
            const h = this[`on${type}`]
            if (typeof h === "function") h.call(this, e)
        }
        close() {
            this.readyState = 2
            this._stop?.()
            this._stop = null
        }
    }
    window.EventSource = DemoEventSource

    function stream(path, es, env) {
        if (path === "/api/events") {
            es._open()
            const send = (data) => es._emit("apps", data)
            send(JSON.stringify(appsJSON()))
            listeners.add(send)
            return () => listeners.delete(send)
        }
        const m = path.match(/^\/api\/apps\/([^/]+)\/logs$/)
        if (m) {
            const a = envsOf(apps.get(decodeURIComponent(m[1])) || { others: [] }).find((e) => e.envName === env)
            if (!a) return null
            es._open()
            // Primeiro o evento history (a última página do log persistido, com a
            // política de retenção e o espaço usado), depois as linhas ao vivo.
            es._emit("history", JSON.stringify(logPage(a, now(), 200)))
            let timer = 0
            const next = () => {
                const burst = Math.random() < 0.2 ? Math.ceil(rand(2, 5)) : 1
                for (let i = 0; i < burst; i++) es._emit("message", JSON.stringify(logLine(a, now())))
                timer = setTimeout(next, a.status === "suspended" ? rand(6000, 9000) : rand(350, 1700))
            }
            timer = setTimeout(next, rand(400, 900))
            return () => clearTimeout(timer)
        }
        return null
    }

    // ---------- logs de mentira, com cara de produção ----------

    const IPS = ["10.0.3.12", "10.0.3.17", "172.17.0.1", "10.0.3.4"]
    const ROUTES_API = [
        ["GET", "/v1/products?page=2", 200], ["GET", "/v1/products/8812", 200], ["POST", "/v1/cart/items", 201], ["GET", "/v1/cart", 200],
        ["POST", "/v1/checkout", 200], ["GET", "/v1/orders/41077", 200], ["GET", "/healthz", 200], ["GET", "/v1/search?q=lamp", 200],
        ["PATCH", "/v1/cart/items/3", 200], ["GET", "/v1/products/9999", 404], ["POST", "/v1/auth/refresh", 200], ["GET", "/v1/categories", 304],
    ]
    const ROUTES_WEB = ["/", "/products/desk-lamp", "/cart", "/checkout", "/_next/static/chunks/main-4f1e.js", "/products?category=lighting", "/account/orders", "/favicon.ico", "/api/revalidate"]
    const JOBS = ["SendOrderEmail", "SyncInventory", "GenerateInvoicePDF", "RefreshSearchIndex", "ChargePayment", "ExpireCarts", "ResizeProductImage"]

    function logLine(a, t) {
        const ms = (lo, hi) => `${Math.round(rand(lo, hi))}ms`
        const r = Math.random()
        let msg
        switch (a.kind) {
            case "api": {
                if (r < 0.04) msg = `level=warn msg="slow query" table=orders duration=${ms(600, 1400)}`
                else if (r < 0.06) msg = `level=error msg="payment provider timeout" order=${Math.floor(rand(41000, 42000))} retry=1`
                else if (r < 0.1) msg = `level=info msg="cache miss" key=product:${Math.floor(rand(8000, 9999))}`
                else {
                    const [verb, url, code] = pick(ROUTES_API)
                    msg = `${pick(IPS)} - - "${verb} ${url} HTTP/1.1" ${code} ${Math.floor(rand(120, 4800))} ${(rand(2, 90) / 1000).toFixed(3)}`
                }
                break
            }
            case "web": {
                if (r < 0.05) msg = `warn  - Fast Refresh disabled in production; ignoring HMR ping`
                else msg = `${pick(["GET", "GET", "GET", "HEAD"])} ${pick(ROUTES_WEB)} ${r < 0.08 ? 404 : 200} in ${ms(3, 180)}`
                break
            }
            case "worker": {
                const job = pick(JOBS)
                if (r < 0.05) msg = `level=warn msg="job retry" job=${job} attempt=2 error="connection reset by peer"`
                else if (r < 0.15) msg = `level=info msg="queue stats" pending=${Math.floor(rand(0, 40))} running=${Math.floor(rand(1, 8))}`
                else msg = `level=info msg="job done" job=${job} id=${Math.floor(rand(100000, 999999))} took=${ms(30, 900)}`
                break
            }
            case "static": {
                msg = `${pick(IPS)} - - "GET ${pick(["/", "/getting-started", "/guides/deploy", "/api/reference", "/assets/app.css", "/search.json"])} HTTP/1.1" ${r < 0.04 ? 404 : 200} ${Math.floor(rand(400, 22000))} "-" "Mozilla/5.0"`
                break
            }
            case "status": {
                const site = pick(["store.example.com", "api.example.com", "docs.example.com", "grafana.example.com"])
                msg = r < 0.06 ? `[MONITOR] WARN: Monitor #${Math.floor(rand(1, 9))} '${site}': Pending: timeout of 48000ms exceeded | Interval: 60 seconds` : `[MONITOR] INFO: Monitor #${Math.floor(rand(1, 9))} '${site}': Successful Response: ${ms(18, 240)} | Interval: 60 seconds | Type: http`
                break
            }
            default: {
                msg = r < 0.05
                    ? `logger=context userId=1 orgId=1 uname=ana t=${iso(t)} level=warn msg="Request Completed" method=GET path=/api/live/ws status=-1 duration=${ms(1, 9)}`
                    : `logger=context userId=1 orgId=1 uname=ana t=${iso(t)} level=info msg="Request Completed" method=GET path=/api/ds/query status=200 duration=${ms(4, 300)}`
            }
        }
        // Como o servidor manda: a linha com o horário e a versão que a
        // escreveu (imagem + task). Antes de LOG_SWITCH rodava a versão anterior.
        const old = t < LOG_SWITCH
        const image = old ? a.builds?.find((b) => b.image && b.image !== a.image)?.image || a.image : a.image
        return { time: iso(t), task: logTask(a, old), slot: "1", image, text: msg, cursor: `demo:${Math.round(t)}` }
    }

    // O log persistido da demo começa 2 h atrás e trocou de versão há 4 min.
    const LOG_START = now() - 2 * HOUR
    const LOG_SWITCH = now() - 4 * MIN
    const logTask = (a, old) => [...`${old ? "p" : "n"}${a.name}${a.envName}`].map((c) => c.charCodeAt(0).toString(36)).join("").padEnd(25, "k").slice(0, 25)

    // GET /api/apps/{name}/logs?lines=N&before=<cursor>: as N linhas
    // anteriores ao cursor, o cursor das anteriores ("" no começo do log), a
    // política de retenção em vigor e o espaço usado.
    function logPage(a, before, n) {
        const lines = []
        for (let t = before - rand(400, 2600); lines.length < n && t > LOG_START; t -= rand(1200, 3800)) lines.unshift(logLine(a, t))
        return {
            lines,
            before: lines.length === n ? lines[0].cursor : "",
            policy: { maxAge: "14d", maxSize: "200MB", maxAgeSeconds: 14 * DAY / SEC, maxSizeBytes: 200 * 1024 ** 2, override: false },
            size: Math.round((now() - LOG_START) / 2500 * 180),
        }
    }

    // ---------- links externos e aba inicial ----------

    // Os domínios das apps são de exemplo: clicar neles não sai da demo.
    document.addEventListener("click", (e) => {
        const link = e.target.closest?.("a[href]")
        if (link instanceof HTMLAnchorElement && new URL(link.href).origin !== location.origin) e.preventDefault()
    }, true)

    const waitFor = async (fn, ms = 15000) => {
        const end = now() + ms
        while (now() < end) {
            const v = fn()
            if (v) return v
            await sleep(80)
        }
        return null
    }
    const visible = (el) => !!el && el.getClientRects().length > 0 && !el.closest("[hidden]")

    if (VIEW === "app" && START_TAB) {
        const order = ["history", "versions", "logs", "vars", "settings"]
        const idx = order.indexOf(START_TAB)
        if (idx > 0) waitFor(() => document.querySelectorAll(".page-app .tabs .tab")[idx]).then((tab) => tab?.click())
    }

    // ---------- autoplay do onboarding ----------

    if (!AUTOPLAY) return

    let stopped = false
    // Qualquer interação de verdade devolve o controle a quem está vendo.
    for (const type of ["pointerdown", "keydown", "wheel", "touchstart"]) {
        window.addEventListener(type, (e) => {
            if (!e.isTrusted || stopped) return
            stopped = true
            cursor?.remove()
        }, { capture: true, passive: true })
    }

    let cursor = null
    const makeCursor = () => {
        const el = document.createElement("div")
        el.setAttribute("aria-hidden", "true")
        el.style.cssText = "position:fixed;left:0;top:0;width:22px;height:22px;z-index:2147483647;pointer-events:none;transform:translate(-40px,-40px);transition:transform .7s cubic-bezier(.3,.7,.2,1),opacity .3s;filter:drop-shadow(0 2px 4px rgb(0 0 0 / .45))"
        el.innerHTML = '<svg viewBox="0 0 24 24" width="22" height="22"><path d="M4 2.5v17.2l4.6-4.3 2.9 6.6 3.1-1.4-2.9-6.5H18Z" fill="#fff" stroke="#111" stroke-width="1.4" stroke-linejoin="round"/></svg>'
        document.body.append(el)
        return el
    }
    let cx = -40, cy = -40
    const moveTo = async (x, y) => {
        cursor ??= makeCursor()
        const d = Math.hypot(x - cx, y - cy)
        const ms = clamp(d * 1.1, 280, 850)
        cursor.style.transitionDuration = `${ms}ms`
        cursor.style.transform = `translate(${x - 4}px, ${y - 3}px)`
        cx = x
        cy = y
        await sleep(ms + 60)
    }
    const ripple = (x, y) => {
        const r = document.createElement("div")
        r.style.cssText = `position:fixed;left:${x - 14}px;top:${y - 14}px;width:28px;height:28px;border-radius:50%;background:rgb(107 155 255 / .45);pointer-events:none;z-index:2147483646`
        document.body.append(r)
        r.animate([{ transform: "scale(.3)", opacity: 1 }, { transform: "scale(1.6)", opacity: 0 }], { duration: 500, easing: "ease-out" }).finished.then(() => r.remove(), () => r.remove())
    }
    const reveal = async (el) => {
        const r = el.getBoundingClientRect()
        if (r.top < 70 || r.bottom > innerHeight - 20) {
            // scrollIntoView rolaria também a página que embute o iframe.
            scrollBy({ top: r.top + r.height / 2 - innerHeight / 2, behavior: "smooth" })
            await sleep(650)
        }
    }
    const point = async (el) => {
        await reveal(el)
        const r = el.getBoundingClientRect()
        await moveTo(r.left + Math.min(r.width / 2, 60), r.top + r.height / 2)
    }
    const click = async (el) => {
        if (stopped || !el) return
        await point(el)
        if (stopped) return
        ripple(cx, cy)
        await sleep(120)
        el.focus?.({ preventScroll: true })
        el.click()
    }
    const type = async (el, text) => {
        for (const ch of text) {
            if (stopped) return
            el.value += ch
            el.dispatchEvent(new InputEvent("input", { bubbles: true, data: ch, inputType: "insertText" }))
            await sleep(rand(45, 120) + (/[/:.]/.test(ch) ? 120 : 0))
        }
    }
    const clear = async (el) => {
        el.select?.()
        await sleep(350)
        el.value = ""
        el.dispatchEvent(new InputEvent("input", { bubbles: true, inputType: "deleteContentBackward" }))
        await sleep(250)
    }
    const card = () => document.querySelector(".page-onboarding .wizard-body .wizard-card")
    const primary = () => [...(card()?.querySelectorAll(".wizard-actions .btn-primary") || [])].find(visible)

    const IMAGE_DEMO = "ghcr.io/acme/shop:2.0.0"
    const NAME_DEMO = "shop"

    async function tour() {
        // Passo Método: "Imagem Docker" (a única disponível) e Continuar.
        const method = await waitFor(() => document.querySelector(".page-onboarding .method-card"))
        if (!method) return
        await sleep(1600)
        await click(method)
        await sleep(700)
        await click(primary())

        // Passo Imagem: digita a imagem; o ghcr.io já está conectado.
        const image = await waitFor(() => card()?.querySelector("input.input.mono"))
        if (!image) return
        await sleep(700)
        await click(image)
        await type(image, IMAGE_DEMO)
        await waitFor(() => visible(card()?.querySelector(".registry-connected")), 3000)
        await sleep(1100)
        await click(primary())

        // Passo App: troca o nome sugerido e dispara o deploy.
        const name = await waitFor(() => card()?.querySelector('input.input.mono[maxlength="63"]'))
        if (!name) return
        await sleep(800)
        await click(name)
        await clear(name)
        await type(name, NAME_DEMO)
        await sleep(1200)
        await click(primary())

        // Deploy: só acompanha as fases até ficar no ar.
        await sleep(1500)
        const phases = document.querySelector(".deploy-phases")
        if (visible(phases)) await point(phases)
        await waitFor(() => document.querySelector(".page-onboarding .success-card"), 45000)
        await sleep(900)
        const open = document.querySelector(".success-card .btn-primary")
        if (open) await point(open)
        await sleep(4200)
    }

    async function loop() {
        await waitFor(() => document.querySelector(".page-onboarding"), 20000)
        while (!stopped) {
            await tour()
            if (stopped) return
            // Recomeça do zero: a app criada some e o assistente reabre.
            apps.delete(NAME_DEMO)
            actions.delete(NAME_DEMO)
            changed()
            await moveTo(innerWidth - 60, innerHeight - 40)
            window.navigation?.navigate("/onboarding", { history: "replace" })
            window.scrollTo({ top: 0 })
            await sleep(600)
        }
    }
    addEventListener("DOMContentLoaded", loop)
})()

// Dentro do iframe da landing, foco e scrollIntoView não podem rolar a
// página de fora: o foco nunca rola e o scrollIntoView só rola o documento
// do próprio demo.
{
    const focus = HTMLElement.prototype.focus
    HTMLElement.prototype.focus = function (opts) { return focus.call(this, { ...opts, preventScroll: true }) }
    Element.prototype.scrollIntoView = function () {
        const r = this.getBoundingClientRect()
        if (r.top < 0 || r.bottom > innerHeight) scrollBy({ top: r.top + r.height / 2 - innerHeight / 2 })
    }
}
