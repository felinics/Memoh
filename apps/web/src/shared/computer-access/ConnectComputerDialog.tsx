import {
  Button,
  CalloutBanner,
  CodePanel,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  SegmentedControl,
  SegmentedItem,
  SettingsRow,
  SettingsSection,
  Spinner,
  Switch,
} from '@memohai/ui'
import { useState } from 'react'
import { toast } from 'sonner'
import {
  buildRuntimeConnectCommand,
  detectRuntimeHostPlatform,
  resolveRuntimeNpmPackage,
  sdkApiBaseUrl,
  type RemoteRuntimeRecord,
  type RuntimeHostPlatform,
} from '@/data'
import { copySensitiveText } from '@/infra/native-mobile'
import { useMessages } from '@/infra/i18n'
import { NativePanel, settings, useNativePanel } from '@/shared/settings/native-panel'
import { useRetainedValue } from '@/shared/dialog/useRetainedValue'
import { ComputerAccessList } from './ComputerAccessList'

export interface ConnectComputerDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly credential: RemoteRuntimeRecord | null
  readonly existing?: boolean
  readonly adoptedName?: string
  readonly readFailed: boolean
  readonly onRetry: () => void
}

const PLATFORM_OPTIONS: readonly { readonly value: RuntimeHostPlatform; readonly label: string }[] = [
  { value: 'windows', label: 'Windows' },
  { value: 'macos', label: 'macOS' },
  { value: 'linux', label: 'Linux' },
]

export function ConnectComputerDialog({
  open,
  onOpenChange,
  credential,
  existing = false,
  adoptedName,
  readFailed,
  onRetry,
}: ConnectComputerDialogProps) {
  const m = useMessages()
  const native = useNativePanel()
  const [replaceBinding, setReplaceBinding] = useState(false)
  const [platform, setPlatform] = useState<RuntimeHostPlatform>(() => detectRuntimeHostPlatform())
  const displayedName = useRetainedValue(adoptedName, open)
  const displayCredential = useRetainedValue(credential, open)
  const displayExisting = useRetainedValue(existing, open) ?? false
  const displayRuntimeId = displayCredential?.id ?? ''

  const [prevOpen, setPrevOpen] = useState(open)
  if (open !== prevOpen) {
    setPrevOpen(open)
    if (open) {
      setReplaceBinding(false)
      setPlatform(detectRuntimeHostPlatform())
    }
  }

  const commandFor = (item: RemoteRuntimeRecord | null | undefined) => buildRuntimeConnectCommand(
    sdkApiBaseUrl(), item, resolveRuntimeNpmPackage(), replaceBinding ? 'replace' : 'connect', platform,
  )
  const command = commandFor(displayCredential)

  if (native) {
    if (!open) return null
    const close = () => onOpenChange(false)
    if (displayedName) {
      return (
        <ComputerAccessList
          runtime={{ id: displayRuntimeId, name: displayedName }}
          nativePage={{ close, done: m.computerConnect_finish() }}
        />
      )
    }
    return (
      <NativePanel
        name="runtimes/connect"
        title={displayExisting ? m.computerConnect_restore() : m.computerConnect_title()}
        onBack={close}
        groups={[
          settings.group(
            displayExisting
              ? m.computerConnect_existingDescription({ name: displayCredential?.name || displayCredential?.hostname || '' })
              : m.computerConnect_commandDescription(),
            settings.choice('platform', m.computerConnect_platformLabel(), platform, PLATFORM_OPTIONS, setPlatform, { tabs: true }),
            settings.toggle('replace', m.computerConnect_replaceAction(), replaceBinding, setReplaceBinding,
              { description: m.computerConnect_replaceDescription() }),
            settings.action('copy', m.common_copy(), async () => {
              if (await copySensitiveText(command)) toast.success(m.common_copied())
              else toast.error(m.common_copyFailed())
            }, { description: commandFor({ ...displayCredential, key: '••••••' }), disabled: !command }),
          ),
          settings.group(undefined, readFailed
            ? settings.action('retry', m.common_retry(), onRetry, { description: m.runtimes_loadFailed() })
            : settings.info(m.computerConnect_waiting())),
        ]}
      />
    )
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="lg" showClose>
        {!displayedName ? (
          <>
            <DialogHeader className="pr-8">
              <DialogTitle>
                {displayExisting ? m.computerConnect_restore() : m.computerConnect_title()}
              </DialogTitle>
              <DialogDescription>
                {displayExisting
                  ? m.computerConnect_existingDescription({
                      name: displayCredential?.name || displayCredential?.hostname || '',
                    })
                  : m.computerConnect_commandDescription()}
              </DialogDescription>
            </DialogHeader>

            <DialogBody className="space-y-4">
              <SegmentedControl
                label={m.computerConnect_platformLabel()}
                size="sm"
                className="w-fit"
              >
                {PLATFORM_OPTIONS.map((item) => (
                  <SegmentedItem
                    key={item.value}
                    active={platform === item.value}
                    onClick={() => setPlatform(item.value)}
                  >
                    {item.label}
                  </SegmentedItem>
                ))}
              </SegmentedControl>

              <SettingsSection bordered>
                <SettingsRow
                  label={m.computerConnect_replaceAction()}
                  description={m.computerConnect_replaceDescription()}
                >
                  <Switch
                    checked={replaceBinding}
                    aria-label={m.computerConnect_replaceAction()}
                    onCheckedChange={setReplaceBinding}
                    className="shrink-0"
                  />
                </SettingsRow>
              </SettingsSection>

              <CodePanel
                code={command}
                wrap
                copyLabel={m.common_copy()}
                copiedLabel={m.common_copied()}
                onCopy={() => toast.success(m.common_copied())}
              />

              {readFailed ? (
                <CalloutBanner
                  tone="danger"
                  description={m.runtimes_loadFailed()}
                  action={<Button size="xs" variant="secondary" onClick={onRetry}>{m.common_retry()}</Button>}
                />
              ) : (
                <CalloutBanner
                  tone="neutral"
                  icon={<Spinner size="sm" className="text-ink-2" />}
                  description={m.computerConnect_waiting()}
                />
              )}
            </DialogBody>

            <DialogFooter>
              <Button type="button" variant="ghost" size="sm" onClick={() => onOpenChange(false)}>
                {m.common_cancel()}
              </Button>
            </DialogFooter>
          </>
        ) : (
          <>
            <DialogHeader className="pr-8">
              <DialogTitle className="break-words">{displayedName}</DialogTitle>
              <DialogDescription>{m.computerAccess_subtitleRuntime()}</DialogDescription>
            </DialogHeader>

            <DialogBody>
              {displayRuntimeId && (
                <ComputerAccessList runtime={{ id: displayRuntimeId, name: displayedName }} />
              )}
            </DialogBody>

            <DialogFooter>
              <Button type="button" variant="primary" size="sm" onClick={() => onOpenChange(false)}>
                {m.computerConnect_finish()}
              </Button>
            </DialogFooter>
          </>
        )}
      </DialogContent>
    </Dialog>
  )
}
