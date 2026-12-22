import { useRouter } from '@tanstack/react-router'
import { useMessages } from '@/infra/i18n'
import { ModelSelect, type ModelSelectProps } from '@/shared/model-select'
import { openSettingsOverlay } from '@/shared/routing'

type BotModelSelectProps = Omit<ModelSelectProps, 'variant' | 'placeholder' | 'popoverAlign' | 'onManageModels'> & {
  readonly providerTab?: 'models' | 'voice' | 'video'
}

export function BotModelSelect({
  models,
  value,
  noneLabel,
  providerTab = 'models',
  ...props
}: BotModelSelectProps) {
  const router = useRouter()
  const m = useMessages()
  // With no catalog entries, leave room for the picker's empty state. A saved
  // model that disappeared from the catalog must still be clearable.
  const canClear = models && (models.length > 0 || Boolean(value))
  const notSet = m.bots_settings_notSet()

  return (
    <ModelSelect
      {...props}
      models={models}
      value={value}
      variant="quiet"
      placeholder={notSet}
      onManageModels={() => openSettingsOverlay(router, 'providers', providerTab)}
      noneLabel={noneLabel ?? (canClear ? notSet : undefined)}
    />
  )
}
