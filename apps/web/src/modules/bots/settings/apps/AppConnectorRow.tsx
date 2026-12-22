import { Button, ConfirmPopover, IconButton, SettingsRow, Switch } from '@memohai/ui'
import { RotateCw, Trash2 } from 'lucide-react'
import type { ReactNode } from 'react'
import type { AppItem } from '@/data'
import { useMessages } from '@/infra/i18n'
import { AppConnectorIcon } from '@/shared/icons'

interface ConnectionControls {
  readonly id: string
  readonly enabled: boolean
  readonly needsReauth: boolean
  readonly pending: ReadonlySet<string>
  readonly onReauthorize?: () => void
  readonly onToggle: (enabled: boolean) => void
  readonly onDisconnect: () => Promise<void> | void
}

interface AppConnectorRowProps {
  readonly app?: AppItem
  readonly type?: string
  readonly name: string
  readonly status: ReactNode
  readonly error?: string
  readonly disabled: boolean
  readonly onAuthorize?: () => void
  readonly connection?: ConnectionControls
}

export function AppConnectorRow({
  app,
  type,
  name,
  status,
  error,
  disabled,
  onAuthorize,
  connection,
}: AppConnectorRowProps) {
  const m = useMessages()
  const pending = !connection?.id || connection.pending.has(connection.id)
  const authDisabled = disabled || pending

  return (
    <SettingsRow
      stack="sm"
      className="wrap-anywhere"
      label={name}
      leading={
        <span className="flex size-8 items-center justify-center overflow-hidden rounded-lg bg-hover-soft">
          <AppConnectorIcon app={app} type={type} />
        </span>
      }
      description={
        <>
          {status}
          {error && (
            <span className="block text-danger">{m.connectors_toolDiscoveryFailed({ error })}</span>
          )}
        </>
      }
    >
      {(onAuthorize || connection) && (
        <div className="flex flex-wrap items-center justify-end gap-1.5">
          {onAuthorize && (
            <Button size="xs" variant="secondary" disabled={disabled} onClick={onAuthorize}>
              {m.apps_connector_authorize()}
            </Button>
          )}
          {connection && (
            <>
              {connection.needsReauth ? (
                <Button
                  size="xs"
                  variant="secondary"
                  disabled={authDisabled}
                  loading={connection.pending.has(`${connection.id}:reauth`)}
                  onClick={connection.onReauthorize}
                >
                  {m.connectors_reauthorize()}
                </Button>
              ) : connection.onReauthorize ? (
                <IconButton
                  label={m.connectors_reauthorize()}
                  size="xs"
                  quiet
                  disabled={authDisabled}
                  onClick={connection.onReauthorize}
                >
                  <RotateCw size={14} strokeWidth={1.7} aria-hidden />
                </IconButton>
              ) : null}
              <Switch
                checked={connection.enabled}
                disabled={pending}
                aria-label={name}
                onCheckedChange={connection.onToggle}
              />
              <ConfirmPopover
                destructive
                title={m.connectors_disconnectTitle()}
                description={m.connectors_disconnectDescription({ name })}
                confirmLabel={m.connectors_disconnect()}
                cancelLabel={m.common_cancel()}
                disabled={authDisabled}
                onConfirm={connection.onDisconnect}
                trigger={
                  <IconButton label={m.connectors_disconnect()} size="xs" quiet disabled={authDisabled}>
                    <Trash2 size={14} strokeWidth={1.7} aria-hidden />
                  </IconButton>
                }
              />
            </>
          )}
        </div>
      )}
    </SettingsRow>
  )
}
