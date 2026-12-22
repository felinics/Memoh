import { code, type HighlightResult, type ThemeInput } from '@streamdown/code'
import { useEffect, useId, useState, type CSSProperties } from 'react'
import { applyMermaidThemeToSource, type MermaidTheme } from '@/data'

export const CODE_PREVIEW_SAMPLE = `function greet(name: string) {
  return \`Hi, \${name}\`
}`

const MERMAID_PREVIEW_SOURCE = `pie
  title Theme palette
  "Chat" : 38
  "Memory" : 27
  "Tools" : 20
  "Skills" : 15`

export function useMermaidPreview(theme: MermaidTheme, resolved: Exclude<MermaidTheme, 'auto'>) {
  const baseId = useId()
  const [preview, setPreview] = useState<{ theme: string; resolved: string; svg: string | null }>()
  useEffect(() => {
    let cancelled = false
    const source = applyMermaidThemeToSource(MERMAID_PREVIEW_SOURCE, theme)
    const id = `mermaid-preview-${baseId.replace(/[^a-zA-Z0-9_-]/g, '')}-${Date.now()}`
    void import('@streamdown/mermaid')
      .then(async ({ mermaid }) => {
        if (cancelled) return
        const { svg } = await mermaid.getMermaid({ theme: resolved }).render(id, source)
        if (!cancelled) setPreview({ theme, resolved, svg })
      })
      .catch(() => {
        if (!cancelled) setPreview({ theme, resolved, svg: null })
      })
    return () => { cancelled = true }
  }, [baseId, resolved, theme])

  return preview?.theme === theme && preview.resolved === resolved ? preview.svg : undefined
}

function extractPrimaryCssValue(raw: string | undefined): string | undefined {
  if (!raw) return undefined
  const first = raw.split(';')[0]?.trim()
  return first || undefined
}

export function tokenStyle(token: HighlightResult['tokens'][number][number]): CSSProperties {
  const htmlStyle = token.htmlStyle
  const style: CSSProperties = {}
  if (htmlStyle && typeof htmlStyle === 'object') {
    const color = htmlStyle.color
    if (typeof color === 'string') style.color = color
    const fontStyle = htmlStyle['font-style']
    if (typeof fontStyle === 'string') style.fontStyle = fontStyle
    const fontWeight = htmlStyle['font-weight']
    if (typeof fontWeight === 'string') style.fontWeight = fontWeight
    const textDecoration = htmlStyle['text-decoration']
    if (typeof textDecoration === 'string') style.textDecoration = textDecoration
  } else if (token.color) {
    style.color = token.color
  }
  return style
}

export function useShikiPreview(themeId: string) {
  const [highlighted, setHighlighted] = useState<{
    readonly themeId: string
    readonly result: HighlightResult
  } | null>(null)

  useEffect(() => {
    let cancelled = false
    const theme = themeId as ThemeInput
    const syncResult = code.highlight(
      {
        code: CODE_PREVIEW_SAMPLE,
        language: 'typescript',
        themes: [theme, theme],
      },
      (asyncResult) => {
        if (!cancelled) {
          setHighlighted({ themeId, result: asyncResult })
        }
      },
    )
    if (syncResult) {
      queueMicrotask(() => {
        if (!cancelled) {
          setHighlighted({ themeId, result: syncResult })
        }
      })
    }
    return () => {
      cancelled = true
    }
  }, [themeId])

  const activeResult = highlighted?.themeId === themeId ? highlighted.result : null
  const bgColor = extractPrimaryCssValue(activeResult?.bg)
  const fgColor = extractPrimaryCssValue(activeResult?.fg)

  return { activeResult, bgColor, fgColor }
}
