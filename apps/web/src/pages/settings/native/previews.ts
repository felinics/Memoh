import { useEffect, useState } from 'react'
import { CODE_PREVIEW_SAMPLE, tokenStyle, useShikiPreview } from '../appearance/appearance-previews'

export function useCodePreview(theme: string) {
  const { activeResult, fgColor, bgColor } = useShikiPreview(theme)
  if (!activeResult) return {
    lines: CODE_PREVIEW_SAMPLE.split('\n').map(text => [{ text }]),
  }
  return {
    background: bgColor,
    foreground: fgColor,
    lines: activeResult.tokens.map(line => line.map((token) => {
      const style = tokenStyle(token)
      return {
        text: token.content,
        color: style.color,
        italic: style.fontStyle === 'italic',
        bold: style.fontWeight === 'bold',
        underline: style.textDecoration === 'underline',
      }
    })),
  }
}

// Mermaid produces SVG with embedded CSS. Rasterize that one illustration
// where its fonts and CSS are available instead of reimplementing its themes.
async function rasterize(svg: string) {
  const element = new DOMParser().parseFromString(svg, 'image/svg+xml').documentElement
  if (!(element instanceof SVGSVGElement)) throw new Error('Expected a Mermaid SVG')
  const { width, height } = element.viewBox.baseVal
  const canvas = document.createElement('canvas')
  canvas.width = 960
  canvas.height = Math.round(canvas.width * height / width)
  element.setAttribute('width', String(canvas.width))
  element.setAttribute('height', String(canvas.height))
  const image = new Image()
  image.src = 'data:image/svg+xml;charset=utf-8,' + encodeURIComponent(new XMLSerializer().serializeToString(element))
  await image.decode()
  const context = canvas.getContext('2d')
  if (!context) throw new Error('Image canvas unavailable')
  context.drawImage(image, 0, 0, canvas.width, canvas.height)
  return canvas.toDataURL('image/png').split(',')[1]
}

export function useDiagramImage(svg: string | null | undefined) {
  const [image, setImage] = useState<{ svg: string; png: string | null }>()
  useEffect(() => {
    if (!svg) return
    let current = true
    void rasterize(svg).then((png) => {
      if (current) setImage({ svg, png })
    }).catch((error: unknown) => {
      console.warn('Cannot prepare Mermaid preview', error)
      if (current) setImage({ svg, png: null })
    })
    return () => { current = false }
  }, [svg])
  if (svg === null) return null
  return image && image.svg === svg ? image.png : undefined
}
