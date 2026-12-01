'use client'

import { useEffect, useState } from 'react'

export interface TocItem {
  id: string
  text: string
  depth: 2 | 3
}

/** "On this page" list. Highlights the section currently at the top of the viewport. */
export default function DocToc({ items }: { items: TocItem[] }) {
  const [active, setActive] = useState<string | null>(items[0]?.id ?? null)

  useEffect(() => {
    const headings = items
      .map((item) => document.getElementById(item.id))
      .filter((el): el is HTMLElement => el !== null)
    if (headings.length === 0) return

    const onScroll = () => {
      // The last heading that has scrolled past the top band is the current section.
      let current = headings[0].id
      for (const h of headings) {
        if (h.getBoundingClientRect().top <= 120) current = h.id
        else break
      }
      setActive(current)
    }
    onScroll()
    window.addEventListener('scroll', onScroll, { passive: true })
    return () => window.removeEventListener('scroll', onScroll)
  }, [items])

  if (items.length < 2) return null

  return (
    <nav aria-label="On this page" className="text-sm">
      <p className="text-white font-medium mb-3">On this page</p>
      <ul className="space-y-2 border-l border-surface-800">
        {items.map((item) => {
          const isActive = item.id === active
          return (
            <li key={item.id}>
              <a
                href={`#${item.id}`}
                className={`-ml-px block border-l py-0.5 transition-colors ${
                  item.depth === 3 ? 'pl-6' : 'pl-3'
                } ${
                  isActive
                    ? 'border-brand-400 text-brand-300'
                    : 'border-transparent text-muted-400 hover:text-white'
                }`}
              >
                {item.text}
              </a>
            </li>
          )
        })}
      </ul>
    </nav>
  )
}
