'use client'

import { usePathname } from 'next/navigation'

/**
 * Navbar inner row. On /docs it spans the full width so the logo lines up
 * with the docs sidebar; everywhere else it stays in the centred 7xl column.
 */
export default function NavContainer({ children }: { children: React.ReactNode }) {
  const pathname = usePathname()
  const isDocs = pathname === '/docs' || pathname?.startsWith('/docs/')
  return (
    <div
      className={`${isDocs ? 'px-4 sm:px-6 lg:px-8' : 'max-w-7xl mx-auto px-4 sm:px-6'} h-16 flex items-center justify-between`}
    >
      {children}
    </div>
  )
}
