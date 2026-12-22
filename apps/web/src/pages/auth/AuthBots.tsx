import { Avatar3D, prefersReducedMotion } from '@memohai/ui'
import { useTheme } from '@/shared/theme'
import './auth-bots.css'

const loginBots = [
  { shape: 'star', color: 'amber', eyes: 'dot', mouth: 'smile', hw: 'none', size: 55 },
  { shape: 'memoh', color: 'teal', eyes: 'tilt', mouth: 'memoh', hw: 'ant-memoh', size: 79 },
  { shape: 'ghost', color: 'purple', eyes: 'oval', mouth: 'cat', hw: 'cat-ears', size: 56 },
] as const

export function AuthBots({ complete = false }: { readonly complete?: boolean }) {
  const { isDark } = useTheme()
  return (
    <div aria-hidden="true" className="auth-bots flex items-center justify-center gap-1">
      {loginBots.map(({ size, ...bot }) => (
        <Avatar3D
          key={bot.shape}
          config={{ ...bot, eyes: complete ? 'happy' : bot.eyes, face: 'none' }}
          size={size}
          seedKey={bot.shape}
          isDark={isDark}
          follow={!complete}
          gazeScope="window"
          clickToPoke
          reducedMotion={prefersReducedMotion()}
        />
      ))}
    </div>
  )
}
