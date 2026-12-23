import { beforeEach, describe, expect, it, vi } from 'vitest'
import { getCronCapabilities, readUISnapshot } from '../api/generated/default/default'
import { readIssueTranscript } from './transcript'

vi.mock('../api/generated/default/default', () => ({
  getCronCapabilities: vi.fn(),
  readUISnapshot: vi.fn(),
}))
const issue = '01HZNQ7VFPK1XGD8R5MABCD4EA'
const url = 'https://agentsview.example/sessions/pi/example'
const ok = (data: unknown) => ({ status: 200, data, headers: new Headers() }) as never
const event = (link = url) => ({
  uid: 'close',
  issue_uid: issue,
  type: 'issue.closed',
  payload: JSON.stringify({ transcript: { agent: 'pi', session_id: 'example', url: link } }),
})
const snapshot = (status: string, close: unknown = event()) =>
  ok({
    selected: { issue: { uid: issue, status }, effective_close_event: close, history: [] },
  })
beforeEach(() => vi.resetAllMocks())
describe('issue transcript', () => {
  it('makes no issue read when integration is off', async () => {
    vi.mocked(getCronCapabilities).mockResolvedValueOnce(ok({ usage: { source: 'none' } }))
    expect(await readIssueTranscript(1, issue, new AbortController().signal)).toBeUndefined()
    expect(readUISnapshot).not.toHaveBeenCalled()
  })
  it('omits reopened issues without retrying', async () => {
    vi.mocked(getCronCapabilities).mockResolvedValueOnce(ok({ usage: { source: 'agentsview' } }))
    vi.mocked(readUISnapshot).mockResolvedValue(
      ok({ selected: { issue: { uid: issue, status: 'open' } } }),
    )
    expect(await readIssueTranscript(1, issue, new AbortController().signal)).toBeUndefined()
    expect(readUISnapshot).toHaveBeenCalledTimes(1)
  })
  it('omits unsafe links', async () => {
    vi.mocked(getCronCapabilities).mockResolvedValueOnce(ok({ usage: { source: 'agentsview' } }))
    vi.mocked(readUISnapshot).mockResolvedValueOnce(
      snapshot('closed', event('https://user:secret@example.com')),
    )
    expect(await readIssueTranscript(1, issue, new AbortController().signal)).toBeUndefined()
  })
})

it('prefers the projected URL for the effective close and falls back to the recorded one', async () => {
  vi.mocked(getCronCapabilities).mockResolvedValue(ok({ usage: { source: 'agentsview' } }))
  const data = {
    selected: {
      issue: { uid: issue, status: 'closed' },
      effective_close_event: event(),
      history: [{ uid: 'close', transcript_url: 'https://new.example/session' }],
    },
  }
  vi.mocked(readUISnapshot)
    .mockResolvedValueOnce(ok(data))
    .mockResolvedValueOnce(
      ok({ ...data, selected: { ...data.selected, history: [{ uid: 'close' }] } }),
    )
  expect(await readIssueTranscript(1, issue, new AbortController().signal)).toBe(
    'https://new.example/session',
  )
  expect(readUISnapshot).toHaveBeenCalledWith(
    { selected_issue_uid: issue, include_history: true, limit: 1 },
    expect.anything(),
  )
  expect(await readIssueTranscript(1, issue, new AbortController().signal)).toBe(url)
})

it.each([
  { second: event(), expected: url },
  { second: null, expected: undefined },
])(
  'retries one inconclusive closed snapshot and returns $expected',
  async ({ second, expected }) => {
    vi.mocked(getCronCapabilities).mockResolvedValue(ok({ usage: { source: 'agentsview' } }))
    vi.mocked(readUISnapshot)
      .mockResolvedValueOnce(snapshot('closed', null))
      .mockResolvedValue(snapshot('closed', second))
    expect(await readIssueTranscript(1, issue, new AbortController().signal)).toBe(expected)
    expect(readUISnapshot).toHaveBeenCalledTimes(2)
  },
)

it('omits the action when the effective close has no recorded locator', async () => {
  vi.mocked(getCronCapabilities).mockResolvedValue(ok({ usage: { source: 'agentsview' } }))
  vi.mocked(readUISnapshot).mockResolvedValueOnce(
    snapshot('closed', {
      ...event(),
      payload: JSON.stringify({ transcript: { agent: 'pi', session_id: 'example' } }),
    }),
  )
  expect(await readIssueTranscript(1, issue, new AbortController().signal)).toBeUndefined()
})
