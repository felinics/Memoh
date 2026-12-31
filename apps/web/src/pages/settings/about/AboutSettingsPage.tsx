import { TargetScope, useUiTarget } from '@memohai/ui'
import { AboutCard } from './AboutCard'

export function AboutSettingsPage() {
  const { ref, targetProps } = useUiTarget<HTMLDivElement>('settings.about', {
    absolute: true,
  })

  return (
    <TargetScope prefix="settings">
      <div className="flex min-h-full flex-1 flex-col items-center">
        <AboutCard identityCardRef={ref} identityCardTargetProps={targetProps} />
      </div>
    </TargetScope>
  )
}
