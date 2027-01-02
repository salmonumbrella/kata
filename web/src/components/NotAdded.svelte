<script lang="ts">
  import { Button } from '@kenn-io/kit-ui'

  type Row = { id: string; text: string }
  let { rows, disabled, onedit }: { rows: Row[]; disabled: boolean; onedit: (row: Row) => void } =
    $props()
</script>

{#each rows as row (row.id)}
  <div role="status">
    <span>Not added: {row.text}</span>
    <Button
      size="sm"
      label="Edit"
      ariaLabel={`Edit ${row.text}`}
      {disabled}
      onclick={() => onedit(row)}
    />
  </div>
{/each}
