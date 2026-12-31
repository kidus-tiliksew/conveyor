// The most bytes of a stored preview link. A passing link holds only ASCII, so
// its length in characters is its length in bytes.
const MAX_LENGTH = 2048

const hostLabel = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/
const numericLabel = /^(0x[0-9a-f]*|[0-9]+)$/
const plainIPv4 = /^(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(\.(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}$/
const ipv6Characters = /^[0-9a-f:.]+$/

// Known shapes of credentials: a match anywhere refuses the link.
const credentialShapes = [
  /\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b/,
  /\bAIza[0-9A-Za-z_-]{20,}\b/,
  /\bsk-[A-Za-z0-9_-]{16,}\b/,
  /\bgh[pousr]_[A-Za-z0-9]{20,}\b/,
  /\bgithub_pat_[A-Za-z0-9_]{20,}/,
  /cv_(?:pat|agent|session|signin|oac|oat|ort|env|reply|cmp)_[A-Za-z0-9_-]{16,}/,
  /\bbearer\s+[A-Za-z0-9._~+/=-]{20,}/i,
  /(?:token|secret|password|api[_-]?key)\s*[:=]\s*["']?[A-Za-z0-9+/=_-]{20,}/i,
  /(?:^|[^A-Za-z0-9])(?:(?:AKIA|ASIA)[0-9A-Z]{16}|xox[a-z]-[A-Za-z0-9-]{10,}|glpat-[A-Za-z0-9_-]{16,}|npm_[A-Za-z0-9]{20,}|[sr]k_(?:live|test)_[A-Za-z0-9]{16,})/,
  /hooks\.slack\.com\/services\//i,
  /[^/]*:[^/]*@/,
]
const credentialName =
  /(token|secret|passw(or)?d|passwd|pwd|credential|signature|api[_-]?key|access[_-]?key|private[_-]?key|session[_-]?id)s?$/i
// The ordinary pages that follow such a name, as in /password/reset.
const credentialPages = new Set([
  'change',
  'confirm',
  'edit',
  'forgot',
  'help',
  'list',
  'new',
  'refresh',
  'reset',
  'settings',
])

function safeHost(host: string) {
  if (host.startsWith('[') && host.endsWith(']')) {
    const address = host.slice(1, -1)
    return address.includes(':') && ipv6Characters.test(address) && URL.canParse(`http://${host}/`)
  }
  if (host === '' || host.length > 253) return false
  const labels = host.split('.')
  if (!labels.every((label) => hostLabel.test(label))) return false
  // A browser reads a host that ends in a number as an IPv4 address in many
  // forms. Only the plain form has one reading.
  return !numericLabel.test(labels[labels.length - 1]) || plainIPv4.test(host)
}

// Decodes the path once. An escape can stand only for a space or for text
// outside ASCII, because any other escape hides a character that the path can
// hold as itself.
function decodePath(path: string) {
  for (const [index, character] of [...path].entries()) {
    if (character !== '%') continue
    const hex = path.slice(index + 1, index + 3)
    if (!/^[0-9a-fA-F]{2}$/.test(hex)) return undefined
    const value = Number.parseInt(hex, 16)
    if (value < 0x80 && value !== 0x20) return undefined
  }
  try {
    const decoded = decodeURIComponent(path)
    return /[\p{Cc}\p{Cf}]/u.test(decoded) ? undefined : decoded
  } catch {
    return undefined
  }
}

// A long run that mixes both cases with digits looks like a random token.
function holdsRandomToken(text: string) {
  return (text.match(/[A-Za-z0-9_-]{24,}/g) ?? []).some(
    (run) => /[A-Z]/.test(run) && /[a-z]/.test(run) && /[0-9]/.test(run),
  )
}

// A name of a credential that a value follows, such as /token/abc.
function namesCredential(path: string) {
  let named = false
  for (const segment of path.split('/')) {
    if (segment === '') continue
    if (named && !credentialPages.has(segment.toLowerCase())) return true
    const colon = segment.indexOf(':')
    if (colon >= 0 && colon < segment.length - 1 && credentialName.test(segment.slice(0, colon))) return true
    named = named || credentialName.test(segment)
  }
  return false
}

/**
 * Returns a served preview link that is safe to show and open, and '' for any
 * other text. The server already filters these links. This check repeats its
 * rules on the raw text, because a browser rewrites an address before it opens
 * it. A caller never shows the text that this function refused.
 */
export function safePreviewURL(value: unknown): string {
  if (typeof value !== 'string' || value === '' || value.length > MAX_LENGTH) return ''
  // Only visible ASCII passes, without the characters that a URL cannot hold
  // and without a query, a fragment, or parameters, where links carry tokens.
  if (!/^[!-~]+$/.test(value) || /[\\"<>^`{|}?#;=&]/.test(value)) return ''
  const parts = /^https?:\/\/([^/]+)(\/.*)?$/i.exec(value)
  if (!parts) return ''
  const authority = parts[1]
  const path = parts[2] ?? ''
  if (/[@%]/.test(authority)) return ''
  const split = /^(\[[^\]]*\]|[^:]*)(?::([0-9]+))?$/.exec(authority)
  if (!split || !safeHost(split[1].toLowerCase())) return ''
  if (split[2] !== undefined && (Number(split[2]) < 1 || Number(split[2]) > 65535)) return ''
  if (path.split('/').some((segment) => segment === '.' || segment === '..')) return ''
  const decoded = decodePath(path)
  if (decoded === undefined || namesCredential(path) || namesCredential(decoded)) return ''
  for (const text of [value, authority, path, decoded]) {
    if (holdsRandomToken(text) || credentialShapes.some((shape) => shape.test(text))) return ''
  }
  return value
}
