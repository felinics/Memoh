// Adapted from Cloud 31758ab9, apps/web/src/components/generative-ui/registry.ts.
import { useBoundProp, type Components } from '@json-render/react'
import {
  Button,
  Collapse,
  FieldStack,
  Input,
  SegmentedControl,
  SegmentedItem,
  Select,
  Slider,
  Switch,
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
} from '@memohai/ui'
import { ChevronRight } from 'lucide-react'
import { useId, useState } from 'react'
import { useMessages } from '@/infra/i18n'
import type { GenerativeUiCatalog } from './catalog'
import { formatChartValue } from './display'
import { usePanelValue } from './view-state'
import { renderScriptText } from './script-text'

type Controls = Pick<Components<GenerativeUiCatalog>,
  'Tabs' | 'Accordion' | 'Button' | 'Segmented' | 'Slider' | 'Input' | 'Select' | 'Switch'
>

function sanitizeOptions(raw: unknown): Array<{ value: string, label: string }> {
  if (!Array.isArray(raw)) return []
  return raw
    .filter((o): o is Record<string, unknown> => Boolean(o && typeof o === 'object' && typeof (o as { value?: unknown }).value === 'string'))
    .map(o => ({ value: String(o.value), label: String(o.label ?? o.value) }))
}

function isTransientNumericDraft(s: string): boolean {
  return s === '' || s === '-' || s === '+' || s === '.' || s === '-.' || s === '+.'
}

function useControl<T>(value: T, path: string | undefined, emit: (event: string) => void) {
  const [, setValue] = useBoundProp<T>(value, path)
  return (next: T) => {
    setValue(next)
    emit('change')
  }
}

const GenUiTabs: Controls['Tabs'] = ({ props, slots, children, bindings, emit }) => {
  const change = useControl(props.value, bindings?.value, emit)
  const [local, setLocal] = usePanelValue<string>(props)
  const items = sanitizeOptions(props.items)
  if (!items.length) return null
  const active = props.value ?? props.defaultValue ?? items[0].value
  const namedPanels = slots && items.some(item => Object.hasOwn(slots, item.value))

  return (
    <Tabs
      value={bindings?.value ? active : local ?? active}
      className="w-full min-w-0"
      onValueChange={(next, event) => {
        if (event.reason !== 'none' || typeof next !== 'string') return
        if (!bindings?.value) setLocal(next)
        change(next)
      }}
    >
      <TabsList className="overflow-x-auto">
        {items.map(item => (
          <TabsTrigger key={item.value} value={item.value}>{item.label}</TabsTrigger>
        ))}
      </TabsList>
      {items.map(item => (
        <TabsContent key={item.value} value={item.value} className="space-y-4 pt-3">
          {namedPanels ? slots[item.value] : children}
        </TabsContent>
      ))}
    </Tabs>
  )
}

const GenUiAccordion: Controls['Accordion'] = ({ props, slots }) => {
  const multiple = props.type === 'multiple'
  const id = useId()
  const [selection, setOpen] = usePanelValue<string[]>(props)
  const initial = props.defaultValue
  const defaults = Array.isArray(initial) ? initial : initial ? [initial] : []
  const open = selection ?? (multiple ? defaults : defaults.slice(0, 1))
  const items = Array.isArray(props.items)
    ? props.items.filter(item => Boolean(item && typeof item === 'object' && typeof item.value === 'string'))
    : []
  if (!items.length) return null

  return (
    <div className="w-full divide-y divide-line">
      {items.map((item, index) => {
        const expanded = open.includes(item.value)
        const panelId = `${id}-${index}`
        return (
          <div key={item.value}>
            <button
              type="button"
              aria-expanded={expanded}
              aria-controls={panelId}
              className="group flex w-full items-center justify-between gap-3 py-3 text-left text-[13.5px] font-medium text-ink outline-none focus-visible:ring-2 focus-visible:ring-accent"
              onClick={() => setOpen(expanded
                ? open.filter(value => value !== item.value)
                : multiple ? [...open, item.value] : [item.value])}
            >
              {String(item.title ?? item.value)}
              <ChevronRight
                size={14}
                strokeWidth={1.65}
                aria-hidden="true"
                className="shrink-0 text-ink-3 transition-transform group-aria-expanded:rotate-90"
              />
            </button>
            <Collapse id={panelId} open={expanded} unmountOnClose>
              <div className="space-y-4 pb-3 text-[13.5px] leading-relaxed text-ink-2">
                {slots?.[item.value] ?? (item.content && <p>{renderScriptText(item.content)}</p>)}
              </div>
            </Collapse>
          </div>
        )
      })}
    </div>
  )
}

const GenUiButton: Controls['Button'] = ({ props, on }) => {
  const press = on('press')
  const variant = props.variant === 'destructive' ? 'danger' : props.variant
  return (
    <Button
      variant={variant === 'outline' ? 'secondary' : variant ?? 'primary'}
      size={props.size === 'default' ? 'md' : 'sm'}
      className={props.fullWidth ? 'w-full' : undefined}
      title={'title' in props && typeof props.title === 'string' ? props.title : undefined}
      disabled={Boolean(props.disabled)}
      onClick={() => press.emit()}
    >
      {String(props.label ?? '')}
    </Button>
  )
}

const GenUiSegmented: Controls['Segmented'] = ({ props, bindings, emit }) => {
  const change = useControl(props.value, bindings?.value, emit)
  const [local, setLocal] = usePanelValue<string>(props)
  const options = sanitizeOptions(props.options)
  if (!options.length) return null
  const active = (bindings?.value ? props.value : local ?? props.value) ?? options[0].value
  return (
    <FieldStack label={props.label} help={props.help} className="min-w-0">
      <div className="overflow-x-auto">
        <SegmentedControl label={props.label || options.map(item => item.label).join(', ')} size="sm">
          {options.map(option => (
            <SegmentedItem
              key={option.value}
              active={active === option.value}
              onClick={() => {
                if (!bindings?.value) setLocal(option.value)
                change(option.value)
              }}
            >
              {option.label}
            </SegmentedItem>
          ))}
        </SegmentedControl>
      </div>
    </FieldStack>
  )
}

const GenUiSlider: Controls['Slider'] = ({ props, bindings, emit }) => {
  const change = useControl(props.value, bindings?.value, emit)
  const min = typeof props.min === 'number' && Number.isFinite(props.min) ? props.min : 0
  const max = typeof props.max === 'number' && Number.isFinite(props.max) ? props.max : 100
  const step = typeof props.step === 'number' && Number.isFinite(props.step) && props.step > 0 ? props.step : 1
  const numericVal = Number.isFinite(Number(props.value)) ? Number(props.value) : min
  const stepDecimals = String(step).split('.')[1]?.length ?? 0
  const readout = formatChartValue(Number(stepDecimals > 0 ? numericVal.toFixed(stepDecimals) : numericVal), props.unit)

  return (
    <FieldStack
      label={props.label}
      help={props.help}
      labelTrailing={<span className="shrink-0 text-[13px] font-semibold text-ink tabular-nums">{readout}</span>}
    >
      <Slider
        data-no-pager-drag
        aria-label={props.label || props.help || readout}
        value={numericVal}
        min={min}
        max={max}
        step={step}
        onValueChange={next => {
          if (Number.isFinite(next)) change(next)
        }}
      />
    </FieldStack>
  )
}

const GenUiInput: Controls['Input'] = ({ props, bindings, emit }) => {
  const m = useMessages()
  const id = useId()
  const change = useControl(props.value, bindings?.value, emit)
  // Keep intermediate decimals (e.g. "12.") until blur, without masking external presets.
  const [draft, setDraft] = useState<{ text: string; committed: typeof props.value }>()
  const numeric = props.type === 'number'
  const value = draft && Object.is(draft.committed, props.value) ? draft.text : String(props.value ?? '')

  return (
    <FieldStack label={props.label} htmlFor={id} help={props.help}>
      <Input
        id={id}
        type={numeric ? 'text' : props.type ?? 'text'}
        inputMode={numeric ? 'decimal' : undefined}
        aria-label={props.label ? undefined : props.placeholder || m.chat_tools_detail_input()}
        value={value}
        placeholder={props.placeholder}
        onValueChange={text => {
          const next = numeric ? Number(text) : text
          if (numeric && (isTransientNumericDraft(text.trim()) || !Number.isFinite(next))) {
            setDraft({ text, committed: props.value })
            return
          }
          setDraft({ text, committed: bindings?.value ? next : props.value })
          change(next)
        }}
        onBlur={() => setDraft(undefined)}
      />
    </FieldStack>
  )
}

const GenUiSelect: Controls['Select'] = ({ props, bindings, emit }) => {
  const m = useMessages()
  const id = useId()
  const change = useControl(props.value, bindings?.value, emit)
  const options = sanitizeOptions(props.options)
  if (!options.length) return null
  return (
    <FieldStack label={props.label} htmlFor={id} help={props.help}>
      <Select
        id={id}
        variant="field"
        label={props.label || props.placeholder || m.chat_tools_browserAction_select()}
        value={String(props.value ?? '')}
        options={options}
        placeholder={props.placeholder}
        onValueChange={change}
      />
    </FieldStack>
  )
}

const GenUiSwitch: Controls['Switch'] = ({ props, bindings, emit }) => {
  const id = useId()
  const change = useControl(props.checked, bindings?.checked, emit)
  const label = String(props.label ?? '')
  return (
    <div className="flex items-center justify-between gap-4 py-1">
      <div className="min-w-0 space-y-1">
        <label htmlFor={id} className="cursor-pointer text-[13px] leading-snug font-medium text-ink">
          {label}
        </label>
        {props.description && (
          <p className="text-[13.5px] leading-relaxed text-ink-2">{renderScriptText(props.description)}</p>
        )}
      </div>
      <Switch id={id} label={label} checked={Boolean(props.checked)} onCheckedChange={change} />
    </div>
  )
}

export const controlComponents = {
  Tabs: GenUiTabs,
  Accordion: GenUiAccordion,
  Button: GenUiButton,
  Segmented: GenUiSegmented,
  Slider: GenUiSlider,
  Input: GenUiInput,
  Select: GenUiSelect,
  Switch: GenUiSwitch,
} satisfies Controls
