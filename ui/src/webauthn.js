// WebAuthn no navegador: converte as opções que o servidor manda (JSON com
// base64url) para o que navigator.credentials espera e a resposta de volta.
// Feito à mão para não depender de parseCreationOptionsFromJSON/toJSON, que
// navegador antigo não tem.
const dec = (s) => Uint8Array.from(atob(s.replace(/-/g, "+").replace(/_/g, "/")), (c) => c.charCodeAt(0))
const enc = (buf) => btoa(String.fromCharCode(...new Uint8Array(buf))).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "")
const ids = (list) => (list || []).map((c) => ({ ...c, id: dec(c.id) }))

// Só em contexto seguro (HTTPS ou localhost) o navegador expõe a API; o
// servidor ainda confere o host (IP não serve).
export const webauthnSupported = () => !!window.PublicKeyCredential && window.isSecureContext

const base = (c) => ({
    id: c.id, rawId: enc(c.rawId), type: c.type,
    authenticatorAttachment: c.authenticatorAttachment || undefined,
    clientExtensionResults: c.getClientExtensionResults(),
})

// Registra uma chave nova a partir das opções de POST /api/2fa/webauthn/begin.
export async function createKey({ publicKey }) {
    const c = await navigator.credentials.create({
        publicKey: {
            ...publicKey,
            challenge: dec(publicKey.challenge),
            user: { ...publicKey.user, id: dec(publicKey.user.id) },
            excludeCredentials: ids(publicKey.excludeCredentials),
        },
    })
    return {
        ...base(c),
        response: {
            clientDataJSON: enc(c.response.clientDataJSON),
            attestationObject: enc(c.response.attestationObject),
            transports: c.response.getTransports?.() || [],
        },
    }
}

// Pede a asserção de uma chave já registrada (segundo passo do login).
export async function getAssertion({ publicKey }) {
    const c = await navigator.credentials.get({
        publicKey: { ...publicKey, challenge: dec(publicKey.challenge), allowCredentials: ids(publicKey.allowCredentials) },
    })
    return {
        ...base(c),
        response: {
            clientDataJSON: enc(c.response.clientDataJSON),
            authenticatorData: enc(c.response.authenticatorData),
            signature: enc(c.response.signature),
            userHandle: c.response.userHandle ? enc(c.response.userHandle) : undefined,
        },
    }
}
