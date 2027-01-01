import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { KataTaskDetail } from '../lib/kata/types'

import { orvalFetch } from '../lib/api/client'
import { checklistNumberError, parseMetadataJSON } from '../lib/kata/checklist'
import { normalizeKataUISnapshot } from '../lib/kata/projection'
import type { UISnapshot } from '../lib/state/snapshot'
import Checklist from './Checklist.svelte'

function makeIssue(
  checklist: KataTaskDetail['issue']['metadata']['checklist'] = [],
  overrides: Partial<KataTaskDetail['issue']> = {},
): KataTaskDetail {
  return {
    issue: {
      id: 1,
      uid: 'issue-1',
      project_id: 1,
      project_uid: 'project-1',
      project_name: 'example-project',
      short_id: 'I-1',
      qualified_id: 'example-project#1',
      title: 'Ship the thing',
      body: 'Body',
      status: 'open',
      metadata: { checklist },
      revision: 1,
      author: 'user-a',
      created_at: '2026-06-01T12:00:00Z',
      updated_at: '2026-06-01T12:00:00Z',
      ...overrides,
    },
    comments: [],
    labels: [],
    links: [],
  }
}

describe('Checklist', () => {
  afterEach(() => {
    cleanup()
  })

  it('reveals the add field when requested', async () => {
    render(Checklist, { props: { issue: makeIssue(), onPatchMetadata: vi.fn(async () => true) } })
    expect(screen.queryByRole('textbox', { name: 'New checklist item' })).toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Add item' }))
    expect(screen.getByRole('textbox', { name: 'New checklist item' })).toBeTruthy()
  })

  it('full-replaces checklist metadata for add, toggle, and remove', async () => {
    const onPatchMetadata = vi.fn(async () => true)

    const { rerender } = render(Checklist, {
      props: {
        issue: makeIssue([{ id: 'item-1', text: 'Send', done: false }]),
        onPatchMetadata,
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Add item' }))
    const item = screen.getByLabelText('New checklist item')
    await fireEvent.input(item, {
      target: { value: 'Confirm' },
    })
    await fireEvent.keyDown(item, { key: 'Enter', keyCode: 229 })
    expect(onPatchMetadata).not.toHaveBeenCalled()
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))

    expect(onPatchMetadata).toHaveBeenLastCalledWith('issue-1', {
      checklist: [
        { id: 'item-1', text: 'Send', done: false },
        { id: expect.any(String) as unknown, text: 'Confirm', done: false },
      ],
    })
    expect(screen.getByLabelText<HTMLInputElement>('New checklist item').value).toBe('Confirm')

    await rerender({
      issue: makeIssue([
        { id: 'item-1', text: 'Send', done: false },
        { id: 'item-2', text: 'Confirm', done: false },
      ]),
      draftResetGeneration: 1,
      onPatchMetadata,
    })
    expect(screen.getByLabelText<HTMLInputElement>('New checklist item').value).toBe('')
    await fireEvent.click(screen.getByLabelText('Send'))

    expect(onPatchMetadata).toHaveBeenLastCalledWith('issue-1', {
      checklist: [
        { id: 'item-1', text: 'Send', done: true },
        { id: 'item-2', text: 'Confirm', done: false },
      ],
    })

    await rerender({
      issue: makeIssue([{ id: 'item-1', text: 'Send', done: false }]),
      onPatchMetadata,
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Remove Send' }))

    expect(onPatchMetadata).toHaveBeenLastCalledWith('issue-1', { checklist: [] })
  })

  it('keeps ordinary edits available without skip support', async () => {
    const onPatchMetadata = vi.fn(async () => true)
    const issue = makeIssue([{ id: 'first', text: 'Review', done: false }])
    render(Checklist, { props: { issue, onPatchMetadata } })
    expect(screen.queryByRole('button', { name: 'Skip Review' })).toBeNull()
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Review' }))
    expect(onPatchMetadata).toHaveBeenCalledWith('issue-1', {
      checklist: [{ id: 'first', text: 'Review', done: true }],
    })
  })

  it('treats a historical string-valued skip as pending', () => {
    const issue = makeIssue(
      JSON.parse(
        '[{"id":"first","text":"Review","done":false,"skipped":"false"}]',
      ) as KataTaskDetail['issue']['metadata']['checklist'],
    )
    render(Checklist, {
      props: { issue, skipEnabled: true, onPatchMetadata: vi.fn(async () => true) },
    })
    expect(screen.getByText('1 open · 0 done · 0 skipped')).toBeTruthy()
    expect(screen.getByRole('checkbox', { name: 'Review' })).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Skip Review' })).toBeTruthy()
    expect(screen.queryByText('Review (Skipped)')).toBeNull()
  })

  it.each([false, true])('refuses an ambiguous skip or reopen with skipped=%s', async (skipped) => {
    const onPatchMetadata = vi.fn(async () => true)
    const issue = makeIssue([
      { id: 'same', text: 'One', done: true },
      { id: 'same', text: 'Two', done: false, skipped },
      { id: 'other', text: 'Three', done: false },
    ])
    render(Checklist, { props: { issue, skipEnabled: true, onPatchMetadata } })
    const name = skipped ? 'Reopen Two' : 'Skip Two'
    const action = screen.getByRole<HTMLButtonElement>('button', { name })
    expect(action.disabled).toBe(true)
    await fireEvent.click(action)
    expect(onPatchMetadata).not.toHaveBeenCalled()
    await fireEvent.click(screen.getByRole('button', { name: 'Skip Three' }))
    expect(onPatchMetadata).toHaveBeenCalledWith('issue-1', {
      checklist: [
        { id: 'same', text: 'One', done: true },
        { id: 'same', text: 'Two', done: false, skipped },
        { id: 'other', text: 'Three', done: false, skipped: true },
      ],
    })
  })

  it('cancels a rename when the same issue refreshes with duplicate IDs', async () => {
    const onPatchMetadata = vi.fn(async () => true)
    const first = { id: 'same', text: 'One', done: false }
    const { rerender } = render(Checklist, {
      props: { issue: makeIssue([first]), onPatchMetadata },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Rename One' }))
    const editor = screen.getByRole('textbox', { name: 'Rename checklist item' })
    await fireEvent.input(editor, { target: { value: 'Changed' } })
    await rerender({
      issue: makeIssue([first, { ...first, text: 'Two' }], { revision: 2 }),
      onPatchMetadata,
    })
    expect(screen.queryAllByRole('textbox', { name: 'Rename checklist item' })).toHaveLength(0)
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Rename One' }).disabled).toBe(
      true,
    )
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Rename Two' }).disabled).toBe(
      true,
    )
    await rerender({ issue: makeIssue([first], { revision: 3 }), onPatchMetadata })
    expect(screen.queryByRole('textbox', { name: 'Rename checklist item' })).toBeNull()
    expect(onPatchMetadata).not.toHaveBeenCalled()
  })

  it('checks long internal zero runs without interpreting escaped strings as numbers', () => {
    const long = `1.${'0'.repeat(32_000)}1`
    const text = 'Quoted "1.2500" and a backslash \\ before 125e-2 and 1e-400'
    const quoted = JSON.stringify(text)
    const safe = parseMetadataJSON(`[{"text":${quoted},"extra":{"n":1.25}}]`)
    expect(safe).toEqual([{ text, extra: { n: 1.25 } }])
    expect(checklistNumberError(safe)).toBeNull()
    const unsafe = parseMetadataJSON(`[{"text":${quoted},"extra":{"n":${long}}}]`)
    expect(checklistNumberError(unsafe)).toContain('safely preserve')
  })

  it.each([
    ['1.0000000000000000001', true],
    ['0.123456789012345678901', true],
    ['1e-400', true],
    ['1.2500', true],
    ['125e-2', true],
    ['1E+2', true],
    ['-0', true],
    ['1.25', false],
    ['-2.75', false],
    ['0.1', false],
  ] as const)('checks raw snapshot numbers before replacing a list: %s', async (n, unsafe) => {
    const raw = `{"selected":{"state":"available","issue":{"uid":"issue-1","status":"open","project_name":"example-project","metadata":{"other":1e-400,"checklist":[{"id":"a","text":"Review","done":false},{"id":"b","text":"Keep","done":false,"extra":{"values":[${n},"1e-400"]}}]}}}}`
    const result = await orvalFetch<{ data: UISnapshot }>(
      '/api/v1/ui/snapshot',
      { method: 'GET', parseJSON: parseMetadataJSON },
      async () => new Response(raw, { headers: { 'Content-Type': 'application/json' } }),
    )
    const issue = normalizeKataUISnapshot(result.data).selected_detail!
    const onPatchMetadata = vi.fn(async () => true)
    render(Checklist, { props: { issue, skipEnabled: true, onPatchMetadata } })
    const skip = screen.getByRole<HTMLButtonElement>('button', { name: 'Skip Review' })
    expect(skip.disabled).toBe(unsafe)
    await fireEvent.click(skip)
    if (unsafe) {
      expect(screen.getByRole('alert').textContent).toContain('safely preserve')
      expect(onPatchMetadata).not.toHaveBeenCalled()
    } else {
      expect(onPatchMetadata).toHaveBeenCalledWith('issue-1', {
        checklist: [
          { id: 'a', text: 'Review', done: false, skipped: true },
          { id: 'b', text: 'Keep', done: false, extra: { values: [Number(n), '1e-400'] } },
        ],
      })
    }
  })

  it('refuses lossy list replacements and permits safe numeric extensions', async () => {
    const raw =
      '[{"id":"first","text":"Review","done":false},{"id":"other","text":"Keep","done":false,"extra":{"values":[9007199254740993,1.25,"9007199254740993"]}}]'
    const onPatchMetadata = vi.fn(async () => true)
    const { rerender } = render(Checklist, {
      props: {
        issue: makeIssue(JSON.parse(raw) as KataTaskDetail['issue']['metadata']['checklist']),
        skipEnabled: true,
        onPatchMetadata,
      },
    })
    expect(screen.getByRole('alert').textContent).toContain('safely preserve')
    const skip = screen.getByRole<HTMLButtonElement>('button', { name: 'Skip Review' })
    expect(skip.disabled).toBe(true)
    expect(screen.getByLabelText<HTMLInputElement>('Review').disabled).toBe(true)
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Remove Review' }).disabled).toBe(
      true,
    )
    await fireEvent.click(skip)
    expect(onPatchMetadata).not.toHaveBeenCalled()
    const safe = JSON.parse(
      raw.replace('9007199254740993', '9007199254740991'),
    ) as KataTaskDetail['issue']['metadata']['checklist']
    await rerender({ issue: makeIssue(safe), skipEnabled: true, onPatchMetadata })
    expect(screen.queryByRole('alert')).toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Skip Review' }))
    expect(onPatchMetadata).toHaveBeenCalledWith('issue-1', {
      checklist: [
        { id: 'first', text: 'Review', done: false, skipped: true },
        {
          id: 'other',
          text: 'Keep',
          done: false,
          extra: { values: [9007199254740991, 1.25, '9007199254740993'] },
        },
      ],
    })
  })

  it('counts an entirely skipped checklist without claiming completion', () => {
    const issue = makeIssue([{ id: 'first', text: 'Review', done: false, skipped: true }])
    render(Checklist, {
      props: { issue, skipEnabled: true, onPatchMetadata: vi.fn(async () => true) },
    })
    expect(screen.getByText('0 open · 0 done · 1 skipped')).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Reopen Review' })).toBeTruthy()
    expect(screen.queryByRole('checkbox')).toBeNull()
  })

  it('skips and reopens a middle item without treating it as done', async () => {
    const onPatchMetadata = vi.fn(async () => true)
    const items = [
      { id: 'first', text: 'First', done: false },
      { id: 'middle', text: 'Conditional', done: false },
      { id: 'last', text: 'Last', done: true },
    ]
    const { rerender } = render(Checklist, {
      props: { issue: makeIssue(items), skipEnabled: true, onPatchMetadata },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Skip Conditional' }))
    const skipped = [items[0]!, { ...items[1]!, skipped: true }, items[2]!]
    expect(onPatchMetadata).toHaveBeenLastCalledWith('issue-1', { checklist: skipped })
    await rerender({ issue: makeIssue(skipped), skipEnabled: true, onPatchMetadata })
    expect(screen.getByText('Conditional (Skipped)')).toBeTruthy()
    expect(screen.getByText('1 open · 1 done · 1 skipped')).toBeTruthy()
    expect(screen.queryByRole('checkbox', { name: 'Conditional' })).toBeNull()
    await fireEvent.click(screen.getByRole('checkbox', { name: 'First' }))
    expect(onPatchMetadata).toHaveBeenLastCalledWith('issue-1', {
      checklist: [{ ...items[0]!, done: true }, skipped[1], skipped[2]],
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Reopen Conditional' }))
    expect(onPatchMetadata).toHaveBeenLastCalledWith('issue-1', { checklist: items })
  })

  it('keeps a failed rename draft for retry and returns focus once it is saved', async () => {
    const onPatchMetadata = vi.fn().mockResolvedValueOnce(false).mockResolvedValueOnce(true)
    const { rerender } = render(Checklist, {
      props: { issue: makeIssue([{ id: 'item-1', text: 'Send', done: false }]), onPatchMetadata },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Rename Send' }))
    const rename = screen.getByRole('textbox', { name: 'Rename checklist item' })
    await fireEvent.input(rename, {
      target: { value: 'Send report' },
    })
    await fireEvent.keyDown(rename, { key: 'Escape', isComposing: true })
    expect(rename.isConnected).toBe(true)
    await fireEvent.keyDown(rename, { key: 'Enter', keyCode: 229 })
    expect(onPatchMetadata).not.toHaveBeenCalled()
    await fireEvent.keyDown(rename, { key: 'Enter' })
    await vi.waitFor(() => expect(onPatchMetadata).toHaveBeenCalledOnce())
    expect(
      screen.getByRole<HTMLInputElement>('textbox', { name: 'Rename checklist item' }).value,
    ).toBe('Send report')
    await fireEvent.keyDown(screen.getByRole('textbox', { name: 'Rename checklist item' }), {
      key: 'Enter',
    })
    expect(onPatchMetadata).toHaveBeenCalledTimes(2)
    expect(onPatchMetadata).toHaveBeenLastCalledWith('issue-1', {
      checklist: [{ id: 'item-1', text: 'Send report', done: false }],
    })
    await rerender({
      issue: makeIssue([{ id: 'item-1', text: 'Send report', done: false }]),
      onPatchMetadata,
    })
    await waitFor(() =>
      expect(document.activeElement).toBe(
        screen.getByRole('button', { name: 'Rename Send report' }),
      ),
    )
    expect(screen.queryByRole('textbox', { name: 'Rename checklist item' })).toBeNull()
  })

  it('clears the add-item draft when the selected task changes', async () => {
    const { rerender } = render(Checklist, {
      props: {
        issue: makeIssue(),
        onPatchMetadata: vi.fn(async () => true),
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Add item' }))
    await fireEvent.input(screen.getByLabelText('New checklist item'), {
      target: { value: 'Leaked draft' },
    })
    await rerender({
      issue: makeIssue([], { uid: 'issue-2', short_id: 'I-2', qualified_id: 'example-project#2' }),
      onPatchMetadata: vi.fn(async () => true),
    })

    expect(screen.getByLabelText<HTMLInputElement>('New checklist item').value).toBe('')
  })

  it('preserves the add-item draft when the mutation transport fails', async () => {
    const onPatchMetadata = vi.fn(async () => false)
    render(Checklist, {
      props: {
        issue: makeIssue(),
        onPatchMetadata,
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Add item' }))
    await fireEvent.input(screen.getByLabelText('New checklist item'), {
      target: { value: 'Keep this draft' },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }))

    await waitFor(() => expect(onPatchMetadata).toHaveBeenCalledOnce())
    expect(screen.getByLabelText<HTMLInputElement>('New checklist item').value).toBe(
      'Keep this draft',
    )
  })

  it('resets the add-item draft after authentication authority changes', async () => {
    const view = render(Checklist, {
      props: {
        issue: makeIssue(),
        draftFenceGeneration: 0,
        onPatchMetadata: vi.fn(async () => true),
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Add item' }))
    await fireEvent.input(screen.getByLabelText('New checklist item'), {
      target: { value: 'Old authority item' },
    })
    await view.rerender({ draftFenceGeneration: 1 })

    expect(screen.getByLabelText<HTMLInputElement>('New checklist item').value).toBe('')
  })

  it('keeps checklist mutations disabled while the owning snapshot is stale', async () => {
    const onPatchMetadata = vi.fn(async () => true)
    render(Checklist, {
      props: {
        issue: makeIssue([{ id: 'item-1', text: 'Send', done: false }]),
        disabled: true,
        skipEnabled: true,
        onPatchMetadata,
      },
    })

    expect(screen.getByLabelText<HTMLInputElement>('Send').disabled).toBe(true)
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Skip Send' }).disabled).toBe(true)
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Remove Send' }).disabled).toBe(
      true,
    )
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Add item' }).disabled).toBe(true)

    await fireEvent.click(screen.getByLabelText('Send'))
    expect(onPatchMetadata).not.toHaveBeenCalled()
  })
})
