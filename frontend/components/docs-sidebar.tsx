'use client'

import Link from 'next/link'
import { usePathname } from 'next/navigation'
import { ChevronDown, Menu, X } from 'lucide-react'
import { useEffect, useState } from 'react'

import { docCategories } from '@/lib/docs-config'

function categoryOf(pathname: string) {
  return docCategories.find((c) => c.items.some((i) => i.href === pathname))?.title
}

function SidebarNav({
  pathname,
  expanded,
  toggle,
  onNavigate,
}: {
  pathname: string
  expanded: string[]
  toggle: (title: string) => void
  onNavigate?: () => void
}) {
  const isActive = (href: string) => pathname === href

  return (
    <>
      <nav className="space-y-4">
        {docCategories.map((category) => (
          <div key={category.title}>
            <button
              onClick={() => toggle(category.title)}
              aria-expanded={expanded.includes(category.title)}
              className="w-full flex items-center justify-between px-3 py-2 text-sm font-medium text-muted-300 hover:text-white transition-colors"
            >
              {category.title}
              <ChevronDown
                className={`w-4 h-4 transition-transform ${expanded.includes(category.title) ? 'rotate-180' : ''
                  }`}
              />
            </button>

            {/* Collapsed sections stay in the HTML, only hidden: crawlers do not
                click, so links rendered on expand are links they never see. */}
            <div hidden={!expanded.includes(category.title)} className="ml-2 space-y-1 mt-2">
              {category.items.map((item) => (
                <Link
                  key={item.href}
                  href={item.href}
                  onClick={onNavigate}
                  className={`block px-3 py-2 rounded text-sm transition-colors ${isActive(item.href)
                      ? 'bg-brand-600/20 text-brand-400 font-medium'
                      : 'text-muted-400 hover:text-muted-200 hover:bg-surface-800/50'
                    }`}
                >
                  {item.title}
                </Link>
              ))}
            </div>
          </div>
        ))}
      </nav>
    </>
  )
}

export default function DocsSidebar() {
  const pathname = usePathname()
  const [expanded, setExpanded] = useState<string[]>(() => {
    const current = categoryOf(pathname)
    return current && current !== 'Getting Started' ? ['Getting Started', current] : ['Getting Started']
  })
  const [open, setOpen] = useState(false)

  const toggle = (title: string) => {
    setExpanded((prev) =>
      prev.includes(title)
        ? prev.filter((t) => t !== title)
        : [...prev, title]
    )
  }

  // Close the mobile drawer when the route changes. Done during render (the
  // React "adjust state when a prop changes" pattern), not in an effect, so the
  // new page never paints with the drawer still open.
  const [drawerPath, setDrawerPath] = useState(pathname)
  if (drawerPath !== pathname) {
    setDrawerPath(pathname)
    setOpen(false)
    const current = categoryOf(pathname)
    if (current && !expanded.includes(current)) setExpanded([...expanded, current])
  }

  useEffect(() => {
    document.body.style.overflow = open ? 'hidden' : ''
    return () => {
      document.body.style.overflow = ''
    }
  }, [open])

  return (
    <>
      {/* Desktop sidebar */}
      <aside className="hidden lg:block w-64 bg-surface-900/50 border-r border-surface-800 px-4 py-8 sticky top-16 h-[calc(100vh-4rem)] overflow-y-auto flex-shrink-0">
        <SidebarNav pathname={pathname} expanded={expanded} toggle={toggle} />
      </aside>

      {/* Mobile docs sub-bar (sits below global Navbar) */}
      <div className="lg:hidden sticky top-16 z-30 flex items-center justify-between px-4 h-12 bg-surface-950/90 backdrop-blur-md border-b border-surface-800">
        <span className="text-xs font-semibold text-muted-400 uppercase tracking-wider">
          Documentation
        </span>
        <button
          type="button"
          onClick={() => setOpen(true)}
          aria-label="Open documentation menu"
          className="flex items-center gap-2 px-3 py-1.5 rounded-md text-sm text-muted-300 hover:text-white hover:bg-surface-800 transition-colors border border-surface-700"
        >
          <Menu className="w-4 h-4" />
          Menu
        </button>
      </div>

      {/* Mobile drawer */}
      {open && (
        <div
          className="lg:hidden fixed inset-0 z-50 bg-surface-950/70 backdrop-blur-sm"
          onClick={() => setOpen(false)}
        >
          <aside
            className="absolute top-0 left-0 h-full w-[85%] max-w-xs bg-surface-950 border-r border-surface-800 p-6 overflow-y-auto"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="flex items-center justify-between mb-6">
              <span className="text-sm font-semibold text-muted-400 uppercase tracking-wider">
                Navigation
              </span>
              <button
                type="button"
                onClick={() => setOpen(false)}
                aria-label="Close menu"
                className="p-1.5 rounded-md text-muted-400 hover:text-white hover:bg-surface-800 transition-colors"
              >
                <X className="w-5 h-5" />
              </button>
            </div>
            <SidebarNav
              pathname={pathname}
              expanded={expanded}
              toggle={toggle}
              onNavigate={() => setOpen(false)}
            />
          </aside>
        </div>
      )}
    </>
  )
}
