// Prefixo do painel quando ele é servido num sub-caminho (dokk -base-path
// /panel atrás de um proxy). O servidor injeta <meta name="dokk-base"> no
// index.html; sem ele (raiz, ou `npm run dev`) o prefixo é vazio e nada muda.
// O resto da UI fala em caminhos "da app" ("/api/apps", "/apps/foo") e este
// módulo é o único lugar que sabe do prefixo: fetch e EventSource ganham o
// prefixo aqui, a navegação usa withBase() e a comparação de rotas appPath().
export const BASE = (document.querySelector('meta[name="dokk-base"]')?.content || "").replace(/\/+$/, "")

// "/apps/foo" -> "/panel/apps/foo". URL absoluta, "//host" ou caminho
// relativo passam intactos. Chame uma vez só: não detecta prefixo repetido.
export function withBase(path) {
    if (!BASE || typeof path !== "string" || !path.startsWith("/") || path.startsWith("//")) return path
    return BASE + path
}

// Caminho da app sem o prefixo: "/panel/apps/foo" -> "/apps/foo", "/panel" -> "/".
export function stripBase(pathname) {
    if (!BASE) return pathname
    if (pathname === BASE) return "/"
    return pathname.startsWith(BASE + "/") ? pathname.slice(BASE.length) : pathname
}

// location.pathname sem o prefixo.
export const appPath = () => stripBase(location.pathname)

if (BASE) {
    const realFetch = window.fetch
    window.fetch = (input, init) => realFetch(typeof input === "string" || input instanceof URL ? withBase(String(input)) : input, init)
    const RealEventSource = window.EventSource
    window.EventSource = class extends RealEventSource {
        constructor(url, opts) { super(withBase(String(url)), opts) }
    }
}
