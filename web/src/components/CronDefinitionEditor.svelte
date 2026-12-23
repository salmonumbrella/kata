<script lang="ts">
  import { Button, LoadError, Spinner } from '@kenn-io/kit-ui'
  import { onMount } from 'svelte'

  import { showCronJob, showCronWorkflow } from '../lib/api/generated/default/default'
  import {
    parseExact,
    type CronDefinitionCurrent,
    type CronDefinitionKind,
    type SaveCronDefinition,
  } from '../lib/cron/exactJSON'
  import Modal from './Modal.svelte'

  interface Props {
    kind: CronDefinitionKind
    projectID: number
    uid: string
    projectName: string
    /** Set while this session may not write; the draft stays open. */
    disabled?: boolean
    onSave: SaveCronDefinition
    onSaved: () => void
    onClose: () => void
  }

  let {
    kind,
    projectID,
    uid,
    projectName,
    disabled = false,
    onSave,
    onSaved,
    onClose,
  }: Props = $props()

  interface Version {
    name: string
    text: string
    eventUID: string
    deleted: boolean
    /** A definition version this editor would damage by saving version 1 over it. */
    unsupported: boolean
  }

  // The version the draft started from, and a newer one a refused save returned.
  let opened = $state<Version | undefined>()
  let newer = $state<Version | undefined>()
  let name = $state('')
  let draft = $state('')
  let failure = $state<
    { code: number | undefined; message: string | undefined; unreachable: boolean } | undefined
  >()
  let error = $state<string | undefined>()
  let saving = $state(false)

  const deleted = $derived((newer ?? opened)?.deleted ?? false)
  const unsupported = $derived(Boolean(opened?.unsupported || newer?.unsupported))
  const locked = $derived(deleted || unsupported)
  const dirty = $derived(opened !== undefined && (name !== opened.name || draft !== opened.text))
  // Over a newer version even the opened text is a change.
  const canSave = $derived(
    !disabled && !saving && !locked && opened !== undefined && (dirty || newer !== undefined),
  )
  const notice = $derived(
    newer?.deleted
      ? `This ${kind} was deleted since you opened it. Your draft is kept.`
      : opened?.deleted
        ? `This ${kind} has been deleted, so it can't be saved.`
        : unsupported
          ? `This ${kind} uses a newer definition version. Update Kata to edit it.`
          : newer
            ? `This ${kind} changed since you opened it. Your draft is kept.`
            : undefined,
  )

  function version(value: CronDefinitionCurrent): Version {
    const definition = value.definition as { version?: unknown }
    return {
      name: value.name,
      text: JSON.stringify(value.definition, null, 2),
      eventUID: value.definition_event_uid,
      deleted: Boolean(value.deleted_at),
      // Compared as text: parseExact keeps numbers as raw JSON.
      unsupported: JSON.stringify(definition.version) !== '1',
    }
  }

  const controller = new AbortController()

  async function load(): Promise<void> {
    failure = undefined
    // The client reads numbers as doubles unless told otherwise.
    const options = { signal: controller.signal, parseJSON: parseExact }
    const path = { projectId: projectID, cronUid: uid }
    try {
      const result =
        kind === 'job'
          ? await showCronJob(path, undefined, options)
          : await showCronWorkflow(path, options)
      if (result.status !== 200) {
        const envelope = result.data as { error?: { message?: unknown } } | undefined
        const message = envelope?.error?.message
        failure = {
          code: result.status,
          message: typeof message === 'string' ? message : undefined,
          unreachable: false,
        }
        return
      }
      const body = result.data as unknown as Record<CronDefinitionKind, CronDefinitionCurrent>
      const read = version(body[kind])
      name = read.name
      draft = read.text
      opened = read
    } catch {
      failure = { code: undefined, message: undefined, unreachable: true }
    }
  }

  onMount(() => {
    void load()
    return () => controller.abort()
  })

  async function save(): Promise<void> {
    const base = newer ?? opened
    if (!canSave || !base) return
    error = undefined
    try {
      const definition = parseExact(draft)
      saving = true
      const current = await onSave(kind, projectID, uid, name, definition, base.eventUID)
      if (current === undefined) onSaved()
      else newer = version(current)
    } catch (reason) {
      error = reason instanceof Error ? reason.message : String(reason)
    } finally {
      saving = false
    }
  }

  function close(): void {
    if (saving) return
    if (dirty && !confirm('Discard your changes?')) return
    onClose()
  }
</script>

<Modal open title={kind === 'job' ? 'Edit job' : 'Edit workflow'} width={720} onClose={close}>
  <div class="editor">
    <p class="project">{projectName}</p>
    {#if failure}
      <LoadError
        title={`Can't load this ${kind}`}
        code={failure.code}
        unreachable={failure.unreachable}
        message={failure.message}
        onretry={() => void load()}
      />
    {:else if !opened}
      <div class="state" role="status"><Spinner size={20} label={`Loading ${kind}`} /></div>
    {:else}
      {#if notice}
        <div class="submit-error" role="alert">{notice}</div>
      {/if}
      {#if error}
        <div class="submit-error" role="alert">{error}</div>
      {/if}
      <label>
        <span>Name</span>
        <textarea class="name" rows="1" bind:value={name} disabled={saving} readonly={locked}
        ></textarea>
      </label>
      <label>
        <span>Definition</span>
        <textarea
          bind:value={draft}
          rows="20"
          spellcheck="false"
          disabled={saving}
          readonly={locked}
        ></textarea>
      </label>
      {#if newer}
        <label>
          <span>Current name</span>
          <textarea class="name" rows="1" value={newer.name} readonly></textarea>
        </label>
        <label>
          <span>Current definition</span>
          <textarea value={newer.text} rows="10" spellcheck="false" readonly></textarea>
        </label>
      {/if}
    {/if}
  </div>
  {#snippet footer()}
    <Button size="sm" label="Cancel" disabled={saving} onclick={close} />
    <Button
      size="sm"
      tone="info"
      surface="solid"
      label={saving ? 'Saving...' : newer && !locked ? 'Save over newer version' : 'Save'}
      disabled={!canSave}
      onclick={() => void save()}
    />
  {/snippet}
</Modal>

<style>
  .editor,
  label {
    display: grid;
    grid-template-columns: minmax(0, 1fr);
  }
  .editor {
    gap: 12px;
  }
  label {
    gap: 4px;
  }
  label > span {
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }
  textarea:not(.name) {
    resize: vertical;
    font-family: var(--font-mono, ui-monospace, monospace);
    font-size: var(--font-size-sm);
  }
  /* A textarea keeps a name's line breaks; it still looks like a one-line input. */
  .name {
    resize: none;
  }
  .project {
    margin: 0;
    color: var(--text-muted);
  }
  .state {
    display: flex;
    justify-content: center;
    padding: var(--space-6);
  }
  .submit-error {
    padding: 8px 10px;
    border-radius: var(--radius-sm);
    background: color-mix(in srgb, var(--accent-red) 12%, transparent);
    color: var(--accent-red);
    font-size: var(--font-size-sm);
    overflow-wrap: anywhere;
  }
</style>
