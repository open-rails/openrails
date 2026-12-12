import { createContext, useContext } from "react"

import type { Translator } from "./messages.ts"

export const MessagesContext = createContext<Translator | null>(null)

/** Returns the provider's translator, or null outside a `BillingProvider`. */
export function useOptionalMessages(): Translator | null {
  return useContext(MessagesContext)
}
