import { getCronCapabilities, readUISnapshot } from '../api/generated/default/default'
import { closingSession } from '../history/transcript'
import { parseEventPayload } from '../kata/projection'

// The snapshot provides the effective close at the same durable cursor as the issue.
export async function readIssueTranscript(
  projectId: number,
  issue: string,
  signal: AbortSignal,
): Promise<string | undefined> {
  const capabilities = await getCronCapabilities({ projectId }, { signal })
  if (capabilities.status !== 200) throw new Error('Could not read Cron capabilities')
  if (capabilities.data.usage?.source !== 'agentsview') return undefined
  for (let attempt = 0; attempt < 2; attempt++) {
    const snapshot = await readUISnapshot(
      { selected_issue_uid: issue, include_history: true, limit: 1 },
      { signal },
    )
    if (snapshot.status !== 200) throw new Error('Could not read issue history')
    const selected = snapshot.data.selected
    if (!selected?.issue || selected.issue.uid !== issue || selected.issue.status !== 'closed')
      return undefined
    const event = selected.effective_close_event
    if (!event) {
      if (attempt === 0) continue
      throw new Error('Issue close is unavailable')
    }
    if (event.issue_uid !== issue || event.type !== 'issue.closed') return undefined
    const projected = selected.history?.find((entry) => entry.uid === event.uid)?.transcript_url
    return closingSession(parseEventPayload(event.payload).transcript, projected)?.url
  }
  return undefined
}
