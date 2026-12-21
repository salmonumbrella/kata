import type { StatusDotStatus } from '@kenn-io/kit-ui'

import type { CronRun, RunSessionState, RunUsage, TriggerResponse } from '../api/generated/models'

/**
 * What a run's status reads as: its label and dot. A running run the daemon
 * judges stale says so, as the terminal view does. Failed keeps the error
 * tone; skipped, cancelled and unknown carry no signal of their own, so their
 * dot stays quiet and the label names them.
 */
export function runStatus(run: Pick<CronRun, 'status' | 'staleness'>): {
  label: string
  dot: StatusDotStatus
} {
  switch (run.status) {
    case 'running':
      return run.staleness?.stale
        ? { label: 'running · stale', dot: 'stale' }
        : { label: 'running', dot: 'working' }
    case 'succeeded':
      return { label: run.status, dot: 'idle' }
    case 'failed':
      return { label: run.status, dot: 'unclean' }
    default:
      return { label: run.status, dot: 'quiet' }
  }
}

const leadUnits = [
  { seconds: 86400, name: 'day' },
  { seconds: 3600, name: 'hour' },
  { seconds: 60, name: 'minute' },
  { seconds: 1, name: 'second' },
]

/** A lead time in the largest unit that divides it evenly, as the terminal view. */
function leadText(seconds: number): string {
  const unit = leadUnits.find((candidate) => seconds % candidate.seconds === 0)
  if (!unit) return `${seconds} seconds`
  const count = seconds / unit.seconds
  return `${count} ${unit.name}${count === 1 ? '' : 's'}`
}

/** A once time as `YYYY-MM-DD HH:mm` in its zone, or the raw text when it does not parse or its zone cannot be loaded. */
function onceText(at: string, timezone: string | undefined): string {
  const time = new Date(at)
  if (Number.isNaN(time.getTime())) return at
  const parts = (zone: string | undefined) => {
    const format = new Intl.DateTimeFormat('en-US', {
      timeZone: zone ?? 'UTC',
      hourCycle: 'h23',
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
    })
    return Object.fromEntries(format.formatToParts(time).map((part) => [part.type, part.value]))
  }
  let p: Record<string, string>
  try {
    p = parts(timezone)
  } catch {
    // Intl cannot load this zone: show the time as stored rather than a UTC time under its label.
    return at
  }
  return `${p.year}-${p.month}-${p.day} ${p.hour}:${p.minute}`
}

/** One line naming when a job fires, with its lead time and timezone. */
export function scheduleText(trigger: TriggerResponse): string {
  let text: string
  switch (trigger.kind) {
    case 'cron':
      text = trigger.cron ?? 'Cron'
      break
    case 'interval':
      text = trigger.interval_seconds ? `Every ${trigger.interval_seconds}s` : 'Interval'
      break
    case 'once':
      text = trigger.at ? `Once at ${onceText(trigger.at, trigger.timezone)}` : 'Once'
      break
    case 'issue-scheduled':
      text = 'Issue scheduled date'
      break
    case 'issue-deadline':
      text = 'Issue deadline'
      if (trigger.lead_seconds && trigger.lead_seconds > 0) {
        text += `, ${leadText(trigger.lead_seconds)} before`
      }
      break
    case 'manual':
      text = 'Manual'
      break
    default:
      text = trigger.kind
  }
  return trigger.timezone && trigger.timezone !== 'UTC' ? `${text} (${trigger.timezone})` : text
}

const missingPrice: Record<Exclude<RunSessionState, 'priced'>, string> = {
  unpriced: 'No model price',
  no_usage: 'No usage data',
  not_found: 'Not in AgentsView yet',
  ambiguous: 'Multiple sessions match',
  unauthorized: 'AgentsView access denied',
  unavailable: 'AgentsView unavailable',
  agent_mismatch: 'Agent does not match',
  unsupported_version: 'Unsupported AgentsView version',
  budget_exhausted: 'Lookup budget exhausted',
}

/** The daemon deduplicates sessions and computes the total. Keep every microdollar. */
export function runCost(usage: RunUsage): string {
  if (usage.state === 'no_sessions') return 'No sessions recorded'
  const cost = usage.cost_microdollars
  let amount = 'Unknown'
  if (usage.state === 'complete' || usage.state === 'partial') {
    if (cost === undefined || !Number.isSafeInteger(cost) || cost < 0) {
      amount = 'Unavailable (cannot display this amount exactly)'
    } else {
      const digits = String(cost).padStart(7, '0')
      const fraction = digits.slice(-6).replace(/0+$/, '').padEnd(2, '0')
      amount = `${usage.estimated ? '~' : ''}$${digits.slice(0, -6)}.${fraction}${usage.state === 'partial' ? '+' : ''}`
    }
  }
  const reasons = new Set<string>()
  if (usage.sessions_incomplete) reasons.add('Session list incomplete')
  for (const session of usage.sessions) {
    if (session.state !== 'priced') reasons.add(missingPrice[session.state] ?? 'Price unavailable')
    if (session.unpriced_models?.length) reasons.add('Some models have no price')
  }
  return [amount, ...reasons].join(' · ')
}
