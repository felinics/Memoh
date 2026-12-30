import type * as Monaco from 'monaco-editor'
import { basenameOfPath } from '@memohai/core/sidebar'

export const MEMOH_LIGHT_THEME = 'memoh-light'
export const MEMOH_DARK_THEME = 'memoh-dark'

const FALLBACK_MONO_FONT =
  'ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace'

const EXTENSION_LANGUAGE_MAP: Record<string, string> = {
  ts: 'typescript',
  tsx: 'typescript',
  mts: 'typescript',
  cts: 'typescript',
  js: 'javascript',
  jsx: 'javascript',
  mjs: 'javascript',
  cjs: 'javascript',
  json: 'json',
  jsonc: 'json',
  json5: 'json',
  go: 'go',
  py: 'python',
  pyi: 'python',
  pyw: 'python',
  rs: 'rust',
  css: 'css',
  scss: 'scss',
  less: 'less',
  html: 'html',
  htm: 'html',
  vue: 'html',
  svelte: 'html',
  handlebars: 'handlebars',
  hbs: 'handlebars',
  md: 'markdown',
  markdown: 'markdown',
  mdx: 'mdx',
  yaml: 'yaml',
  yml: 'yaml',
  toml: 'ini',
  ini: 'ini',
  conf: 'ini',
  cfg: 'ini',
  properties: 'ini',
  env: 'ini',
  sh: 'shell',
  bash: 'shell',
  zsh: 'shell',
  fish: 'shell',
  ash: 'shell',
  sql: 'sql',
  xml: 'xml',
  plist: 'xml',
  xsl: 'xml',
  xslt: 'xml',
  svg: 'xml',
  dockerfile: 'dockerfile',
  java: 'java',
  kt: 'kotlin',
  kts: 'kotlin',
  swift: 'swift',
  c: 'c',
  h: 'c',
  cpp: 'cpp',
  cc: 'cpp',
  cxx: 'cpp',
  hpp: 'cpp',
  hh: 'cpp',
  hxx: 'cpp',
  cs: 'csharp',
  rb: 'ruby',
  php: 'php',
  r: 'r',
  lua: 'lua',
  pl: 'perl',
  pm: 'perl',
  scala: 'scala',
  sc: 'scala',
  dart: 'dart',
  ex: 'elixir',
  exs: 'elixir',
  clj: 'clojure',
  cljs: 'clojure',
  cljc: 'clojure',
  graphql: 'graphql',
  gql: 'graphql',
  proto: 'protobuf',
  tf: 'hcl',
  tfvars: 'hcl',
  hcl: 'hcl',
  ps1: 'powershell',
  psm1: 'powershell',
  bat: 'bat',
  cmd: 'bat',
  makefile: 'shell',
  prisma: 'graphql',
  razor: 'razor',
  cshtml: 'razor',
  pug: 'pug',
  jade: 'pug',
}

const EXACT_FILENAME_LANGUAGE_MAP: Record<string, string> = {
  dockerfile: 'dockerfile',
  makefile: 'shell',
  gnumakefile: 'shell',
  vagrantfile: 'ruby',
  gemfile: 'ruby',
  rakefile: 'ruby',
  '.gitignore': 'ini',
  '.gitattributes': 'ini',
  '.dockerignore': 'ini',
  '.editorconfig': 'ini',
  '.npmrc': 'ini',
  '.nvmrc': 'ini',
  '.prettierrc': 'json',
  '.eslintrc': 'json',
  '.babelrc': 'json',
}

export function inferMonacoLanguage(filePath: string): string {
  const filename = basenameOfPath(filePath).toLowerCase()
  if (!filename) return 'plaintext'

  const exactMatch = EXACT_FILENAME_LANGUAGE_MAP[filename]
  if (exactMatch) return exactMatch
  if (filename.startsWith('dockerfile.')) return 'dockerfile'
  if (filename === '.env' || filename.startsWith('.env.')) return 'ini'

  const dot = filename.lastIndexOf('.')
  if (dot <= 0 || dot === filename.length - 1) return 'plaintext'
  const ext = filename.slice(dot + 1)
  return EXTENSION_LANGUAGE_MAP[ext] ?? 'plaintext'
}

export function isHtmlFilePath(filePath: string): boolean {
  const filename = basenameOfPath(filePath).toLowerCase()
  const dot = filename.lastIndexOf('.')
  if (dot <= 0 || dot === filename.length - 1) return false
  const ext = filename.slice(dot + 1)
  return ext === 'html' || ext === 'htm'
}

export function readMonacoFontFamily(): string {
  if (typeof window === 'undefined' || typeof document === 'undefined') {
    return FALLBACK_MONO_FONT
  }
  const value = window
    .getComputedStyle(document.documentElement)
    .getPropertyValue('--ui-font-mono')
    .trim()
  return value || FALLBACK_MONO_FONT
}

let sharedColorCanvasCtx: CanvasRenderingContext2D | null | undefined

function getSharedColorCanvasCtx(): CanvasRenderingContext2D | null {
  if (sharedColorCanvasCtx !== undefined) return sharedColorCanvasCtx
  if (typeof document === 'undefined') return null
  const canvas = document.createElement('canvas')
  canvas.width = 1
  canvas.height = 1
  sharedColorCanvasCtx = canvas.getContext('2d', { willReadFrequently: true })
  return sharedColorCanvasCtx
}

function formatHexByte(byte: number): string {
  return Math.max(0, Math.min(255, Math.round(byte)))
    .toString(16)
    .padStart(2, '0')
}

function resolveCssTokenHex(
  probe: HTMLElement,
  ctx: CanvasRenderingContext2D,
  rootStyle: CSSStyleDeclaration,
  tokenName: string,
  includeAlpha = true,
): string | undefined {
  const raw = rootStyle.getPropertyValue(tokenName).trim()
  if (!raw) return undefined
  probe.style.color = ''
  probe.style.color = `var(${tokenName})`
  const computed = getComputedStyle(probe).color
  if (!computed) return undefined
  ctx.clearRect(0, 0, 1, 1)
  ctx.fillStyle = 'transparent'
  ctx.fillStyle = computed
  ctx.fillRect(0, 0, 1, 1)
  const [r = 0, g = 0, b = 0, a = 0] = ctx.getImageData(0, 0, 1, 1).data
  if (a === 0) return undefined
  const hex = `#${formatHexByte(r)}${formatHexByte(g)}${formatHexByte(b)}`
  return includeAlpha && a < 255 ? `${hex}${formatHexByte(a)}` : hex
}

function buildThemeColors(): Record<string, string> {
  if (typeof document === 'undefined' || typeof window === 'undefined') {
    return {}
  }
  const ctx = getSharedColorCanvasCtx()
  if (!ctx) return {}

  const root = document.documentElement
  const rootStyle = window.getComputedStyle(root)
  const probe = document.createElement('span')
  probe.style.cssText = 'position:fixed;left:-9999px;top:-9999px;pointer-events:none;'
  ;(document.body ?? root).appendChild(probe)

  try {
    const page = resolveCssTokenHex(probe, ctx, rootStyle, '--page', false)
    const surface = resolveCssTokenHex(probe, ctx, rootStyle, '--surface', false)
    const raised = resolveCssTokenHex(probe, ctx, rootStyle, '--raised', false) ?? surface
    const ink = resolveCssTokenHex(probe, ctx, rootStyle, '--ink', false)
    const ink2 = resolveCssTokenHex(probe, ctx, rootStyle, '--ink-2', false)
    const ink3 = resolveCssTokenHex(probe, ctx, rootStyle, '--ink-3', false)
    const line = resolveCssTokenHex(probe, ctx, rootStyle, '--line', true)
    const lineStrong = resolveCssTokenHex(probe, ctx, rootStyle, '--line-strong', true)
    const selected = resolveCssTokenHex(probe, ctx, rootStyle, '--selected', true)
    const hoverSoft = resolveCssTokenHex(probe, ctx, rootStyle, '--hover-soft', true)
    const accent = resolveCssTokenHex(probe, ctx, rootStyle, '--accent', false)
    const danger = resolveCssTokenHex(probe, ctx, rootStyle, '--danger', false)
    const warning = resolveCssTokenHex(probe, ctx, rootStyle, '--status-warning', false)

    const colors: Record<string, string> = {}
    const assign = (key: string, value: string | undefined) => {
      if (value) colors[key] = value
    }

    assign('editor.background', page)
    assign('editor.foreground', ink)
    assign('editorGutter.background', page)
    assign('editorLineNumber.foreground', ink3)
    assign('editorLineNumber.activeForeground', ink2 ?? ink)
    assign('editorCursor.foreground', accent ?? ink)
    assign('editor.lineHighlightBackground', hoverSoft ?? line)
    assign('editor.selectionBackground', selected)
    assign('editor.inactiveSelectionBackground', hoverSoft ?? selected)
    assign('editorIndentGuide.background1', line)
    assign('editorIndentGuide.activeBackground1', lineStrong)
    assign('editorWhitespace.foreground', lineStrong)
    assign('editorWidget.background', raised)
    assign('editorWidget.foreground', ink)
    assign('editorWidget.border', lineStrong)
    assign('input.background', surface)
    assign('input.foreground', ink)
    assign('input.border', lineStrong)
    assign('focusBorder', accent)
    assign('editorSuggestWidget.background', raised)
    assign('editorSuggestWidget.border', lineStrong)
    assign('editorSuggestWidget.selectedBackground', selected)
    assign('editorHoverWidget.background', raised)
    assign('editorHoverWidget.border', lineStrong)
    assign('editorBracketMatch.background', selected)
    assign('editorBracketMatch.border', lineStrong)
    assign('editorError.foreground', danger)
    assign('editorWarning.foreground', warning)
    assign('editorInfo.foreground', accent)
    assign('scrollbarSlider.background', line)
    assign('scrollbarSlider.hoverBackground', lineStrong)
    assign('scrollbarSlider.activeBackground', ink3)
    assign('editorStickyScroll.background', page)
    assign('editorStickyScrollHover.background', hoverSoft)
    return colors
  } finally {
    probe.remove()
  }
}

export function syncMemohMonacoThemes(
  monaco: typeof Monaco,
): typeof MEMOH_LIGHT_THEME | typeof MEMOH_DARK_THEME {
  const isDark =
    typeof document !== 'undefined' && document.documentElement.classList.contains('dark')
  const colors = buildThemeColors()

  if (isDark) {
    monaco.editor.defineTheme(MEMOH_LIGHT_THEME, {
      base: 'vs',
      inherit: true,
      rules: [],
      colors: {},
    })
    monaco.editor.defineTheme(MEMOH_DARK_THEME, {
      base: 'vs-dark',
      inherit: true,
      rules: [],
      colors,
    })
    monaco.editor.setTheme(MEMOH_DARK_THEME)
    return MEMOH_DARK_THEME
  }

  monaco.editor.defineTheme(MEMOH_DARK_THEME, {
    base: 'vs-dark',
    inherit: true,
    rules: [],
    colors: {},
  })
  monaco.editor.defineTheme(MEMOH_LIGHT_THEME, {
    base: 'vs',
    inherit: true,
    rules: [],
    colors,
  })
  monaco.editor.setTheme(MEMOH_LIGHT_THEME)
  return MEMOH_LIGHT_THEME
}

function buildMarkdownHeadingSymbols(
  model: Monaco.editor.ITextModel,
  monaco: typeof Monaco,
): Monaco.languages.DocumentSymbol[] {
  const lineCount = model.getLineCount()
  const headings: { level: number; name: string; line: number }[] = []
  let fenceChar = ''
  for (let i = 1; i <= lineCount; i += 1) {
    const text = model.getLineContent(i)
    const fence = /^\s*(`{3,}|~{3,})/.exec(text)
    if (fence) {
      const ch = (fence[1] ?? '')[0] ?? ''
      if (!fenceChar) fenceChar = ch
      else if (ch === fenceChar) fenceChar = ''
      continue
    }
    if (fenceChar) continue
    const headingMatch = /^(#{1,6})\s+(.*\S)\s*$/.exec(text)
    if (headingMatch) {
      headings.push({
        level: (headingMatch[1] ?? '').length,
        name: (headingMatch[2] ?? '').replace(/\s+#+\s*$/, ''),
        line: i,
      })
    }
  }

  const symbols: Monaco.languages.DocumentSymbol[] = headings.map((heading, idx) => {
    let endLine = lineCount
    for (let j = idx + 1; j < headings.length; j += 1) {
      const next = headings[j]
      if (next && next.level <= heading.level) {
        endLine = Math.max(heading.line, next.line - 1)
        break
      }
    }
    return {
      name: heading.name || '#',
      detail: '',
      kind: monaco.languages.SymbolKind.String,
      tags: [],
      range: {
        startLineNumber: heading.line,
        startColumn: 1,
        endLineNumber: endLine,
        endColumn: model.getLineMaxColumn(endLine),
      },
      selectionRange: {
        startLineNumber: heading.line,
        startColumn: 1,
        endLineNumber: heading.line,
        endColumn: model.getLineMaxColumn(heading.line),
      },
      children: [],
    }
  })

  const roots: Monaco.languages.DocumentSymbol[] = []
  const stack: { level: number; sym: Monaco.languages.DocumentSymbol }[] = []
  symbols.forEach((sym, idx) => {
    const level = headings[idx]?.level ?? 1
    while (stack.length > 0 && (stack[stack.length - 1]?.level ?? 0) >= level) {
      stack.pop()
    }
    const parent = stack[stack.length - 1]
    if (parent?.sym.children) {
      parent.sym.children.push(sym)
    } else {
      roots.push(sym)
    }
    stack.push({ level, sym })
  })
  return roots
}

let defaultsConfigured = false

function configureMonacoDefaults(monaco: typeof Monaco): void {
  if (defaultsConfigured) return
  defaultsConfigured = true

  monaco.languages.typescript.typescriptDefaults.setCompilerOptions({
    ...monaco.languages.typescript.typescriptDefaults.getCompilerOptions(),
    allowNonTsExtensions: true,
    allowJs: true,
    jsx: monaco.languages.typescript.JsxEmit.ReactJSX,
    target: monaco.languages.typescript.ScriptTarget.ESNext,
    moduleResolution: monaco.languages.typescript.ModuleResolutionKind.NodeJs,
  })
  monaco.languages.typescript.typescriptDefaults.setDiagnosticsOptions({
    noSemanticValidation: true,
    noSyntaxValidation: false,
  })

  monaco.languages.typescript.javascriptDefaults.setCompilerOptions({
    ...monaco.languages.typescript.javascriptDefaults.getCompilerOptions(),
    allowNonTsExtensions: true,
    allowJs: true,
    jsx: monaco.languages.typescript.JsxEmit.ReactJSX,
    target: monaco.languages.typescript.ScriptTarget.ESNext,
    moduleResolution: monaco.languages.typescript.ModuleResolutionKind.NodeJs,
  })
  monaco.languages.typescript.javascriptDefaults.setDiagnosticsOptions({
    noSemanticValidation: true,
    noSyntaxValidation: false,
  })

  monaco.languages.registerDocumentSymbolProvider('markdown', {
    displayName: 'Markdown headings',
    provideDocumentSymbols: (model) => buildMarkdownHeadingSymbols(model, monaco),
  })
}

function installMonacoEnvironment(): void {
  const globalTarget = globalThis as { MonacoEnvironment?: Monaco.Environment }
  if (globalTarget.MonacoEnvironment?.getWorker) return

  globalTarget.MonacoEnvironment = {
    ...globalTarget.MonacoEnvironment,
    async getWorker(_workerId: string, label: string): Promise<Worker> {
      switch (label) {
        case 'json': {
          const { default: JsonWorker } = await import(
            'monaco-editor/esm/vs/language/json/json.worker?worker'
          )
          return new JsonWorker()
        }
        case 'css':
        case 'scss':
        case 'less': {
          const { default: CssWorker } = await import(
            'monaco-editor/esm/vs/language/css/css.worker?worker'
          )
          return new CssWorker()
        }
        case 'html':
        case 'handlebars':
        case 'razor': {
          const { default: HtmlWorker } = await import(
            'monaco-editor/esm/vs/language/html/html.worker?worker'
          )
          return new HtmlWorker()
        }
        case 'typescript':
        case 'javascript': {
          const { default: TsWorker } = await import(
            'monaco-editor/esm/vs/language/typescript/ts.worker?worker'
          )
          return new TsWorker()
        }
        default: {
          const { default: EditorWorker } = await import(
            'monaco-editor/esm/vs/editor/editor.worker?worker'
          )
          return new EditorWorker()
        }
      }
    },
  }
}

let monacoLoadPromise: Promise<typeof Monaco> | null = null

export function loadMonaco(): Promise<typeof Monaco> {
  if (!monacoLoadPromise) {
    installMonacoEnvironment()
    monacoLoadPromise = import('monaco-editor')
      .then((monaco) => {
        configureMonacoDefaults(monaco)
        syncMemohMonacoThemes(monaco)
        return monaco
      })
      .catch((error: unknown) => {
        monacoLoadPromise = null
        throw error
      })
  }
  return monacoLoadPromise
}
