import { type Component, defineComponent, h, type PropType, provide, ref, useId, type VNode, watch } from 'vue'
import { getByPath } from '@json-render/core'
import { type ComponentRegistry, defineRegistry, useStateStore } from '@json-render/vue'
import {
  Accordion,
  AccordionContent,
  AccordionItem,
  AccordionTrigger,
  Badge,
  type BadgeVariants,
  BarList,
  Button,
  CalloutBanner,
  FieldStack,
  formatDataValue as formatChartValue,
  Input,
  Label,
  MetricReadout,
  Progress,
  SegmentedBar,
  SegmentedControl,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
  Separator,
  Slider,
  StatusList,
  Steps,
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
import { GenUiSvg } from './svg-canvas'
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

function resolveDynamicStringParam(raw: unknown, state: Record<string, unknown>): string {
  if (typeof raw === 'string') return raw
  if (raw && typeof raw === 'object' && !Array.isArray(raw)) {
    const statePtr = (raw as { $state?: unknown }).$state
    if (typeof statePtr === 'string' && !hasForbiddenPointerSegment(statePtr)) {
      const resolved = getByPath(state, normalizeJsonPointer(statePtr))
      return resolved == null ? '' : String(resolved)
    }
  }
  return ''
}

function extractSendPromptBindingParams(element: unknown, state: Record<string, unknown>): SendPromptActionParams | null {
  const onMap = (element as { on?: Record<string, unknown> } | undefined)?.on
  const press = onMap?.press
  if (!press) return null
  const list = Array.isArray(press) ? press : [press]
  for (const item of list) {
    if (!item || typeof item !== 'object' || (item as { action?: unknown }).action !== 'sendPrompt') continue
    const params = (item as { params?: unknown }).params
    if (!params || typeof params !== 'object' || Array.isArray(params)) return { prompt: '' }
    const rec = params as Record<string, unknown>
    return {
      prompt: resolveDynamicStringParam(rec.prompt, state),
      includeState: typeof rec.includeState === 'boolean' ? rec.includeState : undefined,
      statePaths: Array.isArray(rec.statePaths) ? rec.statePaths.filter((p): p is string => typeof p === 'string') : undefined,
    }
  }
  return null
}

function mapBadgeVariant(tone?: 'neutral' | 'success' | 'warning' | 'info' | 'destructive'): NonNullable<BadgeVariants['variant']> {
  return !tone || tone === 'neutral' ? 'secondary' : tone
}

export { formatChartValue }

const CHART_HEIGHTS = { sm: 180, md: 224, lg: 280 } as const
const STACK_GAPS = { sm: 'gap-2', md: 'gap-4', lg: 'gap-6' } as const
const GRID_COLS = {
  '1': 'grid-cols-1',
  '2': 'grid-cols-1 sm:grid-cols-2',
  '3': 'grid-cols-1 sm:grid-cols-3',
  '4': 'grid-cols-2 sm:grid-cols-4',
} as const
const NON_REVEAL_TYPES = new Set(['Stack', 'Grid'])
const STATEFUL_REVEAL_TYPES = new Set(['Button', 'Tabs', 'Segmented', 'Slider', 'Input', 'Select', 'Switch'])

function sanitizeOptions(raw: unknown): Array<{ value: string, label: string }> {
  if (!Array.isArray(raw)) return []
  return raw
    .filter((o): o is Record<string, unknown> => Boolean(o && typeof o === 'object' && typeof (o as { value?: unknown }).value === 'string'))
    .map(o => ({ value: String(o.value), label: String(o.label ?? o.value) }))
}

function isTransientNumericDraft(s: string): boolean {
  return s === '' || s === '-' || s === '+' || s === '.' || s === '-.' || s === '+.'
}

// eslint-disable-next-line vue/one-component-per-file -- Isolates Input's focused decimal draft state from non-Input elements.
const GenUiInput = defineComponent({
  name: 'GenUiInput',
  props: {
    fieldId: { type: String, required: true },
    value: { type: [String, Number] as PropType<string | number>, default: undefined },
    inputType: { type: String as PropType<'text' | 'email' | 'number'>, default: 'text' },
    label: { type: String, default: undefined },
    help: { type: String, default: undefined },
    placeholder: { type: String, default: undefined },
    bindingPath: { type: String, default: undefined },
    setState: { type: Function as PropType<(path: string, value: unknown) => void>, default: undefined },
    onChangeEmit: { type: Function as PropType<() => void>, required: true },
  },
  setup(p) {
    const isFocused = ref(false)
    const draft = ref(p.value == null ? '' : String(p.value))
    let lastCommitted: unknown = p.value

    watch(() => p.value, (next) => {
      if (isFocused.value && Object.is(next, lastCommitted)) return
      lastCommitted = next
      draft.value = next == null ? '' : String(next)
    })

    return () => {
      const isNumber = p.inputType === 'number'
      const resolvedStr = p.value == null ? '' : String(p.value)
      const inputNode = h(Input, {
        id: p.fieldId,
        type: isNumber ? 'text' : p.inputType,
        inputmode: isNumber ? 'decimal' : undefined,
        'aria-label': !p.label ? (p.placeholder || p.inputType || 'Input') : undefined,
        modelValue: isFocused.value ? draft.value : resolvedStr,
        placeholder: p.placeholder,
        'onUpdate:modelValue': (next: string | number) => {
          const rawStr = String(next)
          isFocused.value = true
          draft.value = rawStr
          if (isNumber) {
            const trimmed = rawStr.trim()
            if (isTransientNumericDraft(trimmed)) return
            const parsed = Number(trimmed)
            if (!Number.isFinite(parsed)) return
            lastCommitted = parsed
            if (p.bindingPath) p.setState?.(p.bindingPath, parsed)
            p.onChangeEmit()
            return
          }
          lastCommitted = rawStr
          if (p.bindingPath) p.setState?.(p.bindingPath, rawStr)
          p.onChangeEmit()
        },
        onFocus: () => {
          lastCommitted = p.value
          draft.value = resolvedStr
          isFocused.value = true
        },
        onBlur: () => {
          isFocused.value = false
          lastCommitted = p.value
          draft.value = p.value == null ? '' : String(p.value)
        },
      })
      if (!p.label && !p.help) return inputNode
      return h(FieldStack, { label: p.label ?? '', for: p.fieldId, help: p.help }, () => inputNode)
    }
  },
})

function resolveRevealLayout(name: string, elProps?: Record<string, unknown>): 'inline' | 'stretch' | 'fill' | 'block' {
  if (name === 'Badge' || (name === 'Button' && !elProps?.fullWidth)) return 'inline'
  if (name === 'Separator' && elProps?.orientation === 'vertical') return 'stretch'
  if (name === 'Card') return 'fill'
  return 'block'
}

function wrapRegistryWithStreamReveal(registry: ComponentRegistry, callbacks: GenerativeUiActionCallbacks): void {
  for (const [name, InnerComponent] of Object.entries(registry)) {
    if (NON_REVEAL_TYPES.has(name)) continue
    if (!STATEFUL_REVEAL_TYPES.has(name)) {
      registry[name] = ((componentProps: Record<string, unknown>, { slots }: { slots: Record<string, () => VNode[]> }) => {
        const elProps = (componentProps.element as { props?: Record<string, unknown> } | undefined)?.props
        return h(
          GenUiStreamReveal,
          { streaming: Boolean(componentProps.loading), layout: resolveRevealLayout(name, elProps), blur: name !== 'Card' && name !== 'Svg' },
          () => h(InnerComponent, componentProps, slots),
        )
      }) as unknown as Component
      continue
    }

    // eslint-disable-next-line vue/one-component-per-file -- Stateful stream-reveal wrapper for interactive controls alongside GenUiInput.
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
        provide(GENERATIVE_UI_ELEMENT_HOST_KEY, { fieldId, setState: stateCtx.set })

        return () => {
          const el = componentProps.element as { props?: Record<string, unknown>, on?: Record<string, unknown> }
          const elProps = el?.props
          let forceDisabled = false
          let buttonTitle: string | undefined
          if (name === 'Button') {
            const sendPromptParams = extractSendPromptBindingParams(el, stateCtx.state.value)
            if (sendPromptParams) {
              const preview = composeActionPrompt(sendPromptParams, stateCtx.state.value)
              const blocked = !preview || preview.startsWith('/')
              forceDisabled = blocked || Boolean(callbacks.isSendingDisabled?.())
              if (!blocked) buttonTitle = preview
            }
          }

          return h(
            GenUiStreamReveal,
            { streaming: Boolean(componentProps.loading), layout: resolveRevealLayout(name, elProps), blur: true },
            () => h(
              InnerComponent,
              {
                element: forceDisabled ? { ...el, props: { ...elProps, disabled: true } } : el,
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
        const content = [
          headerNode,
          hasChildren ? h('div', { class: 'min-w-0 space-y-5' }, children) : null,
          footerNodes && footerNodes.length > 0
            ? h('div', { class: 'mt-auto flex flex-wrap items-center justify-end gap-2 border-t border-border-soft pt-4' }, footerNodes)
            : null,
        ]

        if (insideOuterCard || props.bordered === false) {
          return h('div', { class: 'w-full space-y-4' }, content)
        }
        return h(
          SurfaceCard,
          { padding: 'lg', bordered: false, class: 'flex h-full w-full flex-col gap-5' },
          () => h(GenerativeUiScope, null, () => content),
        )
      },

      Stack: ({ props, children }) => {
        const isHorizontal = props.direction === 'horizontal'
        const align = { start: 'items-start', center: 'items-center', end: 'items-end', stretch: 'items-stretch' }[
          props.align ?? (isHorizontal ? 'center' : 'stretch')
        ] ?? 'items-stretch'
        const justify = { start: 'justify-start', center: 'justify-center', end: 'justify-end', between: 'justify-between' }[
          props.justify ?? 'start'
        ] ?? 'justify-start'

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
          children,
        )
      },

      Grid: ({ props, children }) => h(
        'div',
        { class: ['grid w-full min-w-0 items-stretch gap-x-6 gap-y-4', GRID_COLS[props.columns ?? '2'] ?? GRID_COLS['2']] },
        children,
      ),

      Separator: ({ props }) => {
        const insideCard = useInsideGenerativeUiCard()
        if (props.orientation === 'vertical') return h(Separator, { orientation: 'vertical', class: 'bg-border-soft' })
        if (!insideCard) return h('div', { 'aria-hidden': 'true', class: 'h-1' })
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

      Badge: ({ props }) => h(Badge, { variant: props.variant ?? 'secondary' }, () => String(props.label ?? '')),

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
        const summary = props.summary && typeof props.summary === 'object' && !Array.isArray(props.summary) ? props.summary : undefined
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
                columns.map(col => h(TableHead, { key: col.key, class: alignClass(col.align) }, () => String(col.label ?? col.key))),
              ),
            ),
            h(TableBody, null, () =>
              rows.map((row, rowIdx) =>
                h(TableRow, { key: rowIdx }, () =>
                  columns.map((col) => {
                    const raw = Object.hasOwn(row, col.key) ? row[col.key] : undefined
                    return h(TableCell, { key: col.key, class: alignClass(col.align) }, () => renderScriptText(raw == null ? '—' : String(raw)))
                  }),
                ),
              ),
            ),
            summary
              ? h(TableFooter, null, () =>
                  h(TableRow, null, () =>
                    columns.map((col) => {
                      const raw = Object.hasOwn(summary, col.key) ? summary[col.key] : undefined
                      return h(
                        TableCell,
                        { key: col.key, 'data-genui-tier': 'medium', class: ['font-medium text-foreground', alignClass(col.align)] },
                        () => renderScriptText(raw == null ? '' : String(raw)),
                      )
                    }),
                  ),
                )
              : null,
          ]),
          props.footnote ? h('p', { class: 'text-caption text-muted-foreground' }, renderScriptText(String(props.footnote))) : null,
        ])
      },

      Chart: ({ props }) => {
        const series = (Array.isArray(props.series) ? props.series : [])
          .filter(s => Boolean(s && typeof s === 'object'))
          .map(s => ({
            name: String(s.name ?? ''),
            data: Array.isArray(s.data) ? s.data.map(v => (Number.isFinite(Number(v)) ? Number(v) : 0)) : [],
          }))
        if (series.length === 0) return null
        const categories = Array.isArray(props.xAxis) ? props.xAxis.map(v => String(v ?? '')) : []
        const formatter = (value: number) => formatChartValue(value, props.unit)

        return h('div', { class: 'w-full space-y-2' }, [
          props.title || props.subtitle
            ? h('div', { class: 'space-y-0.5' }, [
                props.title ? h('h4', { 'data-genui-tier': 'medium', class: 'text-control font-medium text-foreground leading-snug' }, renderScriptText(String(props.title))) : null,
                props.subtitle ? h('p', { class: 'text-body text-muted-foreground' }, renderScriptText(String(props.subtitle))) : null,
              ])
            : null,
          h(DataChart, {
            type: props.type ?? 'bar',
            orientation: props.orientation === 'horizontal' ? 'horizontal' : 'vertical',
            categories,
            series,
            stacked: Boolean(props.stacked),
            height: CHART_HEIGHTS[props.height ?? 'md'] ?? CHART_HEIGHTS.md,
            yAxisMin: typeof props.yAxisMin === 'number' && Number.isFinite(props.yAxisMin) ? props.yAxisMin : undefined,
            yAxisMax: typeof props.yAxisMax === 'number' && Number.isFinite(props.yAxisMax) ? props.yAxisMax : undefined,
            yAxisLabelFormatter: props.unit ? formatter : undefined,
            valueFormatter: formatter,
          }),
          props.footnote ? h('p', { class: 'text-caption text-muted-foreground' }, renderScriptText(String(props.footnote))) : null,
        ])
      },

      BarList: ({ props }) => h(BarList, {
        title: props.title != null ? String(props.title) : undefined,
        subtitle: props.subtitle != null ? String(props.subtitle) : undefined,
        items: props.items,
        series: props.series,
        max: props.max != null ? Number(props.max) : undefined,
        unit: props.unit != null ? String(props.unit) : undefined,
        sort: props.sort,
        footnote: props.footnote != null ? String(props.footnote) : undefined,
      }),

      SegmentedBar: ({ props }) => h(SegmentedBar, {
        title: props.title != null ? String(props.title) : undefined,
        subtitle: props.subtitle != null ? String(props.subtitle) : undefined,
        items: props.items,
        total: props.total,
        unit: props.unit != null ? String(props.unit) : undefined,
        showPercent: props.showPercent !== false && (props.showPercent as unknown) !== 'false',
        footnote: props.footnote != null ? String(props.footnote) : undefined,
      }),

      StatusList: ({ props }) => h(StatusList, {
        title: props.title != null ? String(props.title) : undefined,
        subtitle: props.subtitle != null ? String(props.subtitle) : undefined,
        items: props.items,
        divided: props.divided !== false && (props.divided as unknown) !== 'false',
        footnote: props.footnote != null ? String(props.footnote) : undefined,
      }),

      Steps: ({ props }) => h(Steps, {
        title: props.title != null ? String(props.title) : undefined,
        subtitle: props.subtitle != null ? String(props.subtitle) : undefined,
        items: props.items,
      }),

      Svg: ({ props }) => h(GenUiSvg, {
        code: String(props.code ?? ''),
        viewBox: props.viewBox,
        title: props.title,
        subtitle: props.subtitle,
        caption: props.caption,
        label: props.label,
        maxWidth: props.maxWidth,
        framed: props.framed,
        legend: props.legend,
      }),

      Tabs: ({ props, slots, bindings, emit }) => {
        const items = sanitizeOptions(props.items)
        if (items.length === 0) return null
        const host = useGenerativeUiElementHost()
        const bindingPath = bindings?.value
        const isBound = Boolean(bindingPath)
        const activeVal = (typeof props.value === 'string' ? props.value : undefined)
          ?? (typeof props.defaultValue === 'string' ? props.defaultValue : undefined)
          ?? items[0]?.value
          ?? ''
        const hasNamedPanels = items.some(item => typeof slots[item.value] === 'function')

        return h(
          Tabs,
          {
            ...(isBound ? { modelValue: activeVal } : { defaultValue: activeVal }),
            class: 'w-full',
            'onUpdate:modelValue': (next: string | number) => {
              if (bindingPath) host?.setState(bindingPath, String(next))
              emit('change')
            },
          },
          () => [
            h(TabsList, null, () => items.map(item => h(TabsTrigger, { key: item.value, value: item.value }, () => item.label))),
            ...(hasNamedPanels
              ? items.map(item => h(TabsContent, { key: item.value, value: item.value, class: 'pt-3 space-y-4' }, () => slots[item.value]?.()))
              : typeof slots.default === 'function'
                ? items.map(item => h(TabsContent, { key: item.value, value: item.value, class: 'pt-3 space-y-4' }, () => slots.default?.()))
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
        const defaultValue = mode === 'multiple'
          ? (Array.isArray(props.defaultValue) ? props.defaultValue.map(String) : typeof props.defaultValue === 'string' && props.defaultValue ? [props.defaultValue] : [])
          : (typeof props.defaultValue === 'string' ? props.defaultValue : Array.isArray(props.defaultValue) && typeof props.defaultValue[0] === 'string' ? props.defaultValue[0] : undefined)

        return h(
          Accordion,
          { type: mode, collapsible: true, defaultValue, class: 'w-full' },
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
        const options = sanitizeOptions(props.options)
        if (options.length === 0) return null
        const host = useGenerativeUiElementHost()
        const bindingPath = bindings?.value
        const label = props.label !== undefined ? String(props.label) : undefined
        const help = props.help !== undefined ? String(props.help) : undefined
        const control = h(SegmentedControl, {
          modelValue: (props.value !== undefined ? String(props.value) : undefined) ?? options[0]?.value,
          items: options,
          ariaLabel: label || undefined,
          class: 'w-fit self-start',
          'onUpdate:modelValue': (next: string | number) => {
            if (bindingPath) host?.setState(bindingPath, String(next))
            emit('change')
          },
        })
        return label || help ? h(FieldStack, { label: label ?? '', help }, () => control) : control
      },

      Slider: ({ props, bindings, emit }) => {
        const host = useGenerativeUiElementHost()
        const labelId = host?.fieldId ?? 'genui-slider'
        const bindingPath = bindings?.value
        const min = typeof props.min === 'number' && Number.isFinite(props.min) ? props.min : 0
        const max = typeof props.max === 'number' && Number.isFinite(props.max) ? props.max : 100
        const step = typeof props.step === 'number' && Number.isFinite(props.step) && props.step > 0 ? props.step : 1
        const numericVal = Number.isFinite(Number(props.value)) ? Number(props.value) : min
        const stepDecimals = String(step).includes('.') ? (String(step).split('.')[1]?.length ?? 0) : 0
        const readout = formatChartValue(Number(stepDecimals > 0 ? numericVal.toFixed(stepDecimals) : numericVal), props.unit)
        const label = props.label !== undefined ? String(props.label) : ''
        const help = props.help !== undefined ? String(props.help) : undefined

        return h(
          FieldStack,
          { help },
          {
            label: () => h('div', { class: 'flex items-baseline justify-between gap-3' }, [
              h(Label, { id: labelId }, () => label),
              h('span', { class: 'shrink-0 text-control font-semibold tabular-nums text-foreground' }, readout),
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
        return h(GenUiInput, {
          fieldId: host?.fieldId ?? 'genui-input',
          value: props.value,
          inputType: props.type ?? 'text',
          label: props.label !== undefined ? String(props.label) : undefined,
          help: props.help !== undefined ? String(props.help) : undefined,
          placeholder: props.placeholder !== undefined ? String(props.placeholder) : undefined,
          bindingPath: bindings?.value,
          setState: host?.setState,
          onChangeEmit: () => emit('change'),
        })
      },

      Select: ({ props, bindings, emit }) => {
        const options = sanitizeOptions(props.options)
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
              if (next != null) {
                if (bindingPath) host?.setState(bindingPath, String(next))
                emit('change')
              }
            },
          },
          () => [
            h(
              SelectTrigger,
              { id: fieldId, 'aria-label': !label ? (placeholder || 'Select option') : undefined, class: 'w-full' },
              () => h(SelectValue, { placeholder }),
            ),
            h(SelectContent, null, () => options.map(opt => h(SelectItem, { key: opt.value, value: opt.value }, () => opt.label))),
          ],
        )
        return label || help ? h(FieldStack, { label: label ?? '', for: fieldId, help }, () => selectNode) : selectNode
      },

      Switch: ({ props, bindings, emit }) => {
        const host = useGenerativeUiElementHost()
        const fieldId = host?.fieldId ?? 'genui-switch'
        const bindingPath = bindings?.checked
        const label = String(props.label ?? '')
        const description = props.description !== undefined ? String(props.description) : undefined

        return h('div', { class: 'flex items-center justify-between gap-4 py-1' }, [
          h('div', { class: 'min-w-0 space-y-1' }, [
            h(Label, { for: fieldId, class: 'cursor-pointer text-control font-medium leading-snug text-foreground' }, () => label),
            description ? h('p', { class: 'text-body leading-relaxed text-muted-foreground' }, renderScriptText(description)) : null,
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
