// Advice about a task description while a person writes it. A description is
// for people, so the New task form points out long text and technical detail
// that belongs in the execution plan. The advice never blocks a task.
//
// The server checks a description by the same rule. A change to a limit, a
// pattern, or a file ending here needs the same change there, or a person gets
// advice in one place and none in the other.

const WORD_LIMIT = 200
const SENTENCE_WORD_LIMIT = 25

const LONG_DESCRIPTION = 'Your description has more than 200 words.'
const LONG_SENTENCE = 'At least one sentence has more than 25 words.'
const TECHNICAL_DETAIL = 'This looks like technical detail, such as a file path or a route list. Leave it for the plan.'

// A line that names the task's links carries paths and IDs on purpose.
const linksLine = /^(?:[-*+]\s+)?(?:\*\*)?links:(?:\*\*)?(?:\s|$)/i

const fenceOpen = /^ {0,3}(`{3,}|~{3,})([^\n]*)$/
// A code block can open on a list item line, after the item's marker.
const listItemPrefix = /^ *(?:[-*+]|[0-9]{1,9}[.)]) {1,4}/
const heading = /^ {0,3}#{1,6}(?:[ \t]|$)/
const listItem = /^\s*(?:[-*+]|[0-9]{1,9}[.)])(?:\s|$)/
const blockBreak = /^ {0,3}(?:(?:[-*_=][ \t]*){3,})$/
const delimiterCell = /^:?-+:?$/

// One route or RPC in a sentence is ordinary prose. A list of them is not.
const httpRoute =
  /^\s*(?:(?:[-*+]|[0-9]{1,9}[.)])\s+)?`?(?:GET|POST|PUT|DELETE|PATCH|HEAD|OPTIONS)\s+\/[A-Za-z0-9_./:{}-]+/
const rpcMethod = /\brpc\s+[A-Za-z][A-Za-z0-9_]*\s*\(/i
const checkboxItem = /^\s*(?:[-*+]|[0-9]{1,9}[.)])\s+\[[ xX]\](?:\s|$)/
const LIST_MINIMUM = 2

const schemaDelimiter = /^\s*\|?\s*:?-{2,}:?\s*\|/
const sqlSchema = /\b(?:CREATE\s+TABLE|ALTER\s+TABLE|DROP\s+TABLE|PRIMARY\s+KEY|FOREIGN\s+KEY)\b/i
const constantAssignment =
  /\b(?:[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+\s*(?:=|:)\s*(?:"[^"]*"|'[^']*'|[-+]?[0-9][0-9A-Za-z._-]*)|const\s+[A-Za-z_][A-Za-z0-9_]*\s*=\s*(?:"[^"]*"|[-+]?[0-9]))/
const limitAssignment = /\b[a-z0-9_]*(?:limit|threshold)[a-z0-9_]*`?\s*(?::=|=|:)\s*`?[-+]?[0-9]/i
const fileEdit =
  /\b(?:edit|modify|update|create|add|delete|remove|change|rename|refactor|wire)\b[^.\n]{0,60}(?:[A-Za-z0-9_.-]+\/[A-Za-z0-9_./-]+\.(?:go|ts|tsx|js|jsx|py|sql|ya?ml|json)\b|\b[A-Za-z0-9_-]+\.(?:go|ts|tsx|js|jsx|py|sql)\b|\bfunc\s+[A-Za-z_][A-Za-z0-9_]*\()/i
const functionEdit =
  /\b(?:edit|modify|update|create|add|delete|remove|change|rename|refactor|wire)\s+(?:the\s+)?`?[a-z_][a-z0-9_.]*\([^)]*\)/i
const detailPatterns = [sqlSchema, constantAssignment, limitAssignment, fileEdit, functionEdit]

// The known endings keep times, ports, and version numbers quiet.
const sourceEnding = '\\.(?:go|tsx?|jsx?|py|sql|ya?ml|json|md|css|html|sh)'
const sourceFileLine = new RegExp(`[a-z0-9_-]${sourceEnding}(?::[1-9][0-9]*|#L[1-9][0-9]*)\\b`, 'i')
// A file needs a directory before it. A bare file name stays quiet, and so does
// a route such as /openapi.json.
const sourcePath = new RegExp(`[\\w.@~)\\]}-]/[\\w@.-]*[\\w-]${sourceEnding}\\b`, 'i')
// A host name can end like a source file and carry a port, so the line pattern
// never reads the host. The path of a web address is not a source path.
const addressHost = /\b[a-z][a-z0-9+.-]*:\/\/[^\s/?#<>|"'`)\]]*/gi
const address = /\b[a-z][a-z0-9+.-]*:\/\/[^\s<>|"'`)\]]*/gi

// Every run of text that holds a letter is a word, in any script.
function wordCount(text: string): number {
  return text.split(/\p{White_Space}+/u).filter((run) => /\p{L}/u.test(run)).length
}

// The server trims Unicode white space. The built-in trim also takes a byte order
// mark and leaves a next-line character, so it would read some lines otherwise.
const trimSpace = (text: string) => /\P{White_Space}(?:.*\P{White_Space})?/su.exec(text)?.[0] ?? ''

interface Fence {
  marker: string
  indent: number
}

function openedFence(line: string): Fence | undefined {
  const prefix = listItemPrefix.exec(line)?.[0] ?? ''
  const match = fenceOpen.exec(line.slice(prefix.length))
  if (!match || (match[1].startsWith('`') && match[2].includes('`'))) return undefined
  return { marker: match[1], indent: prefix.length }
}

function closesFence(line: string, fence: Fence): boolean {
  const text = line.replace(/^ +/, '')
  return (
    line.length - text.length <= fence.indent + 3 &&
    text.startsWith(fence.marker) &&
    // Only ASCII spaces and tabs can follow the marker. Any other white space
    // makes the line part of the code.
    /^(?:`+|~+)[ \t]*$/.test(text)
  )
}

// The server's patterns take only ASCII white space as space. A pasted no-break
// space is text to them, so it is text here before a pattern reads a line.
const asPatternText = (line: string) => line.replace(/[^\S\t\n\f\r ]/g, '\u00b7')

const withoutLinks = (lines: string[]) =>
  lines.map((line) => (linksLine.test(asPatternText(trimSpace(line))) ? '' : line))

// One blank line stands for each code block, so the lines around it do not
// become neighbours.
function withoutCode(lines: string[]): string[] {
  const kept: string[] = []
  let fence: Fence | undefined
  for (const line of lines) {
    if (fence) {
      if (closesFence(line, fence)) fence = undefined
      continue
    }
    fence = openedFence(line)
    kept.push(fence ? '' : line)
  }
  return kept
}

const tableCells = (row: string) =>
  trimSpace(row.replaceAll('\\|', '')).replace(/^\|/, '').replace(/\|$/, '').split('|').map(trimSpace)

function startsTable(header: string, delimiter = ''): boolean {
  if (!header.includes('|') || !delimiter.includes('|')) return false
  const cells = tableCells(delimiter)
  return cells.every((cell) => delimiterCell.test(cell)) && cells.length === tableCells(header).length
}

// The text whose sentences are measured, one entry for each block. A plain line
// break stays inside its block, because an editor or a paste can wrap one
// sentence over several lines. Code, tables, and link lines hold no sentences.
function proseBlocks(lines: string[]): string[] {
  const blocks: string[][] = [[]]
  const endBlock = () => blocks.push([])
  const read = withoutLinks(withoutCode(lines))
  let inTable = false
  let delimiterRow = -1
  read.forEach((line, index) => {
    const isBreak = blockBreak.test(line)
    const isListItem = listItem.test(asPatternText(line))
    if (trimSpace(line) === '' || heading.test(line)) {
      inTable = false
      blocks.push([line], [])
      return
    }
    if (index !== delimiterRow && (isBreak || isListItem)) inTable = false
    if (!inTable && startsTable(line, read[index + 1])) {
      inTable = true
      delimiterRow = index + 1
    }
    if (inTable || isBreak || isListItem) endBlock()
    if (!inTable && !isBreak) blocks[blocks.length - 1].push(line)
  })
  return blocks.map((block) => block.join('\n'))
}

// A sentence ends at its mark only before white space, so a version number or
// an address does not cut it in two.
const hasLongSentence = (lines: string[]) =>
  proseBlocks(lines).some((block) =>
    block.split(/[.?!](?=\p{White_Space}|$)/u).some((sentence) => wordCount(sentence) > SENTENCE_WORD_LIMIT),
  )

// Code blocks are read too, because pasted code is the detail to point out.
function hasTechnicalDetail(lines: string[]): boolean {
  const read = withoutLinks(lines).map(asPatternText)
  const isList = (pattern: RegExp) => read.filter((line) => pattern.test(line)).length >= LIST_MINIMUM
  return (
    isList(httpRoute) ||
    isList(rpcMethod) ||
    isList(checkboxItem) ||
    read.some(
      (line, index) =>
        detailPatterns.some((pattern) => pattern.test(line)) ||
        sourceFileLine.test(line.replace(addressHost, ' ')) ||
        sourcePath.test(line.replace(address, ' ')) ||
        (line.includes('|') &&
          schemaDelimiter.test(read[index + 1] ?? '') &&
          /column/i.test(line) &&
          /type/i.test(line)),
    )
  )
}

// The advice lines for a description, each at most once and always in this
// order. An empty list means there is nothing to say.
export function taskDescriptionWarnings(description: string): string[] {
  const lines = description.replaceAll('\r\n', '\n').split('\n')
  const warnings: string[] = []
  if (wordCount(description) > WORD_LIMIT) warnings.push(LONG_DESCRIPTION)
  if (hasLongSentence(lines)) warnings.push(LONG_SENTENCE)
  if (hasTechnicalDetail(lines)) warnings.push(TECHNICAL_DETAIL)
  return warnings
}
