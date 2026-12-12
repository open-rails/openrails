import { useContext } from "react"

import {
  createTranslator,
  defaultMessages,
  type Translator,
} from "./messages.ts"
import { MessagesContext, useOptionalMessages } from "./messages-context.ts"

export { MessagesContext, useOptionalMessages }

let fallbackTranslator: Translator | undefined

/** English defaults when rendered outside a `BillingProvider`. */
export function useMessages(): Translator {
  const ctx = useContext(MessagesContext)
  if (ctx) return ctx
  fallbackTranslator ??= createTranslator(defaultMessages)
  return fallbackTranslator
}
