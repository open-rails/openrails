// Waits that pause while the page is hidden: a poll reads nothing from a
// background tab and reads once when the customer comes back.

// visibleDelay resolves ms from now, or once the page shows if it is hidden
// then. It rejects when signal aborts.
export function visibleDelay(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal.aborted) return reject(signal.reason)
    const shown = () => {
      if (document.visibilityState === "hidden") return
      stop()
      resolve()
    }
    const timer = setTimeout(() => {
      document.addEventListener("visibilitychange", shown)
      shown()
    }, ms)
    const aborted = () => {
      stop()
      reject(signal.reason)
    }
    const stop = () => {
      clearTimeout(timer)
      document.removeEventListener("visibilitychange", shown)
      signal.removeEventListener("abort", aborted)
    }
    signal.addEventListener("abort", aborted, { once: true })
  })
}
