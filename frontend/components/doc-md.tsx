import React from 'react'
import Link from 'next/link'
import ReactMarkdown from 'react-markdown'
import remarkGfm from 'remark-gfm'
import rehypeHighlight from 'rehype-highlight'

import DocPrevNext from '@/components/doc-prev-next'
import MermaidDiagram from '@/components/mermaid-diagram'
import DocToc, { type TocItem } from '@/components/doc-toc'

// react-markdown hands every component its hast `node`. It is not a DOM
// attribute, so it is dropped before the rest is spread onto the element.
function withoutNode<P extends { node?: unknown }>(props: P): Omit<P, 'node'> {
  const rest = { ...props }
  delete rest.node
  return rest
}

function extractText(node: React.ReactNode): string {
  if (typeof node === 'string' || typeof node === 'number') {
    return String(node)
  }
  if (Array.isArray(node)) {
    return node.map(extractText).join('')
  }
  if (React.isValidElement<{ children?: React.ReactNode }>(node)) {
    return extractText(node.props.children)
  }
  return ''
}

function slugify(text: string): string {
  return text
    .toLowerCase()
    .replace(/`/g, '')
    .replace(/[^a-z0-9\s-]/g, '')
    .trim()
    .replace(/\s+/g, '-')
}

/** Hands out unique ids in document order: "setup", "setup-1", ... */
function makeSlugger() {
  const seen = new Map<string, number>()
  return (text: string) => {
    const base = slugify(text) || 'section'
    const n = seen.get(base) ?? 0
    seen.set(base, n + 1)
    return n === 0 ? base : `${base}-${n}`
  }
}

/** Pulls ## and ### headings out of the markdown, skipping fenced code. */
function extractToc(body: string): TocItem[] {
  const slug = makeSlugger()
  const items: TocItem[] = []
  let inFence = false
  for (const line of body.split('\n')) {
    if (/^\s*(```|~~~)/.test(line)) inFence = !inFence
    if (inFence) continue
    const m = /^(##|###)\s+(.+?)\s*#*\s*$/.exec(line)
    if (!m) continue
    const text = m[2].replace(/`([^`]*)`/g, '$1').replace(/\[([^\]]*)\]\([^)]*\)/g, '$1').replace(/[*_]/g, '')
    items.push({ id: slug(text), text, depth: m[1].length as 2 | 3 })
  }
  return items
}

export type DocStatus = 'draft' | 'in-progress' | 'ready'

export interface DocMeta {
  title: string
  lede?: string
  status?: DocStatus
  sourceRef?: string
  related?: { title: string; href: string }[]
}

const statusStyles: Record<DocStatus, string> = {
  draft: 'border-warning-500/30 text-warning-300 bg-warning-500/10',
  'in-progress': 'border-info-500/30 text-info-300 bg-info-500/10',
  ready: 'border-brand-500/30 text-brand-300 bg-brand-500/10',
}

export default function DocMd({ meta, body }: { meta: DocMeta; body: string }) {
  const toc = extractToc(body)
  // Same slugger order as extractToc, so rendered ids match the TOC links.
  const slug = makeSlugger()

  return (
    <div className="xl:grid xl:grid-cols-[minmax(0,1fr)_13rem] xl:gap-14">
    <article className="doc-prose prose prose-invert max-w-3xl min-w-0">
      <header className="not-prose mb-8">
        <div className="flex flex-wrap items-center justify-between gap-3 mb-4">
          <h1 className="text-3xl sm:text-4xl font-bold tracking-tight text-white m-0 break-words">{meta.title}</h1>
          {meta.status && (
            <span
              className={`text-[10px] uppercase tracking-wider px-3 py-1 rounded-full border ${statusStyles[meta.status]}`}
            >
              {meta.status}
            </span>
          )}
        </div>
        {meta.lede && (
          <p className="text-muted-200 text-lg sm:text-xl leading-relaxed mb-3 m-0">{meta.lede}</p>
        )}
        {meta.sourceRef && (
          <p className="text-muted-500 text-xs font-mono m-0">
            Source reference: {meta.sourceRef}
          </p>
        )}
        <hr className="border-surface-800 mt-8 mb-0" />
      </header>

      <ReactMarkdown
        remarkPlugins={[remarkGfm]}
        rehypePlugins={[[rehypeHighlight, { detect: true, ignoreMissing: true, plainText: ['mermaid'] }]]}
        components={{
          h2({ children, ...props }) {
            return <h2 id={slug(extractText(children))} {...withoutNode(props)}>{children}</h2>
          },
          h3({ children, ...props }) {
            return <h3 id={slug(extractText(children))} {...withoutNode(props)}>{children}</h3>
          },
          pre({ children, ...props }) {
            const firstChild = Array.isArray(children) ? children[0] : children
            if (
              React.isValidElement<{ className?: string; children?: React.ReactNode }>(firstChild) &&
              typeof firstChild.props?.className === 'string' &&
              firstChild.props.className.includes('language-mermaid')
            ) {
              const chart = extractText(firstChild.props.children).trim()
              if (chart) {
                return <MermaidDiagram chart={chart} />
              }
            }
            return <pre {...props}>{children}</pre>
          },
        }}
      >
        {body}
      </ReactMarkdown>

      {meta.related && meta.related.length > 0 && (
        <section className="not-prose mt-12 pt-8 border-t border-surface-800">
          <h2 className="text-2xl font-bold text-white mb-4">Related</h2>
          <ul className="space-y-2 list-none p-0 m-0">
            {meta.related.map(({ title, href }) => (
              <li key={href}>
                <Link
                  href={href}
                  className="text-brand-400 hover:text-brand-300 transition-colors"
                >
                  → {title}
                </Link>
              </li>
            ))}
          </ul>
        </section>
      )}

      <div className="not-prose">
        <DocPrevNext />
      </div>
    </article>

    <aside className="hidden xl:block">
      <div className="sticky top-24 max-h-[calc(100vh-7rem)] overflow-y-auto pb-8">
        <DocToc items={toc} />
      </div>
    </aside>
    </div>
  )
}
