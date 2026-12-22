import { useState } from 'react'
import { useMessages } from '@/infra/i18n'
import { settings, type SettingsItem } from '@/shared/settings/native-panel'
import { pairsToRecord, recordToPairs, type KeyValuePair } from './KeyValueEditor'
import { describeSchemaField, type SchemaBinding, type SchemaFieldSpec } from './SchemaField'

export type ConfigField = SchemaFieldSpec & { key: string }
interface Entry extends KeyValuePair { id: number }
interface Pairs { next: number; rows: readonly Entry[] }

// The configuration record cannot represent partially typed keys or blank new rows.
export function useNativeSchema(
  fields: readonly ConfigField[],
  values: Record<string, unknown>,
  onChange: (key: string, next: unknown) => void,
  locked: boolean,
) {
  return useNativeFields(fields.map(field => ({
    field, fieldKey: field.key, value: values[field.key], onChange: next => onChange(field.key, next), disabled: locked,
  })))
}

export function useNativeFields(fields: readonly SchemaBinding[]) {
  const m = useMessages()
  const [drafts, setDrafts] = useState<Record<string, Pairs>>({})

  return fields.flatMap((binding): SettingsItem[] => {
    const { field, fieldKey: key, value, onChange: update, error, secretSaved } = binding
    const { isKeyValueField, isSecretField, isMultiline, isBoolField, isEnumField, isNumberField } =
      describeSchemaField(field, key)
    const id = `config:${key}`
    const label = field.title || key
    const disabled = binding.disabled || field.readonly
    const extra = { description: field.description, disabled }
    const hint = field.placeholder || (field.example == null ? undefined : String(field.example))
    if (isKeyValueField) {
      const headers = key === 'headers'
      const secret = headers || field.secret
      const existing = recordToPairs(value) ?? []
      const draft = drafts[key] ?? {
        next: existing.length, rows: existing.map((pair, index) => ({ ...pair, id: index })),
      }
      function commit(rows: Entry[], next = draft.next) {
        setDrafts(previous => ({ ...previous, [key]: { rows, next } }))
        update(pairsToRecord(rows))
      }
      const change = (row: Entry, patch: Partial<KeyValuePair>) =>
        commit(draft.rows.map(item => item.id === row.id ? { ...item, ...patch } : item))
      return [
        settings.info(label, error ?? field.description),
        ...draft.rows.flatMap(row => [
          settings.field(`${id}:${row.id}:key`, headers ? m.webSearch_headerName() : m.mcp_placeholders_envKey(),
            row.key, key => change(row, { key }), { disabled }),
          settings.field(`${id}:${row.id}:value`, headers ? m.webSearch_headerValue() : m.mcp_placeholders_envValue(),
            row.value, value => change(row, { value }),
            { disabled, format: secret ? 'password' : undefined, hint: secret && row.value ? '••••••••' : undefined }),
          settings.action(`${id}:${row.id}:remove`, m.common_delete(),
            () => commit(draft.rows.filter(item => item.id !== row.id)), { disabled, tone: 'danger' }),
        ]),
        settings.action(`${id}:add`, headers ? m.webSearch_addHeader() : m.common_add(),
          () => commit([...draft.rows, { key: '', value: '', id: draft.next }], draft.next + 1), { disabled }),
      ]
    }

    if (isBoolField && !isSecretField) return [settings.toggle(id, label, Boolean(value ?? field.example === true), update, extra)]
    const text = typeof value === 'string' || typeof value === 'number' ? String(value) : ''
    if (isSecretField) {
      return [settings.field(id, label, text, update, { ...extra, error, format: 'password', hint: value || secretSaved ? '••••••••' : field.placeholder })]
    }
    if (isEnumField && field.enum) {
      return [settings.choice(id, label, text, field.enum.map(option => ({ label: option, value: option })), update, { ...extra, error })]
    }
    if (isNumberField) {
      const { min = -Infinity, max = Infinity } = field.constraint ?? {}
      return [settings.field(id, label, text, raw => {
        if (!raw.trim()) update(undefined)
        else if (Number.isFinite(Number(raw))) update(Math.min(max, Math.max(min, Number(raw))))
      }, { ...extra, error, format: 'number', hint })]
    }
    return [settings.field(id, label, text, update, { ...extra, error, hint, format: isMultiline ? 'multiline' : undefined })]
  })
}
