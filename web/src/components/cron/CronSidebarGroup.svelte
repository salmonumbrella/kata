<script lang="ts">
  import CalendarClockIcon from '@lucide/svelte/icons/calendar-clock'
  import ChevronDownIcon from '@lucide/svelte/icons/chevron-down'

  import type { CronTab } from '../../lib/router'

  interface Props {
    activeTab?: CronTab | undefined
    collapsed: boolean
    onToggle: () => void
    onNavigate: (tab: CronTab) => void
    hrefForTab: (tab: CronTab) => string
  }

  const { activeTab, collapsed, onToggle, onNavigate, hrefForTab }: Props = $props()
  const entries: Array<{ tab: CronTab; label: string }> = [
    { tab: 'jobs', label: 'Jobs' },
    { tab: 'runs', label: 'Runs' },
    { tab: 'workflows', label: 'Workflows' },
  ]
</script>

<section class="cron-sidebar-group">
  <button type="button" class="cron-group-header" aria-expanded={!collapsed} onclick={onToggle}>
    <span class:collapsed class="cron-group-chevron"
      ><ChevronDownIcon size={10} strokeWidth={1.8} /></span
    >
    <CalendarClockIcon size={14} strokeWidth={1.75} />
    <span class="cron-group-label">Cron</span>
  </button>
  {#if !collapsed}
    <div class="cron-group-entries">
      {#each entries as entry (entry.tab)}
        <a
          href={hrefForTab(entry.tab)}
          aria-current={activeTab === entry.tab ? 'page' : undefined}
          class:active={activeTab === entry.tab}
          onclick={(event) => {
            if (
              event.button !== 0 ||
              event.metaKey ||
              event.ctrlKey ||
              event.shiftKey ||
              event.altKey
            )
              return
            event.preventDefault()
            onNavigate(entry.tab)
          }}>{entry.label}</a
        >
      {/each}
    </div>
  {/if}
</section>

<style>
  .cron-sidebar-group {
    display: grid;
    gap: var(--space-1);
    padding: 0 12px var(--space-2);
  }
  .cron-group-header {
    display: flex;
    align-items: center;
    gap: var(--space-3);
    width: 100%;
    min-height: 30px;
    padding: 0 10px;
    border: 0;
    border-radius: var(--radius-md);
    background: transparent;
    color: var(--text-secondary);
    cursor: pointer;
    font: inherit;
    font-size: var(--font-size-md);
    text-align: left;
  }
  .cron-group-header:hover {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }
  .cron-group-chevron {
    display: inline-flex;
    transition: transform 120ms ease;
  }
  .cron-group-chevron.collapsed {
    transform: rotate(-90deg);
  }
  .cron-group-label {
    flex: 1;
  }
  .cron-group-entries {
    display: grid;
    gap: var(--space-1);
    padding-left: 36px;
  }
  .cron-group-entries a {
    min-height: 28px;
    padding: 5px 10px;
    border-radius: var(--radius-md);
    color: var(--text-secondary);
    text-decoration: none;
    font-size: var(--font-size-sm);
  }
  .cron-group-entries a:hover,
  .cron-group-entries a.active {
    background: color-mix(in srgb, var(--accent-blue) 12%, var(--bg-surface));
    color: var(--text-primary);
  }
  @media (max-width: 760px) {
    .cron-sidebar-group {
      display: none;
    }
  }
  @media (prefers-reduced-motion: reduce) {
    .cron-group-chevron {
      transition: none;
    }
  }
</style>
