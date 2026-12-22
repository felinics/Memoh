import { SettingsSection } from '@memohai/ui'
import { useMessages } from '@/infra/i18n'
import { AcpManagedFields } from './AcpManagedFields'
import type { ACPAgentForm, AcpProfile } from './agent-helpers'

export interface SettingsAcpDetailProps {
  readonly profile: AcpProfile
  readonly setup: ACPAgentForm
  readonly onFieldChange: (fieldId: string, value: string) => void
  readonly onCommit: () => void
}

export function SettingsAcpDetail({
  profile,
  setup,
  onFieldChange,
  onCommit,
}: SettingsAcpDetailProps) {
  const m = useMessages()
  const fields = profile.managed_fields ?? []

  return (
    <div className="space-y-5">
      <SettingsSection title={m.bots_settings_acpLaunchSection()}>
        {fields.length > 0 && (
          <div className="px-3.5 py-4">
            <AcpManagedFields
              profile={profile}
              managed={setup.managed}
              fields={fields}
              onFieldChange={onFieldChange}
              onFieldCommit={onCommit}
            />
          </div>
        )}
      </SettingsSection>
    </div>
  )
}
