import { useCallback, useEffect, useRef, useState } from "react"

import { toBillingError, type BillingError } from "../client/errors"

export interface RemoteState<T> {
  data: T | null
  loading: boolean
  error: BillingError | null
  refetch: () => void
}

let nextScopeId = 0
const scopeIds = new WeakMap<object, number>()

export function remoteScopeId(scope: object | undefined): number {
  if (!scope) return 0
  let id = scopeIds.get(scope)
  if (id === undefined) {
    id = ++nextScopeId
    scopeIds.set(scope, id)
  }
  return id
}

// Keyed fetch that keeps the previous data within the same client scope while
// a newer key loads, so a refetch after a mutation never flashes an empty list.
// Changing `scope` (a different client instance) immediately drops prior data
// and ignores any late response from the earlier client.
export function useRemote<T>(
  key: string,
  load: (signal: AbortSignal) => Promise<T>,
  scope?: object
): RemoteState<T> & { replace: (update: (data: T) => T) => void } {
  const [nonce, setNonce] = useState(0)
  const scopeId = remoteScopeId(scope)
  const request = `${scopeId}|${key}|${nonce}`
  const [state, setState] = useState<{
    scopeId: number
    request: string | null
    data: T | null
    error: BillingError | null
  }>({ scopeId, request: null, data: null, error: null })
  const loadRef = useRef(load)
  const requestRef = useRef(request)
  useEffect(() => {
    loadRef.current = load
    requestRef.current = request
  })

  useEffect(() => {
    const ctl = new AbortController()
    loadRef.current(ctl.signal).then(
      (data) => {
        if (!ctl.signal.aborted && requestRef.current === request) {
          setState({ scopeId, request, data, error: null })
        }
      },
      (err: unknown) => {
        if (!ctl.signal.aborted && requestRef.current === request) {
          setState((s) => ({
            scopeId,
            request,
            data: s.scopeId === scopeId ? s.data : null,
            error: toBillingError(err),
          }))
        }
      }
    )
    return () => ctl.abort()
  }, [request, scopeId])

  const refetch = useCallback(() => setNonce((n) => n + 1), [])
  const replace = useCallback(
    (update: (data: T) => T) =>
      setState((s) =>
        s.scopeId === scopeId && s.data !== null
          ? { ...s, data: update(s.data) }
          : s
      ),
    [scopeId]
  )
  const sameScope = state.scopeId === scopeId
  return {
    data: sameScope ? state.data : null,
    loading: state.request !== request,
    error: state.request === request ? state.error : null,
    refetch,
    replace,
  }
}
