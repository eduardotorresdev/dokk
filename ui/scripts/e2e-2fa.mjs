// Teste de ponta a ponta do 2FA num navegador de verdade (Chromium headless
// com um autenticador WebAuthn virtual, via CDP). Não entra no `make check`:
// precisa de um dokk rodando com o diretório de dados vazio e do
// playwright-core, que não é dependência do projeto.
//
//   dokk -addr 127.0.0.1:18931 -data "$(mktemp -d)" &
//   PLAYWRIGHT_CORE=/caminho/para/node_modules/playwright-core \
//     node ui/scripts/e2e-2fa.mjs 18931 [pasta para screenshots]
//
// Cobre: ligar o TOTP (QR + chave + código), códigos de recuperação mostrados
// uma vez, registrar uma chave de segurança em http://localhost e entrar com
// ela, entrar com código do app e com código de recuperação, a recusa do
// WebAuthn por IP (http://127.0.0.1), exigir 2FA e a tela de inscrição
// obrigatória de uma conta nova.
import { createHmac } from "node:crypto"
import { createRequire } from "node:module"
import { join } from "node:path"

const port = process.argv[2]
const shots = process.argv[3] || ""
if (!port) {
    console.error("uso: node ui/scripts/e2e-2fa.mjs <porta> [pasta de screenshots]")
    process.exit(2)
}
const require = createRequire(join(process.env.PLAYWRIGHT_CORE || process.cwd(), "/"))
const { chromium } = require(process.env.PLAYWRIGHT_CORE ? "./index.js" : "playwright-core")

const LOCAL = `http://localhost:${port}`
const BY_IP = `http://127.0.0.1:${port}`
const EMAIL = "admin@example.com"
const PASSWORD = "e2e-password-1234"

// TOTP (RFC 6238) para fazer o papel do app autenticador.
const b32 = (s) => {
    let bits = ""
    for (const c of s.replace(/\s/g, "")) bits += "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567".indexOf(c).toString(2).padStart(5, "0")
    return Buffer.from(bits.match(/.{8}/g).map((b) => parseInt(b, 2)))
}
const totp = (secret, step) => {
    const msg = Buffer.alloc(8)
    msg.writeBigUInt64BE(BigInt(step))
    const h = createHmac("sha1", b32(secret)).update(msg).digest()
    return String((h.readUInt32BE(h[19] & 15) & 0x7fffffff) % 1e6).padStart(6, "0")
}
// Um código só vale uma vez: espera o próximo passo de 30 s se preciso.
const lastStep = {}
async function freshCode(secret) {
    for (;;) {
        const step = Math.floor(Date.now() / 30000)
        if (step > (lastStep[secret] || 0)) {
            lastStep[secret] = step
            return totp(secret, step)
        }
        await new Promise((r) => setTimeout(r, 1000))
    }
}

const browser = await chromium.launch()
let failed = 0
const errors = []
const watch = (page) => {
    page.on("pageerror", (e) => errors.push(`pageerror ${page.url()}: ${e.message}`))
    if (process.env.DEBUG) page.on("response", async (r) => r.url().includes("/api/") && console.log(`   [http ${r.status()} ${r.request().method()} ${r.url()} cookie=${(await r.request().headerValue("cookie") || "").slice(0, 40)}]`))
    page.on("console", (m) => m.type() === "error" && !/Failed to load resource/.test(m.text()) && errors.push(`console ${page.url()}: ${m.text()}`))
}
const step = async (name, fn) => {
    try {
        await fn()
        console.log(`PASS ${name}`)
    } catch (e) {
        failed++
        console.log(`FAIL ${name}: ${e.message.split("\n")[0]}`)
        const shown = await page.$$eval(".form-error:not([hidden])", (els) => els.map((x) => x.textContent)).catch(() => [])
        if (shown.length) console.log(`     erro na tela: ${shown.join(" | ")}`)
    }
}
// Entrou: saiu das telas de acesso (sem docker o admin cai no onboarding, não na home).
const entered = (page) => page.waitForFunction(() => !/^\/(login|setup|invite|enroll-2fa)$/.test(location.pathname))
const shot = (page, name) => shots ? page.screenshot({ path: join(shots, `${name}.png`), fullPage: true }) : null
const assert = (ok, what) => { if (!ok) throw new Error(what) }
const card = (page) => page.locator(".settings-card", { has: page.locator("h3", { hasText: /^Two-factor authentication$/ }) })
const session = (page) => page.evaluate(() => fetch("/api/session").then((r) => r.json().then((b) => ({ status: r.status, ...b }))))
const passwordStep = async (page, origin, email = EMAIL) => {
    await page.goto(origin + "/login")
    await page.fill("input[name=email]", email)
    await page.fill("input[name=password]", PASSWORD)
    await page.click(".login-submit")
}
// Liga o TOTP na tela atual (cartão de Configurações ou inscrição obrigatória).
const enrollTotp = async (page) => {
    await page.waitForSelector(".twofa-qr img:not([hidden])")
    const qr = await page.$eval(".twofa-qr img", (img) => ({ src: img.src, w: img.naturalWidth }))
    assert(qr.src.startsWith("blob:") && qr.w > 100, `QR não carregou: ${JSON.stringify(qr)}`)
    const secret = (await page.inputValue("input[name=secret]")).replace(/\s/g, "")
    assert(/^[A-Z2-7]{32}$/.test(secret), `chave manual inesperada: ${secret}`)
    await page.fill(".twofa-enroll input[name=code]", await freshCode(secret))
    await page.click(".twofa-enroll button[type=submit]")
    await page.waitForSelector(".recovery-codes li")
    const codes = await page.$$eval(".recovery-codes li", (els) => els.map((e) => e.textContent))
    assert(codes.length === 10 && codes.every((c) => /^[A-Z2-7]{4}(-[A-Z2-7]{4}){3}$/.test(c)), `códigos de recuperação: ${codes}`)
    return { secret, codes }
}

const ctx = await browser.newContext({ locale: "en-US" })
const page = await ctx.newPage()
watch(page)
const cdp = await ctx.newCDPSession(page)
await cdp.send("WebAuthn.enable")
const { authenticatorId } = await cdp.send("WebAuthn.addVirtualAuthenticator", {
    options: { protocol: "ctap2", transport: "usb", hasResidentKey: false, hasUserVerification: true, isUserVerified: true, automaticPresenceSimulation: true },
})

let secret, codes
await step("setup: cria o primeiro admin", async () => {
    await page.goto(LOCAL + "/")
    await page.waitForSelector("input[name=confirm]")
    await page.fill("input[name=email]", EMAIL)
    await page.fill("input[name=password]", PASSWORD)
    await page.fill("input[name=confirm]", PASSWORD)
    await page.click(".login-submit")
    await page.waitForFunction(() => !["/setup", "/login"].includes(location.pathname))
})
await step("liga o TOTP: QR, chave manual, código, códigos de recuperação uma vez", async () => {
    await page.goto(LOCAL + "/settings")
    await card(page).getByRole("button", { name: "Enable two-factor authentication" }).click()
    await shot(page, "1-enroll")
    ;({ secret, codes } = await enrollTotp(page))
    await shot(page, "2-recovery-codes")
    await page.getByRole("button", { name: "I saved them" }).click()
    await card(page).getByText("Recovery codes left: 10").waitFor()
    const s = await session(page)
    assert(s.twoFactor === true && s.factors.join() === "totp" && s.mustEnroll === false, `sessão: ${JSON.stringify(s)}`)
})
await step("C30 registra uma chave de segurança em http://localhost (autenticador virtual)", async () => {
    await card(page).getByRole("button", { name: "Add security key" }).click()
    await page.fill("dialog input[name=name]", "Virtual key")
    await page.fill("dialog input[name=password]", PASSWORD)
    await page.fill("dialog input[name=code]", codes[0]) // um código de recuperação também serve
    await page.click("dialog button[type=submit]")
    await card(page).getByText("Virtual key").waitFor()
    const { credentials } = await cdp.send("WebAuthn.getCredentials", { authenticatorId })
    assert(credentials.length === 1 && credentials[0].rpId === "localhost", `credenciais no autenticador: ${JSON.stringify(credentials)}`)
    await card(page).getByText("Recovery codes left: 9").waitFor()
    await shot(page, "3-security-card")
    const s = await session(page)
    assert(s.factors.join() === "totp,webauthn", `fatores: ${s.factors}`)
})
const logout = async () => {
    await page.evaluate(() => fetch("/api/logout", { method: "POST", headers: { "X-Dokk": "1" } }))
    await ctx.clearCookies()
}
await step("C31 senha certa não abre sessão: cai no segundo passo, sem cookie", async () => {
    await logout()
    await passwordStep(page, LOCAL)
    await page.getByRole("button", { name: "Use a security key" }).waitFor()
    await shot(page, "4-login-second-step")
    assert((await ctx.cookies()).every((c) => c.name !== "dokk_session"), "o passo da senha mandou o cookie de sessão")
    const s = await session(page)
    assert(s.status === 401, `sessão depois só da senha: ${JSON.stringify(s)}`)
})
await step("C30 entra com a chave de segurança", async () => {
    await page.getByRole("button", { name: "Use a security key" }).click()
    await entered(page)
    const s = await session(page)
    assert(s.status === 200 && s.email === EMAIL, `sessão: ${JSON.stringify(s)}`)
    const { credentials } = await cdp.send("WebAuthn.getCredentials", { authenticatorId })
    assert(credentials[0].signCount >= 1, `o contador da chave não andou: ${credentials[0].signCount}`)
})
await step("4b troca de senha com 2FA: sem fator recusa; com a chave e com o código troca", async () => {
    const NEW = "e2e-password-5678"
    const pw = page.locator(".settings-card", { has: page.locator("h3", { hasText: /^Password$/ }) })
    const fill = async (from, to) => {
        await pw.locator("input[name=current]").fill(from)
        await pw.locator("input[name=password]").fill(to)
    }
    await page.goto(LOCAL + "/settings")
    await pw.locator("input[name=code]").waitFor()
    // Sem fator, direto na API: 400 e a senha não muda.
    const r = await page.evaluate(([c, n]) => fetch("/api/password", { method: "PUT", headers: { "X-Dokk": "1", "Content-Type": "application/json" }, body: JSON.stringify({ current: c, password: n }) }).then((x) => x.status), [PASSWORD, NEW])
    assert(r === 400, `sem segundo fator = ${r}`)
    await fill(PASSWORD, NEW)
    await pw.getByRole("button", { name: "Change with security key" }).click()
    await page.getByText("Password changed").waitFor()
    await shot(page, "4b-password-key")
    // E de volta, com o código do app.
    await fill(NEW, PASSWORD)
    await pw.locator("input[name=code]").fill(await freshCode(secret))
    await pw.getByRole("button", { name: "Change password" }).click()
    await page.getByText("Password changed").nth(0).waitFor()
    await page.waitForFunction(() => !document.querySelector(".settings-card input[name=current]")?.value)
})
await step("entra com o código do app; código errado e repetido são recusados", async () => {
    await logout()
    await passwordStep(page, LOCAL)
    await page.fill("input[name=code]", "000000")
    await page.click(".login-submit")
    await page.locator(".form-error:not([hidden])").waitFor()
    const good = await freshCode(secret)
    await page.fill("input[name=code]", good)
    await page.click(".login-submit")
    await entered(page)
    await logout()
    await passwordStep(page, LOCAL)
    await page.fill("input[name=code]", good) // replay
    await page.click(".login-submit")
    await page.locator(".form-error:not([hidden])").waitFor()
    assert((await session(page)).status === 401, "o código repetido abriu sessão")
})
await step("entra com um código de recuperação, que vale uma vez", async () => {
    await page.getByRole("button", { name: "Use a recovery code" }).click()
    await page.fill("input[name=code]", codes[1])
    await page.click(".login-submit")
    await entered(page)
    await logout()
    await passwordStep(page, LOCAL)
    await page.getByRole("button", { name: "Use a recovery code" }).click()
    await page.fill("input[name=code]", codes[1])
    await page.click(".login-submit")
    await page.locator(".form-error:not([hidden])").waitFor()
})
await step("C30 por IP (http://127.0.0.1): sem chave de segurança no login nem em Configurações", async () => {
    await passwordStep(page, BY_IP)
    await page.getByRole("button", { name: "Use a recovery code" }).waitFor()
    assert(await page.getByRole("button", { name: "Use a security key" }).isHidden(), "o login por IP oferece a chave de segurança")
    await page.getByRole("button", { name: "Use a recovery code" }).click()
    await page.fill("input[name=code]", codes[2])
    await page.click(".login-submit")
    await entered(page)
    await page.goto(BY_IP + "/settings")
    await card(page).getByText("not by IP address").waitFor()
    assert(await card(page).getByRole("button", { name: "Add security key" }).isHidden(), "Configurações por IP oferece adicionar chave")
    await shot(page, "5-by-ip")
    // E o servidor recusa mesmo que a UI seja contornada.
    const res = await page.evaluate(async ([password, code]) => {
        const r = await fetch("/api/2fa/webauthn/begin", { method: "POST", headers: { "X-Dokk": "1", "Content-Type": "application/json" }, body: JSON.stringify({ password, code }) })
        return r.status
    }, [PASSWORD, codes[3]])
    assert(res === 400, `POST /api/2fa/webauthn/begin por IP = ${res}`)
})

let inviteURL
await step("admin exige 2FA de todos e cria um convite", async () => {
    await page.goto(BY_IP + "/settings")
    await page.check("input[name=require2fa]")
    await page.waitForFunction(() => fetch("/api/users").then((r) => r.json()).then((b) => b.require2fa === true))
    await page.getByRole("button", { name: "Invite", exact: true }).click()
    await page.click("dialog button[type=submit]")
    await page.waitForSelector(".token-reveal input")
    inviteURL = await page.inputValue(".token-reveal input")
    assert(inviteURL.includes("/invite#dokkinv_"), `link do convite: ${inviteURL}`)
    await shot(page, "6-users-require")
})
await step("conta nova cai na inscrição obrigatória e só sai dela com o 2FA ligado", async () => {
    const other = await browser.newContext({ locale: "en-US" })
    const p2 = await other.newPage()
    watch(p2)
    await p2.goto(inviteURL)
    await p2.waitForSelector("input[name=confirm]")
    await p2.fill("input[name=email]", "member@example.com")
    await p2.fill("input[name=password]", PASSWORD)
    await p2.fill("input[name=confirm]", PASSWORD)
    await p2.click(".login-submit")
    await p2.waitForFunction(() => location.pathname === "/enroll-2fa")
    await p2.waitForSelector(".twofa-qr img:not([hidden])")
    await shot(p2, "7-forced-enroll")
    let s = await session(p2)
    assert(s.mustEnroll === true && s.twoFactor === false, `sessão restrita: ${JSON.stringify(s)}`)
    const apps = await p2.evaluate(() => fetch("/api/networks", { cache: "no-store" }).then(async (r) => `${r.status} ${await r.text()}`))
    assert(apps.startsWith("403 "), `GET /api/networks com a sessão restrita = ${apps}`)
    // Tentar outra tela volta para a inscrição.
    await p2.goto(new URL("/settings", inviteURL).href)
    await p2.waitForFunction(() => location.pathname === "/enroll-2fa")
    await enrollTotp(p2)
    await p2.getByRole("button", { name: "I saved them" }).click()
    await entered(p2)
    s = await session(p2)
    assert(s.mustEnroll === false && s.twoFactor === true, `sessão depois de se inscrever: ${JSON.stringify(s)}`)
    assert(await p2.evaluate(() => fetch("/api/tokens", { cache: "no-store" }).then((r) => r.status)) === 200, "a API continua recusada depois da inscrição")
    await other.close()
})
await step("a lista de usuários mostra quem tem 2FA", async () => {
    await page.goto(BY_IP + "/settings")
    await page.locator(".token-row", { hasText: "member@example.com" }).getByText("2FA on").waitFor()
})

await browser.close()
for (const e of errors) console.log("ERRO NO NAVEGADOR:", e)
console.log(failed || errors.length ? `\n${failed} passo(s) falharam, ${errors.length} erro(s) no navegador` : "\ntudo certo")
process.exit(failed || errors.length ? 1 : 0)
