// A pay the server answers 403 captcha_required (card testing) is resent once
// with the token the customer earns in the deployment's captcha widget.
import { useEffect, useRef, useSyncExternalStore } from "react"
import { useMessages } from "@openrails/billing-ui"
import type { CaptchaConfig } from "@openrails/billing-ui/client"

import type { PaymentPageFetch } from "./api"

interface Pending {
  captcha: CaptchaConfig
  resolve: (token: string) => void
  reject: (cause: Error) => void
}

type Widget = { render(el: HTMLElement, options: Record<string, unknown>): unknown }

declare global {
  interface Window {
    turnstile?: Widget
    hcaptcha?: Widget
    grecaptcha?: { ready(fn: () => void): void; execute(key: string, options: { action: string }): Promise<string> }
  }
}

let pending: Pending | null = null
const listeners = new Set<() => void>()
const set = (next: Pending | null) => {
  pending = next
  listeners.forEach((l) => l())
}

function solve(captcha: CaptchaConfig): Promise<string> {
  return new Promise((resolve, reject) => {
    set({
      captcha,
      resolve: (token) => (set(null), resolve(token)),
      reject: (cause) => (set(null), reject(cause)),
    })
  })
}

export function captchaFetch(inner: PaymentPageFetch, captcha: () => CaptchaConfig | null | undefined): PaymentPageFetch {
  return async (input, init = {}) => {
    const res = await inner(input, init)
    const config = captcha()
    if (res.status !== 403 || !config) return res
    const body = (await res.clone().json().catch(() => null)) as { error?: { code?: string } } | null
    if (body?.error?.code !== "captcha_required") return res
    const token = await solve(config)
    const headers = new Headers(init.headers)
    headers.set(config.token_header, token)
    return inner(input, { ...init, headers })
  }
}

const loaded = new Map<string, Promise<void>>()
function load(src: string, failure: string): Promise<void> {
  let script = loaded.get(src)
  if (!script) {
    script = new Promise((resolve, reject) => {
      const el = document.createElement("script")
      el.src = src
      el.async = true
      el.onload = () => resolve()
      el.onerror = () => {
        loaded.delete(src)
        reject(new Error(failure))
      }
      document.head.appendChild(el)
    })
    loaded.set(src, script)
  }
  return script
}

/** The challenge, while a pay waits for one. */
export function CaptchaPrompt({ onFailure }: { onFailure?: () => void } = {}) {
  const m = useMessages()
  const current = useSyncExternalStore(
    (l) => (listeners.add(l), () => listeners.delete(l)),
    () => pending
  )
  const host = useRef<HTMLDivElement>(null)
  const failureRef = useRef(onFailure)
  useEffect(() => {
    failureRef.current = onFailure
  })
  useEffect(() => {
    if (!current || !host.current) return
    const { captcha, resolve, reject } = current
    const el = host.current
    const couldNotLoad = m.t("payPage.challengeLoadError")
    const failed = m.t("payPage.challengeError")
    const fail = (cause: unknown) => {
      failureRef.current?.()
      reject(cause instanceof Error ? cause : new Error(failed))
    }
    load(captcha.script_url, couldNotLoad)
      .then(() => {
        if (captcha.provider === "recaptcha-v3") {
          const g = window.grecaptcha
          if (!g) throw new Error(couldNotLoad)
          g.ready(() => g.execute(captcha.site_key, { action: captcha.action }).then(resolve, fail))
          return
        }
        const widget = captcha.provider === "hcaptcha" ? window.hcaptcha : window.turnstile
        if (!widget) throw new Error(couldNotLoad)
        widget.render(el, {
          sitekey: captcha.site_key,
          callback: (token: string) => resolve(token),
          "error-callback": () => fail(new Error(failed)),
        })
      })
      .catch(fail)
  }, [current])
  if (!current) return null
  return (
    <section className="captcha" aria-label={m.t("payPage.verification")}>
      <p className="muted">{m.t("payPage.verificationPrompt")}</p>
      <div ref={host} />
    </section>
  )
}
