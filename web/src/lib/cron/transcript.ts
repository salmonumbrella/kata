import { getCronCapabilities, readUISnapshot } from '../api/generated/default/default'

import { closingSession } from '../history/transcript'

// Keep in sync with api.UISnapshotContractVersion.
const snapshotContractVersion = '3'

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
    { selected_issue_uid: issue, include_history: true, limit: 1 },
    { signal },
  )
  if (snapshot.status !== 200) throw new Error('Could not read issue history')
  if (snapshot.data.contract_version !== snapshotContractVersion)
    throw new Error('Unsupported snapshot contract')
  const selected = snapshot.data.selected
  if (!selected?.issue || selected.issue.uid !== issue || selected.issue.status !== 'closed')
    return undefined
  const event = selected.effective_close_event
  if (!event || event.issue_uid !== issue || event.type !== 'issue.closed') return undefined
  try {
    const payload: unknown = JSON.parse(event.payload)
    const projected = selected.history?.find((history) => history.uid === event.uid)?.transcript_url
    return closingSession(
      payload && typeof payload === 'object' && !Array.isArray(payload)
        ? (payload as Record<string, unknown>).transcript
        : undefined,
      projected,
    )?.url
  } catch {
    return undefined
  }
}
