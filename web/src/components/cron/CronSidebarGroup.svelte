<script lang="ts">
  import CalendarClockIcon from '@lucide/svelte/icons/calendar-clock'
  import GroupedSidebarSection from '../GroupedSidebarSection.svelte'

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

<div class="cron-sidebar-group">
  <GroupedSidebarSection label="Cron" count={entries.length} {collapsed} onclick={onToggle}>
    {#snippet leading()}<CalendarClockIcon size={14} strokeWidth={1.75} />{/snippet}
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
    </div></GroupedSidebarSection
  >
</div>

<style>
  .cron-sidebar-group {
    display: block;
  }
  .cron-group-entries {
    display: grid;
    gap: var(--space-1);
    padding: 0 12px var(--space-2) 48px;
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
</style>
