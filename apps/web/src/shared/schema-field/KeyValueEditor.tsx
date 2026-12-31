import { Button, IconButton, Input, SecretInput, cn } from '@memohai/ui'
import { Plus, X } from 'lucide-react'
import { useState } from 'react'
import { useMessages } from '@/infra/i18n'

export interface KeyValuePair {
  readonly key: string
  readonly value: string
}

export function cloneConfig<T>(value: T): T {
  if (value == null) return {} as T
  return JSON.parse(JSON.stringify(value)) as T
}

export function pairsToRecord(pairs: readonly KeyValuePair[]): Record<string, string> {
  const result: Record<string, string> = {}
  for (const pair of pairs) {
    const trimmedKey = pair.key.trim()
    if (!trimmedKey) continue
    result[trimmedKey] = pair.value
  }
  return result
}

export function recordToPairs(value: unknown): KeyValuePair[] | null {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return null
  return Object.entries(value as Record<string, unknown>).map(([key, item]) => ({
    key,
    value: item == null ? '' : String(item),
  }))
}

export interface KeyValueEditorProps {
  readonly value: readonly KeyValuePair[]
  readonly onChange: (next: KeyValuePair[]) => void
  readonly keyPlaceholder?: string
  readonly valuePlaceholder?: string
  readonly keyAriaLabel?: string
  readonly valueAriaLabel?: string
  /** When `true` or `valueType === 'password'`, renders masked `SecretInput` for row values. */
  readonly secret?: boolean
  readonly valueType?: 'text' | 'password'
  readonly addLabel?: string
  readonly readonly?: boolean
  readonly disabled?: boolean
  readonly className?: string
}

export function KeyValueEditor({
  value,
  onChange,
  keyPlaceholder,
  valuePlaceholder,
  keyAriaLabel,
  valueAriaLabel,
  secret = false,
  valueType = 'text',
  addLabel,
  readonly = false,
  disabled = false,
  className,
}: KeyValueEditorProps) {
  const m = useMessages()
  const isSecret = secret || valueType === 'password'
  const effectiveDisabled = readonly || disabled
  const resolvedKeyPlaceholder = keyPlaceholder ?? m.mcp_placeholders_envKey()
  const resolvedValuePlaceholder = valuePlaceholder ?? m.mcp_placeholders_envValue()

  const [rowState, setRowState] = useState(() => ({
    nextSeq: value.length,
    ids: value.map((_, index) => `kv-${index}`),
  }))

  let effectiveIds = rowState.ids
  if (rowState.ids.length < value.length) {
    const needed = value.length - rowState.ids.length
    const extra = Array.from({ length: needed }, (_, offset) => `kv-${rowState.nextSeq + offset}`)
    effectiveIds = [...rowState.ids, ...extra]
    setRowState({ nextSeq: rowState.nextSeq + needed, ids: effectiveIds })
  } else if (rowState.ids.length > value.length) {
    effectiveIds = rowState.ids.slice(0, value.length)
    setRowState({ nextSeq: rowState.nextSeq, ids: effectiveIds })
  }

  function updateRow(index: number, field: 'key' | 'value', nextVal: string) {
    const next = [...value]
    const current = next[index]
    if (!current) return
    next[index] = { ...current, [field]: nextVal }
    onChange(next)
  }

  function addRow() {
    setRowState((prev) => ({
      nextSeq: prev.nextSeq + 1,
      ids: [...prev.ids.slice(0, value.length), `kv-${prev.nextSeq}`],
    }))
    onChange([...value, { key: '', value: '' }])
  }

  function removeRow(index: number) {
    setRowState((prev) => ({
      nextSeq: prev.nextSeq,
      ids: prev.ids.filter((_, i) => i !== index),
    }))
    const next = [...value]
    next.splice(index, 1)
    onChange(next)
  }

  return (
    <div data-slot="key-value-editor" className={cn('flex flex-col gap-2', className)}>
      {value.map((pair, index) => (
        <div key={effectiveIds[index] ?? `kv-fallback-${index}`} className="flex items-center gap-2">
          <Input
            size="sm"
            value={pair.key}
            placeholder={resolvedKeyPlaceholder}
            aria-label={keyAriaLabel ?? resolvedKeyPlaceholder}
            readOnly={readonly}
            disabled={disabled}
            onChange={(event) => updateRow(index, 'key', event.target.value)}
            className="min-w-0 flex-1 font-mono"
          />
          {isSecret ? (
            <SecretInput
              size="sm"
              value={pair.value}
              placeholder={resolvedValuePlaceholder}
              aria-label={valueAriaLabel ?? resolvedValuePlaceholder}
              readOnly={readonly}
              disabled={disabled}
              onChange={(nextVal) => updateRow(index, 'value', nextVal)}
              className="min-w-0 flex-1 font-mono"
            />
          ) : (
            <Input
              size="sm"
              type="text"
              value={pair.value}
              placeholder={resolvedValuePlaceholder}
              aria-label={valueAriaLabel ?? resolvedValuePlaceholder}
              readOnly={readonly}
              disabled={disabled}
              onChange={(event) => updateRow(index, 'value', event.target.value)}
              className="min-w-0 flex-1 font-mono"
            />
          )}
          {!readonly && (
            <IconButton
              label={m.common_delete()}
              size="sm"
              quiet
              disabled={disabled}
              onClick={() => removeRow(index)}
              className="shrink-0 text-ink-3 hover:text-danger max-md:size-10"
            >
              <X size={14} strokeWidth={1.75} aria-hidden="true" />
            </IconButton>
          )}
        </div>
      ))}

      {!readonly && (
        <Button
          type="button"
          variant="secondary"
          size="xs"
          shape="rounded"
          disabled={effectiveDisabled}
          leadingIcon={<Plus size={13.5} strokeWidth={1.75} aria-hidden="true" />}
          onClick={addRow}
          className="w-fit max-md:h-10 max-md:w-full"
        >
          {addLabel || m.common_add()}
        </Button>
      )}
    </div>
  )
}
