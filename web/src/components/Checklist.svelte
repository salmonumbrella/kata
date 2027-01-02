<script lang="ts">
  import { Checkbox, Disclosure, InlineRename, isComposingKey, IconButton } from '@kenn-io/kit-ui'
  import { TaskDrafts } from '../lib/kata/taskDrafts'
  import NotAdded from './NotAdded.svelte'
  import DetailSection from './DetailSection.svelte'
  import PlusIcon from '@lucide/svelte/icons/plus'
  import PencilIcon from '@lucide/svelte/icons/pencil'
  import XIcon from '@lucide/svelte/icons/x'

  import type { KataTaskChecklistItem, KataTaskDetail } from '../lib/kata/types'

  interface Props {
    issue: KataTaskDetail
    disabled?: boolean
    drafts?: TaskDrafts
    draftFenceGeneration?: number
    onPatchMetadata: (uid: string, patch: Record<string, unknown>) => boolean | Promise<boolean>
  }

  let {
    issue,
    disabled = false,
    drafts = new TaskDrafts(),
    draftFenceGeneration = 0,
    onPatchMetadata,
  }: Props = $props()

  let edited = $state.raw<KataTaskChecklistItem[]>()
  let pending = $state(0)
  const blocked = $derived(disabled && pending === 0)
  const unsent = $derived(drafts.unsent(issue.issue.uid))
  const rows = $derived(unsent.rows())
  let addingItem = $state(false)
  const showInput = $derived(addingItem || rows.length > 0)
  let checklistDraft = $state('')
  let renamingID = $state<string | null>(null)
  let checklistInput: HTMLInputElement | null = $state(null)
  let lastDraftFenceGeneration = $state<number | null>(null)

  const doneItems = $derived(checklistItems().filter((item) => item.done))
  const openItems = $derived(checklistItems().filter((item) => !item.done))

  $effect(() => {
    // A refresh can confirm a save whose reply was lost.
    const confirmed = issue.issue.metadata.checklist
    for (const row of rows) {
      if (confirmed?.some((item) => item.id === row.id)) unsent.take(row.id)
    }
  })

  $effect(() => {
    const nextGeneration = draftFenceGeneration
    if (lastDraftFenceGeneration === null) {
      lastDraftFenceGeneration = nextGeneration
      return
    }
    if (nextGeneration === lastDraftFenceGeneration) return
    lastDraftFenceGeneration = nextGeneration
    renamingID = null
    queueMicrotask(focusInput)
  })

  function focusInput() {
    checklistInput?.focus()
  }

  function checklistItems(): KataTaskChecklistItem[] {
    return edited ?? issue.issue.metadata.checklist ?? []
  }

  async function save(checklist: KataTaskChecklistItem[]): Promise<boolean> {
    if (blocked) return false
    edited = checklist
    pending++
    try {
      return await onPatchMetadata(issue.issue.uid, { checklist })
    } finally {
      if (--pending === 0) edited = undefined
    }
  }

  function toggleChecklistItem(id: string, done: boolean) {
    return save(checklistItems().map((item) => (item.id === id ? { ...item, done } : item)))
  }

  function removeChecklistItem(id: string) {
    return save(checklistItems().filter((item) => item.id !== id))
  }

  async function renameChecklistItem(id: string, text: string): Promise<false | void> {
    if (!text) return false
    const changed = await save(
      checklistItems().map((item) => (item.id === id ? { ...item, text } : item)),
    )
    if (!changed) return false
  }

  function renameButton(id: string): HTMLElement | null {
    return document.getElementById(`checklist-${id}`)?.querySelector('.row-rename') ?? null
  }

  async function addChecklistItem(): Promise<void> {
    const text = checklistDraft.trim()
    if (!text || blocked) return
    const list = unsent
    const id = list.send(text)
    checklistDraft = ''
    checklistInput?.focus()
    if (await save([...checklistItems(), { id, text, done: false }])) list.take(id)
    else list.failed(id)
  }

  function handleChecklistKeydown(event: KeyboardEvent): void {
    if (event.key === 'Enter' && !isComposingKey(event)) {
      event.preventDefault()
      void addChecklistItem()
    }
  }
</script>

{#snippet checklistRow(item: KataTaskChecklistItem)}
  <div class="checklist-row" class:done={item.done} id={`checklist-${item.id}`}>
    {#if renamingID === item.id}
      <InlineRename
        name={item.text}
        ariaLabel="Rename checklist item"
        disabled={blocked}
        onsave={(text) => renameChecklistItem(item.id, text)}
        onclose={() => (renamingID = null)}
        returnFocus={() => renameButton(item.id)}
      />
    {:else}
      <Checkbox
        class="checklist-item"
        checked={item.done}
        disabled={blocked}
        label={item.text}
        onchange={(done) => void toggleChecklistItem(item.id, done)}
      />
      <IconButton
        size="sm"
        class="row-remove row-rename"
        ariaLabel={`Rename ${item.text}`}
        disabled={blocked}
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
      disabled={blocked}
      onclick={() => void removeChecklistItem(item.id)}
      ><XIcon size={13} strokeWidth={1.9} /></IconButton
    >
  </div>
{/snippet}
<DetailSection
  title="Checklist"
  count={checklistItems().length > 0
    ? `${doneItems.length} of ${checklistItems().length} done`
    : undefined}
  hideBody={checklistItems().length === 0 && !showInput}
>
  {#snippet actions()}
    {#if checklistItems().length === 0 && !showInput}
      <button
        type="button"
        class="section-action"
        disabled={blocked}
        onclick={() => {
          addingItem = true
          queueMicrotask(focusInput)
        }}>Add item</button
      >
    {/if}
  {/snippet}
  {#if openItems.length}<div class="checklist-items">
      {#each openItems as item (item.id)}{@render checklistRow(item)}{/each}
    </div>{/if}
  {#if showInput}<div class="checklist-add">
      <PlusIcon size={14} aria-hidden="true" />
      <input
        bind:this={checklistInput}
        aria-label="New checklist item"
        placeholder="Add item"
        bind:value={checklistDraft}
        disabled={blocked}
        onkeydown={handleChecklistKeydown}
      />
      <button
        type="button"
        class="add-checklist-button"
        disabled={blocked || checklistDraft.trim() === ''}
        onclick={() => void addChecklistItem()}>Add</button
      >
    </div>
    <NotAdded
      {rows}
      disabled={blocked}
      onedit={({ id }: { id: string }) => {
        addingItem = true
        checklistDraft = unsent.take(id, checklistDraft.trim())
        checklistInput?.focus()
      }}
    />
  {:else}
    <button
      type="button"
      class="checklist-add add-item"
      disabled={blocked}
      onclick={() => {
        addingItem = true
        queueMicrotask(focusInput)
      }}><PlusIcon size={14} aria-hidden="true" />Add item</button
    >
  {/if}
  {#if doneItems.length}
    <Disclosure variant="plain" title={`${doneItems.length} done`}>
      <div class="checklist-items">
        {#each doneItems as item (item.id)}{@render checklistRow(item)}{/each}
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
