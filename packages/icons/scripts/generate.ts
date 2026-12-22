import fs from 'node:fs'
import path from 'node:path'
import { manifest } from './manifest'

const ROOT = path.resolve(import.meta.dirname, '..')
const ICONS_DIR = path.resolve(ROOT, 'icons')
const SRC_ICONS_DIR = path.resolve(ROOT, 'src/icons')
const INDEX_FILE = path.resolve(ROOT, 'src/index.ts')

// ---------------------------------------------------------------------------
// SVG → React JSX helpers
// ---------------------------------------------------------------------------

const STRIP_ATTRS = new Set(['p-id', 'xmlns:xlink', 'xml:space'])

const SVG_ATTR_TO_JSX: Record<string, string> = {
  'class': 'className',
  'clip-path': 'clipPath',
  'clip-rule': 'clipRule',
  'color-interpolation': 'colorInterpolation',
  'color-interpolation-filters': 'colorInterpolationFilters',
  'fill-opacity': 'fillOpacity',
  'fill-rule': 'fillRule',
  'flood-color': 'floodColor',
  'flood-opacity': 'floodOpacity',
  'font-family': 'fontFamily',
  'font-size': 'fontSize',
  'font-weight': 'fontWeight',
  'letter-spacing': 'letterSpacing',
  'marker-end': 'markerEnd',
  'marker-mid': 'markerMid',
  'marker-start': 'markerStart',
  'mask-type': 'maskType',
  'paint-order': 'paintOrder',
  'shape-rendering': 'shapeRendering',
  'stop-color': 'stopColor',
  'stop-opacity': 'stopOpacity',
  'stroke-dasharray': 'strokeDasharray',
  'stroke-dashoffset': 'strokeDashoffset',
  'stroke-linecap': 'strokeLinecap',
  'stroke-linejoin': 'strokeLinejoin',
  'stroke-miterlimit': 'strokeMiterlimit',
  'stroke-opacity': 'strokeOpacity',
  'stroke-width': 'strokeWidth',
  'text-anchor': 'textAnchor',
  'vector-effect': 'vectorEffect',
  'word-spacing': 'wordSpacing',
  'xlink:href': 'href',
}

const PRESENTATION_STYLE_PROPS = new Set([
  'fill',
  'fill-opacity',
  'fill-rule',
  'stroke',
  'stroke-width',
  'stroke-opacity',
  'stroke-linecap',
  'stroke-linejoin',
  'stroke-miterlimit',
  'opacity',
  'clip-rule',
])

function toPascalCase(str: string): string {
  return str
    .split('-')
    .map(s => s.charAt(0).toUpperCase() + s.slice(1))
    .join('')
}

function toCamelCase(str: string): string {
  return str.replace(/-([a-z])/g, (_, ch: string) => ch.toUpperCase())
}

function extractSvgAttrs(svg: string): {
  viewBox: string
  innerContent: string
  fillAttr: string | null
  fillRuleAttr: string | null
} {
  const openTag = svg.match(/<svg[^>]*>/)?.[0] ?? ''
  const viewBox = openTag.match(/viewBox="([^"]+)"/)?.[1] ?? '0 0 24 24'

  const fillMatch = openTag.match(/\sfill="([^"]+)"/)
  const fillAttr = fillMatch?.[1] === 'currentColor' || fillMatch?.[1] === 'none'
    ? fillMatch[1]
    : null

  const fillRuleMatch = openTag.match(/\sfill-rule="([^"]+)"/)
  const fillRuleAttr = fillRuleMatch?.[1] ?? null

  const innerMatch = svg.match(/<svg[^>]*>([\s\S]*)<\/svg>/)
  let innerContent = innerMatch?.[1]?.trim() ?? ''

  // Strip XML/HTML comments and <title> elements (not valid/needed in JSX body).
  innerContent = innerContent.replace(/<!--[\s\S]*?-->\s*/g, '')
  innerContent = innerContent.replace(/<title>[^<]*<\/title>\s*/g, '')

  return { viewBox, innerContent: innerContent.trim(), fillAttr, fillRuleAttr }
}

function convertInlineStyles(content: string): string {
  return content.replace(/(?<=[\s<])style="([^"]*)"/g, (_match, rawStyle: string) => {
    const declarations = rawStyle
      .split(';')
      .map(part => part.trim())
      .filter(Boolean)
      .map((decl) => {
        const idx = decl.indexOf(':')
        if (idx === -1) return null
        const prop = decl.slice(0, idx).trim().toLowerCase()
        const val = decl.slice(idx + 1).trim()
        return [prop, val] as const
      })
      .filter((entry): entry is readonly [string, string] => entry !== null)

    if (declarations.length === 0) return ''

    const svgAttrs: string[] = []
    const remainingStyles: string[] = []

    for (const [prop, val] of declarations) {
      if (PRESENTATION_STYLE_PROPS.has(prop)) {
        const jsxName = SVG_ATTR_TO_JSX[prop] ?? toCamelCase(prop)
        svgAttrs.push(`${jsxName}="${val}"`)
      } else {
        const camelProp = toCamelCase(prop)
        remainingStyles.push(`${camelProp}: '${val.replace(/'/g, "\\'")}'`)
      }
    }

    const parts = [...svgAttrs]
    if (remainingStyles.length > 0) {
      parts.push(`style={{ ${remainingStyles.join(', ')} }}`)
    }
    return parts.join(' ')
  })
}

function convertSvgAttrsToJsx(content: string): string {
  let out = convertInlineStyles(content)

  // Strip non-standard attributes like iconfont's p-id or xmlns:xlink.
  out = out.replace(
    /\s([a-zA-Z][a-zA-Z0-9:-]*)="[^"]*"/g,
    (match, attr: string) => {
      if (STRIP_ATTRS.has(attr)) return ''
      if (attr.startsWith('aria-') || attr.startsWith('data-')) return match
      const mapped = SVG_ATTR_TO_JSX[attr]
      if (mapped) {
        return match.replace(` ${attr}=`, ` ${mapped}=`)
      }
      if (attr.includes('-')) {
        return match.replace(` ${attr}=`, ` ${toCamelCase(attr)}=`)
      }
      return match
    },
  )

  return out
}

// Collect all standalone `id="X"` attributes declared inside the SVG inner content.
function collectIds(innerContent: string): Set<string> {
  const ids = new Set<string>()
  for (const m of innerContent.matchAll(/(?<=[\s<])id="([^"]+)"/g)) {
    if (m[1]) ids.add(m[1])
  }
  return ids
}

// Scope all internal id declarations and references using React's `useId()`
// so rendering multiple instances of the same gradient icon never collides.
function scopeIdsForJsx(innerContent: string, ids: Set<string>): string {
  const escapeRe = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
  let out = innerContent

  for (const id of ids) {
    const idRe = escapeRe(id)

    // 1. id="X" → id={`${uid}-X`}
    out = out.replace(
      new RegExp(`(?<=[\\s<])id="${idRe}"`, 'g'),
      `id={\`\${uid}-${id}\`}`,
    )

    // 2. attr="…url(#X)…" → attr={`…url(#${uid}-X)…`}
    out = out.replace(
      new RegExp(
        `(?<=[\\s<])([a-zA-Z][a-zA-Z0-9]*)="([^"]*url\\(#${idRe}\\)[^"]*)"`,
        'g',
      ),
      (_match, attr: string, value: string) => {
        const bound = value.replace(
          new RegExp(`url\\(#${idRe}\\)`, 'g'),
          `url(#\${uid}-${id})`,
        )
        return `${attr}={\`${bound}\`}`
      },
    )

    // 3. href="#X" → href={`#${uid}-X`}
    out = out.replace(
      new RegExp(`(?<=[\\s<])href="#${idRe}"`, 'g'),
      `href={\`#\${uid}-${id}\`}`,
    )
  }

  return out
}

function generateReactComponent(
  componentName: string,
  viewBox: string,
  innerContent: string,
  fillAttr: string | null,
  fillRuleAttr: string | null,
): string {
  const jsxInner = convertSvgAttrsToJsx(innerContent)
  const ids = collectIds(jsxInner)
  const hasIds = ids.size > 0
  const body = hasIds ? scopeIdsForJsx(jsxInner, ids) : jsxInner

  const svgAttrLines = [
    'xmlns="http://www.w3.org/2000/svg"',
    'width={width ?? size}',
    'height={height ?? size}',
    `viewBox="${viewBox}"`,
  ]
  if (fillAttr) svgAttrLines.push(`fill="${fillAttr}"`)
  if (fillRuleAttr) svgAttrLines.push(`fillRule="${fillRuleAttr}"`)
  svgAttrLines.push('{...props}')

  const imports = [
    ...(hasIds ? ["import { useId } from 'react'"] : []),
    "import type { IconProps } from '../types'",
  ].join('\n')

  const uidLine = hasIds ? '  const uid = useId()\n' : ''

  return `${imports}

export function ${componentName}({ size = '1em', width, height, ...props }: IconProps) {
${uidLine}  return (
    <svg
      ${svgAttrLines.join('\n      ')}
    >
      ${body}
    </svg>
  )
}
`
}

// ---------------------------------------------------------------------------
// Main
// ---------------------------------------------------------------------------

console.log('🎨 @memohai/icon React 19 generator\n')

fs.mkdirSync(SRC_ICONS_DIR, { recursive: true })

// Clean legacy .vue icon components if any exist.
let removedLegacy = 0
for (const fname of fs.readdirSync(SRC_ICONS_DIR)) {
  if (fname.endsWith('.vue')) {
    fs.unlinkSync(path.join(SRC_ICONS_DIR, fname))
    removedLegacy++
  }
}

const exports: string[] = []
const knownComponents = new Set<string>()
let generated = 0
let missing = 0

for (const file of manifest) {
  const svgPath = path.join(ICONS_DIR, `${file}.svg`)

  if (!fs.existsSync(svgPath)) {
    console.warn(`   ⚠ SVG not found: ${file}.svg (skipping)`)
    missing++
    continue
  }

  const svg = fs.readFileSync(svgPath, 'utf-8').trim()
  const { viewBox, innerContent, fillAttr, fillRuleAttr } = extractSvgAttrs(svg)

  if (!innerContent) {
    console.warn(`   ⚠ Empty SVG content: ${file}.svg (skipping)`)
    missing++
    continue
  }

  const componentName = toPascalCase(file)
  const tsxContent = generateReactComponent(
    componentName,
    viewBox,
    innerContent,
    fillAttr,
    fillRuleAttr,
  )
  const outPath = path.join(SRC_ICONS_DIR, `${componentName}.tsx`)

  fs.writeFileSync(outPath, tsxContent)
  exports.push(`export { ${componentName} } from './icons/${componentName}'`)
  knownComponents.add(componentName)
  generated++
}

// Preserve any hand-authored React icon components in src/icons/ not listed in manifest.
const orphanExports: string[] = []
for (const fname of fs.readdirSync(SRC_ICONS_DIR)) {
  if (!fname.endsWith('.tsx')) continue
  const componentName = fname.replace(/\.tsx$/, '')
  if (knownComponents.has(componentName)) continue
  orphanExports.push(`export { ${componentName} } from './icons/${componentName}'`)
}

const allExports = [...exports, ...orphanExports].sort()
const indexContent = [
  "export type { IconProps } from './types'",
  ...allExports,
].join('\n') + '\n'

fs.writeFileSync(INDEX_FILE, indexContent)

console.log(`   ✅ Generated: ${generated}, Missing: ${missing}`)
if (removedLegacy > 0) {
  console.log(`   🧹 Removed ${removedLegacy} legacy .vue component(s)`)
}
if (orphanExports.length) {
  console.log(`   📌 Preserved ${orphanExports.length} hand-authored icon(s) not in manifest`)
}
console.log(`   📄 Index: ${allExports.length} icon exports written to src/index.ts`)
console.log('\n✨ Done!\n')
