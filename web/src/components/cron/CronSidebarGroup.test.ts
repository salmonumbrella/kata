import { cleanup, fireEvent, render, screen } from '@testing-library/svelte'
import { afterEach, describe, expect, it, vi } from 'vitest'

import CronSidebarGroup from './CronSidebarGroup.svelte'

afterEach(cleanup)

describe('CronSidebarGroup', () => {
  it('renders entries in order and marks the active tab', () => {
    const onNavigate = vi.fn()
    render(CronSidebarGroup, {
      props: { activeTab: 'runs', collapsed: false, onToggle: vi.fn(), onNavigate },
    })
    expect(screen.getByRole('button', { name: 'Cron' }).getAttribute('aria-expanded')).toBe('true')
    expect(screen.getByRole('link', { name: 'Jobs' }).getAttribute('aria-current')).toBe('false')
    expect(screen.getByRole('link', { name: 'Runs' }).getAttribute('aria-current')).toBe('page')
    expect(screen.getByRole('link', { name: 'Workflows' }).getAttribute('aria-current')).toBe(
      'false',
    )
    expect(
      screen
        .getByRole('link', { name: 'Jobs' })
        .compareDocumentPosition(screen.getByRole('link', { name: 'Runs' })),
    ).toBe(Node.DOCUMENT_POSITION_FOLLOWING)
    fireEvent.click(screen.getByRole('link', { name: 'Jobs' }))
    expect(onNavigate).toHaveBeenCalledWith('jobs')
  })
})
