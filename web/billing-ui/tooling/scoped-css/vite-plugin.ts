import type { Plugin } from "vite"

import { isolateCss } from "./isolate.ts"

const PLACEHOLDER = '"__BILLING_UI_STYLESHEET__"'

/**
 * Vite extracts library CSS; src/styles.ts installs the isolated stylesheet
 * when a scope root mounts, so the build writes the stylesheet into it. The
 * emitted stylesheet stays available for SSR or manual loading.
 */
export function scopedCssPlugin(): Plugin {
  return {
    name: "billing-ui-css",
    enforce: "post",
    async generateBundle(_options, bundle) {
      const stylesheet = Object.values(bundle).find(
        (item) => item.type === "asset" && item.fileName.endsWith(".css")
      )
      if (!stylesheet || stylesheet.type !== "asset") {
        throw new Error("billing-ui build did not emit a stylesheet")
      }

      const css = await isolateCss(String(stylesheet.source))
      stylesheet.source = css

      let found = 0
      for (const item of Object.values(bundle)) {
        if (item.type !== "chunk") continue
        const parts = item.code.split(PLACEHOLDER)
        found += parts.length - 1
        item.code = parts.join(JSON.stringify(css))
      }
      if (found !== 1)
        throw new Error(
          `billing-ui build: the stylesheet placeholder appears ${found} times, want 1`
        )
    },
  }
}
