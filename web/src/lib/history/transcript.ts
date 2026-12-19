/** Only absolute HTTP(S) links without credentials or URL metadata are clickable. */
export function safeTranscriptURL(value: unknown): string | undefined {
  // Reject controls before the URL parser can normalize them.
  // eslint-disable-next-line no-control-regex
  if (typeof value !== 'string' || /[\s\u0000-\u001f\u007f-\u009f?#\\]/u.test(value))
    return undefined
  const authority = /^https?:\/\/([^/]+)/i.exec(value)?.[1]
  if (!authority || authority.includes('@')) return undefined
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
