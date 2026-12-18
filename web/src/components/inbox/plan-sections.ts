// The five headings `submit_plan` requires of every execution plan
// (component-mcp-protocol), in the order the plan panel shows them
// (req-operator-next-action AC-2.3).
export const planHeadings = ['Approach', 'Files touched', 'Ordering', 'Risks', 'Done criteria'] as const

// The section that opens a plan for the person who approves it. A plan
// submitted after the rule opens with it, and an older plan has none, so it is
// optional here (req-readable-agent-text AC-2.4).
export const whatChangesHeading = 'What changes'

export type PlanHeading = (typeof planHeadings)[number] | typeof whatChangesHeading

export interface PlanSection {
  heading: PlanHeading
  body: string
}

export interface PlanSections {
  // Text before the first recognized heading, shown above the sections.
  preamble: string
  // What changes first when the plan opens with it, then the five required
  // sections in the order of planHeadings.
  sections: PlanSection[]
}

// Splits plan markdown at its `##` headings without dropping any text:
// whatever precedes the first recognized heading is the preamble, and any
// other heading stays inside the section it falls in. What changes is
// recognized only as the plan's first `##` heading, so a What changes heading
// later in an older plan stays inside its section. A plan missing any of the
// five required headings returns null, so the caller renders it whole.
export function splitPlanSections(markdown: string): PlanSections | null {
  const starts: { heading: PlanHeading; at: number; body: number }[] = []
  const pattern = /^##[ \t]+(.+?)[ \t]*#*[ \t]*$/gm
  let first = true
  for (let match = pattern.exec(markdown); match; match = pattern.exec(markdown)) {
    const name = match[1].trim().toLowerCase()
    const heading: PlanHeading | undefined =
      first && name === whatChangesHeading.toLowerCase()
        ? whatChangesHeading
        : planHeadings.find((required) => required.toLowerCase() === name)
    first = false
    if (heading && !starts.some((start) => start.heading === heading))
      starts.push({ heading, at: match.index, body: match.index + match[0].length })
  }
  if (planHeadings.some((required) => !starts.some((start) => start.heading === required))) return null
  const bodies = new Map<PlanHeading, string>()
  starts.forEach((start, index) => {
    bodies.set(start.heading, markdown.slice(start.body, starts[index + 1]?.at ?? markdown.length).trim())
  })
  const order: PlanHeading[] = bodies.has(whatChangesHeading)
    ? [whatChangesHeading, ...planHeadings]
    : [...planHeadings]
  return {
    preamble: markdown.slice(0, starts[0].at).trim(),
    sections: order.map((heading) => ({ heading, body: bodies.get(heading) ?? '' })),
  }
}

export interface PlanFile {
  path: string
  note: string
}

export interface PlanFiles {
  // Text before the first file bullet, shown above the list.
  intro: string
  files: PlanFile[]
}

// The Files touched section as its intro text and its top-level bullets, each
// a path with its note: the bullet's first code span when it has one, else its
// first word. Every other line after the first bullet, indented or not, joins
// the previous bullet's note, so no text is dropped.
export function planFiles(section: string): PlanFiles {
  const intro: string[] = []
  const files: PlanFile[] = []
  for (const line of section.split('\n')) {
    const bullet = /^[-*+]\s+(.*)$/.exec(line)
    if (!bullet) {
      const last = files.at(-1)
      if (last) {
        if (line.trim()) last.note = `${last.note} ${line.trim()}`.trim()
      } else intro.push(line)
      continue
    }
    const text = bullet[1].trim()
    if (!text) continue
    const code = /`([^`]+)`/.exec(text)
    const path = code ? code[1] : (text.split(/\s+/)[0] ?? '')
    const rest = code ? text.replace(code[0], '') : text.slice(path.length)
    files.push({ path, note: rest.replace(/^[\s:—–-]+/, '').trim() })
  }
  return { intro: intro.join('\n').trim(), files }
}
