import type { Element, ElementContent, Root as HtmlRoot, RootContent } from 'hast'
import type { Nodes, Paragraph, PhrasingContent, Root } from 'mdast'
import type { CompileContext, Token } from 'mdast-util-from-markdown'
import type { Code, Construct, Effects, State, TokenizeContext } from 'micromark-util-types'
import { Component, type ReactNode } from 'react'
import { type Components, defaultUrlTransform } from 'react-markdown'
import type { BodyMention } from '../../lib/forum'
import { MarkdownProse, type MermaidPolicy } from '../ui/markdown-prose'

// How a Forum post reads as Markdown. Any member and any Companion agent can
// post, so a post never makes the reader's browser call an address by itself:
// an image shows as a link, and a Mermaid fence that could load something
// shows as source (component-forum invariant 10; req-forum AC-6.3).

// --- Mentions --------------------------------------------------------------

const at = 64

function tokenCode(code: Code) {
  return (
    code !== null &&
    ((code >= 48 && code <= 57) ||
      (code >= 65 && code <= 90) ||
      (code >= 97 && code <= 122) ||
      code === 95 ||
      code === 45)
  )
}

// Reads each resolved mention as one token while the post is parsed, so
// emphasis never splits a user ID that holds `_` or `-`. The raw body decides
// where a mention starts (lib/forum.ts bodyMentions): only an `@` at one of
// those offsets is read here. Code spans, code blocks, and link addresses
// are other constructs, so their text never reaches this one.
function mentionConstruct(starts: Map<number, BodyMention>): Construct {
  return {
    name: 'forumMention',
    tokenize(this: TokenizeContext, effects: Effects, ok: State, nok: State): State {
      const mention = starts.get(this.now().offset)
      let left = mention ? mention.end - mention.start : 0
      const inside: State = (code) => {
        if (left === 0) {
          if (tokenCode(code)) return nok(code)
          effects.exit('forumMention')
          return ok(code)
        }
        if (!tokenCode(code)) return nok(code)
        left--
        effects.consume(code)
        return inside
      }
      return (code) => {
        if (!mention || code !== at) return nok(code)
        effects.enter('forumMention')
        left--
        effects.consume(code)
        return inside
      }
    },
  }
}

declare module 'micromark-util-types' {
  interface TokenTypeMap {
    forumMention: 'forumMention'
  }
}

// A mention in the parsed post, with its raw text and its place.
interface ForumMentionNode {
  type: 'forumMention'
  value: string
  position?: { start: { offset?: number } }
  data?: { hName: string; hProperties: Record<string, string | string[]>; hChildren: ElementContent[] }
}

declare module 'mdast' {
  interface PhrasingContentMap {
    forumMention: ForumMentionNode
  }
  interface RootContentMap {
    forumMention: ForumMentionNode
  }
}

type ParserData = { micromarkExtensions?: unknown[]; fromMarkdownExtensions?: unknown[] }

function mentionChip(mention: BodyMention): NonNullable<ForumMentionNode['data']> {
  const person = mention.kind === 'person'
  return {
    hName: 'span',
    hProperties: {
      dataMention: mention.kind,
      title: person ? mention.token : `Agent @${mention.token}`,
      className: ['rounded px-0.5 font-medium', person ? 'bg-raised text-foreground' : 'bg-primary-soft text-primary'],
    },
    // A text node: the display name is never read as Markdown or HTML.
    hChildren: [{ type: 'text', value: `@${mention.kind === 'person' ? mention.name : mention.token}` }],
  }
}

// Markdown also ends a line at a carriage return. The parser keeps it in its
// text, and a browser shows it as a space.
function lineFeeds(text: string) {
  return text.replace(/\r\n?/g, '\n')
}

// Splits the text of a list item or a heading at its line breaks. A paragraph
// keeps its breaks by its own whitespace style, but a tight list item shows
// its text without a paragraph.
function keepLineBreaks(nodes: PhrasingContent[]): PhrasingContent[] {
  return nodes.flatMap((node): PhrasingContent[] => {
    if ('children' in node) {
      node.children = keepLineBreaks(node.children) as typeof node.children
      return [node]
    }
    if (node.type !== 'text' || !node.value.includes('\n')) return [node]
    return node.value
      .split('\n')
      .flatMap((value, index): PhrasingContent[] => [
        ...(index > 0 ? [{ type: 'break' as const }] : []),
        ...(value ? [{ type: 'text' as const, value }] : []),
      ])
  })
}

// A browser lays out nested elements by recursion, and some thousands of
// levels stop the whole tab. No person nests a post this deep.
const deepestPost = 100

function nestsTooDeep(tree: Root) {
  let level: Nodes[] = [tree]
  for (let depth = 0; level.length > 0; depth++) {
    if (depth > deepestPost) return true
    level = level.flatMap((node): Nodes[] => ('children' in node ? node.children : []))
  }
  return false
}

function remarkForumPost(this: { data: () => unknown }, { body, mentions }: { body: string; mentions: BodyMention[] }) {
  const data = this.data() as ParserData
  // The parser drops a leading byte order mark and counts from the next unit.
  const shift = body.startsWith('\uFEFF') ? 1 : 0
  const starts = new Map(mentions.map((mention) => [mention.start - shift, mention]))
  data.micromarkExtensions = [...(data.micromarkExtensions ?? []), { text: { [at]: mentionConstruct(starts) } }]
  data.fromMarkdownExtensions = [
    ...(data.fromMarkdownExtensions ?? []),
    {
      enter: {
        forumMention(this: CompileContext, token: Token) {
          this.enter({ type: 'forumMention', value: this.sliceSerialize(token) }, token)
        },
      },
      exit: {
        forumMention(this: CompileContext, token: Token) {
          this.exit(token)
        },
      },
    },
  ]
  const visit = (node: Nodes, linked: boolean) => {
    if (!('children' in node)) return
    const within = linked || node.type === 'link' || node.type === 'linkReference'
    for (const [index, child] of node.children.entries()) {
      if (child.type === 'forumMention') {
        const mention = starts.get(child.position?.start.offset ?? -1)
        if (mention && !within) child.data = mentionChip(mention)
        else node.children[index] = { type: 'text', value: child.value }
      } else {
        if (child.type === 'text' || child.type === 'code') child.value = lineFeeds(child.value)
        visit(child, within)
        if (child.type === 'heading' || (node.type === 'listItem' && child.type === 'paragraph')) {
          child.children = keepLineBreaks(child.children)
        }
      }
    }
  }
  return (tree: Root) => {
    if (!nestsTooDeep(tree)) return visit(tree, false)
    // The post as it was written. An error here would make React parse the
    // same text a second time.
    const hChildren = [{ type: 'text', value: lineFeeds(body) }]
    const data = { hName: 'div', hProperties: { className: ['whitespace-pre-wrap'] }, hChildren }
    tree.children = [{ type: 'paragraph', children: [], data } as Paragraph]
  }
}

// --- Links and images ------------------------------------------------------

type Piece = { image: boolean; nodes: ElementContent[] }

function hasImage(node: ElementContent): boolean {
  return node.type === 'element' && (node.tagName === 'img' || node.children.some(hasImage))
}

// A link to the image's address with its description, or the address when it
// has none. The browser requests nothing until a person opens the link.
function imageLink(image: Element): Element {
  const address = String(image.properties.src ?? '')
  const label = String(image.properties.alt ?? '').trim() || address
  return { type: 'element', tagName: 'a', properties: { href: address }, children: [{ type: 'text', value: label }] }
}

// Cuts a link's content at its images, so an image's own link never stands
// inside another link.
function splitAtImages(nodes: ElementContent[]): Piece[] {
  const pieces: Piece[] = []
  const add = (piece: Piece) => {
    const last = pieces.at(-1)
    if (last && !last.image && !piece.image) last.nodes.push(...piece.nodes)
    else pieces.push({ ...piece, nodes: [...piece.nodes] })
  }
  for (const node of nodes) {
    if (node.type !== 'element' || !hasImage(node)) add({ image: false, nodes: [node] })
    else if (node.tagName === 'img') add({ image: true, nodes: [imageLink(node)] })
    else {
      for (const piece of splitAtImages(node.children)) add({ ...piece, nodes: [{ ...node, children: piece.nodes }] })
    }
  }
  return pieces
}

function withoutContent(node: ElementContent): boolean {
  if (node.type === 'element') return node.tagName !== 'input' && node.children.every(withoutContent)
  return node.type !== 'text' || node.value.trim() === ''
}

// Shows each image as a link, and each link whose address react-markdown's
// filter refuses as its plain text.
function openLinks(nodes: ElementContent[]): ElementContent[] {
  return nodes.flatMap((node): ElementContent[] => {
    if (node.type !== 'element') return [node]
    if (node.tagName === 'img') return openLinks([imageLink(node)])
    if (node.tagName !== 'a') return [{ ...node, children: openLinks(node.children) }]
    if (hasImage(node)) {
      return splitAtImages(node.children).flatMap((piece) => {
        if (piece.image || piece.nodes.every(withoutContent)) return openLinks(piece.nodes)
        return openLinks([{ ...node, children: piece.nodes }])
      })
    }
    return defaultUrlTransform(String(node.properties.href ?? '')) ? [node] : node.children
  })
}

// remark-rehype writes a line feed after a break. A paragraph that keeps line
// feeds would show that break twice.
function singleBreaks(nodes: ElementContent[]) {
  for (const [index, node] of nodes.entries()) {
    const previous = nodes[index - 1]
    if (node.type === 'element') singleBreaks(node.children)
    else if (node.type === 'text' && previous?.type === 'element' && previous.tagName === 'br') {
      node.value = node.value.replace(/^\n/, '')
    }
  }
}

function rehypeForumPost() {
  return (tree: HtmlRoot) => {
    const nodes = tree.children as ElementContent[]
    singleBreaks(nodes)
    tree.children = openLinks(nodes) as RootContent[]
  }
}

// --- Diagrams --------------------------------------------------------------

// Text that lets Mermaid 11.12.2 load an address, style a drawing, or run
// code, judged on the whole fence before Mermaid sees it. A pattern refuses
// the construct and not the address in it, so a relative, protocol-relative,
// or data address is refused too. When a pattern also matches harmless text,
// the fence shows as source, which is the safe answer.
const refusedSyntax: RegExp[] = [
  // CSS and string escapes, and Markdown labels.
  /[\\`]/,
  // Directives such as %%{init: …}%%, and YAML front matter.
  /%%\s*\{/,
  /^[^\S\n]*-{3,}[^\S\n]*$/m,
  // Node and actor metadata: image and icon shapes.
  /@\s*\{/,
  // HTML and SVG tags. An arrowhead has no letter after `<`.
  /<\s*[a-z/!?]/i,
  // Text that Mermaid or the browser decodes to a tag: HTML entities,
  // Mermaid's own #name; form, and the placeholders it uses for that form.
  /&(?:#|lt|gt|amp|quot|[a-z][a-z0-9]*;)/i,
  /#\w+;|#br#/i,
  /ﬂ°|¶ß/,
  // Math and image labels.
  /\$\$/,
  /!\s*\[/,
  // CSS that loads or hides something.
  /(?:url|src|image|image-set|cross-fade)\s*\(/i,
  /@(?:import|font-face|charset|namespace)/i,
  /\/\*|\*\//,
  /theme(?:CSS|Variables)|font-?family/i,
  // Style statements. One also counts after `end` on the same line.
  /(?:^|[\n;{}]|\bend\b)[^\S\n]*style\s+\S/i,
  /\bstyle\b[^\n]*:/i,
  /\b(?:classDef|linkStyle)\b/i,
  // Icon sources.
  /\bfa[a-z]?:/i,
  // Click acts other than a plain link.
  /(?:^|[\n;]|\bend\b)[^\S\n]*click\s+[^\s"]+\s+(?!(?:href\s+)?")/i,
]

// The only blank characters a fence may hold are the space, the tab, and the
// line feed. JavaScript, Mermaid's own clean-up, and the grammar of each
// diagram type do not agree on the others: one reads a word break or a line
// end where another reads text. A control or an invisible format character
// hides text in the same way. The two joiners stay, because Persian, Hindi,
// and many emoji need them and no reader takes them for a blank.
const ambiguousBlank = /(?![ \t\n\u200C\u200D])[\s\p{Z}\p{Cc}\p{Cf}]/u

// The kinds that a post draws, and how much one drawing holds. Mermaid lays a
// drawing out on the page's own thread, so these limits bound its time. They
// come from a search for the slowest drawing of each kind.
//
// `part` finds what the grammar of Mermaid 11.12.2 needs for each new item,
// whatever its name is made of. In a flowchart and in a sequence diagram that
// is a line feed or a semicolon, and a line adds further nodes only with links
// or with `&`. In a state diagram items follow each other without a
// separator, and a name is a run of text without a blank, a colon, a hyphen,
// or a brace, or the mark [*].
const mostCharacters = 4000
const drawnKinds = [
  { header: /^\s*(?:flowchart|graph)(?=[\s;]|$)/, part: /[\n;]/g, parts: 60, links: 40 },
  { header: /^\s*sequenceDiagram(?=[\s;]|$)/, part: /[\n;]/g, parts: 100, links: 100 },
  { header: /^\s*stateDiagram(?:-v2)?(?=[\s;]|$)/, part: /\[\*\]|[^\s:{-]+/g, parts: 100, links: 30 },
]

// Each run of link marks is a link, and each mark after the third one adds a
// row to it. A line that joins nodes with `&` links each node of one group to
// each node of the next, which is never more links than the square counted here.
function linkCount(text: string) {
  let links = 0
  for (const line of text.split(/[\n;]/)) {
    for (const run of line.match(/[-=.~<>]{2,}/g) ?? []) links += Math.max(1, run.length - 2)
    links += (line.split('&').length - 1) ** 2
  }
  return links
}

// The kind of a fence and its share of the page, or undefined when the fence
// is too large or of another kind. The length is judged first, so nothing here
// or after it reads a long fence.
function measure(source: string) {
  if (source.length > mostCharacters) return undefined
  const text = lineFeeds(source)
  // Mermaid finds the kind without the comments at the end of a line too
  // (detectType). It reads no front matter and no directive here, because a
  // fence with either is refused.
  const named = withoutComments(text)
    .trimStart()
    .replace(/%%.*\n/g, '\n')
  const kind = drawnKinds.find(({ header }) => header.test(named))
  if (!kind || readAsC4.test(named)) return undefined
  const share = {
    drawings: 1,
    characters: text.length,
    parts: text.match(kind.part)?.length ?? 0,
    links: linkCount(text),
  }
  return share.parts > kind.parts || share.links > kind.links ? undefined : share
}

// Mermaid takes a fence for a C4 diagram when one of these words stands
// anywhere in it, also in a flowchart (the first detector in
// mermaid.core.mjs, whose pattern binds only its first word to the start).
const readAsC4 = /C4(?:Context|Container|Component|Dynamic|Deployment)/

// The same reading of `<<fork>>` in a state diagram as Mermaid.
const annotation = /<<\s*\w+\s*>>/g

// The text without the comment lines that Mermaid takes out before it reads a
// diagram (cleanupComments in mermaid.core.mjs), so no comment hides a
// construct.
function withoutComments(text: string) {
  return text
    .split('\n')
    .filter((line) => !/^\s*%%(?!\{)./.test(line))
    .join('\n')
}

// The text of one plain message. Its line holds nothing that ends a message
// or a block, so Mermaid reads the rest of the line as text.
const messageText = /^([\p{L}\p{N}_ \t]+-{1,2}(?:>>|>|x|\))[+-]?[\p{L}\p{N}_ \t]+):[^#;:{}\n]*$/gmu

function drawable(source: string) {
  if (!measure(source)) return false
  const text = lineFeeds(source)
  return !ambiguousBlank.test(text) && [text, withoutComments(text)].every(readsSafe)
}

// Two patterns of Mermaid's sequence lexer try each way to cut a name, and
// some names hold them without end. They run only after these words: participant,
// actor, activate, deactivate, and destroy. So a sequence diagram is drawn
// only when each of its statements has one of the forms below, and the words
// stand only where a form starts with them or where the lexer reads the rest
// of the statement as text.
//
// In a name each character belongs to both patterns, and a hyphen has a
// character after it. So the patterns reach the end of the name on their first
// try.
function plainName(name: string) {
  return name.length <= 100 && /^[^<=>:,;@#+{}%-]+(?:-+[^<=>:,;@#+{}%-]+)*$/.test(name) && /[^ \t]$/.test(name)
}

// The lexer looks for the words at the start of each name of a message or note,
// after a blank in it, and after `-x` or `-)`, which it takes for an arrow.
function namesOnly(names: string[]) {
  return names.every(
    (name) => plainName(name.trim()) && !/\b(?:participant|actor|activate|deactivate|destroy)\b|-[x)]/i.test(name),
  )
}

const declaration = /^(?:(?:create[ \t]+)?(?:participant|actor)|activate|deactivate|destroy)[ \t]+/i
// The lexer reads the rest of these statements as text.
const textStatement =
  /^(?:%%|(?:box|loop|rect|opt|alt|else|par|par_over|and|critical|option|break|title:?)(?:[ \t]|$)|acc(?:Title|Descr)[ \t]*:)/i
const bareStatement = /^(?:|end|autonumber(?:[ \t]+(?:off|\d+(?:[ \t]+\d+)?))?)$/i
const arrow = /<<-->>|<<->>|-->>|->>|-->|->|--x|-x|--\)|-\)/

function plainStatement(statement: string) {
  if (bareStatement.test(statement) || textStatement.test(statement)) return true
  const start = declaration.exec(statement)?.[0]
  // The text after `as` is a label. The name before it has a character.
  if (start) return plainName(statement.slice(start.length).split(/[ \t]+as[ \t]/i, 1)[0])
  // The lexer reads everything after the first colon as text.
  const colon = statement.indexOf(':')
  const head = statement.slice(0, Math.max(0, colon))
  const note = /^note[ \t]+(?:over|left of|right of)[ \t]+/i.exec(head)?.[0]
  if (note) return namesOnly(head.slice(note.length).split(',', 3))
  const sign = arrow.exec(head)
  return (
    !!sign && namesOnly([head.slice(0, sign.index), head.slice(sign.index + sign[0].length).replace(/^[ \t]*[+-]/, '')])
  )
}

// A statement ends at a line end or a semicolon. After a number sign in a text
// the lexer skips the rest of the line, so it never reads more than is read here.
function plainSequence(text: string) {
  const [header, ...statements] = text
    .split(/[\n;]/)
    .map((statement) => statement.trim())
    .filter((statement) => !statement.startsWith('%%') && statement !== '')
  return header === 'sequenceDiagram' && statements.every(plainStatement)
}

function readsSafe(source: string) {
  const text = source.replace(annotation, ' ')
  if (refusedSyntax.some((pattern) => pattern.test(text))) return false
  if (!/sequenceDiagram/i.test(text)) return true
  // Actor properties and details name icons, and details read the page. The
  // two words are refused wherever they stand, except in a message's text.
  return !/properties|details/i.test(text.replace(messageText, '$1')) && plainSequence(source)
}

const xlink = 'http://www.w3.org/1999/xlink'
const refusedElements = new Set([
  'script',
  'iframe',
  'object',
  'embed',
  'link',
  'meta',
  'base',
  'img',
  'video',
  'audio',
])
// Attributes that name something to load.
const addressAttributes = new Set(['href', 'src', 'srcset', 'data', 'poster', 'background', 'action', 'formaction'])

// CSS that still names something to load once its local references are gone.
// A rule such as @import only counts in a style element. A link address can
// hold the same words.
function loadsFromCss(css: string) {
  return /(?:url|image-set)\s*\(/i.test(css.replace(/url\(\s*(['"]?)#[^)'"]*\1\s*\)/gi, ''))
}

// Checks a finished drawing as detached XML, which loads nothing. A link
// keeps its address only when a link in the post could have it too. Any other
// address that is not a place inside the drawing means the source check
// missed something, so the fence shows as source.
function cleanDrawing(svg: string) {
  // Mermaid returns HTML text: xlink:href without its namespace, &nbsp;, and
  // an open <br> where a label has two lines. XML needs each one in its form.
  const xml = svg
    .replace(/^<svg(?![^>]*xmlns:xlink)/, `<svg xmlns:xlink="${xlink}"`)
    .replace(/&nbsp;/g, '&#160;')
    .replace(/<br>/g, '<br/>')
  const drawing = new DOMParser().parseFromString(xml, 'image/svg+xml')
  const refuse = (reason: string): never => {
    throw new Error(`Refused a diagram in a Forum post: ${reason}`)
  }
  if (drawing.getElementsByTagName('parsererror').length > 0 || drawing.documentElement.localName !== 'svg') {
    refuse('it is not one SVG drawing')
  }
  for (const element of [drawing.documentElement, ...drawing.querySelectorAll('*')]) {
    const name = element.localName.toLowerCase()
    if (refusedElements.has(name)) refuse(name)
    const css = name === 'style' ? (element.textContent ?? '') : ''
    if (loadsFromCss(css) || /@(?:import|font-face)/i.test(css)) refuse('a style loads an address')
    const links: Attr[] = []
    for (const attribute of [...element.attributes]) {
      const key = attribute.localName.toLowerCase()
      if (key.startsWith('on')) refuse(key)
      if (loadsFromCss(attribute.value)) refuse(key)
      if (!addressAttributes.has(key)) continue
      if (name === 'a' && key === 'href') links.push(attribute)
      else if (!attribute.value.startsWith('#')) refuse(key)
    }
    if (links.length === 0) continue
    // A browser follows href before xlink:href, so only that one counts.
    const address = defaultUrlTransform((links.find((link) => !link.namespaceURI) ?? links[0]).value)
    for (const link of links) element.removeAttributeNode(link)
    if (address) element.setAttribute('href', address)
  }
  // Mermaid shrinks a wide drawing to its box, whatever its size. Below two
  // thirds of its own width the words are hard to read, so the box scrolls.
  const root = drawing.documentElement
  const width = Number(
    root
      .getAttribute('viewBox')
      ?.trim()
      .split(/[\s,]+/)[2],
  )
  if (width > 0)
    root.setAttribute('style', `${root.getAttribute('style') ?? ''}; min-width: ${Math.round(width * 0.66)}px;`)
  return new XMLSerializer().serializeToString(drawing.documentElement)
}

// The drawings of the one thread that the page shows. They start one at a
// time, in the order of the posts, and the browser handles input between two
// of them. A fence over the page's limit shows as source. A fence that leaves
// the page gives its share back, and its block refuses its turn when it comes.
const pageLimit = { drawings: 20, characters: 12_000, parts: 400, links: 200 }
const amounts = ['drawings', 'characters', 'parts', 'links'] as const
const held = { drawings: 0, characters: 0, parts: 0, links: 0 }
let lastDrawing: Promise<unknown> = Promise.resolve()

function queueDrawing<T>(source: string, draw: () => Promise<T>) {
  const share = measure(source)
  if (!share || amounts.some((amount) => held[amount] + share[amount] > pageLimit[amount])) {
    return { drawing: Promise.reject<T>(new Error('This page holds enough drawings')), leave: () => {} }
  }
  for (const amount of amounts) held[amount] += share[amount]
  const drawing = lastDrawing.then(() => new Promise((resolve) => setTimeout(resolve))).then(draw)
  lastDrawing = drawing.catch(() => {})
  return {
    drawing,
    leave: () => {
      for (const amount of amounts) held[amount] -= share[amount]
    },
  }
}

const forumMermaidPolicy: MermaidPolicy = { allows: drawable, clean: cleanDrawing, queue: queueDrawing }

// --- The post --------------------------------------------------------------

const components: Components = {
  p: ({ children }) => <p className="whitespace-pre-line">{children}</p>,
  // A wide table scrolls in its own box. Its cells break no word, so the box
  // gets a scroll bar instead of columns one letter wide.
  table: ({ children }) => (
    <div className="max-w-full overflow-x-auto">
      <table className="[overflow-wrap:break-word]">{children}</table>
    </div>
  ),
}

// At many punctuation characters the parser looks back at earlier ones or ahead
// for the end of a link, a code span, or an address, and it fills every row of
// a table up to the width of the table. So a post of 32 KiB can hold a browser
// for many seconds. The weight of a post bounds that work before the parser
// starts: each line counts one, and each punctuation character in it counts
// one. A table has a row of hyphens under its header, and it ends at the next
// blank line, so each line from such a row to a blank line also counts the
// cells of that row. The parser reads no mark and no cell in a fenced block, so
// a line of one counts one only.
const heaviestPost = 4500

// A line that opens more quotes and lists than a post may nest.
const manyLevels = new RegExp(`^[ \\t]*(?:(?:[-+*]|\\d+[.)])[ \\t]+|>[ \\t]*){${deepestPost + 1}}`)

function tooHeavy(body: string) {
  let weight = 0
  let cells = 0
  let fence = ''
  // Only a fence that starts at the first column outside every other block is
  // certain. After a line where the parser could see a fence or an HTML block
  // in another way, no later fence is.
  let certain = true
  for (const line of body.replace(/^\uFEFF/, '').split(/\r\n?|\n/)) {
    weight += 1
    if (fence) {
      const end = /^ {0,3}(`+|~+)[ \t]*$/.exec(line)?.[1]
      if (end && end[0] === fence[0] && end.length >= fence.length) fence = ''
    } else {
      const start = certain ? /^(?:(`{3,})[^`]*|(~{3,}).*)$/.exec(line) : null
      fence = start?.[1] ?? start?.[2] ?? ''
      if (!fence && /`{3}|~{3}|^[\s>*+\-\d.)]*</.test(line)) certain = false
      cells = fence || !/[^ \t]/.test(line) ? 0 : Math.max(cells, delimiterCells(line))
      weight += (line.match(/[!-/:-@[-`{-~]/g)?.length ?? 0) + cells
      if (manyLevels.test(line)) return true
    }
    if (weight > heaviestPost) return true
  }
  return false
}

// The cells of a line that can be the row of hyphens of a table, also in a
// quote or a list, or 0. Each cell holds hyphens, and one border can stand at
// each end.
function delimiterCells(line: string) {
  const row = line.replace(/^[ \t>]+/, '').trim()
  const cells = row.slice(row.startsWith('|') ? 1 : 0, row.length > 1 && row.endsWith('|') ? -1 : undefined).split('|')
  return cells.every((cell) => /^[ \t]*:?-+:?[ \t]*$/.test(cell)) ? cells.length : 0
}

// A post as it was written, for a post that the page does not read as
// Markdown.
function RawPost({ body }: { body: string }) {
  return <p className="whitespace-pre-wrap text-sm leading-6 [overflow-wrap:anywhere]">{lineFeeds(body)}</p>
}

// The last resort: whatever the parser throws, such as a stack overflow, the
// thread and its moderation controls stay on the page.
class RawOnFailure extends Component<{ body: string; children: ReactNode }, { failed: boolean }> {
  state = { failed: false }

  static getDerivedStateFromError() {
    return { failed: true }
  }

  render() {
    return this.state.failed ? <RawPost body={this.props.body} /> : this.props.children
  }
}

export function PostMarkdown({ body, mentions }: { body: string; mentions: BodyMention[] }) {
  if (tooHeavy(body)) return <RawPost body={body} />
  return (
    <RawOnFailure key={body} body={body}>
      <MarkdownProse
        className="markdown-demoted min-w-0 max-w-full leading-6 [overflow-wrap:anywhere]"
        components={components}
        remarkPlugins={[[remarkForumPost, { body, mentions }]]}
        rehypePlugins={[rehypeForumPost]}
        mermaidPolicy={forumMermaidPolicy}
      >
        {body}
      </MarkdownProse>
    </RawOnFailure>
  )
}
