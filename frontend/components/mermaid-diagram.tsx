'use client'

import React, { useEffect, useId, useState } from 'react'

let mermaidInitialized = false

export default function MermaidDiagram({ chart }: { chart: string }) {
  const rawId = useId()
  const safeId = `mermaid-${rawId.replace(/[^a-zA-Z0-9_-]/g, '')}`
  const [svg, setSvg] = useState<string | null>(null)
  const [failed, setFailed] = useState(false)

  useEffect(() => {
    let cancelled = false

    async function renderChart() {
      try {
        const mod = await import('mermaid')
        const mermaid = mod.default
        if (!mermaidInitialized) {
          mermaid.initialize({
            startOnLoad: false,
            theme: 'base',
            securityLevel: 'loose',
            fontFamily: 'var(--font-sans), ui-sans-serif, system-ui, sans-serif',
            themeVariables: {
              darkMode: true,
              background: '#23211e',
              primaryColor: '#2d2a26',
              primaryTextColor: '#f7f5f0',
              primaryBorderColor: '#f29e0c',
              lineColor: '#77715f',
              secondaryColor: '#23211e',
              secondaryTextColor: '#d9d4c7',
              secondaryBorderColor: '#403c36',
              tertiaryColor: '#1a1917',
              tertiaryTextColor: '#bdb6a6',
              tertiaryBorderColor: '#403c36',
              clusterBkg: '#1f1d1a',
              clusterBorder: '#403c36',
              edgeLabelBackground: '#23211e',
              actorBkg: '#2d2a26',
              actorBorder: '#f29e0c',
              actorTextColor: '#f7f5f0',
              actorLineColor: '#57524a',
              signalColor: '#bdb6a6',
              signalTextColor: '#f7f5f0',
              noteBkgColor: '#2d2a26',
              noteTextColor: '#d9d4c7',
              noteBorderColor: '#3b82f6',
            },
          })
          mermaidInitialized = true
        }

        const { svg: rendered } = await mermaid.render(safeId, chart.trim())
        if (!cancelled) {
          setSvg(rendered)
          setFailed(false)
        }
      } catch (err) {
        console.error('Mermaid render error:', err)
        if (!cancelled) {
          setFailed(true)
        }
      }
    }

    renderChart()
    return () => {
      cancelled = true
    }
  }, [chart, safeId])

  if (failed) {
    return (
      <pre className="not-prose my-6 p-4 bg-surface-900 border border-surface-800 rounded-xl overflow-x-auto text-xs text-muted-300 font-mono">
        <code>{chart}</code>
      </pre>
    )
  }

  if (!svg) {
    return (
      <div className="not-prose my-6 p-6 bg-surface-900/50 border border-surface-800 rounded-2xl text-xs text-muted-500 font-mono text-center">
        Rendering diagram…
      </div>
    )
  }

  return (
    <div
      className="not-prose my-6 p-4 sm:p-6 bg-surface-900/50 border border-surface-800 rounded-2xl overflow-x-auto flex justify-center [&_svg]:max-w-full [&_svg]:h-auto"
      dangerouslySetInnerHTML={{ __html: svg }}
    />
  )
}
