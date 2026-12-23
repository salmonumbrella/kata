export type CronDefinitionKind = 'job' | 'workflow'
export type CronDefinitionCurrent = {
  name: string
  definition: unknown
  definition_event_uid: string
  deleted_at?: string | null
}
export type SaveCronDefinition = (
  kind: CronDefinitionKind,
  projectID: number,
  uid: string,
  name: string,
  definition: unknown,
  expectedEventUID: string,
) => Promise<CronDefinitionCurrent | undefined>

declare global {
  interface JSON {
    rawJSON(source: string): unknown
  }
}

// Preserve numeric tokens in arbitrary options through the next JSON.stringify.
export function parseExact(text: string): unknown {
  return JSON.parse(text, (_key, value: unknown, context?: { source?: string }) =>
    typeof value === 'number' && context?.source ? JSON.rawJSON(context.source) : value,
  )
}
