import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte'
import { afterEach, expect, it, vi } from 'vitest'

import { setGeneratedFetch } from '../lib/api/client'
import type { CronDefinitionCurrent, SaveCronDefinition } from '../lib/cron/exactJSON'
import { requestURL } from '../test/fetch'
import CronDefinitionEditor from './CronDefinitionEditor.svelte'

const uid = '01HZNQ7VFPK1XGD8R5MABCD4EJ'
const exactDefinition =
  '{"version":1,"enabled":true,"options":{"big":9007199254740993,"ratio":1.10}}'

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
  setGeneratedFetch(fetch)
})

/** The reply as text, so the numbers reach the browser as the daemon wrote them. */
function definitionReply(
  kind: 'job' | 'workflow',
  extra = '',
  definition = exactDefinition,
): Response {
  return new Response(
    `{"${kind}":{"name":"Nightly check","definition":${definition},"definition_event_uid":"event-1"${extra}}}`,
    { headers: { 'Content-Type': 'application/json' } },
  )
}

function answer(...replies: (() => Response)[]): string[] {
  const requested: string[] = []
  setGeneratedFetch(async (input) => {
    requested.push(requestURL(input))
    return replies[Math.min(requested.length, replies.length) - 1]!()
  })
  return requested
}

function renderEditor(props: Record<string, unknown> = {}) {
  const onSave = vi.fn<SaveCronDefinition>(async () => undefined)
  const onSaved = vi.fn()
  const onClose = vi.fn()
  const view = render(CronDefinitionEditor, {
    props: {
      kind: 'job',
      projectID: 7,
      uid,
      projectName: 'example-project',
      onSave,
      onSaved,
      onClose,
      ...props,
    } as never,
  })
  return { view, onSave, onSaved, onClose }
}

async function loaded() {
  const definition = await screen.findByLabelText<HTMLTextAreaElement>('Definition')
  const name = screen.getByLabelText<HTMLTextAreaElement>('Name')
  return { name, definition }
}

function button(name: string): HTMLButtonElement {
  return screen.getByRole<HTMLButtonElement>('button', { name })
}

function sentDefinition(onSave: { mock: { calls: Parameters<SaveCronDefinition>[] } }, call = 0) {
  return JSON.stringify(onSave.mock.calls[call]![4])
}

function current(extra: Partial<CronDefinitionCurrent> = {}): CronDefinitionCurrent {
  return {
    name: 'Renamed elsewhere',
    definition: { version: 1, enabled: false },
    definition_event_uid: 'event-2',
    ...extra,
  }
}

it('loads by project and UID and sends large integers and 1.10 unchanged', async () => {
  const requested = answer(() => definitionReply('job'))
  const { onSave, onSaved } = renderEditor()
  const { name, definition } = await loaded()
  expect(requested).toEqual([expect.stringContaining(`/projects/7/cron/jobs/${uid}`)])
  expect(screen.getByRole('dialog', { name: 'Edit job' })).toBeTruthy()
  expect(screen.getByText('example-project')).toBeTruthy()
  expect(name.value).toBe('Nightly check')
  expect(definition.value).toContain('"big": 9007199254740993,')
  expect(definition.value).toContain('"ratio": 1.10')
  expect(button('Save').disabled).toBe(true)

  await fireEvent.input(name, { target: { value: 'Morning check' } })
  await fireEvent.click(button('Save'))

  await waitFor(() => expect(onSaved).toHaveBeenCalledOnce())
  expect(onSave.mock.calls[0]!.slice(0, 4)).toEqual(['job', 7, uid, 'Morning check'])
  expect(onSave.mock.calls[0]![5]).toBe('event-1')
  expect(sentDefinition(onSave)).toBe(exactDefinition)
})

it('edits a workflow through the workflow read', async () => {
  const requested = answer(() => definitionReply('workflow'))
  const { onSave } = renderEditor({ kind: 'workflow' })
  const { definition } = await loaded()
  expect(requested).toEqual([expect.stringContaining(`/projects/7/cron/workflows/${uid}`)])
  expect(screen.getByRole('dialog', { name: 'Edit workflow' })).toBeTruthy()

  await fireEvent.input(definition, { target: { value: '{"version":1,"steps":[]}' } })
  await fireEvent.click(button('Save'))

  await waitFor(() => expect(onSave).toHaveBeenCalledOnce())
  expect(onSave.mock.calls[0]![0]).toBe('workflow')
  expect(sentDefinition(onSave)).toBe('{"version":1,"steps":[]}')
})

it('keeps the line breaks in a name, as shown and as edited', async () => {
  answer(
    () =>
      new Response(
        '{"job":{"name":"Nightly\\ncheck","definition":{"version":1},"definition_event_uid":"event-1"}}',
        { headers: { 'Content-Type': 'application/json' } },
      ),
  )
  const onSave = vi.fn<SaveCronDefinition>(async () => current({ name: 'Theirs\nnow' }))
  renderEditor({ onSave })
  const { name } = await loaded()
  expect(name.value).toBe('Nightly\ncheck')

  await fireEvent.input(name, { target: { value: 'Morning\ncheck' } })
  await fireEvent.click(button('Save'))

  expect((await screen.findByLabelText<HTMLTextAreaElement>('Current name')).value).toBe(
    'Theirs\nnow',
  )
  expect(onSave.mock.calls[0]![3]).toBe('Morning\ncheck')
})

it('shows a syntax error and sends nothing for invalid JSON', async () => {
  answer(() => definitionReply('job'))
  const { onSave } = renderEditor()
  const { definition } = await loaded()

  await fireEvent.input(definition, { target: { value: '{"enabled": tru}' } })
  await fireEvent.click(button('Save'))

  expect((await screen.findByRole('alert')).textContent).toMatch(/JSON/)
  expect(onSave).not.toHaveBeenCalled()
  expect(definition.value).toBe('{"enabled": tru}')
})

it('holds the fields and Cancel while saving, then shows the daemon’s message', async () => {
  answer(() => definitionReply('job'))
  let refuse: (error: Error) => void = () => {}
  const onSave = vi.fn(
    () => new Promise<undefined>((_, reject: (error: Error) => void) => (refuse = reject)),
  )
  const { onClose, onSaved } = renderEditor({ onSave })
  const { name, definition } = await loaded()
  await fireEvent.input(definition, { target: { value: '{}' } })
  await fireEvent.click(button('Save'))

  expect(button('Saving...').disabled).toBe(true)
  expect(button('Cancel').disabled).toBe(true)
  expect(name.disabled).toBe(true)
  expect(definition.disabled).toBe(true)
  await fireEvent.keyDown(definition, { key: 'Escape' })
  expect(onClose).not.toHaveBeenCalled()

  refuse(new Error('validation: trigger is required'))
  expect((await screen.findByRole('alert')).textContent).toContain(
    'validation: trigger is required',
  )
  expect(definition.value).toBe('{}')
  expect(definition.disabled).toBe(false)
  expect(onSaved).not.toHaveBeenCalled()
})

it('keeps the draft on a conflict and saves over the version it shows', async () => {
  answer(() => definitionReply('job'))
  const onSave = vi
    .fn<SaveCronDefinition>()
    .mockResolvedValueOnce(current())
    .mockResolvedValueOnce(current({ name: 'Renamed again', definition_event_uid: 'event-3' }))
    .mockResolvedValueOnce(undefined)
  const { onSaved } = renderEditor({ onSave })
  const { name, definition } = await loaded()
  await fireEvent.input(definition, { target: { value: '{"enabled":true}' } })
  await fireEvent.click(button('Save'))

  expect((await screen.findByRole('alert')).textContent).toContain(
    'This job changed since you opened it. Your draft is kept.',
  )
  expect(name.value).toBe('Nightly check')
  expect(definition.value).toBe('{"enabled":true}')
  const theirName = screen.getByLabelText<HTMLTextAreaElement>('Current name')
  const theirs = screen.getByLabelText<HTMLTextAreaElement>('Current definition')
  expect(theirName.value).toBe('Renamed elsewhere')
  expect(theirName.readOnly).toBe(true)
  expect(JSON.parse(theirs.value)).toEqual({ version: 1, enabled: false })
  expect(theirs.readOnly).toBe(true)
  expect(screen.queryByRole('button', { name: 'Save' })).toBeNull()

  await fireEvent.click(button('Save over newer version'))
  await waitFor(() => expect(theirName.value).toBe('Renamed again'))
  expect(onSave.mock.calls[1]![5]).toBe('event-2')

  await fireEvent.click(button('Save over newer version'))
  await waitFor(() => expect(onSaved).toHaveBeenCalledOnce())
  expect(onSave.mock.calls[2]![5]).toBe('event-3')
  expect(sentDefinition(onSave, 2)).toBe('{"enabled":true}')
})

it('keeps the draft and the original event when the write result is uncertain', async () => {
  answer(() => definitionReply('job'))
  const onSave = vi
    .fn<SaveCronDefinition>()
    .mockRejectedValue(new Error('The write result is uncertain.'))
  renderEditor({ onSave })
  const { definition } = await loaded()
  await fireEvent.input(definition, { target: { value: '{"enabled":false}' } })

  await fireEvent.click(button('Save'))
  expect((await screen.findByRole('alert')).textContent).toContain('The write result is uncertain.')
  expect(definition.value).toBe('{"enabled":false}')

  await fireEvent.click(button('Save'))
  await waitFor(() => expect(onSave).toHaveBeenCalledTimes(2))
  expect(onSave.mock.calls[1]![5]).toBe('event-1')
})

it('keeps Save off for a definition deleted before it was opened', async () => {
  answer(() => definitionReply('job', ',"deleted_at":"2026-12-18T09:00:00Z"'))
  renderEditor()
  const { definition } = await loaded()
  expect(screen.getByRole('alert').textContent).toContain('This job has been deleted')
  expect(definition.readOnly).toBe(true)
  expect(definition.disabled).toBe(false)

  await fireEvent.input(definition, { target: { value: '{}' } })
  expect(button('Save').disabled).toBe(true)
})

it('keeps Save off when a conflict shows the definition was deleted', async () => {
  answer(() => definitionReply('job'))
  const onSave = vi.fn<SaveCronDefinition>(async () =>
    current({ deleted_at: '2026-12-18T09:00:00Z' }),
  )
  renderEditor({ onSave })
  const { definition } = await loaded()
  await fireEvent.input(definition, { target: { value: '{}' } })
  await fireEvent.click(button('Save'))

  expect((await screen.findByRole('alert')).textContent).toContain(
    'This job was deleted since you opened it. Your draft is kept.',
  )
  expect(definition.value).toBe('{}')
  expect(definition.disabled).toBe(false)
  expect(button('Save').disabled).toBe(true)
  expect(screen.queryByRole('button', { name: 'Save over newer version' })).toBeNull()
})

it.each(['job', 'workflow'] as const)(
  'keeps Save off for a %s opened at a newer definition version',
  async (kind) => {
    answer(() => definitionReply(kind, '', '{"version":2}'))
    renderEditor({ kind })
    const { name, definition } = await loaded()
    expect(screen.getByRole('alert').textContent).toContain(
      `This ${kind} uses a newer definition version. Update Kata to edit it.`,
    )
    expect(name.readOnly).toBe(true)
    expect(definition.readOnly).toBe(true)
    expect(definition.disabled).toBe(false)

    await fireEvent.input(definition, { target: { value: '{"version":1}' } })
    expect(button('Save').disabled).toBe(true)
  },
)

it('keeps the draft but never saves it over a newer definition version', async () => {
  answer(() => definitionReply('job'))
  const onSave = vi.fn<SaveCronDefinition>(async () => current({ definition: { version: 2 } }))
  renderEditor({ onSave })
  const { definition } = await loaded()
  await fireEvent.input(definition, { target: { value: '{"version":1}' } })
  await fireEvent.click(button('Save'))

  expect((await screen.findByRole('alert')).textContent).toContain(
    'This job uses a newer definition version. Update Kata to edit it.',
  )
  expect(definition.value).toBe('{"version":1}')
  expect(definition.readOnly).toBe(true)
  expect(definition.disabled).toBe(false)
  expect(button('Save').disabled).toBe(true)
  expect(screen.queryByRole('button', { name: 'Save over newer version' })).toBeNull()
  expect(onSave).toHaveBeenCalledOnce()
})

it('keeps the draft but turns Save off without write access', async () => {
  answer(() => definitionReply('job'))
  const { view } = renderEditor()
  const { definition } = await loaded()
  await fireEvent.input(definition, { target: { value: '{}' } })
  expect(button('Save').disabled).toBe(false)

  await view.rerender({ disabled: true })
  expect(button('Save').disabled).toBe(true)
  expect(definition.value).toBe('{}')
})

it('asks before closing a changed draft by Cancel, Escape or the backdrop', async () => {
  answer(() => definitionReply('job'))
  const confirm = vi.fn(() => false)
  vi.stubGlobal('confirm', confirm)
  const { onClose } = renderEditor()
  const { definition } = await loaded()
  await fireEvent.input(definition, { target: { value: '{}' } })
  const backdrop = document.querySelector('.kit-modal-overlay')!
  const dismissals = [
    () => fireEvent.click(button('Cancel')),
    () => fireEvent.keyDown(definition, { key: 'Escape' }),
    async () => {
      await fireEvent.pointerDown(backdrop)
      await fireEvent.pointerUp(backdrop)
      await fireEvent.click(backdrop)
    },
  ]
  for (const [index, dismiss] of dismissals.entries()) {
    await dismiss()
    expect(confirm).toHaveBeenCalledTimes(index + 1)
  }
  expect(confirm).toHaveBeenLastCalledWith('Discard your changes?')
  expect(onClose).not.toHaveBeenCalled()

  confirm.mockReturnValue(true)
  await fireEvent.click(button('Cancel'))
  expect(onClose).toHaveBeenCalledOnce()
  vi.unstubAllGlobals()
})

it('closes an unchanged draft without asking', async () => {
  answer(() => definitionReply('job'))
  const confirm = vi.fn(() => false)
  vi.stubGlobal('confirm', confirm)
  const { onClose } = renderEditor()
  await loaded()
  await fireEvent.click(button('Cancel'))
  expect(onClose).toHaveBeenCalledOnce()
  expect(confirm).not.toHaveBeenCalled()
  vi.unstubAllGlobals()
})

it('offers a retry when the definition cannot be read', async () => {
  answer(
    () => Response.json({ error: { message: 'boom' } }, { status: 500 }),
    () => definitionReply('job'),
  )
  renderEditor()
  await screen.findByText("Can't load this job")
  expect(button('Save').disabled).toBe(true)
  await fireEvent.click(button('Try again'))
  expect((await loaded()).name.value).toBe('Nightly check')
})
