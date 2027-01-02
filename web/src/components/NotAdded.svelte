<script lang="ts">
  import { Button } from '@kenn-io/kit-ui'

  type Row = { id: string; text: string }
  let { rows, disabled, onedit }: { rows: Row[]; disabled: boolean; onedit: (row: Row) => void } =
    $props()
</script>

{#if rows.length}
  <div class="not-added">
    {#each rows as row (row.id)}
      <div class="row" role="status">
        <span>Not confirmed: {row.text}</span>
        <Button
          size="sm"
          label="Edit"
          ariaLabel={`Edit ${row.text}`}
          {disabled}
          onclick={() => onedit(row)}
        />
      </div>
    {/each}
  </div>
{/if}

<style>
  .not-added {
    display: grid;
    gap: var(--space-2);
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }

  /* The checklist's add field highlights its whole band, so the text needs air. */
  :global(.checklist-add) + .not-added {
    margin-top: var(--space-2);
  }

  .row {
    display: flex;
    align-items: center;
    gap: var(--space-4);
    min-height: 32px;
  }

  span {
    flex: 1;
    min-width: 0;
    overflow-wrap: anywhere;
  }

  /* In the checklist, Edit matches the Add button above it. */
  .row :global(.kit-button) {
    flex: none;
    padding-inline: var(--space-4);
    background: var(--bg-primary);
    font-weight: inherit;
  }

  /* On the board, it is a text button like the column's others. */
  :global(.add-card) .row :global(.kit-button) {
    padding-inline: var(--space-2);
    border-color: transparent;
    background: transparent;
    box-shadow: none;
    /* The column's inset background needs a darker blue than the accent for 4.5:1. */
    color: color-mix(in srgb, var(--accent-blue) 80%, var(--text-primary));
  }

  :global(.add-card) .row :global(.kit-button:hover:not(:disabled)) {
    border-color: transparent;
    background: var(--bg-surface-hover);
    color: color-mix(in srgb, var(--accent-blue) 80%, var(--text-primary));
  }

  @media (max-width: 640px), (pointer: coarse) {
    .row :global(.kit-button) {
      min-width: 44px;
      min-height: 44px;
    }

    /* In the checklist Edit keeps Add's height, and its tap area stays 44px.
       The inset counts from inside the 1px border. */
    :global(.checklist-add) + .not-added .row {
      min-height: 44px;
    }

    :global(.checklist-add) + .not-added .row :global(.kit-button) {
      min-height: 24px;
    }

    :global(.checklist-add) + .not-added .row :global(.kit-button)::after {
      content: '';
      position: absolute;
      inset: -11px 0;
    }
  }
</style>
