import {
  Input,
  NumberField,
  SearchableSelect,
  SecretInput,
  SettingsRow,
  Switch,
  Textarea,
  cn,
  type SecretInputRefValue,
  type SecretInputValue,
} from '@memohai/ui'
import { CircleAlert } from 'lucide-react'
import { useState } from 'react'
import { useMessages } from '@/infra/i18n'
import {
  KeyValueEditor,
  pairsToRecord,
  recordToPairs,
  type KeyValuePair,
} from './KeyValueEditor'

export interface SchemaFieldConstraint {
  readonly min?: number
  readonly max?: number
  readonly step?: number
}

/**
 * Structural contract matching server-declared `config_schema.fields` across
 * Channels, Voice/Video providers, Web Search, and Fetch providers.
 */
export interface SchemaFieldSpec {
  readonly type?: string
  readonly title?: string
  readonly description?: string
  readonly placeholder?: string
  readonly example?: unknown
  readonly enum?: readonly string[]
  readonly multiline?: boolean
  readonly readonly?: boolean
  readonly required?: boolean
  readonly secret?: boolean
  readonly constraint?: SchemaFieldConstraint | null
}

export interface SchemaFieldProps {
  readonly field: SchemaFieldSpec
  readonly fieldKey: string
  readonly idPrefix: string
  readonly value: unknown
  readonly onChange: (value: unknown) => void
  /**
   * For write-only `secret` fields: signals a secret is already persisted on the server
   * so leaving the field untouched displays a masked placeholder and avoids overwriting it.
   */
  readonly secretSaved?: boolean
  readonly maskedPlaceholder?: string
  readonly onClearSecret?: () => void
  readonly disabled?: boolean
  readonly error?: string
  /** Render control without the outer `SettingsRow` wrapper (e.g. inside dialogs/custom stacks). */
  readonly bare?: boolean
  readonly className?: string
}

export type SchemaBinding = Pick<SchemaFieldProps,
  'field' | 'fieldKey' | 'value' | 'onChange' | 'disabled' | 'error' | 'secretSaved'>

function isSecretRefValue(value: unknown): value is SecretInputRefValue {
  return (
    typeof value === 'object'
    && value !== null
    && (value as { kind?: unknown }).kind === 'secret_ref'
    && typeof (value as { ref?: unknown }).ref === 'string'
  )
}

function serializedRecordKey(pairs: readonly KeyValuePair[]): string {
  return JSON.stringify(pairsToRecord(pairs))
}

export function describeSchemaField(field: SchemaFieldSpec, fieldKey: string) {
  const isKeyValueField =
    field.type === 'key-value' || field.type === 'object' || fieldKey === 'headers'
  const isSecretField = field.type === 'secret' || field.type === 'password' || Boolean(field.secret)
  const isMultiline = !isSecretField && (field.type === 'textarea' || Boolean(field.multiline))
  const isBoolField = field.type === 'bool' || field.type === 'boolean'
  const isEnumField = Boolean(field.enum?.length) && (field.type === 'enum' || !field.type || field.type === 'string' || field.type === 'text')
  const isNumberField = field.type === 'number' || field.type === 'integer'
  return { isKeyValueField, isMultiline, isSecretField, isBoolField, isEnumField, isNumberField }
}

export function SchemaField({
  field,
  fieldKey,
  idPrefix,
  value,
  onChange,
  secretSaved = false,
  maskedPlaceholder,
  onClearSecret,
  disabled = false,
  error,
  bare = false,
  className,
}: SchemaFieldProps) {
  const m = useMessages()
  const fieldId = `${idPrefix}-${fieldKey}`
  const label = field.title || fieldKey
  const isReadonly = Boolean(field.readonly)
  const effectiveDisabled = disabled || isReadonly

  const {
    isKeyValueField, isMultiline, isSecretField, isBoolField, isEnumField, isNumberField,
  } = describeSchemaField(field, fieldKey)
  const fullWidth = isMultiline || isKeyValueField

  const defaultPlaceholder =
    field.placeholder?.trim() || (!isSecretField && field.example != null ? String(field.example) : '')
  const inputPlaceholder = defaultPlaceholder || m.connectors_credentialPlaceholder({ field: label })

  const [localRows, setLocalRows] = useState<KeyValuePair[]>(() => {
    if (!isKeyValueField) return []
    return recordToPairs(value) ?? []
  })
  const [prevSerializedIncoming, setPrevSerializedIncoming] = useState<string>(() => {
    if (!isKeyValueField) return ''
    const incoming = recordToPairs(value)
    return incoming ? serializedRecordKey(incoming) : '__null__'
  })

  // Reconcile incoming external record changes without clobbering newly added blank rows.
  if (isKeyValueField) {
    const incoming = recordToPairs(value)
    const incomingKey = incoming ? serializedRecordKey(incoming) : '__null__'
    if (incomingKey !== prevSerializedIncoming) {
      setPrevSerializedIncoming(incomingKey)
      if (incoming === null) {
        if (Object.keys(pairsToRecord(localRows)).length > 0) {
          setLocalRows([])
        }
      } else if (incomingKey !== serializedRecordKey(localRows)) {
        setLocalRows(incoming)
      }
    }
  }

  function handleKeyValueChange(nextRows: KeyValuePair[]) {
    setLocalRows(nextRows)
    const nextRecord = pairsToRecord(nextRows)
    setPrevSerializedIncoming(JSON.stringify(nextRecord))
    onChange(nextRecord)
  }

  const stringValue =
    typeof value === 'string' || typeof value === 'number' ? String(value) : ''
  const numberValue = typeof value === 'number' && Number.isFinite(value) ? value : null
  const boolValue =
    value === undefined || value === null ? field.example === true : Boolean(value)

  let control: React.ReactNode

  if (isKeyValueField) {
    const isHeaders = fieldKey === 'headers'
    control = (
      <KeyValueEditor
        value={localRows}
        onChange={handleKeyValueChange}
        readonly={isReadonly}
        disabled={disabled}
        secret={isHeaders || Boolean(field.secret)}
        keyPlaceholder={isHeaders ? m.webSearch_headerName() : undefined}
        valuePlaceholder={isHeaders ? m.webSearch_headerValue() : undefined}
        keyAriaLabel={isHeaders ? m.webSearch_headerName() : label}
        valueAriaLabel={isHeaders ? m.webSearch_headerValue() : label}
        addLabel={isHeaders ? m.webSearch_addHeader() : undefined}
      />
    )
  } else if (isMultiline) {
    control = (
      <Textarea
        id={fieldId}
        value={stringValue}
        placeholder={inputPlaceholder}
        readOnly={isReadonly}
        disabled={disabled}
        invalid={Boolean(error)}
        rows={4}
        onChange={(event) => onChange(event.target.value)}
        className="min-h-24 resize-none"
      />
    )
  } else if (isSecretField) {
    const secretVal: SecretInputValue = isSecretRefValue(value) ? value : stringValue
    const secretPlaceholder =
      secretSaved && !stringValue
        ? (maskedPlaceholder || defaultPlaceholder || '••••••••')
        : inputPlaceholder
    control = (
      <SecretInput
        invalid={Boolean(error)}
        id={fieldId}
        value={secretVal}
        onChange={(nextVal) => onChange(nextVal)}
        onClearRef={onClearSecret}
        maskedPreview={maskedPlaceholder || '••••••••'}
        placeholder={secretPlaceholder}
        showLabel={m.common_showSecretField({ field: label })}
        hideLabel={m.common_hideSecretField({ field: label })}
        readOnly={isReadonly}
        disabled={disabled}
        aria-label={label}
      />
    )
  } else if (isBoolField) {
    control = (
      <div className="flex @[420px]/settings-card:justify-end">
        <Switch
          id={fieldId}
          checked={boolValue}
          disabled={effectiveDisabled}
          aria-label={label}
          onCheckedChange={(checked) => onChange(Boolean(checked))}
        />
      </div>
    )
  } else if (isEnumField && field.enum && field.enum.length > 0) {
    control = (
      <SearchableSelect
        id={fieldId}
        value={stringValue}
        onValueChange={(nextVal) => onChange(nextVal)}
        options={field.enum.map((opt) => ({ value: opt, label: opt }))}
        placeholder={defaultPlaceholder || label}
        disabled={effectiveDisabled}
        invalid={Boolean(error)}
        showGroupHeaders={false}
        aria-label={label}
      />
    )
  } else if (isNumberField) {
    control = (
      <NumberField
        id={fieldId}
        value={numberValue}
        placeholder={inputPlaceholder}
        readOnly={isReadonly}
        disabled={disabled}
        invalid={Boolean(error)}
        min={field.constraint?.min}
        max={field.constraint?.max}
        step={field.constraint?.step ?? 1}
        format={{ useGrouping: false }}
        aria-label={label}
        onValueChange={(nextVal) => onChange(nextVal === null ? undefined : nextVal)}
      />
    )
  } else {
    control = (
      <Input
        id={fieldId}
        type="text"
        value={stringValue}
        placeholder={inputPlaceholder}
        readOnly={isReadonly}
        disabled={disabled}
        invalid={Boolean(error)}
        onChange={(event) => onChange(event.target.value)}
      />
    )
  }

  const errorBlock = error ? (
    <p role="alert" className="mt-1.5 flex items-center gap-1.5 text-[12px] text-danger">
      <CircleAlert size={13} strokeWidth={1.75} className="shrink-0" aria-hidden="true" />
      <span>{error}</span>
    </p>
  ) : null

  if (bare) {
    return (
      <div data-slot="schema-field" className={cn('space-y-1.5', className)}>
        <label
          htmlFor={isKeyValueField ? undefined : fieldId}
          className="inline-flex items-center gap-1 text-[13px] leading-snug font-medium text-ink"
        >
          <span>{label}</span>
          {field.required && (
            <span aria-hidden="true" className="text-danger">
              *
            </span>
          )}
        </label>
        {field.description && (
          <p className="text-[12.5px] leading-relaxed text-ink-3">{field.description}</p>
        )}
        {control}
        {errorBlock}
      </div>
    )
  }

  return (
    <SettingsRow
      stack={fullWidth ? 'always' : 'sm'}
      className={className}
      label={
        <label
          htmlFor={isKeyValueField ? undefined : fieldId}
          className="inline-flex items-center gap-1"
        >
          <span>{label}</span>
          {field.required && (
            <span aria-hidden="true" className="text-danger">
              *
            </span>
          )}
        </label>
      }
      description={field.description}
    >
      <div className={fullWidth ? 'w-full' : 'w-full @[420px]/settings-card:w-72'}>
        {control}
        {errorBlock}
      </div>
    </SettingsRow>
  )
}
