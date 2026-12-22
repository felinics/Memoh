import { Button, ConfirmPopover, IconButton, SettingsRow, SettingsSection, Switch, cn } from '@memohai/ui'
import { Trash2 } from 'lucide-react'
import type { ReactNode } from 'react'
import { getMessages, useMessages } from '@/infra/i18n'
import { ProviderIcon } from '@/shared/icons'
import { form, type FormInput, type SettingsAction, type ToggleField } from '@/shared/settings/form'
import { settings, type NativePanelProps } from '@/shared/settings/native-panel'
import { SettingsInput } from '@/shared/settings/SettingsInput'
import { avatarInitials } from './gallery-sections'
import { ProviderIdentityCard } from './ProviderSectionGroup'

export interface ProviderHeader {
  name: string
  enable: ToggleField
  remove?: SettingsAction
}

export function providerDelete(name: string, run: () => void, disabled: boolean, title?: string) {
  const m = getMessages()
  return form.action('delete', m.common_delete(), run, {
    disabled, tone: 'danger', confirm: { title: title ?? m.provider_deleteConfirm(), description: name },
  })
}

export function nativeProviderPage(page: NativePanelProps, header: ProviderHeader): NativePanelProps {
  return {
    ...page, title: header.name || page.title,
    groups: [settings.group(undefined, header.enable)],
    footer: [header.remove],
  }
}

export function ProviderHeading({ header, icon, monochrome, leading, showEnableLabel }: {
  header: ProviderHeader
  icon?: string
  monochrome?: boolean
  leading?: ReactNode
  showEnableLabel?: boolean
}) {
  const m = useMessages()
  const { name, enable, remove } = header
  const initials = <span className="text-[12px] font-medium text-ink-3">{avatarInitials(name, '?')}</span>
  return (
    <ProviderIdentityCard
      name={name}
      media={leading ? 'bare' : 'avatar'}
      leading={leading ?? (icon ? (
        <ProviderIcon icon={icon} monochrome={monochrome} size={22} className="size-5.5">
          {initials}
        </ProviderIcon>
      ) : initials)}
      actions={
        <>
          {remove?.confirm && (
            <ConfirmPopover
              title={remove.confirm.title}
              confirmLabel={remove.label}
              cancelLabel={m.common_cancel()}
              destructive
              disabled={remove.disabled}
              onConfirm={remove.run}
              trigger={
                <IconButton label={remove.label} size="sm" disabled={remove.disabled} className="text-ink-3 hover:text-danger max-md:size-10">
                  <Trash2 size={15} strokeWidth={1.75} aria-hidden="true" />
                </IconButton>
              }
            />
          )}
          {showEnableLabel && <span className="text-[12.5px] text-ink-3">{enable.label}</span>}
          <Switch
            label={enable.label}
            checked={enable.checked}
            disabled={enable.disabled}
            onCheckedChange={enable.onChange}
          />
        </>
      }
    />
  )
}

export function ProviderConfiguration({ id, title, save, saving, beforeSave, afterSave, children }: {
  id?: string
  title: string
  save: SettingsAction
  saving: boolean
  beforeSave?: ReactNode
  afterSave?: ReactNode
  children: ReactNode
}) {
  return (
    <form id={id} onSubmit={event => {
      event.preventDefault()
      if (!save.disabled) save.run()
    }}>
      <SettingsSection
        title={title}
        footerClassName={cn('max-md:px-4 max-md:py-3', beforeSave && 'max-md:grid max-md:grid-cols-2 max-md:gap-2.5')}
        footer={
          <>
            {save.description && (
              <p role="alert" className="col-span-full w-full text-[12.5px] leading-relaxed text-danger">
                {save.description}
              </p>
            )}
            {beforeSave}
            <Button
              type="submit"
              variant="primary"
              size="sm"
              loading={saving}
              disabled={save.disabled}
              className="max-md:h-10 max-md:w-full"
            >
              {save.label}
            </Button>
            {afterSave}
          </>
        }
      >
        {children}
      </SettingsSection>
    </form>
  )
}

export function ProviderField({ item, prefix }: { item: FormInput; prefix: string }) {
  const id = `${prefix}-${item.id}`
  return (
    <SettingsRow
      stack="sm"
      label={<label htmlFor={id}>{item.label}</label>}
      description={item.description}
      className="max-md:flex-col max-md:items-stretch max-md:gap-2"
    >
      <div className="w-full md:w-72">
        <SettingsInput id={id} item={item} />
        {item.error && <p role="alert" className="mt-1 text-[12px] text-danger">{item.error}</p>}
      </div>
    </SettingsRow>
  )
}
