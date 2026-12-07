// toYAML writes a JSON value as block YAML that reads back as the same
// value. A string YAML would read as something else (a number, a boolean,
// null, or one with an indicator) is double-quoted, which is JSON's spelling.
export function toYAML(value: unknown): string {
  return (nested(value) ? block(value, "") : [inline(value)]).join("\n") + "\n"
}

const RESERVED = /^(?:true|false|null|yes|no|on|off|y|n)$/i
const PLAIN = /^[A-Za-z_][\w.@+-]*(?::[\w.@+-]+)*(?: [\w.@+-]+)*$/

function scalar(value: unknown): string {
  if (value === null || value === undefined) return "null"
  if (typeof value === "string")
    return PLAIN.test(value) && !RESERVED.test(value)
      ? value
      : JSON.stringify(value)
  return String(value)
}

function entries(value: object): [string, unknown][] {
  return Object.entries(value).filter(([, item]) => item !== undefined)
}

function nested(value: unknown): value is object {
  if (Array.isArray(value)) return value.length > 0
  return typeof value === "object" && value !== null && entries(value).length > 0
}

function inline(value: unknown): string {
  if (Array.isArray(value)) return "[]"
  if (typeof value === "object" && value !== null) return "{}"
  return scalar(value)
}

function block(value: object, indent: string): string[] {
  if (Array.isArray(value))
    return value.flatMap((item: unknown) => {
      if (!nested(item)) return [`${indent}- ${inline(item)}`]
      const [first, ...rest] = block(item, indent + "  ")
      return [`${indent}- ${first.trimStart()}`, ...rest]
    })
  return entries(value).flatMap(([key, item]) =>
    nested(item)
      ? [`${indent}${scalar(key)}:`, ...block(item, indent + "  ")]
      : [`${indent}${scalar(key)}: ${inline(item)}`]
  )
}
