import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { KataTaskDetail } from '../lib/kata/types'
import { TaskDrafts } from '../lib/kata/taskDrafts'
import { createULID } from '../lib/ulid'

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
    sessionStorage.clear()
  })

  it('reveals the add field when requested', async () => {
    render(Checklist, { props: { issue: makeIssue(), onPatchMetadata: vi.fn(async () => true) } })
    expect(screen.queryByRole('textbox', { name: 'New checklist item' })).toBeNull()
    await fireEvent.click(screen.getByRole('button', { name: 'Add item' }))
    expect(screen.getByRole('textbox', { name: 'New checklist item' })).toBeTruthy()
  })

  it('keeps text typed during a save', async () => {
    const first = Promise.withResolvers<boolean>()
    const props = { issue: makeIssue(), onPatchMetadata: () => first.promise }
    const { rerender } = render(Checklist, { props })
    await fireEvent.click(screen.getByRole('button', { name: 'Add item' }))
    const input = screen.getByLabelText<HTMLInputElement>('New checklist item')
    await fireEvent.input(input, { target: { value: 'Buy milk' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await rerender({ ...props, disabled: true })
    expect(input.disabled).toBe(false)
    expect(input.value).toBe('')
    expect(document.activeElement).toBe(input)
    await fireEvent.input(input, { target: { value: 'Call Ann' } })
    first.resolve(true)
    await rerender({
      ...props,
      issue: makeIssue([{ id: createULID(), text: 'Buy milk', done: false }]),
      disabled: false,
    })
    expect(input.value).toBe('Call Ann')
  })

  it('keeps a failed item beside newer text and swaps them on Edit', async () => {
    const first = Promise.withResolvers<boolean>()
    const drafts = new TaskDrafts()
    const onPatchMetadata = vi.fn(() => first.promise)
    render(Checklist, { props: { issue: makeIssue(), drafts, onPatchMetadata } })
    await fireEvent.click(screen.getByRole('button', { name: 'Add item' }))
    const input = screen.getByLabelText<HTMLInputElement>('New checklist item')
    await fireEvent.input(input, { target: { value: 'Buy milk' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await fireEvent.input(input, { target: { value: 'Call Ann' } })
    first.resolve(false)
    const edit = await screen.findByRole('button', { name: 'Edit Buy milk' })
    const [row] = drafts.unsent('issue-1').rows()
    expect(onPatchMetadata).toHaveBeenCalledWith('issue-1', {
      checklist: [{ ...row, done: false }],
    })
    expect(screen.getByRole('status').textContent).toContain('Not confirmed: Buy milk')
    expect(input.value).toBe('Call Ann')

    await fireEvent.click(edit)
    expect(input.value).toBe('Buy milk')
    expect(document.activeElement).toBe(input)
    expect(screen.getByRole('status').textContent).toContain('Not confirmed: Call Ann')

    await fireEvent.input(input, { target: { value: '' } })
    await fireEvent.click(screen.getByRole('button', { name: 'Edit Call Ann' }))
    expect(input.value).toBe('Call Ann')
    expect(screen.queryByRole('status')).toBeNull()
  })

  it('undoes failed and waiting ticks', async () => {
    const first = Promise.withResolvers<boolean>()
    const onPatchMetadata = vi.fn(() => first.promise)
    const issue = makeIssue(['One', 'Two'].map((text) => ({ id: createULID(), text, done: false })))
    const view = render(Checklist, { props: { issue, onPatchMetadata } })
    const boxes = screen.getAllByRole<HTMLInputElement>('checkbox')
    await fireEvent.click(boxes[0]!)
    await view.rerender({ disabled: true })
    await fireEvent.click(boxes[1]!)
    expect(screen.getByText('2 of 2 done')).toBeTruthy()
    first.resolve(false)
    await waitFor(() =>
      expect(screen.getAllByRole<HTMLInputElement>('checkbox').map((box) => box.checked)).toEqual([
        false,
        false,
      ]),
    )
    expect(onPatchMetadata).toHaveBeenCalledTimes(2)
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
    expect(screen.getByLabelText<HTMLInputElement>('New checklist item').value).toBe('')

    await rerender({
      issue: makeIssue([
        { id: 'item-1', text: 'Send', done: false },
        { id: 'item-2', text: 'Confirm', done: false },
      ]),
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
    expect(screen.getByLabelText<HTMLInputElement>('New checklist item').value).toBe('')
    expect(await screen.findByRole('button', { name: 'Edit Keep this draft' })).toBeTruthy()
  })

  it('removes the retry row when a refresh confirms an item after a lost reply', async () => {
    const drafts = new TaskDrafts()
    const { rerender } = render(Checklist, {
      props: { issue: makeIssue(), drafts, onPatchMetadata: async () => false },
    })
    await fireEvent.click(screen.getByRole('button', { name: 'Add item' }))
    const input = screen.getByLabelText('New checklist item')
    await fireEvent.input(input, { target: { value: 'Buy milk' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await screen.findByRole('button', { name: 'Edit Buy milk' })

    const row = drafts.unsent('issue-1').rows()[0]!
    await rerender({ issue: makeIssue([{ ...row, done: false }]) })
    expect(screen.getByRole('checkbox', { name: 'Buy milk' })).toBeTruthy()
    expect(screen.queryByRole('button', { name: 'Edit Buy milk' })).toBeNull()
    expect(drafts.unsent('issue-1').rows()).toEqual([])
  })

  it('keeps the add-item draft when the session renews on the same task', async () => {
    const view = render(Checklist, {
      props: {
        issue: makeIssue(),
        draftFenceGeneration: 0,
        onPatchMetadata: vi.fn(async () => true),
      },
    })

    await fireEvent.click(screen.getByRole('button', { name: 'Add item' }))
    await fireEvent.input(screen.getByLabelText('New checklist item'), {
      target: { value: 'Call Ann' },
    })
    await view.rerender({ draftFenceGeneration: 1 })

    expect(screen.getByLabelText<HTMLInputElement>('New checklist item').value).toBe('Call Ann')
  })

  it('keeps checklist mutations disabled while the owning snapshot is stale', async () => {
    const onPatchMetadata = vi.fn(async () => true)
    render(Checklist, {
      props: {
        issue: makeIssue([{ id: 'item-1', text: 'Send', done: false }]),
        disabled: true,
        onPatchMetadata,
      },
    })

    expect(screen.getByLabelText<HTMLInputElement>('Send').disabled).toBe(true)
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Remove Send' }).disabled).toBe(
      true,
    )
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Add item' }).disabled).toBe(true)

    await fireEvent.click(screen.getByLabelText('Send'))
    expect(onPatchMetadata).not.toHaveBeenCalled()
  })
})
