import { defineComponent, h } from 'vue'
import { type ComponentRegistry, defineRegistry, useBoundProp } from '@json-render/vue'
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
  SettingsRow,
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
import { composeActionPrompt } from './spec-stream'
import {
  GenerativeUiScope,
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

function elementDispatchesAction(element: unknown, actionName: string): boolean {
  if (!element || typeof element !== 'object') return false
  const onMap = (element as { on?: Record<string, unknown> }).on
  if (!onMap || typeof onMap !== 'object') return false
  const pressBinding = onMap.press
  if (!pressBinding) return false
  const bindings = Array.isArray(pressBinding) ? pressBinding : [pressBinding]
  return bindings.some(
    binding => Boolean(binding && typeof binding === 'object' && (binding as { action?: unknown }).action === actionName),
  )
}

let fieldIdSeq = 0
function nextFieldId(prefix: string): string {
  fieldIdSeq += 1
  return `genui-${prefix}-${fieldIdSeq}`
}

function mapBadgeVariant(
  tone?: 'neutral' | 'success' | 'warning' | 'info' | 'destructive',
): NonNullable<BadgeVariants['variant']> {
  return !tone || tone === 'neutral' ? 'secondary' : tone
}

function formatChartValue(value: number, unit?: string): string {
  const formatted = new Intl.NumberFormat(undefined, { maximumFractionDigits: 2 }).format(value)
  if (!unit) return formatted
  return unit === '%' ? `${formatted}%` : `${formatted} ${unit}`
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
          const forceDisabled = name === 'Button'
            && elementDispatchesAction(el, 'sendPrompt')
            && Boolean(callbacks.isSendingDisabled?.())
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
                      renderScriptText(props.title),
                    )
                  : null,
                props.description
                  ? h('p', { class: 'text-body text-muted-foreground' }, renderScriptText(props.description))
                  : null,
              ]),
              props.badge
                ? h(Badge, { variant: mapBadgeVariant(props.badgeTone), class: 'shrink-0' }, () => renderScriptText(props.badge))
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
        }[props.align ?? (isHorizontal ? 'center' : 'stretch')]
        const justify = {
          start: 'justify-start',
          center: 'justify-center',
          end: 'justify-end',
          between: 'justify-between',
        }[props.justify ?? 'start']

        return h(
          'div',
          {
            class: [
              'flex min-w-0',
              isHorizontal ? 'flex-row' : 'flex-col',
              STACK_GAPS[props.gap ?? 'md'],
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
        { class: ['grid w-full min-w-0 items-stretch gap-x-6 gap-y-4', GRID_COLS[props.columns ?? '2']] },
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
        label: props.label,
        value: String(props.value ?? ''),
        sub: props.sub,
        status: props.status,
        framed: false,
        bordered: false,
      }),

      Badge: ({ props }) => h(
        Badge,
        { variant: props.variant ?? 'secondary' },
        () => renderScriptText(props.label),
      ),

      Callout: ({ props }) => {
        const insideCard = useInsideGenerativeUiCard()
        return h(CalloutBanner, {
          title: props.title,
          description: props.description,
          tone: props.tone ?? 'neutral',
          size: 'sm',
          bare: insideCard || Boolean(props.bare),
        })
      },

      Progress: ({ props }) => {
        const clamped = Math.max(0, Math.min(100, Number(props.value ?? 0)))
        const readout = props.valueLabel ?? `${Math.round(clamped)}%`
        return h('div', { class: 'w-full space-y-1.5' }, [
          props.label || props.valueLabel !== undefined
            ? h('div', { class: 'flex items-center justify-between gap-2 text-body' }, [
                h('span', { class: 'truncate text-muted-foreground' }, renderScriptText(props.label ?? '')),
                h('span', { 'data-genui-tier': 'medium', class: 'shrink-0 font-medium tabular-nums text-foreground' }, renderScriptText(readout)),
              ])
            : null,
          h(Progress, { modelValue: clamped }),
        ])
      },

      Table: ({ props }) => {
        const insideCard = useInsideGenerativeUiCard()
        const alignClass = (align?: 'left' | 'center' | 'right') =>
          align === 'right' ? 'text-right tabular-nums' : align === 'center' ? 'text-center' : 'text-left whitespace-normal'

        return h('div', { class: 'w-full space-y-2' }, [
          props.title
            ? h('h4', { 'data-genui-tier': 'medium', class: 'text-control font-medium text-foreground leading-snug' }, renderScriptText(props.title))
            : null,
          h(Table, { bordered: insideCard }, () => [
            h(TableHeader, null, () =>
              h(TableRow, null, () =>
                props.columns.map(col =>
                  h(TableHead, { key: col.key, class: alignClass(col.align) }, () => renderScriptText(col.label)),
                ),
              ),
            ),
            h(TableBody, null, () =>
              props.rows.map((row, rowIdx) =>
                h(TableRow, { key: rowIdx }, () =>
                  props.columns.map((col) => {
                    const raw = row[col.key]
                    const cellText = raw === null || raw === undefined ? '—' : String(raw)
                    return h(TableCell, { key: col.key, class: alignClass(col.align) }, () => renderScriptText(cellText))
                  }),
                ),
              ),
            ),
            props.summary
              ? h(TableFooter, null, () =>
                  h(TableRow, null, () =>
                    props.columns.map((col) => {
                      const raw = props.summary?.[col.key]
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
            ? h('p', { class: 'text-caption text-muted-foreground' }, renderScriptText(props.footnote))
            : null,
        ])
      },

      Chart: ({ props }) => {
        const formatter = (value: number) => formatChartValue(value, props.unit)
        return h('div', { class: 'w-full space-y-2' }, [
          props.title || props.subtitle
            ? h('div', { class: 'space-y-0.5' }, [
                props.title
                  ? h('h4', { 'data-genui-tier': 'medium', class: 'text-control font-medium text-foreground leading-snug' }, renderScriptText(props.title))
                  : null,
                props.subtitle
                  ? h('p', { class: 'text-body text-muted-foreground' }, renderScriptText(props.subtitle))
                  : null,
              ])
            : null,
          h(DataChart, {
            type: props.type,
            categories: props.xAxis ?? [],
            series: props.series,
            stacked: Boolean(props.stacked),
            height: CHART_HEIGHTS[props.height ?? 'md'],
            yAxisMin: props.yAxisMin,
            yAxisMax: props.yAxisMax,
            yAxisLabelFormatter: props.unit ? formatter : undefined,
            valueFormatter: formatter,
          }),
          props.footnote
            ? h('p', { class: 'text-caption text-muted-foreground' }, renderScriptText(props.footnote))
            : null,
        ])
      },

      Tabs: ({ props, slots, bindings, emit }) => {
        const [boundValue, setBoundValue] = useBoundProp<string>(props.value, bindings?.value)
        const isBound = Boolean(bindings?.value)
        const defaultTab = props.defaultValue ?? props.items[0]?.value ?? ''
        const hasNamedPanels = props.items.some(item => typeof slots[item.value] === 'function')

        return h(
          Tabs,
          {
            ...(isBound ? { modelValue: boundValue ?? defaultTab } : { defaultValue: props.value ?? defaultTab }),
            class: 'w-full',
            'onUpdate:modelValue': (next: string | number) => {
              const str = String(next)
              if (isBound) setBoundValue(str)
              emit('change')
            },
          },
          () => [
            h(TabsList, null, () =>
              props.items.map(item => h(TabsTrigger, { key: item.value, value: item.value }, () => renderScriptText(item.label))),
            ),
            ...(hasNamedPanels
              ? props.items.map(item =>
                  h(TabsContent, { key: item.value, value: item.value, class: 'pt-3 space-y-4' }, () => slots[item.value]?.()),
                )
              : slots.default
                ? [h('div', { class: 'pt-3 space-y-4' }, slots.default())]
                : []),
          ],
        )
      },

      Accordion: ({ props, slots }) => h(
        Accordion,
        { type: props.type ?? 'single', collapsible: true, defaultValue: props.defaultValue, class: 'w-full' },
        () => props.items.map(item =>
          h(AccordionItem, { key: item.value, value: item.value }, () => [
            h(AccordionTrigger, null, () => renderScriptText(item.title)),
            h(
              AccordionContent,
              null,
              () => slots[item.value]?.() ?? (item.content ? h('p', { class: 'text-body text-muted-foreground' }, renderScriptText(item.content)) : null),
            ),
          ]),
        ),
      ),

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
          () => props.label,
        )
      },

      Segmented: ({ props, bindings, emit }) => {
        const [val, setVal] = useBoundProp<string>(props.value, bindings?.value)
        const current = val ?? props.options[0]?.value
        const control = h(SegmentedControl, {
          modelValue: current,
          items: props.options,
          class: 'w-fit self-start',
          'onUpdate:modelValue': (next: string | number) => {
            setVal(String(next))
            emit('change')
          },
        })
        if (!props.label && !props.help) return control
        return h(FieldStack, { label: props.label ?? '', help: props.help }, () => control)
      },

      Slider: ({ props, bindings, emit }) => {
        const min = props.min ?? 0
        const max = props.max ?? 100
        const step = props.step ?? 1
        const [val, setVal] = useBoundProp<number>(props.value, bindings?.value)
        const numericVal = typeof val === 'number' && Number.isFinite(val) ? val : min
        const stepDecimals = String(step).includes('.') ? (String(step).split('.')[1]?.length ?? 0) : 0
        const formatted = stepDecimals > 0 ? numericVal.toFixed(stepDecimals) : String(numericVal)
        const readout = props.unit
          ? (props.unit === '%' ? `${formatted}%` : `${formatted} ${props.unit}`)
          : formatted

        return h(
          FieldStack,
          { help: props.help },
          {
            label: () => h('div', { class: 'flex items-baseline justify-between gap-3' }, [
              h(Label, null, () => renderScriptText(props.label ?? '')),
              h('span', { 'data-genui-tier': 'figure', class: 'shrink-0 text-control font-semibold tabular-nums text-foreground' }, renderScriptText(readout)),
            ]),
            default: () => h(Slider, {
              modelValue: [numericVal],
              min,
              max,
              step,
              class: 'py-1',
              'onUpdate:modelValue': (next?: number[]) => {
                const first = next?.[0]
                if (typeof first === 'number') {
                  setVal(first)
                  emit('change')
                }
              },
            }),
          },
        )
      },

      Input: ({ props, bindings, emit }) => {
        const [val, setVal] = useBoundProp<string | number>(props.value, bindings?.value)
        const fieldId = nextFieldId('input')
        const inputNode = h(Input, {
          id: fieldId,
          type: props.type ?? 'text',
          modelValue: val === undefined ? '' : String(val),
          placeholder: props.placeholder,
          'onUpdate:modelValue': (next: string | number) => {
            setVal(props.type === 'number' ? (next === '' ? 0 : Number(next)) : String(next))
            emit('change')
          },
        })
        if (!props.label && !props.help) return inputNode
        return h(FieldStack, { label: props.label ?? '', for: fieldId, help: props.help }, () => inputNode)
      },

      Select: ({ props, bindings, emit }) => {
        const [val, setVal] = useBoundProp<string>(props.value, bindings?.value)
        const fieldId = nextFieldId('select')
        const selectNode = h(
          Select,
          {
            modelValue: val,
            'onUpdate:modelValue': (next: unknown) => {
              if (next !== null && next !== undefined) {
                setVal(String(next))
                emit('change')
              }
            },
          },
          () => [
            h(SelectTrigger, { id: fieldId, class: 'w-full' }, () => h(SelectValue, { placeholder: props.placeholder })),
            h(SelectContent, null, () =>
              props.options.map(opt => h(SelectItem, { key: opt.value, value: opt.value }, () => renderScriptText(opt.label))),
            ),
          ],
        )
        if (!props.label && !props.help) return selectNode
        return h(FieldStack, { label: props.label ?? '', for: fieldId, help: props.help }, () => selectNode)
      },

      Switch: ({ props, bindings, emit }) => {
        const [checked, setChecked] = useBoundProp<boolean>(props.checked, bindings?.checked)
        return h(
          SettingsRow,
          { label: props.label, description: props.description, divider: false },
          () => h(Switch, {
            modelValue: Boolean(checked),
            'onUpdate:modelValue': (next: boolean) => {
              setChecked(Boolean(next))
              emit('change')
            },
          }),
        )
      },
    },

    actions: {
      sendPrompt: async (params, _setState, state) => {
        if (!params || callbacks.isSendingDisabled?.()) return
        const composed = composeActionPrompt(params, state)
        if (composed) await callbacks.onSendPrompt(composed)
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
