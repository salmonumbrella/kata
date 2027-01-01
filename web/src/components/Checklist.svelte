<script lang="ts">
  import { Checkbox, Disclosure, InlineRename, isComposingKey, IconButton } from '@kenn-io/kit-ui'
  import { SvelteSet } from 'svelte/reactivity'
  import DetailSection from './DetailSection.svelte'
  import PlusIcon from '@lucide/svelte/icons/plus'
  import PencilIcon from '@lucide/svelte/icons/pencil'
  import XIcon from '@lucide/svelte/icons/x'

  import type { KataTaskChecklistItem, KataTaskDetail } from '../lib/kata/types'
  import { createULID } from '../lib/ulid'
  import { checklistNumberError } from '../lib/kata/checklist'

  interface Props {
    issue: KataTaskDetail
    disabled?: boolean
    skipEnabled?: boolean
    draftResetGeneration?: number
    draftFenceGeneration?: number
    onPatchMetadata: (uid: string, patch: Record<string, unknown>) => boolean | Promise<boolean>
  }

  let {
    issue,
    disabled: readOnly = false,
    skipEnabled = false,
    draftResetGeneration = 0,
    draftFenceGeneration = 0,
    onPatchMetadata,
  }: Props = $props()

  let checklistPending = $state(false)
  let checklistDraft = $state('')
  let addingItem = $state(false)
  let renamingID = $state<string | null>(null)
  let checklistInput: HTMLInputElement | null = $state(null)
  let trackedUID = $state<string | null>(null)
  let lastDraftResetGeneration = $state<number | null>(null)
  let lastDraftFenceGeneration = $state<number | null>(null)
  let pendingDraftResetUID = $state<string | null>(null)
  let pendingDraftResetGeneration = $state<number | null>(null)

  const doneItems = $derived(checklistItems().filter((item) => item.done && item.skipped !== true))
  const visibleItems = $derived(
    checklistItems().filter((item) => !item.done || item.skipped === true),
  )
  const skippedCount = $derived(checklistItems().filter((item) => item.skipped === true).length)
  const numberError = $derived(checklistNumberError(checklistItems()))
  const disabled = $derived(readOnly || numberError !== null)
  const duplicateIDs = $derived.by(() => {
    const seen = new SvelteSet<string>()
    const duplicates = new SvelteSet<string>()
    for (const item of checklistItems()) {
      if (seen.has(item.id)) duplicates.add(item.id)
      seen.add(item.id)
    }
    return duplicates
  })

  $effect(() => {
    if (renamingID !== null && duplicateIDs.has(renamingID)) renamingID = null
  })

  $effect(() => {
    const uid = issue.issue.uid
    if (trackedUID === null) {
      trackedUID = uid
      return
    }
    if (uid === trackedUID) return
    trackedUID = uid
    checklistDraft = ''
    renamingID = null
    checklistPending = false
    pendingDraftResetUID = null
    pendingDraftResetGeneration = null
  })

  $effect(() => {
    const nextGeneration = draftFenceGeneration
    if (lastDraftFenceGeneration === null) {
      lastDraftFenceGeneration = nextGeneration
      return
    }
    if (nextGeneration === lastDraftFenceGeneration) return
    lastDraftFenceGeneration = nextGeneration
    resetChecklistDraft()
  })

  $effect(() => {
    const nextGeneration = draftResetGeneration
    if (lastDraftResetGeneration === null) {
      lastDraftResetGeneration = nextGeneration
      return
    }
    if (nextGeneration === lastDraftResetGeneration) return
    lastDraftResetGeneration = nextGeneration
    if (
      pendingDraftResetUID === issue.issue.uid &&
      pendingDraftResetGeneration !== nextGeneration
    ) {
      resetChecklistDraft()
    }
  })

  function checklistItems(): KataTaskChecklistItem[] {
    return issue.issue.metadata.checklist ?? []
  }

  function resetChecklistDraft(): void {
    checklistDraft = ''
    renamingID = null
    pendingDraftResetUID = null
    pendingDraftResetGeneration = null
    queueMicrotask(() => checklistInput?.focus())
  }

  async function guarded(work: () => boolean | Promise<boolean>): Promise<boolean> {
    if (disabled || checklistPending) return false
    checklistPending = true
    try {
      return await work()
    } finally {
      checklistPending = false
    }
  }

  async function toggleChecklistItem(id: string, done: boolean): Promise<void> {
    const uid = issue.issue.uid
    await guarded(() =>
      onPatchMetadata(uid, {
        checklist: checklistItems().map((item) => {
          if (item.id !== id) return item
          const updated = { ...item, done }
          delete updated.skipped
          return updated
        }),
      }),
    )
  }

  async function setChecklistSkipped(id: string, skipped: boolean): Promise<void> {
    if (!skipEnabled || duplicateIDs.has(id)) return
    const uid = issue.issue.uid
    await guarded(() =>
      onPatchMetadata(uid, {
        checklist: checklistItems().map((item) => {
          if (item.id !== id) return item
          const updated = { ...item, done: false }
          if (skipped) updated.skipped = true
          else delete updated.skipped
          return updated
        }),
      }),
    )
  }

  async function removeChecklistItem(id: string): Promise<void> {
    const uid = issue.issue.uid
    await guarded(() =>
      onPatchMetadata(uid, { checklist: checklistItems().filter((item) => item.id !== id) }),
    )
  }

  // The issue view reports a failure, so the field gets no message.
  async function renameChecklistItem(id: string, text: string): Promise<false | void> {
    if (!text || duplicateIDs.has(id)) return false
    const uid = issue.issue.uid
    const changed = await guarded(() =>
      onPatchMetadata(uid, {
        checklist: checklistItems().map((item) => (item.id === id ? { ...item, text } : item)),
      }),
    )
    if (!changed) return false
  }

  function renameButton(id: string): HTMLElement | null {
    return document.getElementById(`checklist-${id}`)?.querySelector('.row-rename') ?? null
  }

  async function addChecklistItem(): Promise<void> {
    const text = checklistDraft.trim()
    if (!text) return
    const mutationUID = issue.issue.uid
    const resetGeneration = draftResetGeneration
    const changed = await guarded(() =>
      onPatchMetadata(mutationUID, {
        checklist: [...checklistItems(), { id: createULID(), text, done: false }],
      }),
    )
    if (!changed || issue.issue.uid !== mutationUID) return
    if (draftResetGeneration !== resetGeneration) {
      resetChecklistDraft()
    } else {
      pendingDraftResetUID = mutationUID
      pendingDraftResetGeneration = resetGeneration
    }
  }

  function handleChecklistKeydown(event: KeyboardEvent): void {
    if (event.key === 'Enter' && !isComposingKey(event)) {
      event.preventDefault()
      void addChecklistItem()
    }
  }
</script>

{#snippet checklistRow(item: KataTaskChecklistItem)}
  {@const skipped = item.skipped === true}
  {@const ambiguous = duplicateIDs.has(item.id)}
  <div
    class="checklist-row"
    class:done={item.done && !skipped}
    id={ambiguous ? undefined : `checklist-${item.id}`}
  >
    {#if renamingID === item.id && !ambiguous}
      <InlineRename
        name={item.text}
        ariaLabel="Rename checklist item"
        {disabled}
        onsave={(text) => renameChecklistItem(item.id, text)}
        onclose={() => (renamingID = null)}
        returnFocus={() => renameButton(item.id)}
      />
    {:else}
      {#if skipped}
        <span class="checklist-item">{item.text} (Skipped)</span>
      {:else}
        <Checkbox
          class="checklist-item"
          checked={item.done}
          disabled={disabled || checklistPending || ambiguous}
          label={item.text}
          onchange={(done) => void toggleChecklistItem(item.id, done)}
        />
      {/if}
      {#if skipEnabled}
        <button
          type="button"
          class="add-checklist-button"
          aria-label={skipped ? `Reopen ${item.text}` : `Skip ${item.text}`}
          disabled={disabled || checklistPending || ambiguous}
          onclick={() => void setChecklistSkipped(item.id, !skipped)}
          >{skipped ? 'Reopen' : 'Skip'}</button
        >
      {/if}
      <IconButton
        size="sm"
        class="row-remove row-rename"
        ariaLabel={`Rename ${item.text}`}
        disabled={disabled || checklistPending || ambiguous}
        onclick={() => {
          renamingID = item.id
        }}><PencilIcon size={13} aria-hidden="true" /></IconButton
      >
    {/if}
    <IconButton
      size="sm"
      tone="danger"
      class="row-remove"
      ariaLabel={`Remove ${item.text}`}
      disabled={disabled || checklistPending || ambiguous}
      onclick={() => void removeChecklistItem(item.id)}
      ><XIcon size={13} strokeWidth={1.9} /></IconButton
    >
  </div>
{/snippet}
<DetailSection
  title="Checklist"
  count={checklistItems().length > 0
    ? `${visibleItems.length - skippedCount} open · ${doneItems.length} done · ${skippedCount} skipped`
    : undefined}
  hideBody={checklistItems().length === 0 && !addingItem}
>
  {#snippet actions()}
    {#if checklistItems().length === 0 && !addingItem}
      <button
        type="button"
        class="section-action"
        disabled={disabled || checklistPending}
        onclick={() => {
          addingItem = true
          queueMicrotask(() => checklistInput?.focus())
        }}>Add item</button
      >
    {/if}
  {/snippet}
  {#if numberError}<p role="alert">{numberError}</p>{/if}
  {#if duplicateIDs.size > 0}
    <p role="alert">Items with duplicate IDs cannot be edited individually.</p>
  {/if}
  {#if visibleItems.length}<div class="checklist-items">
      {#each visibleItems as item, index (duplicateIDs.has(item.id) ? index : item.id)}{@render checklistRow(
          item,
        )}{/each}
    </div>{/if}
  {#if addingItem}<div class="checklist-add">
      <PlusIcon size={14} aria-hidden="true" />
      <input
        bind:this={checklistInput}
        aria-label="New checklist item"
        placeholder="Add item"
        bind:value={checklistDraft}
        disabled={disabled || checklistPending}
        onkeydown={handleChecklistKeydown}
      />
      <button
        type="button"
        class="add-checklist-button"
        disabled={disabled || checklistPending || checklistDraft.trim() === ''}
        onclick={() => void addChecklistItem()}>Add</button
      >
    </div>{:else}
    <button
      type="button"
      class="checklist-add add-item"
      disabled={disabled || checklistPending}
      onclick={() => {
        addingItem = true
        queueMicrotask(() => checklistInput?.focus())
      }}><PlusIcon size={14} aria-hidden="true" />Add item</button
    >
  {/if}
  {#if doneItems.length}
    <Disclosure variant="plain" title={`${doneItems.length} done`}>
      <div class="checklist-items">
        {#each doneItems as item, index (duplicateIDs.has(item.id) ? index : item.id)}{@render checklistRow(
            item,
          )}{/each}
      </div>
    </Disclosure>
  {/if}
</DetailSection>

<style>
  .checklist-items {
    display: grid;
  }

  /* A record row: the box starts at the pane inset and the highlight runs
     to the pane's edges. */
  .checklist-row,
  .checklist-add {
    min-height: 32px;
    margin-inline: -16px;
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 2px 16px;
  }

  .checklist-row:hover,
  .checklist-add:hover:not(:disabled),
  .checklist-add:focus-within {
    background: var(--bg-surface-hover);
  }

  :global(.checklist-item) {
    flex: 1;
    min-width: 0;
  }

  :global(.checklist-item .kit-checkbox__label) {
    color: var(--text-primary);
  }

  .checklist-row.done :global(.checklist-item .kit-checkbox__label) {
    color: var(--text-muted);
    text-decoration: line-through;
  }

  /* Row actions stay hidden until the row is hovered or they receive
     keyboard focus; a screen that can't hover shows them always. */
  .checklist-row :global(.row-remove) {
    color: var(--text-secondary);
    opacity: 0;
  }

  .checklist-row:hover :global(.row-remove),
  .checklist-row :global(.row-remove:focus-visible) {
    opacity: 1;
  }

  @media (hover: none) {
    .checklist-row :global(.row-remove) {
      opacity: 1;
    }
  }

  .checklist-add {
    width: calc(100% + 32px);
    color: var(--text-secondary);
  }

  .add-item {
    border: 0;
    background: transparent;
    font: inherit;
    font-size: var(--font-size-sm);
    text-align: left;
    cursor: pointer;
  }

  .checklist-add :global(svg) {
    flex: none;
    color: var(--text-muted);
  }

  .checklist-add input {
    flex: 1;
    min-width: 0;
    height: 24px;
    border: 0;
    background: transparent;
    color: var(--text-primary);
    font: inherit;
    font-size: var(--font-size-sm);
    padding: 0;
  }

  .checklist-add input:focus {
    outline: none;
  }

  .add-checklist-button {
    min-height: 24px;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-primary);
    color: var(--text-secondary);
    font: inherit;
    font-size: var(--font-size-sm);
    padding: 0 8px;
    cursor: pointer;
  }

  .add-checklist-button:disabled {
    cursor: default;
    opacity: var(--opacity-disabled);
  }

  .add-checklist-button:not(:disabled):hover {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }
</style>
