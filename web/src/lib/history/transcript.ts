/** Only absolute HTTP(S) links without credentials or URL metadata are clickable. */
export function safeTranscriptURL(value: unknown): string | undefined {
  // Reject controls before the URL parser can normalize them.
  // eslint-disable-next-line no-control-regex
  if (typeof value !== 'string' || /[\u0000-\u001f\u007f-\u009f?#\\]/u.test(value)) return undefined
  const authority = /^https?:\/\/([^/]+)/i.exec(value)?.[1]
  if (!authority || authority.includes('@') || /\s/u.test(authority)) return undefined
  try {
    const parsed = new URL(value)
    if (
      !/^https?:$/.test(parsed.protocol) ||
      !parsed.hostname ||
      parsed.username ||
      parsed.password
    )
      return undefined
    return value
  } catch {
    return undefined
  }
}

/** Extract the session described by a close event, optionally using its projected URL. */
export function closingSession(
  value: unknown,
  projectedURL?: string,
): { label: string; url?: string } | undefined {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return undefined
  const ref = value as Record<string, unknown>
  if (
    typeof ref.agent !== 'string' ||
    !/^[a-z0-9][a-z0-9-]{0,31}$/.test(ref.agent) ||
    typeof ref.session_id !== 'string' ||
    !/^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$/.test(ref.session_id)
  )
    return undefined
  const url = safeTranscriptURL(projectedURL ?? ref.url)
  return { label: `Session: ${ref.agent} ${ref.session_id}`, ...(url ? { url } : {}) }
}
