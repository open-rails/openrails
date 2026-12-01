import postcss, { type Plugin, type Rule } from "postcss"

// Every styled element is inside a scope root, dialog portals included: the
// portal element is one.
const SCOPE_ROOT = ".orck"

function removeCascadeLayers(): Plugin {
  return {
    postcssPlugin: "billing-ui-remove-layers",
    Once(root) {
      root.walkAtRules("layer", (rule) => {
        if (rule.nodes) {
          rule.replaceWith(...rule.nodes)
          return
        }

        rule.remove()
      })
    },
  }
}

function isKeyframeStep(rule: Rule): boolean {
  const parent = rule.parent
  return parent?.type === "atrule" && /keyframes$/i.test(parent.name)
}

function alreadyScoped(selector: string): boolean {
  return (
    selector === SCOPE_ROOT ||
    selector.startsWith(`${SCOPE_ROOT}.`) ||
    selector.startsWith(`${SCOPE_ROOT}[`) ||
    selector.startsWith(`${SCOPE_ROOT}:`) ||
    selector.startsWith(`${SCOPE_ROOT} `) ||
    selector.startsWith(`${SCOPE_ROOT}-`)
  )
}

function sameElementSelector(selector: string): string | undefined {
  if (selector === "*") return SCOPE_ROOT
  if (selector.startsWith("*:")) {
    return `${SCOPE_ROOT}${selector.slice(1)}`
  }
  if (selector.startsWith(".") || selector.startsWith("[")) {
    return `${SCOPE_ROOT}${selector}`
  }
  if (/^::?(before|after|backdrop)$/.test(selector)) {
    return `${SCOPE_ROOT}${selector}`
  }
  return undefined
}

function scopeSelectors(): Plugin {
  return {
    postcssPlugin: "billing-ui-scope-selectors",
    Once(root) {
      root.walkRules((rule) => {
        if (isKeyframeStep(rule)) return

        const scoped = rule.selectors.flatMap((selector) => {
          if ([":root", ":host", "html", "body"].includes(selector)) {
            return [SCOPE_ROOT]
          }
          if (alreadyScoped(selector)) return [selector]

          const selectors = [`${SCOPE_ROOT} ${selector}`]
          const sameElement = sameElementSelector(selector)
          if (sameElement) selectors.push(sameElement)
          return selectors
        })

        rule.selectors = [...new Set(scoped)]
      })
    },
  }
}

function namespaceTailwindInternals(): Plugin {
  return {
    postcssPlugin: "billing-ui-namespace-tailwind-internals",
    Once(root) {
      root.walkAtRules((rule) => {
        if (/keyframes$/i.test(rule.name) && !rule.params.startsWith("orck-")) {
          rule.params = `orck-${rule.params}`
        }
        rule.params = rule.params.replaceAll("--tw-", "--orck-tw-")
      })
      root.walkDecls((declaration) => {
        declaration.prop = declaration.prop.replaceAll("--tw-", "--orck-tw-")
        declaration.value = declaration.value
          .replaceAll("--tw-", "--orck-tw-")
          .replace(/\b(spin|pulse|enter|exit)\b/g, "orck-$1")
      })
    },
  }
}

/**
 * Turns Tailwind's global library output into purchase-owned CSS.
 *
 * Layers are removed because a host's later layer can outrank a more specific
 * purchase selector. Selectors, Tailwind variables, and keyframes are then
 * namespaced so neither side can style the other accidentally.
 */
export async function isolateCss(css: string): Promise<string> {
  const result = await postcss([
    removeCascadeLayers(),
    scopeSelectors(),
    namespaceTailwindInternals(),
  ]).process(css, { from: undefined })

  return result.css
}
