import { getCronCapabilities, readUISnapshot } from '../api/generated/default/default'

import { safeTranscriptURL } from '../history/transcript'

function locator(value: unknown): string | undefined {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return undefined
  const ref = value as Record<string, unknown>
  if (typeof ref.agent !== 'string' || !/^[a-z0-9][a-z0-9-]{0,31}$/.test(ref.agent))
    return undefined
  if (
    typeof ref.session_id !== 'string' ||
    !/^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$/.test(ref.session_id)
  )
    return undefined
  if (
    (ref.agent === 'claude' || ref.agent === 'codex') &&
    !/^[a-f\d]{8}(-[a-f\d]{4}){3}-[a-f\d]{12}$/i.test(ref.session_id)
  )
    return undefined
  return safeTranscriptURL(ref.url)
}

// The snapshot provides the effective close at the same durable cursor as the issue.
export async function readIssueTranscript(
  projectId: number,
  issue: string,
  signal: AbortSignal,
): Promise<string | undefined> {
  const capabilities = await getCronCapabilities({ projectId }, { signal })
  if (capabilities.status !== 200) throw new Error('Could not read Cron capabilities')
  if (capabilities.data.usage?.source !== 'agentsview') return undefined
  const snapshot = await readUISnapshot(
    { selected_issue_uid: issue, include_history: true },
    { signal },
  )
  if (snapshot.status !== 200) throw new Error('Could not read issue history')
  const selected = snapshot.data.selected
  if (!selected?.issue || selected.issue.uid !== issue || selected.issue.status !== 'closed')
    return undefined
  const event = selected.effective_close_event
  if (!event || event.issue_uid !== issue || event.type !== 'issue.closed') return undefined
  try {
    const payload: unknown = JSON.parse(event.payload)
    return locator(
      payload && typeof payload === 'object' && !Array.isArray(payload)
        ? (payload as Record<string, unknown>).transcript
        : undefined,
    )
  } catch {
    return undefined
  }
}
