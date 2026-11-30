import { t, store } from "shablon"
import { api, closeModal, logout, me, navigate, toast } from "../shared.js"
import { fmtDate, tr } from "../i18n.js"
import { authLayout } from "./login.js"
import { createKey, webauthnSupported } from "../webauthn.js"

// 2FA do próprio usuário: o cartão "Segurança" de Configurações e a tela de
// inscrição obrigatória (quando o admin exige 2FA e a conta ainda não tem).
// Os textos settings.security.* são registrados por settings.js, que o
// main.js sempre carrega.

const group4 = (s) => s.replace(/(.{4})(?=.)/g, "$1 ")

// Os códigos de recuperação, que só aparecem uma vez.
function recoveryList(codes) {
    const ui = store({ copied: false })
    return t.div({ className: "recovery" },
        t.ul({ className: "recovery-codes mono" }, ...codes.map((c) => t.li({ textContent: c }))),
        t.button({
            type: "button", className: "btn btn-sm", textContent: () => tr(ui.copied ? "settings.security.recovery.copied" : "settings.security.recovery.copy"),
            onclick: async () => { await navigator.clipboard?.writeText(codes.join("\n")).catch(() => {}); ui.copied = true },
        }),
    )
}

// Modal dos códigos: só fecha em "Já guardei".
function recoveryDialog(codes) {
    return new Promise((resolve) => {
        const dialog = t.dialog({ className: "modal" },
            t.h2({ className: "modal-title", textContent: () => tr("settings.security.recovery.title") }),
            t.p({ className: "modal-text", textContent: () => tr("settings.security.recovery.text") }),
            recoveryList(codes),
            t.div({ className: "modal-actions" },
                t.button({ type: "button", className: "btn btn-primary", textContent: () => tr("settings.security.recovery.saved"), onclick: () => { closeModal(dialog, { remove: true }); resolve() } }),
            ),
        )
        dialog.addEventListener("cancel", (e) => e.preventDefault())
        document.body.append(dialog)
        dialog.showModal()
    })
}

// Inscrição no app autenticador: QR + chave para digitar + o primeiro código.
// O servidor só liga o 2FA quando o código confere; onDone recebe os códigos
// de recuperação.
function totpEnroll(onDone, onCancel) {
    const ui = store({ secret: "", qr: "", noQr: false, code: "", busy: false, error: "" })
    const start = async () => {
        try {
            ui.secret = (await api("POST", "/api/2fa/totp")).secret
            // O QR vem por fetch (nunca com o segredo na URL) e vira um blob local.
            const res = await fetch("/api/2fa/totp/qr")
            if (res.ok) ui.qr = URL.createObjectURL(await res.blob())
            else ui.noQr = true
        } catch (err) { ui.error = err.message; ui.noQr = true }
    }
    start()
    const confirm = async (e) => {
        e.preventDefault()
        if (ui.busy) return
        ui.busy = true
        ui.error = ""
        try {
            const out = await api("POST", "/api/2fa/totp/confirm", { code: ui.code.trim() })
            if (ui.qr) URL.revokeObjectURL(ui.qr)
            onDone(out.recovery)
        } catch (err) {
            ui.error = err.message
            ui.code = ""
        } finally { ui.busy = false }
    }
    return t.form({ className: "settings-form twofa-enroll", onsubmit: confirm },
        t.p({ className: "muted", textContent: () => tr("settings.security.enroll.scan") }),
        t.div({ className: "twofa-qr", hidden: () => ui.noQr },
            t.img({ hidden: () => !ui.qr, src: () => ui.qr, alt: () => tr("settings.security.enroll.qr.alt"), width: 180, height: 180 }),
            t.span({ className: "spinner", hidden: () => !!ui.qr })),
        t.label({ className: "field" },
            t.span({ textContent: () => tr("settings.security.enroll.manual") }),
            t.input({ className: "input mono", name: "secret", readOnly: true, value: () => group4(ui.secret), onfocus: (e) => e.target.select() })),
        t.label({ className: "field" },
            t.span({ textContent: () => tr("settings.security.enroll.code") }),
            t.input({
                className: "input mono", name: "code", inputMode: "numeric", autocomplete: "one-time-code", maxLength: 6, required: true, placeholder: "000000",
                value: () => ui.code, oninput: (e) => { ui.code = e.target.value; ui.error = "" },
            })),
        t.p({ className: "form-error", role: "alert", hidden: () => !ui.error, textContent: () => ui.error }),
        t.div({ className: "settings-actions" },
            onCancel ? t.button({ type: "button", className: "btn", textContent: () => tr("common.cancel"), onclick: onCancel }) : null,
            t.button({ type: "submit", className: "btn btn-primary", disabled: () => ui.busy || !ui.secret, textContent: () => tr("settings.security.enroll.submit") })),
    )
}

// Mexer no 2FA já ligado pede a senha atual e um código (do app ou de
// recuperação). withName: também o nome da chave de segurança nova.
function identityDialog({ title, text, submit, danger = false, withName = false }) {
    return new Promise((resolve) => {
        const ui = { password: "", code: "", name: "" }
        const field = (label, key, attrs) => t.label({ className: "field" },
            t.span({ textContent: label }),
            t.input({ className: "input", name: key, ...attrs, oninput: (e) => ui[key] = e.target.value }))
        const dialog = t.dialog({ className: "modal" },
            t.form({ method: "dialog", onsubmit: () => done({ ...ui, code: ui.code.trim(), name: ui.name.trim() }) },
                t.h2({ className: "modal-title", textContent: title }),
                t.p({ className: "modal-text", textContent: text }),
                withName ? field(tr("settings.security.keys.name.label"), "name", { maxLength: 64, autocomplete: "off", placeholder: tr("settings.security.keys.name.placeholder") }) : null,
                field(tr("settings.security.confirm.password"), "password", { type: "password", autocomplete: "current-password", required: true }),
                field(tr("settings.security.confirm.code"), "code", { className: "input mono", autocomplete: "one-time-code", required: true, spellcheck: false }),
                t.div({ className: "modal-actions" },
                    t.button({ type: "button", className: "btn", textContent: tr("common.cancel"), onclick: () => done(null) }),
                    t.button({ type: "submit", className: danger ? "btn btn-danger" : "btn btn-primary", textContent: submit }),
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

// Cartão "Segurança": ligar o 2FA (QR, chave manual, código), códigos de
// recuperação, chaves de segurança (onde o navegador permite) e desligar.
export function securitySection() {
    const ui = store({ loading: true, enabled: false, recovery: 0, keys: [], webauthn: false, required: false, enrolling: false, busy: false, error: "" })
    let enrollForm = null
    const load = () => api("GET", "/api/2fa")
        .then((b) => {
            Object.assign(ui, { enabled: b.enabled, recovery: b.recovery, keys: b.keys, webauthn: b.webauthn, required: b.required })
            // A troca de senha (mesma tela) segue o estado do 2FA.
            Object.assign(me, { twoFactor: b.enabled, factors: [...(b.enabled ? ["totp"] : []), ...(b.keys.length ? ["webauthn"] : [])] })
        })
        .catch((e) => ui.error = e.message)
        .finally(() => ui.loading = false)
    load()
    const run = async (fn) => {
        if (ui.busy) return
        ui.busy = true
        ui.error = ""
        try { await fn() } catch (err) {
            // O navegador cancelou ou não achou a chave: mensagem nossa.
            ui.error = err instanceof DOMException ? tr("settings.security.keys.failed") : err.message
        } finally { ui.busy = false }
        await load()
    }
    const enable = () => {
        ui.error = ""
        enrollForm = totpEnroll(async (codes) => {
            ui.enrolling = false
            ui.enabled = true
            toast(tr("settings.security.enabled"))
            await recoveryDialog(codes)
            load()
        }, () => ui.enrolling = false)
        ui.enrolling = true
    }
    const regenerate = async () => {
        const who = await identityDialog({ title: tr("settings.security.recovery.regenerate"), text: tr("settings.security.recovery.regenerate.text"), submit: tr("settings.security.recovery.regenerate") })
        if (who) run(async () => recoveryDialog((await api("POST", "/api/2fa/recovery", who)).recovery))
    }
    const addKey = async () => {
        const who = await identityDialog({ title: tr("settings.security.keys.add"), text: tr("settings.security.keys.add.text"), submit: tr("settings.security.keys.add"), withName: true })
        if (!who) return
        run(async () => {
            const credential = await createKey(await api("POST", "/api/2fa/webauthn/begin", who))
            await api("POST", "/api/2fa/webauthn/finish", { name: who.name, credential })
            toast(tr("settings.security.keys.added"))
        })
    }
    const keyName = (k) => k.name || tr("settings.security.keys.default")
    const removeKey = async (k) => {
        const who = await identityDialog({ title: tr("settings.security.keys.remove.title", { name: keyName(k) }), text: tr("settings.security.keys.remove.text"), submit: tr("common.remove"), danger: true })
        if (who) run(() => api("DELETE", `/api/2fa/webauthn/${encodeURIComponent(k.id)}`, who))
    }
    const disable = async () => {
        const who = await identityDialog({ title: tr("settings.security.disable"), text: tr("settings.security.disable.text"), submit: tr("settings.security.disable"), danger: true })
        if (who) run(async () => { await api("DELETE", "/api/2fa", who); toast(tr("settings.security.disabled")) })
    }
    const keyRow = (k) => t.li({ rid: k.id, className: "token-row" },
        t.div({ className: "token-main" },
            t.strong({ textContent: () => keyName(k) }),
            t.span({ className: "muted", textContent: () => [k.host, tr("settings.security.keys.addedAt", { date: fmtDate(new Date(k.createdAt)) })].join(" · ") })),
        t.button({ type: "button", className: "icon-btn icon-btn-danger", title: () => tr("common.remove"), "html-aria-label": () => tr("common.remove"), onclick: () => removeKey(k) },
            t.span({ className: "icon icon-trash" })),
    )
    const canUseKeys = () => ui.webauthn && webauthnSupported()
    const enabled = () => t.div({ rid: "on", className: "settings-form" },
        t.div({ className: "twofa-line" },
            t.span({ textContent: () => tr("settings.security.recovery.left", { n: ui.recovery }) }),
            t.button({ type: "button", className: "btn btn-sm", disabled: () => ui.busy, onclick: regenerate, textContent: () => tr("settings.security.recovery.regenerate") })),
        t.h4({ className: "twofa-sub", textContent: () => tr("settings.security.keys.title") }),
        t.p({ className: "muted", hidden: canUseKeys, textContent: () => tr("settings.security.keys.unavailable") }),
        t.div({}, () => ui.keys.length
            ? t.ul({ rid: "keys", className: "token-list" }, ...ui.keys.map(keyRow))
            : t.p({ rid: "nokeys", className: "muted", hidden: () => !canUseKeys(), textContent: () => tr("settings.security.keys.empty") })),
        t.div({ className: "settings-actions" },
            t.button({ type: "button", className: "btn btn-danger-ghost", disabled: () => ui.busy, onclick: disable, textContent: () => tr("settings.security.disable") }),
            t.button({ type: "button", className: "btn", hidden: () => !canUseKeys(), disabled: () => ui.busy, onclick: addKey, textContent: () => tr("settings.security.keys.add") })),
    )
    const disabled = () => t.div({ rid: "off", className: "settings-actions" },
        t.button({ type: "button", className: "btn btn-primary", onclick: enable, textContent: () => tr("settings.security.enable") }))

    return t.section({ className: "settings-card twofa" },
        t.div({ className: "settings-card-head" },
            t.h3({ textContent: () => tr("settings.security.title") }),
            t.span({ className: "registry-status", hidden: () => ui.loading },
                t.span({ className: () => `dot ${ui.enabled ? "dot-running" : "dot-exited"}` }),
                t.span({ textContent: () => tr(ui.enabled ? "settings.security.status.on" : "settings.security.status.off") })),
        ),
        t.p({ className: "muted", textContent: () => tr(ui.required ? "settings.security.required" : "settings.security.text") }),
        t.p({ className: "form-error", role: "alert", hidden: () => !ui.error, textContent: () => ui.error }),
        t.div({}, () => ui.loading ? null : ui.enrolling ? enrollForm : ui.enabled ? enabled() : disabled()),
    )
}

// Tela de inscrição obrigatória: a sessão só serve para isto até o 2FA ser
// ligado (o servidor recusa todo o resto).
export function enroll2fa() {
    const ui = store({ codes: null })
    const enroll = totpEnroll((codes) => ui.codes = codes)
    return authLayout(t.div({ className: "login-form twofa-forced" },
        t.span({ className: "setup-step mono", textContent: () => tr("auth.enroll.step") }),
        t.h1({ className: "login-title-oauth", textContent: () => tr("auth.enroll.title") }),
        t.p({ className: "muted", textContent: () => tr(ui.codes ? "settings.security.recovery.text" : "auth.enroll.subtitle") }),
        t.div({ hidden: () => !!ui.codes }, enroll),
        t.div({}, () => ui.codes
            ? t.div({ rid: "codes", className: "settings-form" },
                recoveryList(ui.codes),
                t.button({ type: "button", className: "btn btn-primary login-submit", textContent: () => tr("settings.security.recovery.saved"), onclick: () => navigate("/", { replace: true }) }))
            : null),
        t.button({ type: "button", className: "link-btn twofa-logout", textContent: () => tr("common.user.logout"), onclick: logout }),
    ))
}
