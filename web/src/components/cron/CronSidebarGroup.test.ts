import { cleanup, fireEvent, render, screen } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'

import CronSidebarGroup from './CronSidebarGroup.svelte'

afterEach(cleanup)

describe('CronSidebarGroup', () => {
  it('renders entries in order and marks the active tab', () => {
    const onNavigate = vi.fn()
    render(CronSidebarGroup, {
      props: {
        activeTab: 'runs',
        collapsed: false,
        onToggle: vi.fn(),
        onNavigate,
        hrefForTab: (tab) => `/kata?view=cron&cron_tab=${tab}`,
      },
    })
    expect(screen.getByRole('button', { name: /^Cron/ }).getAttribute('aria-expanded')).toBe('true')
    expect(screen.getByRole('link', { name: 'Jobs' }).getAttribute('aria-current')).toBeNull()
    expect(screen.getByRole('link', { name: 'Runs' }).getAttribute('aria-current')).toBe('page')
    expect(screen.getByRole('link', { name: 'Runs' }).getAttribute('href')).toBe(
      '/kata?view=cron&cron_tab=runs',
    )
    expect(screen.getByRole('link', { name: 'Workflows' }).getAttribute('aria-current')).toBeNull()
    expect(
      screen
        .getByRole('link', { name: 'Jobs' })
        .compareDocumentPosition(screen.getByRole('link', { name: 'Runs' })),
    ).toBe(Node.DOCUMENT_POSITION_FOLLOWING)
    fireEvent.click(screen.getByRole('link', { name: 'Jobs' }))
    expect(onNavigate).toHaveBeenCalledWith('jobs')
  })

  it('keeps the group inactive outside Cron and preserves modified-link navigation', async () => {
    const onNavigate = vi.fn()
    render(CronSidebarGroup, {
      props: {
        activeTab: undefined,
        collapsed: false,
        onToggle: vi.fn(),
        onNavigate,
        hrefForTab: (tab) => `/kata?view=cron&cron_tab=${tab}`,
      },
    })
    expect(screen.getByRole('link', { name: 'Jobs' }).getAttribute('aria-current')).toBeNull()
    await fireEvent.click(screen.getByRole('link', { name: 'Runs' }), { ctrlKey: true })
    expect(onNavigate).toHaveBeenCalledTimes(0)
  })
})
