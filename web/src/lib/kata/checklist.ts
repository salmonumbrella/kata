// The marker survives snapshot projection and Svelte proxies. It cannot
// collide with a JSON property or appear in a serialized request.
const numberLoss = Symbol('numberLoss')

export function copyNumberLoss(source: object, target: object): void {
  if (numberLoss in source) Object.defineProperty(target, numberLoss, { value: true })
}

// Federation compares numeric tokens exactly. Even 1.2500 becoming 1.25
// would look like an intentional edit to an untouched extension.
function survivesSerialization(token: string): boolean {
  return JSON.stringify(Number(token)) === token
}

// Inspect original tokens before JSON.parse loses their spelling. A second
// parse identifies the containers whose numbers would be rewritten.
export function parseMetadataJSON(text: string): unknown {
  const parsed: unknown = JSON.parse(text)
  const masked = text.replace(
    /"[^"\\]*(?:\\.[^"\\]*)*"|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?/g,
    (token) => (token.startsWith('"') || survivesSerialization(token) ? token : 'null'),
  )
  if (masked !== text) markNumberLoss(parsed, JSON.parse(masked) as unknown)
  return parsed
}

function markNumberLoss(value: unknown, masked: unknown): void {
  if (value === null || typeof value !== 'object') return
  const comparison = masked as Record<string, unknown>
  for (const [key, child] of Object.entries(value as Record<string, unknown>)) {
    if (typeof child === 'number' && comparison[key] === null) {
      Object.defineProperty(value, numberLoss, { value: true })
    } else {
      markNumberLoss(child, comparison[key])
    }
  }
}

// Inspect nested JSON for changed numeric tokens and unsafe integers supplied
// by callers that did not retain the original response text.
function hasUnsafeNumber(value: unknown): boolean {
  if (typeof value === 'number') {
    return !Number.isFinite(value) || (Number.isInteger(value) && !Number.isSafeInteger(value))
  }
  if (value === null || typeof value !== 'object') return false
  return numberLoss in value || Object.values(value).some(hasUnsafeNumber)
}

export function metadataNumberError(value: unknown): string | null {
  if (!hasUnsafeNumber(value)) return null
  return 'This metadata contains a number the browser cannot safely preserve.'
}

export function checklistNumberError(checklist: unknown): string | null {
  const error = Array.isArray(checklist) ? metadataNumberError(checklist) : null
  return error ? `${error} Use the CLI to edit the checklist.` : null
}
