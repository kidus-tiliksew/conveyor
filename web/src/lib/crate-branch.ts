// The longest slug a generated crate branch carries before any collision
// suffix (req-crates AC-7.5).
const maxSlug = 60

// The crate/<slug> branch the server generates first for a new crate name,
// or an empty string when the name holds no ASCII letter or digit. It follows
// the server rule in internal/store/crates.go: ASCII A-Z become lowercase,
// a-z and 0-9 stay, each run of other characters becomes one hyphen, outer
// hyphens go, the slug stops at 60 characters, and a hyphen the cut leaves
// goes too. Unicode letters are not transliterated. The server alone adds a
// collision suffix or falls back to the crate ID, so this preview never
// predicts either (req-crates AC-7.5, AC-7.7; component-crates invariant 43;
// DEC-164(2)).
export function autoCrateBranch(name: string): string {
  let slug = ''
  let pendingHyphen = false
  for (const character of name) {
    // Only ASCII A-Z changes case. toLowerCase would also fold other letters.
    const lower = /^[A-Z]$/.test(character) ? character.toLowerCase() : character
    if (/^[a-z0-9]$/.test(lower)) {
      if (pendingHyphen && slug) slug += '-'
      pendingHyphen = false
      slug += lower
      continue
    }
    pendingHyphen = true
  }
  slug = slug.slice(0, maxSlug).replace(/-+$/, '')
  return slug ? `crate/${slug}` : ''
}
