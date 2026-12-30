import { useState } from 'react'
import {
  Avatar3D,
  AvatarCustomizer,
  Button,
  prefersReducedMotion,
  randomAvatarConfig,
  type BotAvatarConfig,
} from '@memohai/ui'
import { Shuffle, SlidersHorizontal } from 'lucide-react'
import { useMessages } from '@/infra/i18n'
import { buildAvatarCustomizerLabels } from '@/shared/bot-avatar'
import { useTheme } from '@/shared/theme'

interface BotAvatarPickerProps {
  readonly value: BotAvatarConfig
  readonly onChange: (patch: Partial<BotAvatarConfig>) => void
  readonly disabled: boolean
  readonly seedKey: string
  readonly centered?: boolean
}

export function BotAvatarPicker({ value, onChange, disabled, seedKey, centered = false }: BotAvatarPickerProps) {
  const [open, setOpen] = useState(false)
  const { isDark } = useTheme()
  const m = useMessages()
  return (
    <fieldset disabled={disabled} className="min-w-0">
      <div className={centered ? 'flex flex-col items-center gap-2' : 'flex items-center gap-4'}>
        <Avatar3D
          config={value}
          seedKey={seedKey}
          size={centered ? 88 : 72}
          isDark={isDark}
          gazeScope="window"
          reducedMotion={prefersReducedMotion()}
          clickToPoke
        />
        <div className="flex flex-wrap items-center justify-center gap-1.5">
          <Button
            type="button"
            variant="secondary"
            size="sm"
            aria-expanded={open}
            onClick={() => setOpen(!open)}
            leadingIcon={<SlidersHorizontal size={14} aria-hidden="true" />}
          >
            {open ? m.v15_avatar_done() : m.bots_editAvatar()}
          </Button>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            onClick={() => onChange(randomAvatarConfig())}
            leadingIcon={<Shuffle size={14} aria-hidden="true" />}
          >
            {m.v15_avatar_random()}
          </Button>
        </div>
      </div>
      {open && (
        <div className="mt-3 rounded-xl bg-rail p-3">
          <AvatarCustomizer
            value={value}
            onChange={onChange}
            isDark={isDark}
            labels={buildAvatarCustomizerLabels(m)}
          />
        </div>
      )}
    </fieldset>
  )
}
