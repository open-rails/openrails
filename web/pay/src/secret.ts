// A pay URL carries its secret in the fragment, which a browser never sends to
// a server. The page reads it once, keeps it for this tab (reloads, and returns
// from 3-D Secure or a provider's page) and drops it from the address bar and
// history.

const storageKey = (payableId: string) => `openrails.payment.${payableId}`

function readSecret(hash: string): string | null {
  const candidate = hash.replace(/^#/, "")
  return candidate.startsWith("pus_") ? candidate : null
}

export function payableIdFromPath(path = window.location.pathname): string | null {
  const match = /^\/pay\/((?:in|cs)_[0-9a-f-]{36})\/?$/.exec(path)
  return match ? match[1] : null
}

export function takeSecret(payableId: string): string | null {
  const fromHash = readSecret(window.location.hash)
  if (fromHash) {
    try {
      window.sessionStorage.setItem(storageKey(payableId), fromHash)
    } catch {
      // Storage refused: this load still has the secret.
    }
    window.history.replaceState(null, "", window.location.pathname + window.location.search)
    return fromHash
  }
  try {
    return readSecret(window.sessionStorage.getItem(storageKey(payableId)) ?? "")
  } catch {
    return null
  }
}
