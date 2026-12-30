import {
  Dialog,
  DialogBody,
  DialogContent,
  DialogHeader,
  DialogTitle,
  ScrollArea,
  SearchableSelect,
  Select,
  SettingsRow,
  useUiTarget,
  SettingsSection,
  Switch,
  cn,
} from '@memohai/ui'
import { useEffect, useRef } from 'react'
import type { MermaidTheme } from '@/data'
import { useMessages } from '@/infra/i18n'
import { CODE_PREVIEW_SAMPLE, tokenStyle, useMermaidPreview, useShikiPreview } from './appearance-previews'
import { useAdvancedAppearance } from './useAdvancedAppearance'

function MermaidThemePreview({
  theme,
  resolvedTheme,
}: {
  readonly theme: MermaidTheme
  readonly resolvedTheme: Exclude<MermaidTheme, 'auto'>
}) {
  const containerRef = useRef<HTMLDivElement>(null)
  const svg = useMermaidPreview(theme, resolvedTheme)

  useEffect(() => {
    const container = containerRef.current
    if (!container) return
    if (!svg) {
      container.replaceChildren()
      return
    }
    const element = new DOMParser().parseFromString(svg, 'image/svg+xml').documentElement
    if (element.nodeName.toLowerCase() === 'svg') {
      container.replaceChildren(document.importNode(element, true))
    }
  }, [svg])

  return (
    <div
      ref={containerRef}
      className="flex w-full max-w-md items-center justify-center [&_svg]:h-auto [&_svg]:max-h-[12rem] [&_svg]:max-w-full"
    />
  )
}

function ShikiCodePreview({
  themeId,
  fontFamily,
}: {
  readonly themeId: string
  readonly fontFamily: string
}) {
  const { activeResult, bgColor, fgColor } = useShikiPreview(themeId)

  return (
    <div className="overflow-hidden rounded-inset bg-inset">
      <ScrollArea orientation="horizontal">
        <pre
          style={{
            fontFamily,
            backgroundColor: bgColor,
            color: fgColor,
          }}
          className="m-0 min-w-full w-max px-3 py-2.5 text-[12px] leading-[1.6] bg-code text-ink"
        >
          <code>
            {activeResult
              ? activeResult.tokens.map((line, lineIdx) => (
                  <span key={lineIdx} className="block">
                    {line.length === 0 ? '\n' : null}
                    {line.map((token, tokenIdx) => (
                      <span key={tokenIdx} style={tokenStyle(token)}>
                        {token.content}
                      </span>
                    ))}
                  </span>
                ))
              : CODE_PREVIEW_SAMPLE}
          </code>
        </pre>
      </ScrollArea>
    </div>
  )
}

export interface AppearanceAdvancedDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
}

export function AppearanceAdvancedDialog({
  open,
  onOpenChange,
}: AppearanceAdvancedDialogProps) {
  const m = useMessages()
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="xl" showClose>
        <DialogHeader className="pr-8">
          <DialogTitle>{m.settings_appearance_advanced()}</DialogTitle>
        </DialogHeader>

        <DialogBody className="pb-1">
          <AppearanceAdvancedContent />
        </DialogBody>
      </DialogContent>
    </Dialog>
  )
}

export function AppearanceAdvancedContent() {
  const m = useMessages()
  const { ref: highlightRef, targetProps: highlightProps } = useUiTarget('settings.general.highlight', { absolute: true })
  const { ref: mermaidRef, targetProps: mermaidProps } = useUiTarget('settings.general.mermaid', { absolute: true })
  const {
    examples, light, dark, mermaid, previewFontFamily, resolvedMermaidTheme, mermaidPolarityMismatch,
  } = useAdvancedAppearance()

  return (
    <div className="space-y-6">
      <SettingsSection cardClassName="inset-ring-0 bg-inset">
        <SettingsRow
          target="settings.general.examples"
          label={examples.label}
          description={examples.description}
        >
          <Switch
            checked={examples.checked}
            aria-label={examples.label}
            onCheckedChange={examples.onCheckedChange}
          />
        </SettingsRow>
      </SettingsSection>

      <section ref={highlightRef} {...highlightProps} className="space-y-3">
        <h3 className="text-[13.5px] font-medium text-ink">
          {m.settings_appearance_codeHighlight()}
        </h3>
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
          <div className="space-y-2">
            <SearchableSelect
              value={light.value}
              onValueChange={light.onValueChange}
              options={light.options}
              placeholder={light.label}
              searchPlaceholder={m.settings_appearance_shikiThemeSearch()}
              emptyText={m.settings_appearance_shikiThemeEmpty()}
              aria-label={light.label}
              showGroupHeaders={false}
              size="sm"
            />
            <ShikiCodePreview themeId={light.value} fontFamily={previewFontFamily} />
          </div>

          <div className="space-y-2">
            <SearchableSelect
              value={dark.value}
              onValueChange={dark.onValueChange}
              options={dark.options}
              placeholder={dark.label}
              searchPlaceholder={m.settings_appearance_shikiThemeSearch()}
              emptyText={m.settings_appearance_shikiThemeEmpty()}
              aria-label={dark.label}
              showGroupHeaders={false}
              size="sm"
            />
            <ShikiCodePreview themeId={dark.value} fontFamily={previewFontFamily} />
          </div>
        </div>
      </section>

      <section ref={mermaidRef} {...mermaidProps} className="space-y-3">
        <div className="flex min-h-9 items-center justify-between gap-4">
          <h3 className="text-[13.5px] font-medium text-ink">
            {mermaid.label}
          </h3>
          <Select<MermaidTheme> {...mermaid} />
        </div>

        <div
          className={cn(
            'pointer-events-none flex min-h-[13rem] items-center justify-center rounded-xl border border-line p-4',
            mermaidPolarityMismatch && 'bg-send-neutral text-send-neutral-ink',
          )}
        >
          <MermaidThemePreview
            theme={mermaid.value}
            resolvedTheme={resolvedMermaidTheme}
          />
        </div>
      </section>
    </div>
  )
}
