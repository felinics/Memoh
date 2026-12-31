import { Button, ConfirmPopover, IconButton, SettingsSection } from '@memohai/ui'
import { Plus, Trash2 } from 'lucide-react'
import { getMessages, useMessages } from '@/infra/i18n'
import { form } from '@/shared/settings/form'
import { settings } from '@/shared/settings/native-panel'
import { ModelListRow } from './ProviderSectionGroup'

interface MediaModel { id?: string; name?: string; model_id?: string }

export function mediaModels<T extends MediaModel>(props: {
  title: string
  empty: string
  importLabel: string
  models: readonly T[]
  configured: boolean
  importing: boolean
  loading: boolean
  retry?: () => void
  onAdd: () => void
  onImport: () => void
  onEdit: (model: T) => void
  onDelete: (id: string) => void
  deleting: boolean
}) {
  const m = getMessages()
  const message = props.retry ? m.models_loadFailed()
    : props.loading ? m.common_loading()
    : props.models.length ? undefined : props.empty
  return {
    title: props.title,
    message,
    retry: props.retry && form.action('retryModels', m.common_retry(), props.retry),
    add: props.configured && form.action('add', m.models_addModel(), props.onAdd, { tone: 'link' }),
    importAction: props.configured && form.action('import', props.importLabel, props.onImport, { disabled: props.importing }),
    rows: props.models.map(model => {
      const label = model.name || model.model_id || ''
      const description = model.name && model.name !== model.model_id ? model.model_id : undefined
      const edit = model.id
        ? form.action(`model:${model.id}`, label, () => props.onEdit(model), { tone: 'link', description })
        : undefined
      const remove = model.id ? removeModel(model.id, label, props.onDelete, props.deleting) : undefined
      return { key: model.id || model.model_id, label, description, edit, remove }
    }),
  }
}

function removeModel(id: string, title: string, onDelete: (id: string) => void, disabled: boolean) {
  const m = getMessages()
  return form.action('delete', m.common_delete(), () => onDelete(id), {
    tone: 'danger', disabled, confirm: { title: m.models_deleteModelConfirm(), description: title },
  })
}

export function mediaEditor(
  id: string, title: string, onBack: () => void, onDelete: (id: string) => void, deleting: boolean,
) {
  return {
    name: `providers/media/${id}`, title, onBack,
    remove: removeModel(id, title, onDelete, deleting),
  }
}

export type MediaModels = ReturnType<typeof mediaModels>

export function nativeMediaModels({ title, message, retry, add, importAction, rows }: MediaModels) {
  return settings.group(title, importAction, add,
    message ? settings.info(message) : undefined, retry,
    ...rows.map(row => row.edit ?? settings.info(row.label, row.description)))
}

export function MediaModelList({ title, message, retry, add, importAction, rows }: MediaModels) {
  const m = useMessages()
  return (
    <SettingsSection
      dividerInset="0.875rem"
      title={title}
      action={add && importAction && (
        <div className="flex items-center gap-2 max-md:flex-wrap max-md:justify-end">
          <Button
            variant="secondary" size="xs" className="max-md:h-9 max-md:px-3"
            loading={importAction.disabled} onClick={importAction.run}
          >
            {importAction.label}
          </Button>
          <Button
            variant="primary" size="xs" className="max-md:h-9 max-md:px-3"
            leadingIcon={<Plus size={13} strokeWidth={1.75} aria-hidden="true" />}
            onClick={add.run}
          >
            {add.label}
          </Button>
        </div>
      )}
    >
      {message && (
        <div className="flex items-center justify-center gap-3 px-4 py-10 text-[12.5px] text-ink-3">
          {message}
          {retry && <Button variant="secondary" size="sm" onClick={retry.run}>{retry.label}</Button>}
        </div>
      )}
      {rows.map(({ key, label, description, edit, remove }, index) => (
        <ModelListRow
          key={key ?? index}
          label={label}
          meta={description}
          onEdit={edit?.run}
          trailing={remove?.confirm && (
            <ConfirmPopover
              title={remove.confirm.title}
              confirmLabel={remove.label}
              cancelLabel={m.common_cancel()}
              destructive
              loading={remove.disabled}
              onConfirm={remove.run}
              trigger={
                <IconButton
                  label={remove.label} size="xs" quiet
                  className="shrink-0 text-ink-3 opacity-0 transition-opacity group-hover/model-row:opacity-100 hover:text-danger focus-visible:opacity-100 [@media(hover:none)]:opacity-100 max-md:size-11"
                >
                  <Trash2 size={13.5} strokeWidth={1.75} aria-hidden="true" />
                </IconButton>
              }
            />
          )}
        />
      ))}
    </SettingsSection>
  )
}
