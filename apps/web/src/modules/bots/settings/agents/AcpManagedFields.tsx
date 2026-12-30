import { FieldStack, FormStack, Input, SecretInput, Textarea } from '@memohai/ui'
import { useMessages } from '@/infra/i18n'
import {
  acpInputType,
  acpManagedFieldAutocomplete,
  acpManagedFieldHelp,
  acpManagedFieldLabel,
  acpManagedFieldName,
  acpManagedPlaceholder,
  normalizeAgentID,
  type AcpManagedField,
  type AcpProfile,
} from './agent-helpers'

export interface AcpManagedFieldsProps {
  readonly profile: AcpProfile
  readonly managed: Readonly<Record<string, string>>
  readonly fields: readonly AcpManagedField[]
  readonly onFieldChange: (fieldId: string, value: string) => void
  readonly onFieldCommit: () => void
}

export function AcpManagedFields({
  profile,
  managed,
  fields,
  onFieldChange,
  onFieldCommit,
}: AcpManagedFieldsProps) {
  const m = useMessages()
  return (
    <FormStack>
      {fields.map((field) => {
        const id = normalizeAgentID(field.id)
        const fieldKey = field.id || id
        const fieldName = acpManagedFieldName(profile, field)
        const label = acpManagedFieldLabel(profile, field, m)
        const help = acpManagedFieldHelp(profile, field)
        const placeholder = acpManagedPlaceholder(field)
        const value = managed[id] ?? ''

        return (
          <FieldStack
            key={fieldKey}
            label={label}
            htmlFor={fieldName}
            help={help || undefined}
            required={Boolean(field.required)}
            gap="card"
          >
            {field.type === 'textarea' ? (
              <Textarea
                id={fieldName}
                name={fieldName}
                value={value}
                rows={4}
                autoComplete="off"
                autoCapitalize="off"
                autoCorrect="off"
                spellCheck={false}
                placeholder={placeholder}
                onChange={(event) => {
                  if (id) onFieldChange(id, event.target.value)
                }}
                onBlur={onFieldCommit}
              />
            ) : field.type === 'password' ? (
              <div
                onBlur={(event) => {
                  if (!event.currentTarget.contains(event.relatedTarget)) {
                    onFieldCommit()
                  }
                }}
                onKeyDown={(event) => {
                  if (event.nativeEvent.isComposing || event.keyCode === 229) return
                  if (event.key === 'Enter') {
                    event.preventDefault()
                    onFieldCommit()
                  }
                }}
              >
                <SecretInput
                  id={fieldName}
                  name={fieldName}
                  value={value}
                  placeholder={placeholder}
                  aria-label={label}
                  onChange={(nextValue) => {
                    if (id) onFieldChange(id, nextValue)
                  }}
                />
              </div>
            ) : (
              <Input
                id={fieldName}
                name={fieldName}
                type={acpInputType(field.type)}
                value={value}
                autoComplete={acpManagedFieldAutocomplete(field)}
                autoCapitalize="off"
                autoCorrect="off"
                spellCheck={false}
                placeholder={placeholder}
                onValueChange={(nextValue) => {
                  if (id) onFieldChange(id, nextValue)
                }}
                onBlur={onFieldCommit}
                onKeyDown={(event) => {
                  if (event.nativeEvent.isComposing || event.keyCode === 229) return
                  if (event.key === 'Enter') {
                    event.preventDefault()
                    onFieldCommit()
                  }
                }}
              />
            )}
          </FieldStack>
        )
      })}
    </FormStack>
  )
}
