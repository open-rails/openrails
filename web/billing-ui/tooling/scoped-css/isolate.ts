import postcss, { type Plugin, type Rule } from "postcss"

export interface IsolateCssOptions {
  scopeRoot?: string
  prefix?: string
}

function removeCascadeLayers(prefix: string): Plugin {
  return {
    postcssPlugin: `${prefix}-remove-layers`,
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

function alreadyScoped(selector: string, scopeRoot: string): boolean {
  return (
    selector === scopeRoot ||
    selector.startsWith(`${scopeRoot}.`) ||
    selector.startsWith(`${scopeRoot}[`) ||
    selector.startsWith(`${scopeRoot}:`) ||
    selector.startsWith(`${scopeRoot} `) ||
    selector.startsWith(`${scopeRoot}-`)
  )
}

function sameElementSelector(
  selector: string,
  scopeRoot: string
): string | undefined {
  if (selector === "*") return scopeRoot
  if (selector.startsWith("*:")) {
    return `${scopeRoot}${selector.slice(1)}`
  }
  if (selector.startsWith(".") || selector.startsWith("[")) {
    return `${scopeRoot}${selector}`
  }
  if (/^::?(before|after|backdrop)$/.test(selector)) {
    return `${scopeRoot}${selector}`
  }
  return undefined
}

function scopeSelectors(scopeRoot: string, prefix: string): Plugin {
  return {
    postcssPlugin: `${prefix}-scope-selectors`,
    Once(root) {
      root.walkRules((rule) => {
        if (isKeyframeStep(rule)) return

        const scoped = rule.selectors.flatMap((selector) => {
          if ([":root", ":host", "html", "body"].includes(selector)) {
            return [scopeRoot]
          }
          if (alreadyScoped(selector, scopeRoot)) return [selector]

          const selectors = [`${scopeRoot} ${selector}`]
          const sameElement = sameElementSelector(selector, scopeRoot)
          if (sameElement) selectors.push(sameElement)
          return selectors
        })

        rule.selectors = [...new Set(scoped)]
      })
    },
  }
}

function namespaceTailwindInternals(prefix: string): Plugin {
  return {
    postcssPlugin: `${prefix}-namespace-tailwind-internals`,
    Once(root) {
      root.walkAtRules((rule) => {
        if (
          /keyframes$/i.test(rule.name) &&
          !rule.params.startsWith(`${prefix}-`)
        ) {
          rule.params = `${prefix}-${rule.params}`
        }
        rule.params = rule.params.replaceAll("--tw-", `--${prefix}-tw-`)
      })
      root.walkDecls((declaration) => {
        declaration.prop = declaration.prop.replaceAll(
          "--tw-",
          `--${prefix}-tw-`
        )
        declaration.value = declaration.value
          .replaceAll("--tw-", `--${prefix}-tw-`)
          .replace(/(?<!-)\b(spin|pulse|enter|exit)\b(?!-)/g, `${prefix}-$1`)
      })
    },
  }
}

/**
 * Turns Tailwind's global library output into scoped CSS (`.orck` for buyer
 * components, `.orba` for admin components).
 *
 * Layers are removed because a host's later layer can outrank a more specific
 * scoped selector. Selectors, Tailwind variables, and keyframes are then
 * namespaced so neither side can style the other accidentally.
 */
export async function isolateCss(
  css: string,
  options: IsolateCssOptions = {}
): Promise<string> {
  const scopeRoot = options.scopeRoot ?? ".orck"
  const prefix = options.prefix ?? "orck"
  const result = await postcss([
    removeCascadeLayers(prefix),
    scopeSelectors(scopeRoot, prefix),
    namespaceTailwindInternals(prefix),
  ]).process(css, { from: undefined })

  return result.css
}
