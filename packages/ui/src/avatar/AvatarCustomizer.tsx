import { useState, type ReactNode } from 'react'
import { cn } from '../primitives/cn'
import { SegmentedControl, SegmentedItem } from '../primitives/SegmentedControl'
import { Tabs, TabsList, TabsTrigger } from '../primitives/Tabs'
import { Avatar3D, FacePartPreview } from './Avatar3D'
import {
  AVATAR_EYES,
  AVATAR_FACES,
  AVATAR_HEADWEARS,
  AVATAR_MOUTHS,
  AVATAR_SHAPES,
  type AvatarEyeId,
  type AvatarFaceId,
  type AvatarHeadwearId,
  type AvatarMouthId,
  type AvatarShapeId,
  type BotAvatarConfig,
} from './avatar-engine'
import { AVATAR_PALETTES, PALETTE_MAP, type AvatarColorId } from './avatar-palettes'

type CustomizerTab = 'look' | 'face' | 'extras'

export interface AvatarCustomizerLabels {
  readonly sectionsLabel: string
  readonly tabs: {
    readonly look: string
    readonly face: string
    readonly extras: string
  }
  readonly groups: {
    readonly shape: string
    readonly color: string
    readonly eyes: string
    readonly mouth: string
    readonly cheeks: string
    readonly headwear: string
  }
  readonly shapes: Readonly<Record<AvatarShapeId, string>>
  readonly colors: Readonly<Record<AvatarColorId, string>>
  readonly eyes: Readonly<Record<AvatarEyeId, string>>
  readonly mouths: Readonly<Record<AvatarMouthId, string>>
  readonly faces: Readonly<Record<AvatarFaceId, string>>
  readonly headwear: Readonly<Record<AvatarHeadwearId, string>>
}

export interface AvatarCustomizerProps {
  readonly value: BotAvatarConfig
  readonly onChange: (patch: Partial<BotAvatarConfig>) => void
  readonly isDark: boolean
  readonly labels: AvatarCustomizerLabels
  readonly compact?: boolean
  readonly variant?: 'tile' | 'contour'
  readonly trailing?: ReactNode
}

function tileClass(active: boolean, contour: boolean, layout: string): string {
  return cn(
    'rounded-xl transition-colors outline-none focus-visible:ring-2 focus-visible:ring-accent',
    layout,
    !contour && (active ? 'bg-selected ring-[1.5px] ring-ink/35' : 'hover:bg-hover-soft'),
  )
}

const contourRing = 'ring-1 ring-current ring-offset-2 ring-offset-page'

function faceSwatchClass(active: boolean, compact: boolean, contour: boolean): string {
  return cn(
    'relative grid place-items-center rounded-full transition-transform duration-150 outline-none focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-offset-2 focus-visible:ring-offset-dialog active:scale-[0.96]',
    compact ? 'h-[29px] w-[54px]' : 'h-[33px] w-[62px]',
    !active && 'opacity-90 hover:scale-[1.06] hover:opacity-100',
    active && (contour ? contourRing : 'scale-[1.04] ring-2 ring-ink/75 ring-offset-2 ring-offset-dialog'),
  )
}

export function AvatarCustomizer({
  value,
  onChange,
  isDark,
  labels,
  compact = false,
  variant = 'tile',
  trailing,
}: AvatarCustomizerProps) {
  const [tab, setTab] = useState<CustomizerTab>('look')
  const contour = variant === 'contour'
  const tones = PALETTE_MAP[value.color]
  const tabClass = contour ? 'h-8 px-4' : 'h-9 justify-center text-[13px]'

  return (
    <div className={compact ? 'space-y-3' : 'space-y-3.5'}>
      {compact || trailing ? (
        <div className="flex items-center justify-between gap-2">
          <SegmentedControl size="sm" label={labels.sectionsLabel}>
            <SegmentedItem active={tab === 'look'} onClick={() => setTab('look')}>
              {labels.tabs.look}
            </SegmentedItem>
            <SegmentedItem active={tab === 'face'} onClick={() => setTab('face')}>
              {labels.tabs.face}
            </SegmentedItem>
            <SegmentedItem active={tab === 'extras'} onClick={() => setTab('extras')}>
              {labels.tabs.extras}
            </SegmentedItem>
          </SegmentedControl>
          {trailing}
        </div>
      ) : (
        <Tabs
          value={tab}
          onValueChange={(next) => {
            if (next === 'look' || next === 'face' || next === 'extras') {
              setTab(next)
            }
          }}
        >
          <TabsList
            variant={contour ? 'pill' : 'underline'}
            aria-label={labels.sectionsLabel}
            className={contour ? 'mx-auto' : 'grid w-full grid-cols-3 gap-0'}
          >
            <TabsTrigger value="look" className={tabClass}>
              {labels.tabs.look}
            </TabsTrigger>
            <TabsTrigger value="face" className={tabClass}>
              {labels.tabs.face}
            </TabsTrigger>
            <TabsTrigger value="extras" className={tabClass}>
              {labels.tabs.extras}
            </TabsTrigger>
          </TabsList>
        </Tabs>
      )}

      {/* Stack all three panels in one CSS Grid cell so Look / Face / Extras share exact
          height across every locale and density mode — zero dialog or tab-bar height jumps. */}
      <div className="grid">
        <div
          aria-hidden={tab !== 'look' || undefined}
          inert={tab !== 'look' || undefined}
          className={cn(
            '[grid-area:1/1] transition-opacity duration-150 ease-[var(--ease-out)]',
            compact ? 'space-y-3' : 'space-y-3.5',
            tab === 'look' ? 'opacity-100' : 'pointer-events-none invisible opacity-0 select-none',
          )}
        >
          <div>
            <div className="mb-1.5 px-0.5 text-[11px] text-ink-3">{labels.groups.shape}</div>
            <div
              role="group"
              aria-label={labels.groups.shape}
              className={cn('grid grid-cols-6', compact ? 'gap-1' : 'gap-1.5')}
            >
              {AVATAR_SHAPES.map((shapeId) => {
                const active = value.shape === shapeId
                const label = labels.shapes[shapeId]
                const nextHw: AvatarHeadwearId =
                  shapeId === 'memoh'
                    ? 'ant-memoh'
                    : value.shape === 'memoh' && value.hw === 'ant-memoh'
                      ? 'none'
                      : value.hw
                return (
                  <button
                    key={shapeId}
                    type="button"
                    title={label}
                    aria-label={label}
                    aria-pressed={active}
                    onClick={() => onChange({ shape: shapeId, hw: nextHw })}
                    data-avatar-option=""
                    className={tileClass(active, contour, compact ? 'grid h-10 place-items-center' : 'grid h-12 place-items-center')}
                  >
                    <Avatar3D
                      config={{ ...value, shape: shapeId, hw: nextHw }}
                      outlined={contour && active}
                      seedKey={`pick-${shapeId}`}
                      size={compact ? 30 : 36}
                      isDark={isDark}
                      follow={false}
                    />
                  </button>
                )
              })}
            </div>
          </div>

          <div>
            <div className="mb-2 px-0.5 text-[11px] text-ink-3">{labels.groups.color}</div>
            <div
              role="group"
              aria-label={labels.groups.color}
              className={cn(
                'grid grid-cols-6 place-items-center',
                compact ? 'gap-y-2.5 px-1' : contour ? 'gap-x-1.5 gap-y-3' : 'gap-y-3 px-4',
              )}
            >
              {AVATAR_PALETTES.map((palette) => {
                const active = value.color === palette.id
                const label = labels.colors[palette.id]
                const main = isDark ? palette.dark.main : palette.light.main
                return (
                  <button
                    key={palette.id}
                    type="button"
                    title={label}
                    aria-label={label}
                    aria-pressed={active}
                    onClick={() => onChange({ color: palette.id })}
                    className={cn(
                      'relative grid place-items-center rounded-full transition-transform outline-none focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-offset-2 focus-visible:ring-offset-raised',
                      compact ? 'size-6' : 'size-7',
                      !active && 'hover:scale-105',
                      active && (contour ? contourRing : 'scale-105 ring-2 ring-ink/70 ring-offset-2 ring-offset-raised'),
                    )}
                    style={{ backgroundColor: main, color: contour ? main : undefined }}
                  />
                )
              })}
            </div>
          </div>
        </div>

        <div
          style={contour ? { color: isDark ? tones.dark.main : tones.light.main } : undefined}
          aria-hidden={tab !== 'face' || undefined}
          inert={tab !== 'face' || undefined}
          className={cn(
            '[grid-area:1/1] space-y-3 transition-opacity duration-150 ease-[var(--ease-out)]',
            tab === 'face' ? 'opacity-100' : 'pointer-events-none invisible opacity-0 select-none',
          )}
        >
          <div>
            <div className="mb-2 px-0.5 text-[11px] text-ink-3">{labels.groups.eyes}</div>
            <div
              role="group"
              aria-label={labels.groups.eyes}
              className="grid grid-cols-4 place-items-center gap-y-2.5"
            >
              {AVATAR_EYES.map((eyeId) => {
                const active = value.eyes === eyeId
                const label = labels.eyes[eyeId]
                return (
                  <button
                    key={eyeId}
                    type="button"
                    title={label}
                    aria-label={label}
                    aria-pressed={active}
                    onClick={() => onChange({ eyes: eyeId })}
                    className={faceSwatchClass(active, compact, contour)}
                  >
                    <FacePartPreview
                      part="eyes"
                      config={{ ...value, eyes: eyeId }}
                      isDark={isDark}
                      width={compact ? 54 : 62}
                      height={compact ? 30 : 34}
                    />
                  </button>
                )
              })}
            </div>
          </div>

          <div>
            <div className="mb-2 px-0.5 text-[11px] text-ink-3">{labels.groups.mouth}</div>
            <div
              role="group"
              aria-label={labels.groups.mouth}
              className="grid grid-cols-3 place-items-center gap-y-2.5 px-2"
            >
              {AVATAR_MOUTHS.map((mouthId) => {
                const active = value.mouth === mouthId
                const label = labels.mouths[mouthId]
                return (
                  <button
                    key={mouthId}
                    type="button"
                    title={label}
                    aria-label={label}
                    aria-pressed={active}
                    onClick={() => onChange({ mouth: mouthId })}
                    className={faceSwatchClass(active, compact, contour)}
                  >
                    <FacePartPreview
                      part="mouth"
                      config={{ ...value, mouth: mouthId }}
                      isDark={isDark}
                      width={compact ? 54 : 62}
                      height={compact ? 30 : 34}
                    />
                  </button>
                )
              })}
            </div>
          </div>

          <div>
            <div className="mb-2 px-0.5 text-[11px] text-ink-3">{labels.groups.cheeks}</div>
            <div
              role="group"
              aria-label={labels.groups.cheeks}
              className="grid grid-cols-4 place-items-center gap-y-2.5"
            >
              {AVATAR_FACES.map((faceId) => {
                const active = value.face === faceId
                const label = labels.faces[faceId]
                return (
                  <button
                    key={faceId}
                    type="button"
                    title={label}
                    aria-label={label}
                    aria-pressed={active}
                    onClick={() => onChange({ face: faceId })}
                    className={faceSwatchClass(active, compact, contour)}
                  >
                    <FacePartPreview
                      part="face"
                      config={{ ...value, face: faceId }}
                      isDark={isDark}
                      width={compact ? 54 : 62}
                      height={compact ? 30 : 34}
                    />
                  </button>
                )
              })}
            </div>
          </div>
        </div>

        <div
          aria-hidden={tab !== 'extras' || undefined}
          inert={tab !== 'extras' || undefined}
          className={cn(
            '[grid-area:1/1] transition-opacity duration-150 ease-[var(--ease-out)]',
            tab === 'extras' ? 'opacity-100' : 'pointer-events-none invisible opacity-0 select-none',
          )}
        >
          <div className="mb-1.5 px-0.5 text-[11px] text-ink-3">{labels.groups.headwear}</div>
          <div
            role="group"
            aria-label={labels.groups.headwear}
            className={cn('grid grid-cols-4', compact ? 'gap-1' : 'gap-1.5')}
          >
            {AVATAR_HEADWEARS.map((hwId) => {
              const active = value.hw === hwId
              const label = labels.headwear[hwId]
              return (
                <button
                  key={hwId}
                  type="button"
                  title={label}
                  aria-label={label}
                  aria-pressed={active}
                  onClick={() => onChange({ hw: hwId })}
                  data-avatar-option=""
                  className={tileClass(active, contour, 'flex flex-col items-center justify-center gap-0.5 py-1.5')}
                >
                  <Avatar3D
                    config={{ ...value, hw: hwId }}
                    outlined={contour && active}
                    seedKey={`hw-${hwId}`}
                    size={compact ? 32 : 36}
                    isDark={isDark}
                    follow={false}
                  />
                  <span className="max-w-full truncate px-1 text-[10px] text-ink-3">{label}</span>
                </button>
              )
            })}
          </div>
        </div>
      </div>
    </div>
  )
}
