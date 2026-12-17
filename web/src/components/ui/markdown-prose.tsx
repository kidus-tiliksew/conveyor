import { createContext, useContext, useEffect, useId, useMemo, useState } from 'react'
import Markdown, { type Components, type Options } from 'react-markdown'
import remarkGfm from 'remark-gfm'

type Mermaid = typeof import('mermaid')['default']

// Mermaid loads only when a diagram block mounts, so it stays out of the
// dashboard's entry bundle and its preload links (component-web-dashboard).
// Every block shares one import, which initializes Mermaid once. A failed
// import is forgotten, so a later block can try again.
let mermaidLoad: Promise<Mermaid> | undefined

function loadMermaid() {
  mermaidLoad ??= import('mermaid').then(
    ({ default: mermaid }) => {
      mermaid.initialize({ startOnLoad: false, securityLevel: 'strict' })
      return mermaid
    },
    (error: unknown) => {
      mermaidLoad = undefined
      throw error
    },
  )
  return mermaidLoad
}

// Extra rules for the diagrams of text that any member or agent can write.
// `allows` judges the fence before Mermaid sees it, because Mermaid can fetch
// an address while it draws. `clean` judges the finished drawing before it
// reaches the page and throws when the drawing must not show. `queue` decides
// when a drawing starts, or that it does not start; `leave` tells it that the
// block is gone. Without a policy a diagram is drawn at once, as Mermaid
// returns it.
export type MermaidPolicy = {
  allows: (source: string) => boolean
  clean: (svg: string) => string
  queue: <T>(source: string, draw: () => Promise<T>) => { drawing: Promise<T>; leave: () => void }
}

const MermaidPolicyContext = createContext<MermaidPolicy | undefined>(undefined)

function MermaidSource({ source }: { source: string }) {
  return (
    <pre>
      <code className="language-mermaid">{source}</code>
    </pre>
  )
}

function MermaidFence({ source }: { source: string }) {
  const policy = useContext(MermaidPolicyContext)
  const allowed = useMemo(() => policy?.allows(source), [policy, source])
  if (!policy) return <MermaidBlock source={source} />
  // A refused fence never mounts the renderer. The key gives each source its
  // own block, so an earlier drawing never stands in for a later source.
  if (!allowed) return <MermaidSource source={source} />
  return <MermaidBlock key={source} source={source} policy={policy} />
}

// The code fence stays visible while Mermaid loads or renders, and after a
// load or parse failure. A result that arrives after the source changes or
// the block unmounts is dropped.
function MermaidBlock({ source, policy }: { source: string; policy?: MermaidPolicy }) {
  const id = `mermaid-${useId().replace(/:/g, '')}`
  const [svg, setSvg] = useState<string>()
  const [failed, setFailed] = useState(false)

  useEffect(() => {
    let active = true
    setSvg(undefined)
    setFailed(false)
    const draw = () =>
      loadMermaid().then((mermaid) => {
        // The post can leave the page while the drawing waits for its turn or
        // while Mermaid loads.
        if (policy && !active) throw new Error('The post left the page')
        return mermaid.render(id, source)
      })
    const turn = policy?.queue(source, draw)
    ;(turn ? turn.drawing : draw())
      .then(({ svg: rendered }) => {
        if (active) setSvg(policy ? policy.clean(rendered) : rendered)
      })
      .catch(() => {
        // Mermaid leaves its measuring element in the page after a failure.
        if (policy) document.getElementById(`d${id}`)?.remove()
        if (active) setFailed(true)
      })
    return () => {
      active = false
      turn?.leave()
    }
  }, [id, source, policy])

  if (!svg || failed) return <MermaidSource source={source} />
  return <div data-mermaid dangerouslySetInnerHTML={{ __html: svg }} />
}

const sharedComponents: Components = {
  code({ className, children, ...props }) {
    const source = String(children).replace(/\n$/, '')
    if (className === 'language-mermaid') return <MermaidFence source={source} />
    return (
      <code className={className} {...props}>
        {children}
      </code>
    )
  },
}

// Shared safe GFM presentation for human-authored prose. React Markdown keeps
// raw HTML disabled unless rehype-raw is added; do not add it here. The extra
// plugins and the Mermaid policy are for one surface at a time; without them
// nothing changes.
export function MarkdownProse({
  children,
  className = '',
  components,
  remarkPlugins = [],
  rehypePlugins,
  mermaidPolicy,
}: {
  children: string
  className?: string
  components?: Components
  // Run after remark-gfm.
  remarkPlugins?: NonNullable<Options['remarkPlugins']>
  rehypePlugins?: Options['rehypePlugins']
  mermaidPolicy?: MermaidPolicy
}) {
  const prose = (
    <div className={`markdown ${className}`.trim()}>
      <Markdown
        remarkPlugins={[remarkGfm, ...remarkPlugins]}
        rehypePlugins={rehypePlugins}
        components={{ ...sharedComponents, ...components }}
      >
        {children}
      </Markdown>
    </div>
  )
  if (!mermaidPolicy) return prose
  return <MermaidPolicyContext.Provider value={mermaidPolicy}>{prose}</MermaidPolicyContext.Provider>
}

// Phrasing-only Markdown for a one-line preview inside a link, such as a
// Decisions list row: code spans, emphasis, and strikethrough render, and
// every other element, including paragraphs, lists, headings, and links,
// unwraps to its text, so the preview adds no block and no nested link. It
// uses the same GFM parser with raw HTML disabled; do not add rehype-raw here.
const inlineElements = ['code', 'em', 'strong', 'del']

export function InlineMarkdown({ children, className = '' }: { children: string; className?: string }) {
  return (
    <span className={`markdown markdown-inherit ${className}`.trim()}>
      <Markdown remarkPlugins={[remarkGfm]} allowedElements={inlineElements} unwrapDisallowed>
        {children}
      </Markdown>
    </span>
  )
}

// A document page already shows its title in the header, so a body that opens
// by repeating it starts at its first real content instead.
export function withoutLeadingTitle(content: string, title?: string) {
  if (!title) return content
  const match = /^\s*#{1,2}\s+(.+?)\s*#*\s*(?:\n|$)/.exec(content)
  if (!match || match[1].trim().toLowerCase() !== title.trim().toLowerCase()) return content
  return content.slice(match[0].length).trimStart()
}
