export function closingSession(
  value: unknown,
  projectedURL?: string,
): { label: string; url?: string } | undefined {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return undefined
  const ref = value as Record<string, unknown>
  if (
    typeof ref.agent !== 'string' ||
    ref.agent.length > 32 ||
    !/^[a-z0-9][a-z0-9-]*$/.test(ref.agent) ||
    typeof ref.session_id !== 'string' ||
    !/^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$/.test(ref.session_id)
  ) {
    return undefined
  }

  const session: { label: string; url?: string } = {
    label: `Session: ${ref.agent} ${ref.session_id}`,
  }
  const link = projectedURL ?? ref.url
  if (typeof link === 'string') {
    try {
      const url = new URL(link)
      if (
        (url.protocol === 'http:' || url.protocol === 'https:') &&
        !url.username &&
        !url.password &&
        !link.includes('?') &&
        !link.includes('#')
      ) {
        session.url = link
      }
    } catch {
      // A valid identifier remains useful without a usable locator.
    }
  }
  return session
}
