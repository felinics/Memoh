import { defineComponent, h, provide, ref, useId, watch } from 'vue'
import { getByPath } from '@json-render/core'
import { type ComponentRegistry, defineRegistry, useStateStore } from '@json-render/vue'
import {
  Accordion,
  AccordionContent,
  AccordionItem,
  AccordionTrigger,
  Badge,
  type BadgeVariants,
  Button,
  CalloutBanner,
  FieldStack,
  Input,
  Label,
  MetricReadout,
  Progress,
  SegmentedControl,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Separator,
  Slider,
  SurfaceCard,
  Switch,
  Table,
  TableBody,
  TableCell,
  TableFooter,
  TableHead,
  TableHeader,
  TableRow,
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
} from '@felinic/ui'
import { DataChart } from '@/components/chart'
import { canOpenDesktopExternalUrl, openDesktopExternalUrl, parseSafeHttpUrl } from '@/lib/external-url'
import { generativeUiCatalog } from './catalog'
import GenUiStreamReveal from './gen-ui-stream-reveal.vue'
import { renderScriptText } from './script-text'
import {
  composeActionPrompt,
  hasForbiddenPointerSegment,
  normalizeJsonPointer,
  type SendPromptActionParams,
} from './spec-stream'
import {
  GENERATIVE_UI_ELEMENT_HOST_KEY,
  GenerativeUiScope,
  useGenerativeUiElementHost,
  useInsideGenerativeUiCard,
} from './surface-context'

export interface GenerativeUiActionCallbacks {
  onSendPrompt: (prompt: string) => Promise<void> | void
  onCopyText: (text: string) => Promise<void> | void
  onOpenUrl?: (url: string) => Promise<void> | void
  isSendingDisabled?: () => boolean
}

export function resolveSafeExternalUrl(rawUrl: unknown): string | null {
  if (typeof rawUrl !== 'string') return null
  const trimmed = rawUrl.trim()
  if (!trimmed) return null
  try {
    return parseSafeHttpUrl(trimmed, 'INVALID_EXTERNAL_URL')
  }
  catch {
    return null
  }
}

function extractPressBindings(element: unknown): Array<Record<string, unknown>> {
  if (!element || typeof element !== 'object') return []
  const onMap = (element as { on?: Record<string, unknown> }).on
  if (!onMap || typeof onMap !== 'object') return []
  const pressBinding = onMap.press
  if (!pressBinding) return []
  const list = Array.isArray(pressBinding) ? pressBinding : [pressBinding]
  return list.filter(
    (item): item is Record<string, unknown> => Boolean(item && typeof item === 'object' && !Array.isArray(item)),
  )
}

function resolveDynamicStringParam(raw: unknown, state: Record<string, unknown>): string {
  if (typeof raw === 'string') return raw
  if (raw && typeof raw === 'object' && !Array.isArray(raw)) {
    const statePtr = (raw as { $state?: unknown }).$state
    if (typeof statePtr === 'string' && !hasForbiddenPointerSegment(statePtr)) {
      const resolved = getByPath(state, normalizeJsonPointer(statePtr))
      return resolved === null || resolved === undefined ? '' : String(resolved)
    }
  }
  return ''
}

function extractSendPromptBindingParams(
  element: unknown,
  state: Record<string, unknown>,
): SendPromptActionParams | null {
  for (const binding of extractPressBindings(element)) {
    if (binding.action !== 'sendPrompt') continue
    const params = binding.params
    if (!params || typeof params !== 'object' || Array.isArray(params)) {
      return { prompt: '' }
    }
    const record = params as Record<string, unknown>
    return {
      prompt: resolveDynamicStringParam(record.prompt, state),
      includeState: typeof record.includeState === 'boolean' ? record.includeState : undefined,
      statePaths: Array.isArray(record.statePaths)
        ? record.statePaths.filter((p): p is string => typeof p === 'string')
        : undefined,
    }
  }
  return null
}

function mapBadgeVariant(
  tone?: 'neutral' | 'success' | 'warning' | 'info' | 'destructive',
): NonNullable<BadgeVariants['variant']> {
  return !tone || tone === 'neutral' ? 'secondary' : tone
}

const PREFIX_CURRENCY_UNITS = new Set([
  '$',
  'US$',
  'HK$',
  'NT$',
  '¥',
  '￥',
  'CN¥',
  'JP¥',
  '€',
  '£',
  '₩',
])

export function formatChartValue(value: number, unit?: string): string {
  const safeVal = Number.isFinite(value) ? (Object.is(value, -0) ? 0 : value) : 0
  if (!unit) {
    return new Intl.NumberFormat(undefined, { maximumFractionDigits: 2 }).format(safeVal)
  }
  const trimmedUnit = unit.trim()
  if (!trimmedUnit) {
    return new Intl.NumberFormat(undefined, { maximumFractionDigits: 2 }).format(safeVal)
  }
  if (trimmedUnit === '%') {
    const formatted = new Intl.NumberFormat(undefined, { maximumFractionDigits: 2 }).format(safeVal)
    return `${formatted}%`
  }
  if (PREFIX_CURRENCY_UNITS.has(trimmedUnit)) {
    const absFormatted = new Intl.NumberFormat(undefined, { maximumFractionDigits: 2 }).format(Math.abs(safeVal))
    const sign = safeVal < 0 ? '-' : ''
    return `${sign}${trimmedUnit}${absFormatted}`
  }
  const formatted = new Intl.NumberFormat(undefined, { maximumFractionDigits: 2 }).format(safeVal)
  return `${formatted} ${trimmedUnit}`
}

const CHART_HEIGHTS = { sm: 180, md: 224, lg: 280 } as const
const STACK_GAPS = { sm: 'gap-2', md: 'gap-4', lg: 'gap-6' } as const
const GRID_COLS = {
  '1': 'grid-cols-1',
  '2': 'grid-cols-1 sm:grid-cols-2',
  '3': 'grid-cols-1 sm:grid-cols-3',
  '4': 'grid-cols-2 sm:grid-cols-4',
} as const
const NON_REVEAL_TYPES = new Set(['Stack', 'Grid'])

interface OptionItem {
  value: string
  label: string
}

function sanitizeOptionItems(raw: unknown): OptionItem[] {
  if (!Array.isArray(raw)) return []
  return raw
    .filter((opt): opt is Record<string, unknown> => Boolean(opt && typeof opt === 'object' && typeof (opt as { value?: unknown }).value === 'string'))
    .map(opt => ({
      value: String(opt.value),
      label: String(opt.label ?? opt.value),
    }))
}

function isTransientNumericDraft(trimmed: string): boolean {
  return trimmed === '' || trimmed === '-' || trimmed === '+' || trimmed === '.' || trimmed === '-.' || trimmed === '+.'
}

function wrapRegistryWithStreamReveal(
  registry: ComponentRegistry,
  callbacks: GenerativeUiActionCallbacks,
): void {
  for (const [name, InnerComponent] of Object.entries(registry)) {
    if (NON_REVEAL_TYPES.has(name)) continue
    registry[name] = defineComponent({
      name: `GenUiReveal_${name}`,
      props: {
        element: { type: Object, required: true },
        emit: { type: Function, required: true },
        on: { type: Function, required: true },
        bindings: { type: Object, default: undefined },
        loading: { type: Boolean, default: undefined },
      },
      setup(componentProps, { slots }) {
        const fieldId = useId()
        const stateCtx = useStateStore()
        const initialVal = (componentProps.element as { props?: Record<string, unknown> })?.props?.value
        const isInputFocused = ref(false)
        const inputDraft = ref(initialVal === undefined || initialVal === null ? '' : String(initialVal))
        let lastCommitted: unknown = initialVal

        if (name === 'Input') {
          watch(
            () => (componentProps.element as { props?: Record<string, unknown> })?.props?.value,
            (next) => {
              if (isInputFocused.value && Object.is(next, lastCommitted)) return
              lastCommitted = next
              inputDraft.value = next === undefined || next === null ? '' : String(next)
            },
          )
        }

        provide(GENERATIVE_UI_ELEMENT_HOST_KEY, {
          fieldId,
          setState: stateCtx.set,
          isInputFocused,
          inputDraft,
          focusInputDraft(currentValue: unknown) {
            lastCommitted = currentValue
            inputDraft.value = currentValue === undefined || currentValue === null ? '' : String(currentValue)
            isInputFocused.value = true
          },
          updateInputDraft(rawStr: string, isNumber: boolean, bindingPath?: string): boolean {
            isInputFocused.value = true
            inputDraft.value = rawStr
            if (isNumber) {
              const trimmed = rawStr.trim()
              if (isTransientNumericDraft(trimmed)) return false
              const parsed = Number(trimmed)
              if (!Number.isFinite(parsed)) return false
              lastCommitted = parsed
              if (bindingPath) stateCtx.set(bindingPath, parsed)
              return true
            }
            lastCommitted = rawStr
            if (bindingPath) stateCtx.set(bindingPath, rawStr)
            return true
          },
          blurInputDraft(currentValue: unknown) {
            isInputFocused.value = false
            lastCommitted = currentValue
            inputDraft.value = currentValue === undefined || currentValue === null ? '' : String(currentValue)
          },
        })

        return () => {
          const el = componentProps.element as { props?: Record<string, unknown>, on?: Record<string, unknown> }
          const elProps = el?.props
          const layout = name === 'Badge' || (name === 'Button' && !elProps?.fullWidth)
            ? 'inline'
            : name === 'Separator' && elProps?.orientation === 'vertical'
              ? 'stretch'
              : name === 'Card'
                ? 'fill'
                : 'block'

          let forceDisabled = false
          let buttonTitle: string | undefined
          if (name === 'Button') {
            const sendPromptParams = extractSendPromptBindingParams(el, stateCtx.state.value)
            if (sendPromptParams) {
              const preview = composeActionPrompt(sendPromptParams, stateCtx.state.value)
              const blockedPrompt = !preview || preview.startsWith('/')
              forceDisabled = blockedPrompt || Boolean(callbacks.isSendingDisabled?.())
              if (!blockedPrompt) {
                buttonTitle = preview
              }
            }
          }

          const forwardedElement = forceDisabled
            ? { ...el, props: { ...elProps, disabled: true } }
            : el

          return h(
            GenUiStreamReveal,
            { streaming: Boolean(componentProps.loading), layout, blur: name !== 'Card' },
            () => h(
              InnerComponent,
              {
                element: forwardedElement,
                emit: componentProps.emit,
                on: componentProps.on,
                bindings: componentProps.bindings,
                loading: componentProps.loading,
                ...(buttonTitle ? { title: buttonTitle } : {}),
              },
              slots,
            ),
          )
        }
      },
    })
  }
}

export function createGenerativeUiRegistry(callbacks: GenerativeUiActionCallbacks) {
  const defined = defineRegistry(generativeUiCatalog, {
    components: {
      Card: ({ props, children, slots }) => {
        const insideOuterCard = useInsideGenerativeUiCard()
        const footerNodes = slots.footer?.()
        const hasHeader = Boolean(props.title || props.description || props.badge)

        const headerNode = hasHeader
          ? h('div', { class: 'flex items-start justify-between gap-3' }, [
              h('div', { class: 'min-w-0 space-y-1' }, [
                props.title
                  ? h(
                      'h3',
                      {
                        'data-genui-tier': insideOuterCard ? 'medium' : 'heading',
                        class: insideOuterCard
                          ? 'text-control font-medium text-foreground leading-snug'
                          : 'text-title font-semibold text-foreground leading-snug',
                      },
                      renderScriptText(String(props.title)),
                    )
                  : null,
                props.description
                  ? h('p', { class: 'text-body text-muted-foreground' }, renderScriptText(String(props.description)))
                  : null,
              ]),
              props.badge
                ? h(Badge, { variant: mapBadgeVariant(props.badgeTone), class: 'shrink-0' }, () => String(props.badge))
                : null,
            ])
          : null

        const hasChildren = Array.isArray(children) ? children.length > 0 : Boolean(children)
        const hasFooter = Boolean(footerNodes && footerNodes.length > 0)

        const content = [
          headerNode,
          hasChildren ? h('div', { class: 'min-w-0 space-y-5' }, children) : null,
          hasFooter
            ? h('div', { class: 'mt-auto flex flex-wrap items-center justify-end gap-2 border-t border-border-soft pt-4' }, footerNodes)
            : null,
        ]

        // Prevent card-in-card nesting: inner Cards degrade to plain sections.
        if (insideOuterCard || props.bordered === false) {
          return h('div', { class: 'w-full space-y-4' }, content)
        }

        return h(
          SurfaceCard,
          { padding: 'lg', bordered: false, class: 'flex h-full w-full flex-col gap-5' },
          () => h(GenerativeUiScope, { card: true }, () => content),
        )
      },

      Stack: ({ props, children }) => {
        const isHorizontal = props.direction === 'horizontal'
        const align = {
          start: 'items-start',
          center: 'items-center',
          end: 'items-end',
          stretch: 'items-stretch',
        }[props.align ?? (isHorizontal ? 'center' : 'stretch')] ?? 'items-stretch'
        const justify = {
          start: 'justify-start',
          center: 'justify-center',
          end: 'justify-end',
          between: 'justify-between',
        }[props.justify ?? 'start'] ?? 'justify-start'

        return h(
          'div',
          {
            class: [
              'flex min-w-0',
              isHorizontal ? 'flex-row' : 'flex-col',
              STACK_GAPS[props.gap ?? 'md'] ?? 'gap-4',
              align,
              justify,
              props.wrap ? 'flex-wrap' : '',
            ],
          },
          h(GenerativeUiScope, null, () => children),
        )
      },

      Grid: ({ props, children }) => h(
        'div',
        { class: ['grid w-full min-w-0 items-stretch gap-x-6 gap-y-4', GRID_COLS[props.columns ?? '2'] ?? GRID_COLS['2']] },
        h(GenerativeUiScope, null, () => children),
      ),

      Separator: ({ props }) => {
        const insideCard = useInsideGenerativeUiCard()
        if (props.orientation === 'vertical') {
          return h(Separator, { orientation: 'vertical', class: 'bg-border-soft' })
        }
        if (!insideCard) {
          return h('div', { 'aria-hidden': 'true', class: 'h-1' })
        }
        return h(Separator, { orientation: 'horizontal', class: 'bg-border-soft' })
      },

      Text: ({ props }) => {
        const content = String(props.text ?? '')
        const tone = props.muted ? 'text-muted-foreground' : 'text-foreground'
        switch (props.variant ?? 'body') {
          case 'heading':
            return h('h3', { 'data-genui-tier': 'heading', class: ['text-title font-semibold leading-snug', tone] }, renderScriptText(content))
          case 'subheading':
            return h('h4', { 'data-genui-tier': 'medium', class: ['text-control font-medium leading-snug', tone] }, renderScriptText(content))
          case 'caption':
            return h('p', { class: ['text-caption', props.muted === false ? 'text-foreground' : 'text-muted-foreground'] }, renderScriptText(content))
          case 'mono':
            return h('p', { class: ['font-mono text-caption tabular-nums', tone] }, content)
          default:
            return h('p', { class: ['text-body leading-relaxed', tone] }, renderScriptText(content))
        }
      },

      Metric: ({ props }) => h(MetricReadout, {
        label: String(props.label ?? ''),
        value: String(props.value ?? ''),
        sub: props.sub !== undefined ? String(props.sub) : undefined,
        status: props.status,
        framed: false,
        bordered: false,
      }),

      Badge: ({ props }) => h(
        Badge,
        { variant: props.variant ?? 'secondary' },
        () => String(props.label ?? ''),
      ),

      Callout: ({ props }) => {
        const insideCard = useInsideGenerativeUiCard()
        return h(CalloutBanner, {
          title: props.title !== undefined ? String(props.title) : undefined,
          description: props.description !== undefined ? String(props.description) : undefined,
          tone: props.tone ?? 'neutral',
          size: 'sm',
          bare: insideCard || Boolean(props.bare),
        })
      },

      Progress: ({ props }) => {
        const rawNum = Number(props.value ?? 0)
        const clamped = Number.isFinite(rawNum) ? Math.max(0, Math.min(100, rawNum)) : 0
        const readout = props.valueLabel !== undefined ? String(props.valueLabel) : `${Math.round(clamped)}%`
        return h('div', { class: 'w-full space-y-1.5' }, [
          props.label || props.valueLabel !== undefined
            ? h('div', { class: 'flex items-center justify-between gap-2 text-body' }, [
                h('span', { class: 'truncate text-muted-foreground' }, renderScriptText(String(props.label ?? ''))),
                h('span', { 'data-genui-tier': 'medium', class: 'shrink-0 font-medium tabular-nums text-foreground' }, readout),
              ])
            : null,
          h(Progress, { modelValue: clamped }),
        ])
      },

      Table: ({ props }) => {
        const columns = Array.isArray(props.columns)
          ? props.columns.filter(col => Boolean(col && typeof col === 'object' && typeof col.key === 'string'))
          : []
        if (columns.length === 0) return null
        const rows = Array.isArray(props.rows)
          ? props.rows.filter((row): row is Record<string, unknown> => Boolean(row && typeof row === 'object' && !Array.isArray(row)))
          : []
        const summary = props.summary && typeof props.summary === 'object' && !Array.isArray(props.summary)
          ? props.summary
          : undefined

        const insideCard = useInsideGenerativeUiCard()
        const alignClass = (align?: 'left' | 'center' | 'right') =>
          align === 'right' ? 'text-right tabular-nums' : align === 'center' ? 'text-center' : 'text-left whitespace-normal'

        return h('div', { class: 'w-full space-y-2' }, [
          props.title
            ? h('h4', { 'data-genui-tier': 'medium', class: 'text-control font-medium text-foreground leading-snug' }, renderScriptText(String(props.title)))
            : null,
          h(Table, { bordered: insideCard }, () => [
            h(TableHeader, null, () =>
              h(TableRow, null, () =>
                columns.map(col =>
                  h(TableHead, { key: col.key, class: alignClass(col.align) }, () => String(col.label ?? col.key)),
                ),
              ),
            ),
            h(TableBody, null, () =>
              rows.map((row, rowIdx) =>
                h(TableRow, { key: rowIdx }, () =>
                  columns.map((col) => {
                    const raw = Object.hasOwn(row, col.key) ? row[col.key] : undefined
                    const cellText = raw === null || raw === undefined ? '—' : String(raw)
                    return h(TableCell, { key: col.key, class: alignClass(col.align) }, () => renderScriptText(cellText))
                  }),
                ),
              ),
            ),
            summary
              ? h(TableFooter, null, () =>
                  h(TableRow, null, () =>
                    columns.map((col) => {
                      const raw = Object.hasOwn(summary, col.key) ? summary[col.key] : undefined
                      const cellText = raw === null || raw === undefined ? '' : String(raw)
                      return h(
                        TableCell,
                        { key: col.key, 'data-genui-tier': 'medium', class: ['font-medium text-foreground', alignClass(col.align)] },
                        () => renderScriptText(cellText),
                      )
                    }),
                  ),
                )
              : null,
          ]),
          props.footnote
            ? h('p', { class: 'text-caption text-muted-foreground' }, renderScriptText(String(props.footnote)))
            : null,
        ])
      },

      Chart: ({ props }) => {
        const rawSeries = Array.isArray(props.series) ? props.series : []
        const series = rawSeries
          .filter(s => Boolean(s && typeof s === 'object'))
          .map(s => ({
            name: String(s.name ?? ''),
            data: Array.isArray(s.data)
              ? s.data.map((v) => {
                  const n = typeof v === 'number' ? v : Number(v)
                  return Number.isFinite(n) ? n : 0
                })
              : [],
          }))
        if (series.length === 0) return null

        const categories = Array.isArray(props.xAxis) ? props.xAxis.map(v => String(v ?? '')) : []
        const formatter = (value: number) => formatChartValue(value, props.unit)

        return h('div', { class: 'w-full space-y-2' }, [
          props.title || props.subtitle
            ? h('div', { class: 'space-y-0.5' }, [
                props.title
                  ? h('h4', { 'data-genui-tier': 'medium', class: 'text-control font-medium text-foreground leading-snug' }, renderScriptText(String(props.title)))
                  : null,
                props.subtitle
                  ? h('p', { class: 'text-body text-muted-foreground' }, renderScriptText(String(props.subtitle)))
                  : null,
              ])
            : null,
          h(DataChart, {
            type: props.type ?? 'bar',
            categories,
            series,
            stacked: Boolean(props.stacked),
            height: CHART_HEIGHTS[props.height ?? 'md'] ?? CHART_HEIGHTS.md,
            yAxisMin: typeof props.yAxisMin === 'number' && Number.isFinite(props.yAxisMin) ? props.yAxisMin : undefined,
            yAxisMax: typeof props.yAxisMax === 'number' && Number.isFinite(props.yAxisMax) ? props.yAxisMax : undefined,
            yAxisLabelFormatter: props.unit ? formatter : undefined,
            valueFormatter: formatter,
          }),
          props.footnote
            ? h('p', { class: 'text-caption text-muted-foreground' }, renderScriptText(String(props.footnote)))
            : null,
        ])
      },

      Tabs: ({ props, slots, bindings, emit }) => {
        const items = sanitizeOptionItems(props.items)
        if (items.length === 0) return null
        const host = useGenerativeUiElementHost()
        const bindingPath = bindings?.value
        const isBound = Boolean(bindingPath)
        const currentValue = typeof props.value === 'string' ? props.value : undefined
        const defaultTab = (typeof props.defaultValue === 'string' ? props.defaultValue : undefined) ?? items[0]?.value ?? ''
        const hasNamedPanels = items.some(item => typeof slots[item.value] === 'function')

        return h(
          Tabs,
          {
            ...(isBound ? { modelValue: currentValue ?? defaultTab } : { defaultValue: currentValue ?? defaultTab }),
            class: 'w-full',
            'onUpdate:modelValue': (next: string | number) => {
              const str = String(next)
              if (bindingPath) host?.setState(bindingPath, str)
              emit('change')
            },
          },
          () => [
            h(TabsList, null, () =>
              items.map(item => h(TabsTrigger, { key: item.value, value: item.value }, () => item.label)),
            ),
            ...(hasNamedPanels
              ? items.map(item =>
                  h(TabsContent, { key: item.value, value: item.value, class: 'pt-3 space-y-4' }, () => slots[item.value]?.()),
                )
              : typeof slots.default === 'function'
                ? items.map(item =>
                    h(TabsContent, { key: item.value, value: item.value, class: 'pt-3 space-y-4' }, () => slots.default?.()),
                  )
                : []),
          ],
        )
      },

      Accordion: ({ props, slots }) => {
        const items = Array.isArray(props.items)
          ? props.items.filter(item => Boolean(item && typeof item === 'object' && typeof item.value === 'string'))
          : []
        if (items.length === 0) return null

        const mode = props.type === 'multiple' ? 'multiple' : 'single'
        const normalizedDefaultValue = mode === 'multiple'
          ? (Array.isArray(props.defaultValue)
              ? props.defaultValue.map(String)
              : typeof props.defaultValue === 'string' && props.defaultValue
                ? [props.defaultValue]
                : [])
          : (typeof props.defaultValue === 'string'
              ? props.defaultValue
              : Array.isArray(props.defaultValue)
                ? (typeof props.defaultValue[0] === 'string' ? props.defaultValue[0] : undefined)
                : undefined)

        return h(
          Accordion,
          {
            type: mode,
            collapsible: true,
            defaultValue: normalizedDefaultValue,
            class: 'w-full',
          },
          () => items.map(item =>
            h(AccordionItem, { key: item.value, value: item.value }, () => [
              h(AccordionTrigger, null, () => String(item.title ?? item.value)),
              h(
                AccordionContent,
                null,
                () => slots[item.value]?.() ?? (item.content ? h('p', { class: 'text-body text-muted-foreground' }, renderScriptText(String(item.content))) : null),
              ),
            ]),
          ),
        )
      },

      Button: ({ props, on }) => {
        const press = on('press')
        return h(
          Button,
          {
            type: 'button',
            variant: props.variant ?? 'primary',
            size: props.size ?? 'sm',
            block: Boolean(props.fullWidth),
            disabled: Boolean(props.disabled),
            onClick: () => press.emit(),
          },
          () => String(props.label ?? ''),
        )
      },

      Segmented: ({ props, bindings, emit }) => {
        const options = sanitizeOptionItems(props.options)
        if (options.length === 0) return null
        const host = useGenerativeUiElementHost()
        const bindingPath = bindings?.value
        const current = (props.value !== undefined ? String(props.value) : undefined) ?? options[0]?.value
        const label = props.label !== undefined ? String(props.label) : undefined
        const help = props.help !== undefined ? String(props.help) : undefined

        const control = h(SegmentedControl, {
          modelValue: current,
          items: options,
          ariaLabel: label || undefined,
          class: 'w-fit self-start',
          'onUpdate:modelValue': (next: string | number) => {
            if (bindingPath) host?.setState(bindingPath, String(next))
            emit('change')
          },
        })
        if (!label && !help) return control
        return h(FieldStack, { label: label ?? '', help }, () => control)
      },

      Slider: ({ props, bindings, emit }) => {
        const host = useGenerativeUiElementHost()
        const labelId = host?.fieldId ?? 'genui-slider'
        const bindingPath = bindings?.value
        const min = typeof props.min === 'number' && Number.isFinite(props.min) ? props.min : 0
        const max = typeof props.max === 'number' && Number.isFinite(props.max) ? props.max : 100
        const step = typeof props.step === 'number' && Number.isFinite(props.step) && props.step > 0 ? props.step : 1
        const coercedVal = typeof props.value === 'number' ? props.value : Number(props.value)
        const numericVal = Number.isFinite(coercedVal) ? coercedVal : min
        const stepDecimals = String(step).includes('.') ? (String(step).split('.')[1]?.length ?? 0) : 0
        const formatted = stepDecimals > 0 ? numericVal.toFixed(stepDecimals) : String(numericVal)
        const readout = formatChartValue(Number(formatted), props.unit)
        const label = props.label !== undefined ? String(props.label) : ''
        const help = props.help !== undefined ? String(props.help) : undefined

        return h(
          FieldStack,
          { help },
          {
            label: () => h('div', { class: 'flex items-baseline justify-between gap-3' }, [
              h(Label, { id: labelId }, () => label),
              h('span', { 'data-genui-tier': 'figure', class: 'shrink-0 text-control font-semibold tabular-nums text-foreground' }, readout),
            ]),
            default: () => h(Slider, {
              modelValue: [numericVal],
              min,
              max,
              step,
              'aria-label': label || undefined,
              'aria-labelledby': label ? labelId : undefined,
              class: 'py-1',
              'onUpdate:modelValue': (next?: number[]) => {
                const first = next?.[0]
                if (typeof first === 'number' && Number.isFinite(first)) {
                  if (bindingPath) host?.setState(bindingPath, first)
                  emit('change')
                }
              },
            }),
          },
        )
      },

      Input: ({ props, bindings, emit }) => {
        const host = useGenerativeUiElementHost()
        const fieldId = host?.fieldId ?? 'genui-input'
        const bindingPath = bindings?.value
        const inputType = props.type ?? 'text'
        const isNumber = inputType === 'number'
        const label = props.label !== undefined ? String(props.label) : undefined
        const help = props.help !== undefined ? String(props.help) : undefined
        const placeholder = props.placeholder !== undefined ? String(props.placeholder) : undefined

        const resolvedValueStr = props.value === undefined || props.value === null ? '' : String(props.value)
        const inputNode = h(Input, {
          id: fieldId,
          type: isNumber ? 'text' : inputType,
          inputmode: isNumber ? 'decimal' : undefined,
          'aria-label': !label ? (placeholder || inputType || 'Input') : undefined,
          modelValue: host && host.isInputFocused.value ? host.inputDraft.value : resolvedValueStr,
          placeholder,
          'onUpdate:modelValue': (next: string | number) => {
            const committed = host?.updateInputDraft(String(next), isNumber, bindingPath) ?? false
            if (committed) emit('change')
          },
          onFocus: () => {
            host?.focusInputDraft(props.value)
          },
          onBlur: () => {
            host?.blurInputDraft(props.value)
          },
        })

        if (!label && !help) return inputNode
        return h(FieldStack, { label: label ?? '', for: fieldId, help }, () => inputNode)
      },

      Select: ({ props, bindings, emit }) => {
        const options = sanitizeOptionItems(props.options)
        if (options.length === 0) return null
        const host = useGenerativeUiElementHost()
        const fieldId = host?.fieldId ?? 'genui-select'
        const bindingPath = bindings?.value
        const label = props.label !== undefined ? String(props.label) : undefined
        const help = props.help !== undefined ? String(props.help) : undefined
        const placeholder = props.placeholder !== undefined ? String(props.placeholder) : undefined

        const selectNode = h(
          Select,
          {
            modelValue: props.value !== undefined ? String(props.value) : undefined,
            'onUpdate:modelValue': (next: unknown) => {
              if (next !== null && next !== undefined) {
                if (bindingPath) host?.setState(bindingPath, String(next))
                emit('change')
              }
            },
          },
          () => [
            h(
              SelectTrigger,
              {
                id: fieldId,
                'aria-label': !label ? (placeholder || 'Select option') : undefined,
                class: 'w-full',
              },
              () => h(SelectValue, { placeholder }),
            ),
            h(SelectContent, null, () =>
              options.map(opt => h(SelectItem, { key: opt.value, value: opt.value }, () => opt.label)),
            ),
          ],
        )
        if (!label && !help) return selectNode
        return h(FieldStack, { label: label ?? '', for: fieldId, help }, () => selectNode)
      },

      Switch: ({ props, bindings, emit }) => {
        const host = useGenerativeUiElementHost()
        const fieldId = host?.fieldId ?? 'genui-switch'
        const bindingPath = bindings?.checked
        const label = String(props.label ?? '')
        const description = props.description !== undefined ? String(props.description) : undefined

        return h('div', { class: 'flex items-center justify-between gap-4 py-1' }, [
          h('div', { class: 'min-w-0 space-y-1' }, [
            h(
              Label,
              { for: fieldId, class: 'cursor-pointer text-control font-medium leading-snug text-foreground' },
              () => label,
            ),
            description
              ? h('p', { class: 'text-body leading-relaxed text-muted-foreground' }, renderScriptText(description))
              : null,
          ]),
          h(Switch, {
            id: fieldId,
            'aria-label': label || undefined,
            modelValue: Boolean(props.checked),
            'onUpdate:modelValue': (next: boolean) => {
              if (bindingPath) host?.setState(bindingPath, Boolean(next))
              emit('change')
            },
          }),
        ])
      },
    },

    actions: {
      sendPrompt: async (params, _setState, state) => {
        if (!params || callbacks.isSendingDisabled?.()) return
        const composed = composeActionPrompt(params, state)
        if (!composed || composed.startsWith('/')) return
        await callbacks.onSendPrompt(composed)
      },
      copyText: async (params) => {
        if (params?.text) await callbacks.onCopyText(params.text)
      },
      openUrl: async (params) => {
        const safeUrl = resolveSafeExternalUrl(params?.url)
        if (!safeUrl) return
        if (callbacks.onOpenUrl) {
          await callbacks.onOpenUrl(safeUrl)
          return
        }
        if (typeof window !== 'undefined') {
          if (canOpenDesktopExternalUrl()) {
            await openDesktopExternalUrl(safeUrl)
            return
          }
          window.open(safeUrl, '_blank', 'noopener,noreferrer')
        }
      },
    },
  })

  wrapRegistryWithStreamReveal(defined.registry, callbacks)
  return defined
}
