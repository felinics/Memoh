import {
  Button,
  CalloutBanner,
  Checkbox,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  FieldStack,
  FormStack,
  cn,
} from '@memohai/ui'
import { useId, useLayoutEffect, useRef, useState, type ReactNode } from 'react'
import { useMessages } from '@/infra/i18n'
import type { FormControl, FormRow } from './form'
import { SettingsInput, type FieldPresentation } from './SettingsInput'
import { useFormAction } from './useFormAction'

type DataAttributes = Partial<Record<`data-${string}`, string>>

interface WebPresentation {
  id?: string
  size?: 'md' | 'lg'
  showClose?: boolean
  dialog?: DataAttributes
  submit?: DataAttributes
  field?: (id: string) => FieldPresentation
  optionIcon?: (id: string, value: string) => ReactNode
  errorDetails?: ReactNode
}

interface SettingsFormProps {
  title: string
  description?: string
  open: boolean
  onOpenChange: (open: boolean) => void
  sections: readonly (readonly FormRow[])[]
  submit: { label: string; run: () => Promise<void>; disabled?: boolean }
  error?: string
  web?: WebPresentation
}

export function SettingsForm({
  title, description, open, onOpenChange, sections, submit, error, web,
}: SettingsFormProps) {
  const m = useMessages()
  const id = useId()
  const formId = web?.id ?? id
  const { pending, run, isRunning } = useFormAction<'submit'>()
  const busy = pending !== null
  const element = useRef<HTMLFormElement>(null)
  const [submissions, setSubmissions] = useState(0)

  // The footer stays visible while the field list scrolls. Reveal feedback only
  // after a submit, including retries that produce exactly the same error.
  useLayoutEffect(() => {
    if (!submissions) return
    const alert = element.current?.querySelector('[role="alert"]')
    if (!alert) return
    const target = alert.closest('[data-slot="field-stack"]') ?? alert
    target.scrollIntoView({ block: 'nearest' })
  }, [submissions])

  const close = () => {
    if (!isRunning()) onOpenChange(false)
  }
  const disabled = busy || submit.disabled
  function save() {
    if (disabled) return
    return run('submit', async () => {
      await submit.run()
      setSubmissions(count => count + 1)
    })
  }

  function renderControl(item: FormControl, index: number) {
    const key = item.type === 'info' ? `note:${index}` : item.id
    return <WebControl key={key} item={item} formId={formId} web={web} busy={busy} />
  }

  const large = web?.size === 'lg'
  const buttonSize = large ? 'md' : 'sm'
  return (
    <Dialog open={open} onOpenChange={next => { if (!next) close() }}>
      <DialogContent size={web?.size ?? 'md'} showClose={!busy && web?.showClose !== false} {...web?.dialog}>
        <DialogHeader className={large ? 'pr-8' : undefined}>
          <DialogTitle>{title}</DialogTitle>
          {description && <DialogDescription>{description}</DialogDescription>}
        </DialogHeader>
        <DialogBody>
          <form
            ref={element}
            id={formId}
            noValidate
            inert={busy}
            className={large ? 'py-1' : undefined}
            onSubmit={event => {
              event.preventDefault()
              void save()
            }}
          >
            <FormStack>
              {sections.flat().map((row, index) => {
                if (!('controls' in row)) return renderControl(row, index)
                const { controls } = row
                const first = controls[0]
                if (!first) return null
                const key = first.type === 'info' ? `row:${index}` : first.id
                return (
                  <div key={key} className={cn('grid grid-cols-1 gap-3', controls.length > 1 && columns[row.columns])}>
                    {controls.map(renderControl)}
                  </div>
                )
              })}
              {error && <CalloutBanner tone="danger" description={error} details={web?.errorDetails} />}
            </FormStack>
          </form>
        </DialogBody>
        <DialogFooter>
          <Button type="button" variant="secondary" size={buttonSize} disabled={busy} onClick={close}>
            {m.common_cancel()}
          </Button>
          <Button
            type="submit"
            form={formId}
            variant="primary"
            size={buttonSize}
            loading={busy}
            disabled={disabled}
            {...web?.submit}
          >
            {submit.label}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

const columns = {
  'narrow-start': 'sm:grid-cols-[9.5rem_minmax(0,1fr)]',
  'narrow-end': 'sm:grid-cols-[minmax(0,1fr)_8.5rem]',
  equal: 'sm:grid-flow-col sm:auto-cols-fr sm:grid-cols-none',
}

const inset = 'rounded-inset border border-inset-border bg-inset px-3.5 py-3'

function WebControl({ item, formId, web, busy }: {
  item: FormControl
  formId: string
  web?: WebPresentation
  busy: boolean
}) {
  if (item.type === 'info') {
    return <div className={cn(inset, 'text-[12.5px] leading-relaxed text-ink-2')}>{item.label}</div>
  }
  const field = web?.field?.(item.id)
  const id = field?.id ?? `${formId}-${item.id}`
  const disabled = busy || item.disabled
  if (item.type === 'toggle') {
    return (
      <div className={item.description ? inset : 'pt-1'}>
        <Checkbox
          {...field}
          id={id}
          checked={item.checked}
          onCheckedChange={item.onChange}
          disabled={disabled}
          label={item.label}
          description={item.description}
        />
      </div>
    )
  }
  return (
    <FieldStack label={item.label} htmlFor={id} error={item.error} help={item.description}>
      <SettingsInput item={item} id={id} disabled={disabled} field={field} optionIcon={web?.optionIcon} />
    </FieldStack>
  )
}
