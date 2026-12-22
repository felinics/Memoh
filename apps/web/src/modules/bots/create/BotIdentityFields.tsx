import { CustomizeIcon, PresetsIcon, RandomIcon } from '@memohai/icon/ui'
import {
  Avatar3D,
  AvatarCustomizer,
  Button,
  IconButton,
  Input,
  prefersReducedMotion,
  type BotAvatarConfig,
} from '@memohai/ui'
import type { KeyboardEventHandler, ReactNode, Ref } from 'react'
import { useMessages } from '@/infra/i18n'
import { buildAvatarCustomizerLabels } from '@/shared/bot-avatar'
import { useTheme } from '@/shared/theme'
import { looks, suggestAvatar } from './avatar-suggestions'
import './bot-identity.css'

const CAT_NAME_PRESETS = [
  'Neko', 'Tama', 'Nyanko', 'Mimi', 'Miao', 'Kitty', 'Mochi', 'Yuzu',
  'Momo', 'Kiki', 'Sora', 'Hana', 'Nori', 'Tofu', 'Sumi', 'Kuro',
  'Miso', 'Peach', 'Luna', 'Maple', 'Olive', 'Bean', 'Coco', 'Pip',
  'Boba', 'Pepper', 'Milo', 'Basil', 'Chai', 'Sunny', 'Poppy', 'Fig',
  'Nana', 'Mugi', 'Aki', 'Mika', 'Taro', 'Uni', 'Kumo', 'Suki',
] as const

export function randomCatName(current?: string, names: readonly string[] = []): string {
  const taken = new Set(names.map(name => name.trim().toLowerCase()))
  const choices = CAT_NAME_PRESETS.filter(name => name.toLowerCase() !== current?.trim().toLowerCase())
  const fresh = choices.filter(name => !taken.has(name.toLowerCase()))
  const pool = fresh.length ? fresh : choices
  return pool[Math.floor(Math.random() * pool.length)]!
}

export interface BotNameProps {
  name: string
  existingNames?: readonly string[]
  disabled?: boolean
  onChange: (next: string) => void
}

export function RandomNameButton({ name, existingNames, disabled, onChange, small }: BotNameProps & { small?: boolean }) {
  const m = useMessages()
  return (
    <IconButton
      type="button"
      label={m.onboarding_bot_randomName()}
      size={small ? 'sm' : 'lg'}
      onClick={() => onChange(randomCatName(name, existingNames))}
      disabled={disabled}
    >
      <RandomIcon size={16} aria-hidden />
    </IconButton>
  )
}

export function BotNameInput({ name, existingNames, disabled, onChange, label, ref, onKeyDown, children }: BotNameProps & {
  label: string
  ref?: Ref<HTMLInputElement>
  onKeyDown?: KeyboardEventHandler<HTMLInputElement>
  children?: ReactNode
}) {
  const m = useMessages()
  return (
    <Input
      size="xl"
      surface="composer"
      className="h-13 pr-2 pl-5 text-base max-md:h-13"
      aria-label={label}
      ref={ref}
      onKeyDown={onKeyDown}
      placeholder={m.bots_displayNamePlaceholder()}
      autoComplete="off"
      enterKeyHint={children ? 'next' : 'done'}
      value={name}
      onChange={(event) => onChange(event.target.value)}
      disabled={disabled}
      trailing={(
        <>
          <RandomNameButton name={name} existingNames={existingNames} disabled={disabled} onChange={onChange} />
          {children}
        </>
      )}
    />
  )
}

export function BotPortrait({ avatar, seedKey, interactive = true }: {
  avatar: BotAvatarConfig
  seedKey: string
  interactive?: boolean
}) {
  const { isDark } = useTheme()
  const reducedMotion = prefersReducedMotion()
  return (
    <div className="first-bot-arrival">
      <Avatar3D
        config={avatar}
        seedKey={seedKey}
        gazeScope="window"
        size={144}
        className="size-full"
        isDark={isDark}
        reducedMotion={reducedMotion}
        clickToPoke={interactive && !reducedMotion && 'nod'}
      />
    </div>
  )
}

interface AvatarOptionsProps {
  readonly avatar: BotAvatarConfig
  readonly onAvatarChange: (patch: Partial<BotAvatarConfig>) => void
  readonly customizing: boolean
}

export function BotAvatarOptions({ avatar, onAvatarChange, customizing, uploaded }: AvatarOptionsProps & { uploaded?: boolean }) {
  const m = useMessages()
  const labels = buildAvatarCustomizerLabels(m)
  const { isDark } = useTheme()
  return customizing ? (
    <div className="first-bot-reveal">
      <AvatarCustomizer
        variant="contour"
        value={avatar}
        onChange={onAvatarChange}
        isDark={isDark}
        labels={labels}
      />
    </div>
  ) : (
    <div className="grid grid-cols-6 gap-1.5 sm:gap-2" role="group" aria-label={m.onboarding_bot_presets()}>
      {looks.map((look) => {
        const active = !uploaded && look.shape === avatar.shape && look.color === avatar.color && look.hw === avatar.hw
          && look.eyes === avatar.eyes && look.mouth === avatar.mouth && look.face === avatar.face
        return (
          <Button
            key={look.shape}
            variant="ghost"
            type="button"
            aria-label={labels.shapes[look.shape]}
            aria-pressed={active}
            onClick={() => onAvatarChange(look)}
            data-avatar-option=""
            className="first-bot-look aspect-square h-auto w-full min-w-0 rounded-2xl p-1 hover:bg-transparent active:bg-transparent"
          >
            <Avatar3D
              outlined={active}
              config={look}
              seedKey={look.shape}
              size={52}
              className="size-full"
              isDark={isDark}
              follow={false}
            />
          </Button>
        )
      })}
    </div>
  )
}

export function BotAvatarTools({ customizing, onAvatarChange, onCustomize, onPresets, onRandom, children }: Omit<AvatarOptionsProps, 'avatar'> & {
  onCustomize: () => void
  onPresets?: () => void
  onRandom?: () => void
  children?: ReactNode
}) {
  const m = useMessages()
  return (
    <div className="first-bot-tools flex items-center justify-center gap-1">
      {(!customizing || onPresets) && (
        <Button
          type="button"
          variant="ghost"
          className="leading-5"
          leadingIcon={customizing ? <PresetsIcon size={16} aria-hidden /> : <CustomizeIcon size={16} aria-hidden />}
          onClick={customizing ? onPresets : onCustomize}
        >
          {customizing ? m.onboarding_bot_presets() : m.onboarding_bot_customize()}
        </Button>
      )}
      <Button
        type="button"
        variant="ghost"
        className="leading-5"
        leadingIcon={<RandomIcon size={16} aria-hidden />}
        onClick={onRandom ?? (() => onAvatarChange(suggestAvatar([])))}
      >
        {m.v15_avatar_random()}
      </Button>
      {children}
    </div>
  )
}
