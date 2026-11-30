import { t, store } from "shablon"
import { getAssertion, webauthnSupported } from "../webauthn.js"
import { api, closeModal, confirmDialog, isAdmin, me, skeleton, toast } from "../shared.js"
import { fmtDate, register, tr } from "../i18n.js"
import { withBase } from "../base.js"
import { securitySection } from "./security.js"
import en from "../locales/en/settings.js"
import es from "../locales/es/settings.js"
import ptBR from "../locales/pt-BR/settings.js"

register({ en, es, "pt-BR": ptBR })

const getJSON = async (path) => {
    const r = await fetch(path)
    const body = await r.json().catch(() => ({}))
    if (!r.ok) throw new Error(body.error || r.statusText)
    return body
}

// Envia o manifest para o GitHub num POST de form (o GitHub só aceita assim).
function postManifest(action, manifest) {
    const form = t.form({ method: "post", action, hidden: true },
        t.input({ type: "hidden", name: "manifest", value: manifest }))
    document.body.append(form)
    form.submit()
}

// Lê e limpa o ?github= que o servidor deixa ao voltar do GitHub. Guarda o
// valor por um instante: a página pode ser montada mais de uma vez na entrada.
let githubNotice = ""
function takeGithubNotice() {
    const q = new URLSearchParams(location.search)
    const v = q.get("github")
    if (v) {
        q.delete("github")
        history.replaceState(history.state, "", location.pathname + (q.size ? `?${q}` : ""))
        githubNotice = ["installed", "state", "error"].includes(v) ? v : ""
        setTimeout(() => githubNotice = "", 3000)
    }
    return githubNotice
}

// GitHub App: conectar pelo manifest flow (cria a App no GitHub com um
// clique); a configuração manual (App ID, slug, chave) fica em "Avançado".
function githubSection() {
    const ui = store({
        loading: true, configured: false, appId: "", slug: "", key: "", installUrl: "", busy: false, error: "",
        org: "", connecting: false, notice: takeGithubNotice(), repos: null, reposError: "",
    })
    const loadRepos = () => getJSON("/api/github/repos").then((l) => ui.repos = l).catch((e) => ui.reposError = e.message)
    const apply = (b) => {
        Object.assign(ui, { configured: !!b.configured, appId: b.appId ? String(b.appId) : "", slug: b.slug || "", installUrl: b.installUrl || "" })
        if (ui.configured && !ui.repos) loadRepos()
    }
    getJSON("/api/github").then(apply).catch((e) => ui.error = e.message).finally(() => ui.loading = false)
    if (ui.notice === "installed" && !takeGithubNotice.toasted) { takeGithubNotice.toasted = true; toast(tr("settings.github.notice.installed")); setTimeout(() => takeGithubNotice.toasted = false, 3000) }

    const connect = async (e) => {
        e.preventDefault()
        if (ui.connecting) return
        ui.connecting = true
        ui.error = ""
        try {
            const out = await api("POST", "/api/github/manifest", { org: ui.org.trim() })
            postManifest(out.action, out.manifest)
        } catch (err) {
            ui.error = err.message
            ui.connecting = false
        }
    }
    const save = async (e) => {
        e.preventDefault()
        if (ui.busy) return
        ui.busy = true
        ui.error = ""
        try {
            apply(await api("PUT", "/api/github", { appId: Number(ui.appId), slug: ui.slug.trim(), privateKey: ui.key }))
            ui.key = ""
            toast(tr("settings.github.saved"))
        } catch (err) {
            ui.error = err.message
        } finally { ui.busy = false }
    }
    const field = (label, input) => t.label({ className: "field" }, t.span({ textContent: label }), input)

    const connectForm = () => t.form({ rid: "connect", className: "settings-form", onsubmit: connect },
        field(() => tr("settings.github.org.label"), t.input({
            className: "input mono", autocomplete: "off", spellcheck: false, maxLength: 39,
            placeholder: () => tr("settings.github.org.placeholder"),
            value: () => ui.org, oninput: (e) => { ui.org = e.target.value; ui.error = "" },
        })),
        t.p({ className: "muted", textContent: () => tr("settings.github.org.hint") }),
        t.div({ className: "settings-actions" },
            t.button({ type: "submit", className: "btn btn-primary", disabled: () => ui.connecting || ui.loading },
                () => ui.connecting ? [t.span({ className: "spinner" }), t.span({ textContent: () => tr("settings.github.connecting") })] : [t.span({ textContent: () => tr("settings.github.connect") })]),
        ),
    )
    const connected = () => t.div({ rid: "connected", className: "settings-form" },
        t.p({ className: "muted" },
            t.span({ textContent: () => tr("settings.github.connectedAs") + " " }),
            t.a({ className: "mono", href: `https://github.com/apps/${ui.slug}`, target: "_blank", rel: "noopener", textContent: ui.slug })),
        t.div({}, () => {
            if (ui.reposError) return t.p({ rid: "re", className: "form-error", textContent: ui.reposError })
            if (!ui.repos) return t.p({ rid: "rl", className: "muted", textContent: () => tr("settings.github.repos.loading") })
            if (!ui.repos.length) return t.p({ rid: "r0", className: "muted", textContent: () => tr("settings.github.repos.empty") })
            return t.div({ rid: "rs" },
                t.p({ className: "muted", textContent: () => tr("settings.github.repos.title", { n: ui.repos.length }) }),
                t.ul({ className: "gh-repo-list" }, ...ui.repos.map((r) => t.li({ className: "mono" },
                    t.span({ textContent: r.fullName }),
                    r.private ? t.span({ className: "chip", textContent: () => tr("settings.github.repos.private") }) : null))))
        }),
        t.div({ className: "settings-actions" },
            ui.installUrl ? t.a({ className: "btn", href: ui.installUrl, textContent: () => tr("settings.github.install") }) : null),
    )

    return t.section({ className: "settings-card" },
        t.div({ className: "settings-card-head" },
            t.h3({ textContent: () => tr("settings.github.title") }),
            t.span({ className: "registry-status", hidden: () => ui.loading },
                t.span({ className: () => `dot ${ui.configured ? "dot-running" : "dot-exited"}` }),
                t.span({ textContent: () => tr(ui.configured ? "settings.github.status.configured" : "settings.github.status.missing") })),
        ),
        t.p({ className: "muted", textContent: () => tr("settings.github.text") }),
        t.p({ className: "form-error", role: "alert", hidden: () => ui.notice !== "state" && ui.notice !== "error", textContent: () => ui.notice === "state" ? tr("settings.github.notice.state") : ui.notice === "error" ? tr("settings.github.notice.error") : "" }),
        t.div({}, () => ui.loading ? null : ui.configured ? connected() : connectForm()),
        t.p({ className: "form-error", role: "alert", hidden: () => !ui.error, textContent: () => ui.error }),
        t.details({ className: "settings-advanced" },
            t.summary({ textContent: () => tr("settings.github.advanced") }),
            t.form({ className: "settings-form", onsubmit: save },
                field(() => tr("settings.github.appId.label"), t.input({
                    className: "input mono", inputMode: "numeric", required: true, autocomplete: "off",
                    value: () => ui.appId, oninput: (e) => { ui.appId = e.target.value.replace(/\D/g, ""); ui.error = "" },
                })),
                field(() => tr("settings.github.slug.label"), t.input({
                    className: "input mono", required: true, autocomplete: "off", spellcheck: false, title: () => tr("settings.github.slug.hint"),
                    value: () => ui.slug, oninput: (e) => { ui.slug = e.target.value; ui.error = "" },
                })),
                field(() => tr("settings.github.key.label"), t.textarea({
                    className: "input mono settings-key", rows: 4, spellcheck: false, autocomplete: "off",
                    required: () => !ui.configured,
                    placeholder: () => tr("settings.github.key.placeholder"),
                    value: () => ui.key, oninput: (e) => { ui.key = e.target.value; ui.error = "" },
                })),
                t.p({ className: "muted", hidden: () => !ui.configured, textContent: () => tr("settings.github.key.keep") }),
                t.div({ className: "settings-actions" },
                    t.button({ type: "submit", className: "btn", disabled: () => ui.busy || ui.loading },
                        () => ui.busy ? [t.span({ className: "spinner" }), t.span({ textContent: () => tr("settings.github.busy") })] : [t.span({ textContent: () => tr("settings.github.save") })]),
                ),
            ),
        ),
    )
}

// Lê e limpa o ?gitlab= que o servidor deixa ao voltar do GitLab (mesma
// lógica do ?github=).
let gitlabNotice = ""
function takeGitlabNotice() {
    const q = new URLSearchParams(location.search)
    const v = q.get("gitlab")
    if (v) {
        q.delete("gitlab")
        history.replaceState(history.state, "", location.pathname + (q.size ? `?${q}` : ""))
        gitlabNotice = ["connected", "state", "error"].includes(v) ? v : ""
        setTimeout(() => gitlabNotice = "", 3000)
    }
    return gitlabNotice
}

// Linha "rótulo: valor [Copiar]" do passo a passo do GitLab.
function copyRow(label, value) {
    const ui = store({ copied: false })
    return t.div({ className: "copy-row" },
        t.span({ className: "muted", textContent: label }),
        t.code({ className: "mono", textContent: value }),
        t.button({
            type: "button", className: "btn btn-sm", textContent: () => tr(ui.copied ? "settings.gitlab.copied" : "settings.gitlab.copy"),
            onclick: async () => {
                await navigator.clipboard?.writeText(typeof value === "function" ? value() : value).catch(() => {})
                ui.copied = true
                setTimeout(() => ui.copied = false, 1500)
            },
        }),
    )
}

// GitLab: não há App Manifest. O usuário cria uma OAuth Application na
// instância (passo a passo com os valores prontos) e cola ID + Secret; depois
// "Conectar ao GitLab" faz o OAuth com PKCE.
function gitlabSection() {
    const ui = store({
        loading: true, url: "https://gitlab.com", urlInput: "https://gitlab.com", group: "", clientId: "", secret: "",
        hasApp: false, connected: false, username: "", appName: "", redirectUri: "", scopes: "api",
        busy: false, connecting: false, error: "", notice: takeGitlabNotice(), repos: null, reposError: "",
    })
    const loadRepos = () => getJSON("/api/gitlab/repos").then((l) => ui.repos = l).catch((e) => ui.reposError = e.message)
    const apply = (b) => {
        Object.assign(ui, {
            url: b.url, urlInput: b.url, clientId: b.clientId || "", hasApp: !!b.hasApp, connected: !!b.connected,
            username: b.username || "", appName: b.appName || "", redirectUri: b.redirectUri || "", scopes: b.scopes || "api",
        })
        if (ui.connected && !ui.repos) loadRepos()
        if (!ui.connected) ui.repos = null
    }
    getJSON("/api/gitlab").then(apply).catch((e) => ui.error = e.message).finally(() => ui.loading = false)
    if (ui.notice === "connected" && !takeGitlabNotice.toasted) { takeGitlabNotice.toasted = true; toast(tr("settings.gitlab.notice.connected")); setTimeout(() => takeGitlabNotice.toasted = false, 3000) }

    const base = () => (ui.urlInput.trim() || "https://gitlab.com").replace(/\/+$/, "").replace(/^(?!https?:\/\/)/, "https://")
    const appsUrl = () => ui.group.trim()
        ? `${base()}/groups/${ui.group.trim().split("/").map(encodeURIComponent).join("/")}/-/settings/applications`
        : `${base()}/-/user_settings/applications`
    const run = async (fn) => {
        if (ui.busy) return
        ui.busy = true
        ui.error = ""
        try { await fn() } catch (err) { ui.error = err.message } finally { ui.busy = false }
    }
    const save = (e) => {
        e.preventDefault()
        run(async () => {
            apply(await api("PUT", "/api/gitlab", { url: ui.urlInput.trim(), clientId: ui.clientId.trim(), clientSecret: ui.secret.trim() }))
            ui.secret = ""
            toast(tr("settings.gitlab.saved"))
        })
    }
    const connect = async () => {
        if (ui.connecting) return
        ui.connecting = true
        ui.error = ""
        try {
            const out = await api("POST", "/api/gitlab/connect")
            location.href = out.url
        } catch (err) {
            ui.error = err.message
            ui.connecting = false
        }
    }
    const disconnect = async () => {
        if (!await confirmDialog({
            title: tr("settings.gitlab.disconnect.confirm.title"),
            text: tr("settings.gitlab.disconnect.confirm.text"),
            confirm: tr("settings.gitlab.disconnect"),
            danger: true,
        })) return
        run(async () => apply(await api("DELETE", "/api/gitlab/connection")))
    }
    const field = (label, input) => t.label({ className: "field" }, t.span({ textContent: label }), input)

    // Passo a passo + formulário da Application (também serve para trocar).
    const appForm = () => t.form({ rid: "app", className: "settings-form", onsubmit: save },
        t.ol({ className: "gitlab-steps" },
            t.li({},
                field(() => tr("settings.gitlab.url.label"), t.input({
                    className: "input mono", autocomplete: "off", spellcheck: false, placeholder: "https://gitlab.com",
                    value: () => ui.urlInput, oninput: (e) => { ui.urlInput = e.target.value; ui.error = "" },
                })),
                field(() => tr("settings.gitlab.group.label"), t.input({
                    className: "input mono", autocomplete: "off", spellcheck: false, placeholder: () => tr("settings.gitlab.group.placeholder"),
                    value: () => ui.group, oninput: (e) => { ui.group = e.target.value },
                })),
            ),
            t.li({},
                t.p({},
                    t.span({ textContent: () => tr("settings.gitlab.step.open") + " " }),
                    t.a({ href: appsUrl, target: "_blank", rel: "noopener", className: "mono", textContent: appsUrl })),
                t.div({ className: "copy-rows" },
                    copyRow(() => tr("settings.gitlab.step.name"), () => ui.appName),
                    copyRow(() => tr("settings.gitlab.step.redirect"), () => ui.redirectUri),
                    copyRow(() => tr("settings.gitlab.step.scopes"), () => ui.scopes),
                ),
                t.p({ className: "muted", textContent: () => tr("settings.gitlab.step.confidential") }),
            ),
            t.li({},
                t.p({ textContent: () => tr("settings.gitlab.step.paste") }),
                field(() => tr("settings.gitlab.clientId.label"), t.input({
                    className: "input mono", required: true, autocomplete: "off", spellcheck: false,
                    value: () => ui.clientId, oninput: (e) => { ui.clientId = e.target.value; ui.error = "" },
                })),
                field(() => tr("settings.gitlab.secret.label"), t.input({
                    className: "input mono", type: "password", autocomplete: "off", spellcheck: false,
                    required: () => !ui.hasApp,
                    value: () => ui.secret, oninput: (e) => { ui.secret = e.target.value; ui.error = "" },
                })),
                t.p({ className: "muted", hidden: () => !ui.hasApp, textContent: () => tr("settings.gitlab.secret.keep") }),
            ),
        ),
        t.div({ className: "settings-actions" },
            t.button({ type: "submit", className: () => ui.hasApp ? "btn" : "btn btn-primary", disabled: () => ui.busy || ui.loading || !ui.clientId.trim() },
                () => ui.busy ? [t.span({ className: "spinner" }), t.span({ textContent: () => tr("settings.gitlab.busy") })] : [t.span({ textContent: () => tr("settings.gitlab.save") })]),
        ),
    )
    const connectButton = () => t.div({ rid: "connect", className: "settings-actions" },
        t.button({ type: "button", className: "btn btn-primary", disabled: () => ui.connecting || ui.loading, onclick: connect },
            () => ui.connecting ? [t.span({ className: "spinner" }), t.span({ textContent: () => tr("settings.gitlab.connecting") })] : [t.span({ textContent: () => tr("settings.gitlab.connect") })]))
    const connected = () => t.div({ rid: "connected", className: "settings-form" },
        t.p({ className: "muted" },
            t.span({ textContent: () => tr("settings.gitlab.connectedAs") + " " }),
            t.a({ className: "mono", href: `${ui.url}/${ui.username}`, target: "_blank", rel: "noopener", textContent: ui.username ? `@${ui.username}` : ui.url }),
            t.span({ textContent: ` · ${ui.url.replace(/^https?:\/\//, "")}` })),
        t.div({}, () => {
            if (ui.reposError) return t.p({ rid: "re", className: "form-error", textContent: ui.reposError })
            if (!ui.repos) return t.p({ rid: "rl", className: "muted", textContent: () => tr("settings.github.repos.loading") })
            if (!ui.repos.length) return t.p({ rid: "r0", className: "muted", textContent: () => tr("settings.gitlab.repos.empty") })
            return t.div({ rid: "rs" },
                t.p({ className: "muted", textContent: () => tr("settings.gitlab.repos.title", { n: ui.repos.length }) }),
                t.ul({ className: "gh-repo-list" }, ...ui.repos.map((r) => t.li({ className: "mono" },
                    t.span({ textContent: r.fullName }),
                    r.private ? t.span({ className: "chip", textContent: () => tr("settings.github.repos.private") }) : null))))
        }),
        t.div({ className: "settings-actions" },
            t.button({ type: "button", className: "btn", disabled: () => ui.busy, onclick: disconnect, textContent: () => tr("settings.gitlab.disconnect") })),
    )

    return t.section({ className: "settings-card" },
        t.div({ className: "settings-card-head" },
            t.h3({ textContent: () => tr("settings.gitlab.title") }),
            t.span({ className: "registry-status", hidden: () => ui.loading },
                t.span({ className: () => `dot ${ui.connected ? "dot-running" : "dot-exited"}` }),
                t.span({ textContent: () => tr(ui.connected ? "settings.gitlab.status.connected" : ui.hasApp ? "settings.gitlab.status.ready" : "settings.gitlab.status.missing") })),
        ),
        t.p({ className: "muted", textContent: () => tr("settings.gitlab.text") }),
        t.p({ className: "form-error", role: "alert", hidden: () => ui.notice !== "state" && ui.notice !== "error", textContent: () => ui.notice === "state" ? tr("settings.gitlab.notice.state") : ui.notice === "error" ? tr("settings.gitlab.notice.error") : "" }),
        t.div({}, () => {
            if (ui.loading) return null
            if (ui.connected) return connected()
            if (ui.hasApp) return connectButton()
            return appForm()
        }),
        t.p({ className: "form-error", role: "alert", hidden: () => !ui.error, textContent: () => ui.error }),
        t.details({ className: "settings-advanced", hidden: () => ui.loading || !ui.hasApp },
            t.summary({ textContent: () => tr("settings.gitlab.advanced") }),
            t.div({}, () => ui.hasApp ? appForm() : null),
        ),
    )
}

// Mostra o token (ou o link de convite) recém-criado uma única vez, com
// botão de copiar.
function newTokenDialog(token, title = () => tr("settings.tokens.new.title"), text = () => tr("settings.tokens.new.text")) {
    const ui = store({ copied: false })
    const dialog = t.dialog({ className: "modal" },
        t.h2({ className: "modal-title", textContent: title }),
        t.p({ className: "modal-text", textContent: text }),
        t.div({ className: "token-reveal" },
            t.input({ className: "input mono", readOnly: true, value: token, onfocus: (e) => e.target.select() }),
            t.button({
                type: "button", className: "btn", textContent: () => tr(ui.copied ? "settings.tokens.new.copied" : "settings.tokens.new.copy"),
                onclick: async () => { await navigator.clipboard?.writeText(token).catch(() => {}); ui.copied = true },
            }),
        ),
        t.div({ className: "modal-actions" },
            t.button({ type: "button", className: "btn btn-primary", textContent: () => tr("settings.tokens.new.done"), onclick: () => closeModal(dialog, { remove: true }) }),
        ),
    )
    dialog.addEventListener("cancel", (e) => { e.preventDefault(); closeModal(dialog, { remove: true }) })
    document.body.append(dialog)
    dialog.showModal()
}

// ---------- escopo de token (Configurações e consentimento do OAuth) ----------

export const SCOPE_LEVELS = ["read", "operate", "admin"]
// Chaves literais (o check-i18n confere cada uma).
const SCOPE_TEXT = {
    read: { label: () => tr("settings.scope.read"), hint: () => tr("settings.scope.read.hint"), short: () => tr("settings.scope.read.short") },
    operate: { label: () => tr("settings.scope.operate"), hint: () => tr("settings.scope.operate.hint"), short: () => tr("settings.scope.operate.short") },
    admin: { label: () => tr("settings.scope.admin"), hint: () => tr("settings.scope.admin.hint"), short: () => tr("settings.scope.admin.short") },
}

// newScope: o estado do seletor (níveis marcados e apps).
export const newScope = ({ read = true, operate = true, admin = false, all = true, apps = [] } = {}) => store({ read, operate, admin, all, apps })
export const scopeBody = (s) => ({ levels: SCOPE_LEVELS.filter((l) => s[l]), apps: s.all ? null : [...s.apps] })
export const scopeValid = (s) => (s.read || s.admin) && (s.all || s.apps.length > 0)

// scopeText resume um escopo do servidor ({levels, apps}).
export function scopeText(sc) {
    if (!sc) return tr("settings.scope.legacy")
    const apps = sc.apps?.length ? sc.apps.join(", ") : tr("settings.scope.allApps.short")
    return `${sc.levels.map((l) => SCOPE_TEXT[l]?.short() ?? l).join(" + ")} · ${apps}`
}

// scopePicker: níveis (operate implica read) e apps (todas ou uma lista).
// levels: os que dá para marcar (o pedido do cliente; admin só para admin);
// fixedApps: o cliente pediu uma lista, então "todas" não é opção.
export function scopePicker(s, { levels = SCOPE_LEVELS, apps = [], fixedApps = false } = {}) {
    const level = (name) => t.label({ className: "check-row", hidden: !levels.includes(name) },
        t.input({
            type: "checkbox", name: `scope-${name}`, checked: () => s[name],
            onchange: (e) => {
                s[name] = e.target.checked
                if (name === "operate" && s.operate) s.read = true
                if (name === "read" && !s.read) s.operate = false
            },
        }),
        t.span({},
            t.span({ textContent: SCOPE_TEXT[name].label }),
            t.span({ className: "muted", textContent: SCOPE_TEXT[name].hint })))
    const toggle = (app, on) => { s.apps = on ? [...new Set([...s.apps, app])] : s.apps.filter((a) => a !== app) }
    const radio = (all) => t.label({ className: "check-row" },
        t.input({ type: "radio", name: "scope-apps", checked: () => s.all === all, onchange: () => { s.all = all } }),
        t.span({ textContent: () => tr(all ? "settings.scope.allApps" : "settings.scope.someApps") }))
    return t.div({ className: "scope-picker" },
        t.span({ className: "field-label", textContent: () => tr("settings.scope.levels") }),
        ...SCOPE_LEVELS.map(level),
        t.span({ className: "field-label", textContent: () => tr("settings.scope.apps") }),
        ...(fixedApps ? [] : [radio(true), radio(false)]),
        t.div({ className: "scope-app-list", hidden: () => s.all },
            apps.length ? null : t.p({ className: "muted", textContent: () => tr("settings.users.noApps") }),
            ...apps.map((app) => t.label({ className: "check-row" },
                t.input({ type: "checkbox", name: `scope-app-${app}`, checked: () => s.apps.includes(app), onchange: (e) => toggle(app, e.target.checked) }),
                t.span({ className: "mono", textContent: app })))),
    )
}

// appNames: as apps que o usuário enxerga (sem repetir ambientes).
export const appNames = () => getJSON("/api/apps").then((l) => [...new Set(l.map((a) => a.name))].sort()).catch(() => [])

// Modal do token novo: nome, escopo e validade (7, 30 ou 90 dias).
function tokenDialog(apps) {
    return new Promise((resolve) => {
        const scope = newScope({ admin: false })
        const ui = store({ name: "", days: 30, error: "", busy: false })
        const submit = async (e) => {
            e.preventDefault()
            if (ui.busy) return
            if (!ui.name.trim() || !scopeValid(scope)) { ui.error = tr("settings.scope.invalid"); return }
            ui.busy = true
            ui.error = ""
            try {
                const out = await api("POST", "/api/tokens", { name: ui.name.trim(), scope: scopeBody(scope), days: ui.days })
                closeModal(dialog, { remove: true })
                resolve(out)
            } catch (err) { ui.error = err.message } finally { ui.busy = false }
        }
        const dialog = t.dialog({ className: "modal" },
            t.form({ onsubmit: submit },
                t.h2({ className: "modal-title", textContent: () => tr("settings.tokens.dialog.title") }),
                t.label({ className: "field" },
                    t.span({ textContent: () => tr("settings.tokens.name.label") }),
                    t.input({
                        className: "input", name: "token-name", maxLength: 64, autocomplete: "off", placeholder: () => tr("settings.tokens.name.placeholder"),
                        value: () => ui.name, oninput: (e) => { ui.name = e.target.value; ui.error = "" },
                    })),
                scopePicker(scope, { levels: isAdmin() ? SCOPE_LEVELS : ["read", "operate"], apps }),
                t.label({ className: "field" },
                    t.span({ textContent: () => tr("settings.tokens.days.label") }),
                    t.select({ className: "input", name: "token-days", onchange: (e) => { ui.days = Number(e.target.value) } },
                        ...[7, 30, 90].map((n) => t.option({ value: n, selected: () => ui.days === n, textContent: () => tr("settings.tokens.days.option", { n }) })))),
                t.p({ className: "form-error", role: "alert", hidden: () => !ui.error, textContent: () => ui.error }),
                t.div({ className: "modal-actions" },
                    t.button({ type: "button", className: "btn", textContent: () => tr("common.cancel"), onclick: () => { closeModal(dialog, { remove: true }); resolve(null) } }),
                    t.button({ type: "submit", className: "btn btn-primary", disabled: () => ui.busy },
                        () => ui.busy ? [t.span({ className: "spinner" }), t.span({ textContent: () => tr("settings.tokens.busy") })] : [t.span({ textContent: () => tr("settings.tokens.create") })])),
            ),
        )
        dialog.addEventListener("cancel", () => resolve(null))
        document.body.append(dialog)
        dialog.showModal()
    })
}

function tokensSection() {
    const ui = store({ list: [], loading: true, error: "" })
    const load = () => getJSON("/api/tokens").then((l) => ui.list = l).catch((e) => ui.error = e.message).finally(() => ui.loading = false)
    load()

    const create = async () => {
        ui.error = ""
        const out = await tokenDialog(await appNames())
        if (!out) return
        newTokenDialog(out.token)
        await load()
    }
    const revoke = async (tok) => {
        if (!await confirmDialog({
            title: tr("settings.tokens.delete.confirm.title", { name: tok.name }),
            text: tr("settings.tokens.delete.confirm.text"),
            confirm: tr("settings.tokens.delete.submit"),
            danger: true,
        })) return
        try {
            await api("DELETE", `/api/tokens/${encodeURIComponent(tok.id)}`)
            await load()
        } catch (err) { ui.error = err.message }
    }
    const expiry = (tok) => {
        const date = fmtDate(new Date(tok.expiresAt))
        if (new Date(tok.expiresAt) <= new Date()) return tr("settings.tokens.expired", { date })
        return tok.legacy ? tr("settings.tokens.legacy", { date }) : tr("settings.tokens.expiresAt", { date })
    }
    const row = (tok) => t.li({ rid: tok.id, className: "token-row" },
        t.div({ className: "token-main" },
            t.strong({ textContent: tok.name }),
            t.span({ className: "muted", textContent: () => scopeText(tok.scope) }),
            t.span({
                className: () => tok.legacy || new Date(tok.expiresAt) <= new Date() ? "token-warn" : "muted", textContent: () => [
                    tr("settings.tokens.createdAt", { date: fmtDate(new Date(tok.createdAt)) }),
                    tok.lastUsedAt ? tr("settings.tokens.lastUsed", { date: fmtDate(new Date(tok.lastUsedAt)) }) : tr("settings.tokens.neverUsed"),
                    expiry(tok),
                ].join(" · "),
            }),
        ),
        t.button({ type: "button", className: "icon-btn icon-btn-danger", title: () => tr("settings.tokens.delete.title"), onclick: () => revoke(tok) },
            t.span({ className: "icon icon-trash" })),
    )
    // T7: tokens sem escopo (de antes da atualização) param de valer.
    const legacy = () => ui.list.find((tok) => tok.legacy && new Date(tok.expiresAt) > new Date())

    return t.section({ className: "settings-card" },
        t.div({ className: "settings-card-head" },
            t.h3({ textContent: () => tr("settings.tokens.title") }),
            t.button({ type: "button", className: "btn btn-primary", onclick: create, textContent: () => tr("settings.tokens.create") }),
        ),
        t.p({ className: "muted", textContent: () => tr("settings.tokens.text") }),
        t.div({ className: "proxy-banner token-banner", role: "status", hidden: () => !legacy() },
            t.span({ className: "icon-dot warn" }),
            t.p({ textContent: () => legacy() ? tr("settings.tokens.legacyBanner", { date: fmtDate(new Date(legacy().expiresAt)) }) : "" })),
        t.p({ className: "form-error", role: "alert", hidden: () => !ui.error, textContent: () => ui.error }),
        t.div({}, () => {
            if (ui.loading) return skeleton(t.ul({ className: "token-list" }, row({ id: "x", name: "token", createdAt: new Date().toISOString(), expiresAt: new Date().toISOString(), scope: { levels: ["read"] } })))
            if (!ui.list.length) return t.p({ rid: "empty", className: "muted", textContent: () => tr("settings.tokens.empty") })
            return t.ul({ className: "token-list" }, ...ui.list.map(row))
        }),
    )
}

// T9: os logins da CLI e do MCP (sessões do OAuth), cada um revogável.
function sessionsSection() {
    const ui = store({ list: [], loading: true, error: "" })
    const load = () => getJSON("/api/sessions").then((l) => ui.list = l).catch((e) => ui.error = e.message).finally(() => ui.loading = false)
    load()
    const revoke = async (se) => {
        if (!await confirmDialog({
            title: tr("settings.sessions.confirm.title", { client: se.client }),
            text: tr("settings.sessions.confirm.text"),
            confirm: tr("settings.tokens.delete.submit"),
            danger: true,
        })) return
        try {
            await api("DELETE", `/api/sessions/${encodeURIComponent(se.id)}`)
            await load()
        } catch (err) { ui.error = err.message }
    }
    const row = (se) => t.li({ rid: se.id, className: "token-row" },
        t.div({ className: "token-main" },
            t.strong({ textContent: se.client }),
            t.span({ className: "muted", textContent: () => scopeText(se.scope) }),
            t.span({
                className: "muted", textContent: () => tr("settings.sessions.row", {
                    created: fmtDate(new Date(se.createdAt)), used: fmtDate(new Date(se.lastUsedAt)), expires: fmtDate(new Date(se.expiresAt)),
                }),
            }),
        ),
        t.button({ type: "button", className: "icon-btn icon-btn-danger", title: () => tr("settings.sessions.revoke"), onclick: () => revoke(se) },
            t.span({ className: "icon icon-trash" })),
    )
    return t.section({ className: "settings-card" },
        t.h3({ textContent: () => tr("settings.sessions.title") }),
        t.p({ className: "muted", textContent: () => tr("settings.sessions.text") }),
        t.p({ className: "form-error", role: "alert", hidden: () => !ui.error, textContent: () => ui.error }),
        t.div({}, () => {
            if (ui.loading) return null
            if (!ui.list.length) return t.p({ rid: "empty", className: "muted", textContent: () => tr("settings.sessions.empty") })
            return t.ul({ className: "token-list" }, ...ui.list.map(row))
        }),
    )
}

const roleLabel = (role) => role === "admin" ? tr("settings.users.role.admin") : tr("settings.users.role.member")
const levelLabel = (level) => level === "operate" ? tr("settings.users.level.operate") : tr("settings.users.level.view")
// Resumo do acesso: "Admin" ou "web (operar), api (ver)".
const accessText = (x) => x.role === "admin" ? tr("settings.users.access.all")
    : Object.keys(x.grants).sort().map((app) => `${app} (${levelLabel(x.grants[app])})`).join(", ") || tr("settings.users.access.none")

// Modal de papel + acesso por app (convite novo ou edição de um usuário).
// lockAdmin: o último admin não pode deixar de ser admin.
function accessDialog({ title, submit, role = "member", grants = {}, apps, lockAdmin = false }) {
    return new Promise((resolve) => {
        const ui = store({ role, grants: { ...grants } })
        // Apps que existem + as que o usuário já tinha (uma pode ter sido removida por fora).
        const names = [...new Set([...apps, ...Object.keys(grants)])].sort()
        const dialog = t.dialog({ className: "modal" },
            t.form({ method: "dialog", onsubmit: () => done({ role: ui.role, grants: ui.role === "admin" ? {} : ui.grants }) },
                t.h2({ className: "modal-title", textContent: title }),
                t.label({ className: "field" },
                    t.span({ textContent: () => tr("settings.users.role.label") }),
                    t.select({ className: "input", disabled: lockAdmin, onchange: (e) => ui.role = e.target.value },
                        ...["member", "admin"].map((r) => t.option({ value: r, textContent: () => roleLabel(r), selected: () => ui.role === r }))),
                    t.span({ className: "muted", textContent: () => lockAdmin ? tr("settings.users.lastAdmin") : tr(ui.role === "admin" ? "settings.users.role.admin.hint" : "settings.users.role.member.hint") }),
                ),
                t.div({ className: "access-grid", hidden: () => ui.role === "admin" },
                    names.length ? null : t.p({ className: "muted", textContent: () => tr("settings.users.noApps") }),
                    ...names.map((app) => t.label({ className: "access-row" },
                        t.span({ className: "mono", textContent: app }),
                        t.select({
                            className: "input", "html-aria-label": app,
                            onchange: (e) => {
                                const next = { ...ui.grants }
                                if (e.target.value) next[app] = e.target.value
                                else delete next[app]
                                ui.grants = next
                            },
                        },
                            t.option({ value: "", textContent: () => tr("settings.users.level.none"), selected: () => !ui.grants[app] }),
                            ...["view", "operate"].map((l) => t.option({ value: l, textContent: () => levelLabel(l), selected: () => ui.grants[app] === l })))))),
                t.div({ className: "modal-actions" },
                    t.button({ type: "button", className: "btn", textContent: () => tr("common.cancel"), onclick: () => done(null) }),
                    t.button({ type: "submit", className: "btn btn-primary", textContent: submit }),
                ),
            ),
        )
        let settled = false
        function done(value) {
            if (settled) return
            settled = true
            closeModal(dialog, { remove: true })
            resolve(value)
        }
        dialog.addEventListener("cancel", (e) => { e.preventDefault(); done(null) })
        document.body.append(dialog)
        dialog.showModal()
    })
}

// Usuários e convites (só admin). O convite vira um link de uso único que o
// admin copia e manda por conta própria: o dokk não envia e-mail.
function usersSection() {
    const ui = store({ users: [], invites: [], apps: [], require2fa: false, loading: true, error: "" })
    const load = () => getJSON("/api/users").then((b) => { ui.users = b.users; ui.invites = b.invites; ui.require2fa = !!b.require2fa }).catch((e) => ui.error = e.message).finally(() => ui.loading = false)
    load()
    getJSON("/api/apps").then((l) => ui.apps = l.map((a) => a.name)).catch(() => {})
    const lastAdmin = (u) => u.role === "admin" && ui.users.filter((x) => x.role === "admin").length === 1
    const run = async (fn) => {
        ui.error = ""
        try { await fn() } catch (err) { ui.error = err.message }
        await load()
    }
    const invite = async () => {
        const access = await accessDialog({ title: tr("settings.users.invite.title"), submit: tr("settings.users.invite.submit"), apps: ui.apps })
        if (!access) return
        run(async () => {
            const out = await api("POST", "/api/invites", access)
            newTokenDialog(out.url, () => tr("settings.users.invite.created.title"), () => tr("settings.users.invite.created.text"))
        })
    }
    const edit = async (u) => {
        const access = await accessDialog({ title: tr("settings.users.edit.title", { name: u.name || u.email }), submit: tr("common.save"), role: u.role, grants: u.grants, apps: ui.apps, lockAdmin: lastAdmin(u) })
        if (access) run(() => api("PUT", `/api/users/${encodeURIComponent(u.id)}`, access))
    }
    const remove = async (u) => {
        if (!await confirmDialog({
            title: tr("settings.users.remove.confirm.title", { name: u.name || u.email }),
            text: tr("settings.users.remove.confirm.text"),
            confirm: tr("common.remove"),
            danger: true,
        })) return
        run(() => api("DELETE", `/api/users/${encodeURIComponent(u.id)}`))
    }
    const revoke = (i) => run(() => api("DELETE", `/api/invites/${encodeURIComponent(i.id)}`))
    // Exigir 2FA de todos: o servidor recusa se quem liga ainda não tem o seu.
    const require2fa = async (e) => {
        await run(() => api("PUT", "/api/2fa/required", { required: e.target.checked }))
        e.target.checked = ui.require2fa
    }
    const userRow = (u) => t.li({ rid: u.id, className: "token-row" },
        t.div({ className: "token-main" },
            t.strong({ textContent: () => (u.name || u.email) + (u.id === me.id ? ` · ${tr("settings.users.you")}` : "") }),
            t.span({ className: "muted", textContent: () => [u.name ? u.email : "", roleLabel(u.role), accessText(u), tr(u.twoFactor ? "settings.users.twoFactor.on" : "settings.users.twoFactor.off")].filter(Boolean).join(" · ") }),
        ),
        t.button({ type: "button", className: "icon-btn", title: () => tr("settings.users.edit.aria"), "html-aria-label": () => tr("settings.users.edit.aria"), onclick: () => edit(u) },
            t.span({ className: "icon icon-edit" })),
        t.button({
            type: "button", className: "icon-btn icon-btn-danger", disabled: lastAdmin(u),
            title: () => lastAdmin(u) ? tr("settings.users.lastAdmin") : tr("common.remove"), "html-aria-label": () => tr("common.remove"), onclick: () => remove(u),
        }, t.span({ className: "icon icon-trash" })),
    )
    const inviteRow = (i) => t.li({ rid: i.id, className: "token-row" },
        t.div({ className: "token-main" },
            t.strong({ textContent: () => tr("settings.users.invite.pending") }),
            t.span({ className: "muted", textContent: () => [roleLabel(i.role), accessText(i), tr("settings.users.invite.expires", { date: fmtDate(new Date(i.expiresAt)) })].join(" · ") }),
        ),
        t.button({ type: "button", className: "icon-btn icon-btn-danger", title: () => tr("settings.users.invite.revoke"), "html-aria-label": () => tr("settings.users.invite.revoke"), onclick: () => revoke(i) },
            t.span({ className: "icon icon-trash" })),
    )
    return t.section({ className: "settings-card" },
        t.div({ className: "settings-card-head" },
            t.h3({ textContent: () => tr("settings.users.title") }),
            t.button({ type: "button", className: "btn btn-primary", onclick: invite, textContent: () => tr("settings.users.invite") }),
        ),
        t.p({ className: "muted", textContent: () => tr("settings.users.text") }),
        t.label({ className: "check-row" },
            t.input({ type: "checkbox", name: "require2fa", checked: () => ui.require2fa, disabled: () => ui.loading, onchange: require2fa }),
            t.span({},
                t.span({ textContent: () => tr("settings.users.require2fa") }),
                t.span({ className: "muted", textContent: () => tr("settings.users.require2fa.hint") }))),
        t.p({ className: "form-error", role: "alert", hidden: () => !ui.error, textContent: () => ui.error }),
        t.div({}, () => ui.loading
            ? skeleton(t.ul({ className: "token-list" }, userRow({ id: "x", name: "user", email: "user@example.com", role: "member", grants: {} })))
            : t.ul({ className: "token-list" }, ...ui.users.map(userRow), ...ui.invites.map(inviteRow))),
    )
}

// Troca da própria senha: pede a atual e, com 2FA ligado, também um segundo
// fator (código do app, de recuperação ou uma chave); as outras sessões e os
// tokens caem.
function passwordSection() {
    const ui = store({ current: "", password: "", code: "", busy: false, error: "" })
    const keyOK = () => me.factors.includes("webauthn") && webauthnSupported()
    const change = async (extra) => {
        if (ui.busy) return
        ui.busy = true
        ui.error = ""
        try {
            await api("PUT", "/api/password", { current: ui.current, password: ui.password, ...await extra() })
            ui.current = ui.password = ui.code = ""
            toast(tr("settings.password.saved"))
        } catch (err) {
            ui.error = err instanceof DOMException ? tr("settings.security.keys.failed") : err.message
        } finally { ui.busy = false }
    }
    const save = (e) => {
        e.preventDefault()
        change(async () => me.twoFactor ? { code: ui.code.trim() } : {})
    }
    // Pela chave: o formulário precisa estar válido (senhas), menos o código.
    const withKey = (e) => {
        const form = e.target.closest("form")
        if (!form.current.reportValidity() || !form.password.reportValidity()) return
        change(async () => ({ credential: await getAssertion(await api("POST", "/api/password/webauthn/begin")) }))
    }
    const input = (key, autocomplete, label) => t.label({ className: "field" },
        t.span({ textContent: label }),
        t.input({ className: "input", name: key, type: "password", autocomplete, required: true, minLength: key === "password" ? 10 : 1, value: () => ui[key], oninput: (e) => { ui[key] = e.target.value; ui.error = "" } }))
    return t.section({ className: "settings-card" },
        t.h3({ textContent: () => tr("settings.password.title") }),
        t.p({ className: "muted", textContent: () => tr("settings.password.text") }),
        t.form({ className: "settings-form", onsubmit: save },
            input("current", "current-password", () => tr("settings.password.current")),
            input("password", "new-password", () => tr("settings.password.new")),
            t.label({ className: "field", hidden: () => !me.twoFactor },
                t.span({ textContent: () => tr("settings.password.code") }),
                t.input({ className: "input mono", name: "code", autocomplete: "one-time-code", spellcheck: false, required: () => me.twoFactor, value: () => ui.code, oninput: (e) => { ui.code = e.target.value; ui.error = "" } })),
            t.p({ className: "form-error", role: "alert", hidden: () => !ui.error, textContent: () => ui.error }),
            t.div({ className: "settings-actions" },
                t.button({ type: "submit", className: "btn btn-primary", disabled: () => ui.busy, textContent: () => tr("settings.password.submit") }),
                t.button({ type: "button", className: "btn", hidden: () => !me.twoFactor || !keyOK(), disabled: () => ui.busy, onclick: withKey, textContent: () => tr("settings.password.withKey") })),
        ),
    )
}

// Página Configurações: para o admin, GitHub e GitLab lado a lado e os
// usuários; para todos, os próprios tokens de API, o 2FA e a troca de senha.
export function settings() {
    return t.main({ className: "page" },
        t.header({ className: "page-head" },
            t.div({ className: "title" }, t.h1({ textContent: () => tr("settings.title") })),
        ),
        t.div({ className: "settings" },
            ...(isAdmin() ? [t.div({ className: "settings-providers" }, githubSection(), gitlabSection()), usersSection()] : []),
            tokensSection(),
            sessionsSection(),
            securitySection(),
            passwordSection()),
    )
}

// Próxima versão (patch) a partir da maior estável da lista.
function nextVersion(versions) {
    let cur = [0, 0, 0]
    for (const v of versions) {
        const m = /^(\d+)\.(\d+)\.(\d+)$/.exec(v || "")
        if (!m) continue
        const n = m.slice(1).map(Number)
        if (n[0] > cur[0] || (n[0] === cur[0] && (n[1] > cur[1] || (n[1] === cur[1] && n[2] > cur[2])))) cur = n
    }
    return `${cur[0]}.${cur[1]}.${cur[2] + 1}`
}


// "Conectar GitHub" dentro da app: leva ao GitHub na mesma aba (criar a App,
// se falta, e instalar) e, na volta (?github=<resultado> na URL da app), mostra
// o que houve. outcome vem de lá: { kind, repo }. Quem opera a app vê o botão;
// só o admin cria a App, e o membro sem ela é mandado a um admin.
export function githubConnect(name, env, outcome, onLinked) {
    const base = `/api/apps/${encodeURIComponent(name)}/github`
    const ui = store({ loading: true, configured: false, canSetup: false, choices: [], busy: false, error: "", kind: outcome?.kind || "", repo: outcome?.repo || "" })
    const load = () => getJSON(`${base}/connect`)
        .then((c) => Object.assign(ui, { configured: c.configured, canSetup: c.canSetup, choices: c.choices || [] }))
        .catch((e) => ui.error = e.message)
        .finally(() => ui.loading = false)
    load()
    if (ui.kind === "linked") {
        if (!outcome.toasted) { outcome.toasted = true; toast(tr("settings.connect.linked", { repo: ui.repo })) }
        onLinked?.()
    }
    const connect = async () => {
        if (ui.busy) return
        ui.busy = true
        ui.error = ""
        try {
            const out = await api("POST", `${base}/connect`, { env })
            if (out.mode === "manifest") postManifest(out.action, out.manifest)
            else location.assign(out.url)
        } catch (err) {
            ui.error = err.message
            ui.busy = false
        }
    }
    const choose = async (repo) => {
        if (ui.busy) return
        ui.busy = true
        ui.error = ""
        try {
            await api("POST", `${base}/link`, { repo })
            Object.assign(ui, { kind: "linked", repo, choices: [] })
            toast(tr("settings.connect.linked", { repo }))
            onLinked?.()
        } catch (err) {
            ui.error = err.message
        } finally { ui.busy = false }
    }
    const NOTICE = { none: "settings.connect.none", taken: "settings.connect.taken", pending: "settings.connect.pending", error: "settings.connect.error", state: "settings.connect.state" }
    return t.div({ className: "github-connect" },
        () => ui.loading ? null : !ui.configured && !ui.canSetup
            ? t.p({ rid: "ask", className: "muted", textContent: () => tr("settings.connect.askAdmin") })
            : t.button({ rid: "go", type: "button", className: "btn btn-primary", disabled: () => ui.busy, onclick: connect },
                () => ui.busy ? [t.span({ className: "spinner" }), t.span({ textContent: () => tr("settings.connect.busy") })] : [t.span({ textContent: () => tr("settings.connect.button") })]),
        () => NOTICE[ui.kind] ? t.p({ rid: "notice", className: ui.kind === "none" || ui.kind === "pending" || ui.kind === "taken" ? "muted" : "form-error", role: "status", textContent: () => tr(NOTICE[ui.kind]) }) : null,
        () => ui.kind === "linked" && ui.repo ? t.p({ rid: "linked", className: "muted", textContent: () => tr("settings.connect.linked", { repo: ui.repo }) }) : null,
        () => ui.choices.length ? t.div({ rid: "choose", className: "github-choose" },
            t.p({ className: "muted", textContent: () => tr("settings.connect.choose") }),
            ...ui.choices.map((r) => t.div({ rid: r.fullName, className: "github-choice" },
                t.span({ className: "mono", textContent: r.fullName }),
                t.button({ type: "button", className: "btn", disabled: () => ui.busy, onclick: () => choose(r.fullName), textContent: () => tr("settings.connect.link") })))) : null,
        t.p({ className: "form-error", role: "alert", hidden: () => !ui.error, textContent: () => ui.error }),
    )
}

// Cartão enxuto da aba Configurações para quem opera a app mas não é admin
// (o admin tem o appRepoCard completo).
export function githubConnectCard(name, env, outcome) {
    const ui = store({ repo: null })
    getJSON(`/api/apps/${encodeURIComponent(name)}/github`).then((l) => ui.repo = l.repo).catch(() => {})
    return t.section({ className: "settings-card" },
        t.h3({ textContent: () => tr("settings.appRepo.title") }),
        t.p({ className: "muted", textContent: () => ui.repo ? tr("settings.connect.current", { repo: ui.repo }) : tr("settings.appRepo.text") }),
        githubConnect(name, env, outcome, () => getJSON(`/api/apps/${encodeURIComponent(name)}/github`).then((l) => ui.repo = l.repo).catch(() => {})))
}

const PROVIDERS = [{ key: "github", label: "GitHub" }, { key: "gitlab", label: "GitLab" }]

// Cartão da aba Configurações da app: vincula a app a um repo do GitHub ou
// do GitLab (rotas neutras /repo).
export function appRepoCard(name, env, outcome) {
    const base = `/api/apps/${encodeURIComponent(name)}/repo`
    const ui = store({
        loading: true, provider: "github", linkedProvider: null, repo: null, installed: false, input: "", busy: false, error: "",
        repos: [], format: "v{version}", formatInput: "v{version}", versions: [],
        github: { configured: false, installUrl: "" }, gitlab: { connected: false },
    })
    const listId = `repos-${name}`
    const ready = (p) => p === "gitlab" ? ui.gitlab.connected : ui.github.configured
    Promise.all([getJSON(base), getJSON("/api/github").catch(() => ({})), getJSON("/api/gitlab").catch(() => ({}))])
        .then(([link, gh, gl]) => {
            ui.github = { configured: !!gh.configured, installUrl: gh.installUrl || "" }
            ui.gitlab = { connected: !!gl.connected }
            applyLink(link)
            // Sem vínculo: começa no provedor conectado (GitHub se os dois).
            if (!link.repo && !ui.github.configured && ui.gitlab.connected) ui.provider = "gitlab"
            if (ui.github.configured || ui.gitlab.connected) getJSON("/api/repos").then((l) => ui.repos = l).catch(() => {})
        })
        .catch((e) => ui.error = e.message)
        .finally(() => ui.loading = false)

    const applyLink = (link) => {
        Object.assign(ui, { repo: link.repo, installed: link.installed, input: link.repo || "", linkedProvider: link.provider || null })
        if (link.provider) ui.provider = link.provider
        ui.format = ui.formatInput = link.tagFormat || "v{version}"
        loadVersions()
    }
    const loadVersions = () => {
        ui.versions = []
        if (ui.repo && ui.installed) getJSON(`${base}/releases`).then((l) => ui.versions = l.map((r) => r.version)).catch(() => {})
    }
    const run = async (fn) => {
        if (ui.busy) return
        ui.busy = true
        ui.error = ""
        try {
            applyLink(await fn())
        } catch (err) {
            ui.error = err.message
        } finally { ui.busy = false }
    }
    // Um repo que já é de outra app volta 409 com o nome dela: pergunta antes de
    // reenviar com force (o admin pode, de propósito).
    const save = (e) => {
        e.preventDefault()
        const put = (force) => api("PUT", base, { provider: ui.provider, repo: ui.input.trim(), tagFormat: ui.formatInput.trim(), ...(force ? { force: true } : {}) })
        run(() => put(false).catch(async (err) => {
            if (err.status !== 409 || !await confirmDialog({ title: tr("settings.appRepo.force.title"), text: err.message, confirm: tr("settings.appRepo.force.confirm") })) throw err
            return put(true)
        }))
    }
    const formatOK = () => (ui.formatInput.trim().match(/\{version\}/g) || []).length === 1
    const dirty = () => ui.input.trim() !== (ui.repo || "") || ui.provider !== (ui.linkedProvider || ui.provider) || (!!ui.input.trim() && ui.formatInput.trim() !== ui.format)
    const unlink = () => run(() => api("DELETE", base))
    const reposOf = () => ui.repos.filter((r) => (r.provider || "github") === ui.provider)
    const label = (p) => PROVIDERS.find((x) => x.key === p)?.label || p

    return t.section({ className: "settings-card" },
        t.h3({ textContent: () => tr("settings.appRepo.title") }),
        t.p({ className: "muted", textContent: () => tr("settings.appRepo.text") }),
        githubConnect(name, env, outcome, () => getJSON(base).then(applyLink).catch(() => {})),
        t.form({ className: "rename-form", onsubmit: save },
            t.select({
                className: "input repo-provider", "html-aria-label": () => tr("settings.appRepo.provider.label"), disabled: () => ui.loading || ui.busy,
                onchange: (e) => { ui.provider = e.target.value; ui.error = ""; if (ui.provider !== ui.linkedProvider) ui.input = "" },
            }, ...PROVIDERS.map((p) => t.option({ value: p.key, textContent: p.label, selected: () => ui.provider === p.key }))),
            t.input({
                className: "input mono", autocomplete: "off", spellcheck: false, "html-aria-label": () => tr("settings.appRepo.repo.label"),
                "html-list": listId, type: "search",
                placeholder: () => reposOf().length ? tr("settings.appRepo.repo.pick") : ui.provider === "gitlab" ? "group/project" : "owner/repo",
                disabled: () => ui.loading || ui.busy,
                value: () => ui.input, oninput: (e) => { ui.input = e.target.value; ui.error = "" },
            }),
            t.button({ type: "submit", className: "btn", disabled: () => ui.busy || !ui.input.trim() || !formatOK() || !dirty() },
                () => ui.busy ? [t.span({ className: "spinner" }), t.span({ textContent: () => tr("settings.appRepo.busy") })] : [t.span({ textContent: () => tr("settings.appRepo.save") })]),
            t.datalist({ id: listId }, () => reposOf().map((r) => t.option({ rid: `${r.provider}:${r.fullName}`, value: r.fullName }))),
            () => ui.repo ? t.button({ rid: "unlink", type: "button", className: "btn", disabled: () => ui.busy, onclick: unlink, textContent: () => tr("settings.appRepo.unlink") }) : null,
        ),
        t.label({ className: "field tag-format" },
            t.span({ textContent: () => tr("settings.appRepo.format.label") }),
            t.input({
                className: "input mono", autocomplete: "off", spellcheck: false, maxLength: 100,
                placeholder: "v{version}", disabled: () => ui.loading || ui.busy,
                value: () => ui.formatInput, oninput: (e) => { ui.formatInput = e.target.value; ui.error = "" },
            }),
            t.span({
                className: () => formatOK() ? "muted" : "form-error",
                textContent: () => formatOK()
                    ? tr("settings.appRepo.format.next", { tag: ui.formatInput.trim().replace("{version}", nextVersion(ui.versions)) })
                    : tr("settings.appRepo.format.invalid"),
            }),
        ),
        t.p({ className: "form-error", role: "alert", hidden: () => !ui.error, textContent: () => ui.error }),
        t.div({ className: "settings-status", hidden: () => ui.loading || !ui.repo }, () => {
            const p = ui.linkedProvider || "github"
            if (!ready(p)) {
                return t.p({ rid: `nc-${p}`, className: "muted" },
                    t.span({ textContent: () => tr(p === "gitlab" ? "settings.appRepo.gitlab.notConnected" : "settings.appRepo.github.notConfigured") + " " }),
                    t.a({ href: withBase("/settings"), textContent: () => tr("settings.appRepo.configure") }))
            }
            if (ui.installed) {
                return t.span({ rid: `ok-${p}`, className: "registry-status" }, t.span({ className: "dot dot-running" }),
                    t.span({ textContent: () => tr("settings.appRepo.ok", { provider: label(p) }) }))
            }
            if (p === "gitlab") {
                return t.p({ rid: "na-gitlab", className: "muted" },
                    t.span({ className: "registry-status" }, t.span({ className: "dot dot-exited" }), t.span({ textContent: () => tr("settings.appRepo.gitlab.noAccess") })))
            }
            return t.p({ rid: "ni", className: "muted" },
                t.span({ className: "registry-status" }, t.span({ className: "dot dot-exited" }), t.span({ textContent: () => tr("settings.appRepo.github.notInstalled") })),
                " ",
                t.a({ href: () => ui.github.installUrl, target: "_blank", rel: "noopener", textContent: () => tr("settings.appRepo.github.install") }))
        }),
    )
}
