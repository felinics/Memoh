import { useEffect, useId, useImperativeHandle, useLayoutEffect, useRef, type CSSProperties, type ReactNode, type Ref } from 'react'
import { cn } from '../primitives/cn'
import {
  alignContourRotation,
  createGazeMotion,
  getShapeGeom,
  lerpContour,
  MEMOH_EYE_PATH,
  ptsToPath,
  REST_POSE,
  stepAvatarSpring,
  subscribeVisibleAvatarTick,
  type AvatarController,
  type AvatarEyeId,
  type AvatarFaceId,
  type AvatarHeadwearId,
  type AvatarMouthId,
  type AvatarShapeId,
  type AvatarSpring,
  type AvatarStyleMode,
  type AvatarVec2,
  type BotAvatarConfig,
  type BuiltShapeGeom,
  type LocalPointerState,
  type PokeKind,
} from './avatar-engine'
import { AVATAR_ART_COLORS, PALETTE_MAP } from './avatar-palettes'

const DEG = Math.PI / 180
const EYE_BASE_X = 11.4
const EYE_BASE_Y = -1.6

/** 7-slice rounded-bevel 3D slab (z in SVG units, bevel cap scale) for flat 3D silhouette projection. */
const SLAB_SLICES: readonly [number, number][] = [
  [-10.5, 0.9],
  [-7.5, 0.965],
  [-4.0, 0.992],
  [0.0, 1.0],
  [4.0, 0.992],
  [7.5, 0.965],
  [10.5, 0.9],
]
const VISOR_Z = 10.6
const FACE_Z = 11.4
const HW_BACK_Z = -2.2
const HW_FRONT_Z = 3.2

/** Compute 2D orthographic projection matrix of 3D rotation Rz(roll) * Ry(yaw) * Rx(pitch). */
function compute3DProjection(
  yawDeg: number,
  pitchDeg: number,
  rollDeg: number,
  tx: number,
  ty: number,
  sx: number,
  sy: number,
) {
  const y = yawDeg * DEG
  const p = pitchDeg * DEG
  const r = rollDeg * DEG
  const cy = Math.cos(y)
  const sy_ = Math.sin(y)
  const cp = Math.cos(p)
  const sp = Math.sin(p)
  const cr = Math.cos(r)
  const sr = Math.sin(r)

  const m0 = cr * cy
  const m1 = -cr * sy_ * sp - sr * cp
  const m2 = cr * sy_ * cp - sr * sp
  const m3 = sr * cy
  const m4 = -sr * sy_ * sp + cr * cp
  const m5 = sr * sy_ * cp + cr * sp

  const sliceMatrix = (z: number, s: number) => {
    const a = m0 * s * sx
    const b = m3 * s * sy
    const c = m1 * s * sx
    const d = m4 * s * sy
    const e = 50 + tx + m2 * z * sx
    const f = 52 + ty + m5 * z * sy
    return `matrix(${a.toFixed(4)},${b.toFixed(4)},${c.toFixed(4)},${d.toFixed(4)},${e.toFixed(2)},${f.toFixed(2)})`
  }

  const sLx = Math.max(0.72, 1 + 0.22 * sy_)
  const sRx = Math.max(0.72, 1 - 0.22 * sy_)

  return { sliceMatrix, sLx, sRx }
}

function hashSeed(str: string): number {
  let h = 2166136261 >>> 0
  for (let i = 0; i < str.length; i++) {
    h ^= str.charCodeAt(i)
    h = Math.imul(h, 16777619) >>> 0
  }
  return h % 10000
}

function renderSingleEyeSvg(kind: AvatarEyeId, sd: number, fill: string, pupilBg: string) {
  switch (kind) {
    case 'oval':
      return <ellipse rx="4.0" ry="5.1" fill={fill} />
    case 'dot':
      return <circle r="4.1" fill={fill} />
    case 'shiny':
      return (
        <>
          <ellipse rx="4.7" ry="5.4" fill={fill} />
          <circle cx="1.35" cy="-1.75" r="1.65" fill={pupilBg} />
          <circle cx="-1.35" cy="1.75" r="0.85" fill={pupilBg} opacity="0.9" />
        </>
      )
    case 'happy':
      return (
        <path
          d="M-4.5,1.6 Q0,-4.6 4.5,1.6"
          fill="none"
          stroke={fill}
          strokeWidth="3.05"
          strokeLinecap="round"
        />
      )
    case 'wink':
      return sd > 0 ? (
        <path
          d="M-4.5,1.6 Q0,-4.6 4.5,1.6"
          fill="none"
          stroke={fill}
          strokeWidth="3.05"
          strokeLinecap="round"
        />
      ) : (
        <path d={MEMOH_EYE_PATH} fill={fill} transform="rotate(4.5)" />
      )
    case 'star':
      return (
        <path
          d="M0,-5.5 Q1.1,-1.1 5.5,0 Q1.1,1.1 0,5.5 Q-1.1,1.1 -5.5,0 Q-1.1,-1.1 0,-5.5 Z"
          fill={fill}
        />
      )
    case 'heart':
      return (
        <path d="M0,4.5 C-6.0,0 -4.3,-5.8 0,-2.4 C4.3,-5.8 6.0,0 0,4.5 Z" fill={fill} />
      )
    default:
      return <path d={MEMOH_EYE_PATH} fill={fill} transform="rotate(4.5)" />
  }
}

function renderEyesSvg(kind: AvatarEyeId, fill: string, pupilBg: string) {
  const EX = 12.2
  const EY = -1.6
  return (
    <>
      <g transform={`translate(${-EX},${EY})`}>{renderSingleEyeSvg(kind, -1, fill, pupilBg)}</g>
      <g transform={`translate(${EX},${EY})`}>{renderSingleEyeSvg(kind, 1, fill, pupilBg)}</g>
    </>
  )
}

function renderMouthSvg(kind: AvatarMouthId, stroke: string) {
  switch (kind) {
    case 'none':
      return null
    case 'smile':
      return (
        <path
          d="M-5.0,6.6 Q0,11.8 5.0,6.6"
          fill="none"
          stroke={stroke}
          strokeWidth="3.0"
          strokeLinecap="round"
        />
      )
    case 'grin':
      return (
        <path
          d="M-5.6,6.0 L5.6,6.0 A5.6,5.4 0 0 1 -5.6,6.0 Z"
          fill={stroke}
          stroke={stroke}
          strokeWidth="1.0"
          strokeLinejoin="round"
        />
      )
    case 'cat':
      return (
        <path
          d="M-5.4,6.6 Q-2.7,10.4 0,7.2 Q2.7,10.4 5.4,6.6"
          fill="none"
          stroke={stroke}
          strokeWidth="2.7"
          strokeLinecap="round"
          strokeLinejoin="round"
        />
      )
    case 'o':
      return <ellipse cy="8.2" rx="2.6" ry="3.2" fill={stroke} />
    default:
      return (
        <path
          d="M-5.4,7.4 C-2.1,8.6 2.6,8.5 6.0,5.3"
          fill="none"
          stroke={stroke}
          strokeWidth="3.05"
          strokeLinecap="round"
        />
      )
  }
}

function renderCheeksSvg(kind: AvatarFaceId, ink: string): { under?: ReactNode; over?: ReactNode } {
  if (kind === 'blush') {
    return {
      under: (
        <>
          <ellipse cx="-16.8" cy="5.0" rx="4.2" ry="2.3" fill={AVATAR_ART_COLORS.blush} opacity="0.55" />
          <ellipse cx="16.8" cy="5.0" rx="4.2" ry="2.3" fill={AVATAR_ART_COLORS.blush} opacity="0.55" />
        </>
      ),
    }
  }
  if (kind === 'freckle') {
    return {
      under: (
        <>
          {[
            [-17.4, 4.6],
            [-14.8, 5.9],
            [-18.0, 7.0],
            [17.4, 4.6],
            [14.8, 5.9],
            [18.0, 7.0],
          ].map(([x, y], i) => (
            <circle key={i} cx={x} cy={y} r="1.0" fill={ink} opacity="0.5" />
          ))}
        </>
      ),
    }
  }
  if (kind === 'whisker') {
    return {
      over: (
        <g fill="none" stroke={ink} strokeOpacity="0.55" strokeWidth="1.45" strokeLinecap="round">
          <path d="M-12,5.2 L-21.5,4.2 M-12.2,7.0 L-22,7.2 M-12,8.8 L-21,10.5" />
          <path d="M12,5.2 L21.5,4.2 M12.2,7.0 L22,7.2 M12,8.8 L21,10.5" />
        </g>
      ),
    }
  }
  return {}
}

// A stroked accessory needs its own thickness in addition to the selection gap.
function headwearStroke(color: string, width: number) {
  return {
    stroke: `var(--avatar-outline-ink, ${color})`,
    strokeWidth: `calc(${width}px + var(--avatar-outline-width, 0px))`,
  }
}

function renderHeadwearSvg(
  hw: AvatarHeadwearId,
  g: BuiltShapeGeom,
  cols: { readonly a: string; readonly b: string; readonly main: string },
  mode: AvatarStyleMode,
): { back?: ReactNode; front?: ReactNode } {
  if (hw === 'none') return {}
  const [cx, cy] = g.crown
  const hatW = Math.max(30, Math.min(40, g.bounds.w * 0.48))
  const leftTone = cols.main
  const rightTone = cols.main
  const baseTone = mode === 'flat-visor' ? cols.main : cols.b

  switch (hw) {
    case 'ant-memoh':
      return {
        back: (
          <>
            <g transform={`translate(${g.antL.p[0]},${g.antL.p[1]}) rotate(${g.antL.a})`}>
              <path
                d={`M0,6.5 L0,${-g.antL.len}`}
                {...headwearStroke(leftTone, g.antL.w)}
                strokeLinecap="round"
              />
            </g>
            <g transform={`translate(${g.antR.p[0]},${g.antR.p[1]}) rotate(${g.antR.a})`}>
              <path
                d={`M0,6.5 L0,${-g.antR.len}`}
                {...headwearStroke(rightTone, g.antR.w)}
                strokeLinecap="round"
              />
            </g>
          </>
        ),
      }
    case 'ant-ball':
      return {
        back: (
          <>
            <g transform={`translate(${g.antL.p[0]},${g.antL.p[1]}) rotate(${g.antL.a - 5})`}>
              <path d="M0,6.5 L0,-11.5" {...headwearStroke(leftTone, 3.4)} strokeLinecap="round" />
              <circle cx="0" cy="-11.5" r="4.0" fill={leftTone} />
            </g>
            <g transform={`translate(${g.antR.p[0]},${g.antR.p[1]}) rotate(${g.antR.a + 3})`}>
              <path d="M0,6.5 L0,-10.5" {...headwearStroke(rightTone, 3.4)} strokeLinecap="round" />
              <circle cx="0" cy="-10.5" r="4.0" fill={rightTone} />
            </g>
          </>
        ),
      }
    case 'ant-one':
      return {
        back: (
          <g transform={`translate(${cx},${cy}) rotate(5)`}>
            <path d="M0,6.5 L0,-13.5" {...headwearStroke(leftTone, 3.5)} strokeLinecap="round" />
            <circle cx="0" cy="-13.5" r="4.5" fill={leftTone} />
          </g>
        ),
      }
    case 'ahoge':
      return {
        back: (
          <g transform={`translate(${cx},${cy})`}>
            <path
              d="M0,6 C-1,-4 10,-6 7.5,-15.5"
              fill="none"
              {...headwearStroke(leftTone, 4.6)}
              strokeLinecap="round"
            />
          </g>
        ),
      }
    case 'sprout':
      return {
        back: (
          <g transform={`translate(${cx},${cy})`}>
            <path
              d="M0,6 Q-1,-2 1,-10"
              fill="none"
              {...headwearStroke(AVATAR_ART_COLORS.sproutStem, 3)}
              strokeLinecap="round"
            />
            <path
              d="M1,-9 C-4,-15 -12,-13 -12.5,-8 C-7.5,-5 -2.5,-5.5 1,-9 Z"
              fill={AVATAR_ART_COLORS.sproutLeafLight}
            />
            <path
              d="M1,-10 C4,-18 12,-18.5 13.5,-13 C9.5,-8.5 4.8,-8 1,-10 Z"
              fill={AVATAR_ART_COLORS.sproutLeafDark}
            />
          </g>
        ),
      }
    case 'halo':
      return {
        front: (
          <g transform={`translate(${cx},${cy - 10})`}>
            <ellipse
              rx={hatW * 0.44}
              ry="4.2"
              fill="var(--avatar-outline-ink, none)"
              {...headwearStroke(AVATAR_ART_COLORS.haloOuter, 3.4)}
            />
            <ellipse
              rx={hatW * 0.44}
              ry="4.2"
              cy="-0.6"
              fill="none"
              {...headwearStroke(AVATAR_ART_COLORS.haloInner, 1.2)}
              opacity="0.9"
            />
          </g>
        ),
      }
    case 'phones': {
      const [lx, ly] = g.sideL
      const [rx, ry] = g.sideR
      const topY = g.bounds.y0 - 14
      return {
        back: (
          <path
            d={`M${lx + 2},${ly - 2} C${lx - 1},${topY} ${rx + 1},${topY} ${rx - 2},${ry - 2}`}
            fill="var(--avatar-outline-ink, none)"
            {...headwearStroke(AVATAR_ART_COLORS.hatInk, 4.2)}
            strokeLinecap="round"
          />
        ),
        front: (
          <>
            <g transform={`translate(${lx},${ly})`}>
              <rect x="-5.2" y="-8.5" width="10.4" height="17" rx="5.2" fill={AVATAR_ART_COLORS.hatInk} />
              <rect x="-2.4" y="-4.6" width="4.8" height="9.2" rx="2.4" fill={leftTone} />
            </g>
            <g transform={`translate(${rx},${ry})`}>
              <rect x="-5.2" y="-8.5" width="10.4" height="17" rx="5.2" fill={AVATAR_ART_COLORS.hatInk} />
              <rect x="-2.4" y="-4.6" width="4.8" height="9.2" rx="2.4" fill={baseTone} />
            </g>
          </>
        ),
      }
    }
    case 'beret':
      return {
        front: (
          <g transform={`translate(${cx - 1},${cy + 2}) rotate(-7)`}>
            <ellipse cx="1.2" cy="1.0" rx={hatW * 0.54} ry="6.2" fill={AVATAR_ART_COLORS.hatInk} />
            <ellipse cx="-0.4" cy="0" rx={hatW * 0.51} ry="5.6" fill={AVATAR_ART_COLORS.hatInkLight} />
            <path
              d="M-0.8,-5 Q1,-9.8 2.8,-10.2"
              fill="none"
              {...headwearStroke(AVATAR_ART_COLORS.hatInk, 2.5)}
              strokeLinecap="round"
            />
          </g>
        ),
      }
    case 'beanie': {
      const h = hatW / 2
      return {
        front: (
          <g transform={`translate(${cx},${cy + 3.5})`}>
            <path
              d={`M${-h + 1},1 C${-h + 1},${-hatW * 0.56} ${h - 1},${-hatW * 0.56} ${h - 1},1 Z`}
              fill={baseTone}
            />
            <path
              d={`M${-h - 1},2.2 Q0,-2.2 ${h + 1},2.2`}
              fill="none"
              {...headwearStroke(AVATAR_ART_COLORS.beanieRim, 6.2)}
              strokeLinecap="round"
            />
            <circle cy={-hatW * 0.44 - 2} r="4.0" fill={leftTone} />
          </g>
        ),
      }
    }
    case 'bow':
      return {
        front: (
          <g transform={`translate(${g.bowPt.p[0]},${g.bowPt.p[1]}) rotate(${g.bowPt.a})`}>
            <path
              d="M-1.2,1.0 L-3.8,6.8 M1.2,1.0 L3.8,6.8"
              {...headwearStroke(AVATAR_ART_COLORS.bowTail, 2.2)}
              strokeLinecap="round"
            />
            <path
              d="M0,0 C-3.8,-7.2 -11.5,-6.4 -10.5,0.8 C-9.6,6.0 -3.8,3.6 0,0 Z M0,0 C3.8,-7.2 11.5,-6.4 10.5,0.8 C9.6,6.0 3.8,3.6 0,0 Z"
              fill={AVATAR_ART_COLORS.bowWing}
            />
            <circle r="2.9" fill={AVATAR_ART_COLORS.bowKnot} />
          </g>
        ),
      }
    case 'cat-ears':
      return {
        back: (
          <>
            <g transform={`translate(${g.antL.p[0]},${g.antL.p[1] + 1.5}) rotate(${g.antL.a - 8})`}>
              <path d="M-9.5,6 Q-1,-16 0.5,-16 Q2,-16 9.5,6 Z" fill={leftTone} />
              <path
                d="M-4.6,3 Q-0.5,-9 0.2,-9 Q1,-9 4.6,3 Z"
                fill={AVATAR_ART_COLORS.catInnerEar}
                opacity="0.52"
              />
            </g>
            <g transform={`translate(${g.antR.p[0]},${g.antR.p[1] + 1.5}) rotate(${g.antR.a + 4})`}>
              <path d="M-9.5,6 Q-1,-16 0.5,-16 Q2,-16 9.5,6 Z" fill={rightTone} />
              <path
                d="M-4.6,3 Q-0.5,-9 0.2,-9 Q1,-9 4.6,3 Z"
                fill={AVATAR_ART_COLORS.catInnerEar}
                opacity="0.52"
              />
            </g>
          </>
        ),
      }
  }
}

function AvatarOutline({ id, color, size }: { id: string; color: string; size: number }) {
  // Trace the union of the projected layers and both headwear planes. Cutting
  // out the inner stroke leaves the actual surface visible through the gap.
  const bounds = { x: -30, y: -30, width: 160, height: 160 }
  function silhouette(ink: string, outset: number) {
    const width = (2 * outset * 100) / size
    return (
      <use
        href={`#${id}`}
        stroke={ink}
        strokeWidth={width}
        strokeLinejoin="round"
        strokeLinecap="round"
        style={{ '--avatar-outline-ink': ink, '--avatar-outline-width': `${width}px` } as CSSProperties}
      />
    )
  }

  return (
    <>
      <mask id={`${id}_gap`} maskUnits="userSpaceOnUse" {...bounds}>
        <rect {...bounds} fill="white" />
        {silhouette('black', 2)}
      </mask>
      <g mask={`url(#${id}_gap)`}>{silhouette(color, 3)}</g>
    </>
  )
}

export interface Avatar3DProps {
  readonly config: BotAvatarConfig
  readonly seedKey: string
  readonly size: number
  readonly isDark: boolean
  readonly mode?: AvatarStyleMode
  readonly follow?: boolean
  readonly gazeScope?: 'zone' | 'window'
  readonly reducedMotion?: boolean
  readonly outlined?: boolean
  readonly clickToPoke?: boolean | PokeKind
  readonly className?: string
  readonly ref?: Ref<AvatarController>
}

interface ActiveShapeMorph {
  seedKey: string
  shapeId: AvatarShapeId
  fromBody: readonly AvatarVec2[]
  toBody: readonly AvatarVec2[]
  fromVisor: readonly AvatarVec2[]
  toVisor: readonly AvatarVec2[]
  fromFace: { x: number; y: number; s: number; rot: number }
  toFace: { x: number; y: number; s: number; rot: number }
  targetBodyPath: string
  targetVisorPath: string
  spring: AvatarSpring
  active: boolean
}

function formatFaceTransform(
  face: { readonly x: number; readonly y: number; readonly s: number; readonly rot: number },
  sizeMul: number,
): string {
  const scale = face.s * sizeMul
  return `translate(${(face.x - 50).toFixed(2)},${(face.y - 52).toFixed(2)}) rotate(${face.rot.toFixed(2)}) scale(${scale.toFixed(3)})`
}

export function Avatar3D({
  config,
  seedKey,
  size,
  isDark,
  mode = 'flat-visor',
  follow = true,
  gazeScope = 'zone',
  reducedMotion = false,
  outlined = false,
  clickToPoke = false,
  className,
  ref,
}: Avatar3DProps) {
  const rawUid = useId()
  const bodyDefId = `av_${rawUid.replace(/[^a-zA-Z0-9]/g, '')}_b`

  const geom = getShapeGeom(config.shape)
  const pal = PALETTE_MAP[config.color] ?? PALETTE_MAP.purple

  const svgRef = useRef<SVGSVGElement>(null)
  const bodyPathRef = useRef<SVGPathElement>(null)
  const visorPathRef = useRef<SVGPathElement>(null)
  const faceAnchorRef = useRef<SVGGElement>(null)
  const hwBackRef = useRef<SVGGElement>(null)
  const hwFrontRef = useRef<SVGGElement>(null)
  const visorRef = useRef<SVGGElement>(null)
  const facePlaneRef = useRef<SVGGElement>(null)
  const eyeLRef = useRef<SVGGElement>(null)
  const eyeRRef = useRef<SVGGElement>(null)
  const motionRef = useRef<ReturnType<typeof createGazeMotion> | null>(null)
  const motionKeyRef = useRef<string | null>(null)
  const morphRef = useRef<ActiveShapeMorph | null>(null)
  const wakeRef = useRef<(() => void) | null>(null)

  const compact = size <= 44
  const small = size <= 20
  // Touch-only navigation icons have no hover interaction. Keep their SVG
  // still so an idle chat doesn't repaint every frame.
  const touchIcon = compact && !clickToPoke && globalThis.matchMedia?.('(hover: none)').matches
  const animate = !small && follow && !touchIcon
  const faceSizeMul = small ? 1.16 : size <= 38 ? 1.04 : 1.0
  const faceSizeMulRef = useRef(faceSizeMul)

  useImperativeHandle(
    ref,
    () => ({
      poke(kind?: PokeKind) {
        motionRef.current?.poke(kind)
        wakeRef.current?.()
      },
    }),
    [],
  )

  const tones = isDark ? pal.dark : pal.light
  const visorFill = isDark ? pal.dark.softVisor : AVATAR_ART_COLORS.visorLight
  const faceInk = isDark ? pal.dark.softInk : pal.light.ink
  const pupilBg = visorFill

  const showMouth = !small && config.mouth !== 'none'
  const showFace = !small && config.face !== 'none'
  const showHw = !small || config.hw === 'ant-memoh'
  const fScale = geom.face.s * faceSizeMul

  const initPose = animate ? REST_POSE : { yaw: 20, pitch: -9, roll: -3.5 }
  const initProj = compute3DProjection(initPose.yaw, initPose.pitch, initPose.roll, 0, 0, 1, 1)
  const fx = geom.face.x
  const fy = geom.face.y

  // Start or seamlessly retarget a 60fps 3D contour morph whenever `config.shape` changes,
  // preserving live mid-morph vertices before browser paint so React JSX updates never snap.
  useLayoutEffect(() => {
    faceSizeMulRef.current = faceSizeMul
    const mediaReduced =
      typeof window !== 'undefined' && typeof window.matchMedia === 'function'
        ? window.matchMedia('(prefers-reduced-motion: reduce)').matches
        : false
    const reduced = Boolean(reducedMotion || mediaReduced)
    const prev = morphRef.current

    if (!animate || reduced || !prev || prev.seedKey !== seedKey) {
      morphRef.current = {
        seedKey,
        shapeId: geom.id,
        fromBody: geom.bodyPts,
        toBody: geom.bodyPts,
        fromVisor: geom.visorPts,
        toVisor: geom.visorPts,
        fromFace: { ...geom.face },
        toFace: { ...geom.face },
        targetBodyPath: geom.bodyPath,
        targetVisorPath: geom.visorPath,
        spring: { x: 1, v: 0, t: 1 },
        active: false,
      }
      bodyPathRef.current?.setAttribute('d', geom.bodyPath)
      visorPathRef.current?.setAttribute('d', geom.visorPath)
      faceAnchorRef.current?.setAttribute('transform', formatFaceTransform(geom.face, faceSizeMul))
      return
    }

    if (prev.shapeId !== geom.id) {
      const curT = prev.active ? prev.spring.x : 1
      const curBody = prev.active ? lerpContour(prev.fromBody, prev.toBody, curT) : prev.toBody
      const curVisor = prev.active ? lerpContour(prev.fromVisor, prev.toVisor, curT) : prev.toVisor
      const curFace = prev.active
        ? {
            x: prev.fromFace.x + (prev.toFace.x - prev.fromFace.x) * curT,
            y: prev.fromFace.y + (prev.toFace.y - prev.fromFace.y) * curT,
            s: prev.fromFace.s + (prev.toFace.s - prev.fromFace.s) * curT,
            rot: prev.fromFace.rot + (prev.toFace.rot - prev.fromFace.rot) * curT,
          }
        : { ...prev.toFace }

      const alignedBody = alignContourRotation(curBody, geom.bodyPts)
      const alignedVisor = alignContourRotation(curVisor, geom.visorPts)

      morphRef.current = {
        seedKey,
        shapeId: geom.id,
        fromBody: curBody,
        toBody: alignedBody,
        fromVisor: curVisor,
        toVisor: alignedVisor,
        fromFace: curFace,
        toFace: { ...geom.face },
        targetBodyPath: geom.bodyPath,
        targetVisorPath: geom.visorPath,
        spring: { x: 0, v: 0, t: 1 },
        active: true,
      }
      bodyPathRef.current?.setAttribute('d', ptsToPath(curBody))
      visorPathRef.current?.setAttribute('d', ptsToPath(curVisor))
      faceAnchorRef.current?.setAttribute('transform', formatFaceTransform(curFace, faceSizeMul))
      wakeRef.current?.()
      return
    }

    if (prev.active) {
      const t = prev.spring.x
      const liveFace = {
        x: prev.fromFace.x + (prev.toFace.x - prev.fromFace.x) * t,
        y: prev.fromFace.y + (prev.toFace.y - prev.fromFace.y) * t,
        s: prev.fromFace.s + (prev.toFace.s - prev.fromFace.s) * t,
        rot: prev.fromFace.rot + (prev.toFace.rot - prev.fromFace.rot) * t,
      }
      bodyPathRef.current?.setAttribute('d', ptsToPath(lerpContour(prev.fromBody, prev.toBody, t)))
      visorPathRef.current?.setAttribute(
        'd',
        ptsToPath(lerpContour(prev.fromVisor, prev.toVisor, t)),
      )
      faceAnchorRef.current?.setAttribute('transform', formatFaceTransform(liveFace, faceSizeMul))
    }
  }, [animate, faceSizeMul, geom, reducedMotion, seedKey, tones.main, visorFill])

  useEffect(() => {
    const svg = svgRef.current
    if (!svg || !animate) {
      motionRef.current = null
      motionKeyRef.current = null
      return
    }

    const motionKey = `${seedKey}:${compact ? '1' : '0'}`
    if (!motionRef.current || motionKeyRef.current !== motionKey) {
      motionRef.current = createGazeMotion(hashSeed(seedKey), compact)
      motionKeyRef.current = motionKey
    }
    const motion = motionRef.current

    const sliceNodes = Array.from(svg.querySelectorAll<SVGUseElement>('[data-avatar-slice]'))
    const mediaReduced =
      typeof window !== 'undefined' && typeof window.matchMedia === 'function'
        ? window.matchMedia('(prefers-reduced-motion: reduce)').matches
        : false
    const reduced = Boolean(reducedMotion || mediaReduced)

    const localPtr: LocalPointerState = { hovered: false, x: 0, y: 0 }
    let trackingFrame = 0
    let rect: DOMRect | null = null
    let blinkTimer: ReturnType<typeof setTimeout> | null = null
    let isVisible = false

    const clearBlinkTimer = () => {
      if (blinkTimer !== null) {
        clearTimeout(blinkTimer)
        blinkTimer = null
      }
    }

    const scheduleHeroBlink = () => {
      clearBlinkTimer()
      // Only large showcase/hero avatars schedule occasional idle blinks via setTimeout;
      // compact sidebar/header icons stay completely idle (0 rAF) until hovered/poked.
      if (compact || reduced || !isVisible) return
      blinkTimer = setTimeout(() => {
        blinkTimer = null
        if (!isVisible) return
        motion.triggerBlink()
        ticker.wake()
        scheduleHeroBlink()
      }, motion.nextBlinkDelayMs())
    }

    const ticker = subscribeVisibleAvatarTick(
      svg,
      (now, dt) => {
        if (follow && !reduced && localPtr.hovered && trackingFrame++ % 10 === 0) {
          rect = svg.getBoundingClientRect()
        }
        const m = motion.step(now, dt, rect, localPtr, follow, reduced)

        const morph = morphRef.current
        if (morph?.active) {
          stepAvatarSpring(morph.spring, 16.5, 0.78, dt)
          const t = morph.spring.x

          if (Math.abs(1 - t) < 0.0015 && Math.abs(morph.spring.v) < 0.015) {
            morph.spring.x = 1
            morph.spring.v = 0
            morph.active = false
            bodyPathRef.current?.setAttribute('d', morph.targetBodyPath)
            visorPathRef.current?.setAttribute('d', morph.targetVisorPath)
            faceAnchorRef.current?.setAttribute(
              'transform',
              formatFaceTransform(morph.toFace, faceSizeMulRef.current),
            )
          } else {
            const liveFace = {
              x: morph.fromFace.x + (morph.toFace.x - morph.fromFace.x) * t,
              y: morph.fromFace.y + (morph.toFace.y - morph.fromFace.y) * t,
              s: morph.fromFace.s + (morph.toFace.s - morph.fromFace.s) * t,
              rot: morph.fromFace.rot + (morph.toFace.rot - morph.fromFace.rot) * t,
            }
            bodyPathRef.current?.setAttribute(
              'd',
              ptsToPath(lerpContour(morph.fromBody, morph.toBody, t)),
            )
            visorPathRef.current?.setAttribute(
              'd',
              ptsToPath(lerpContour(morph.fromVisor, morph.toVisor, t)),
            )
            faceAnchorRef.current?.setAttribute(
              'transform',
              formatFaceTransform(liveFace, faceSizeMulRef.current),
            )
          }
        }

        const proj = compute3DProjection(
          m.yaw,
          m.pitch,
          m.roll,
          m.tx,
          m.ty,
          m.sx,
          m.sy,
        )

        for (let i = 0; i < SLAB_SLICES.length; i++) {
          const el = sliceNodes[i]
          const slice = SLAB_SLICES[i]
          if (el && slice) {
            el.setAttribute('transform', proj.sliceMatrix(slice[0], slice[1]))
          }
        }
        if (hwBackRef.current) {
          hwBackRef.current.setAttribute('transform', proj.sliceMatrix(HW_BACK_Z, 1))
        }
        if (hwFrontRef.current) {
          hwFrontRef.current.setAttribute('transform', proj.sliceMatrix(HW_FRONT_Z, 1))
        }
        if (visorRef.current) {
          visorRef.current.setAttribute('transform', proj.sliceMatrix(VISOR_Z, 0.94))
        }
        if (facePlaneRef.current) {
          facePlaneRef.current.setAttribute('transform', proj.sliceMatrix(FACE_Z, 0.94))
        }
        if (eyeLRef.current) {
          eyeLRef.current.setAttribute(
            'transform',
            `translate(${(-EYE_BASE_X).toFixed(2)},${EYE_BASE_Y}) scale(${proj.sLx.toFixed(3)},${m.blinkScaleY.toFixed(3)})`,
          )
        }
        if (eyeRRef.current) {
          eyeRRef.current.setAttribute(
            'transform',
            `translate(${EYE_BASE_X.toFixed(2)},${EYE_BASE_Y}) scale(${proj.sRx.toFixed(3)},${m.blinkScaleY.toFixed(3)})`,
          )
        }

        return !(m.settled && !morphRef.current?.active)
      },
      (visible) => {
        isVisible = visible
        if (visible) {
          scheduleHeroBlink()
        } else {
          clearBlinkTimer()
        }
      },
    )

    wakeRef.current = ticker.wake

    const onEnter: EventListener = (e) => {
      const pe = e as PointerEvent
      localPtr.hovered = true
      localPtr.x = pe.clientX
      localPtr.y = pe.clientY
      trackingFrame = 0
      ticker.wake()
    }
    const onMove: EventListener = (e) => {
      const pe = e as PointerEvent
      localPtr.hovered = true
      localPtr.x = pe.clientX
      localPtr.y = pe.clientY
      ticker.wake()
    }
    const onLeave: EventListener = () => {
      localPtr.hovered = false
      trackingFrame = 0
      ticker.wake()
    }

    let detachPointerListeners: () => void
    if (gazeScope === 'window') {
      const docRoot = document.documentElement
      window.addEventListener('pointermove', onMove, { passive: true })
      docRoot.addEventListener('mouseleave', onLeave, { passive: true })
      window.addEventListener('blur', onLeave)
      detachPointerListeners = () => {
        window.removeEventListener('pointermove', onMove)
        docRoot.removeEventListener('mouseleave', onLeave)
        window.removeEventListener('blur', onLeave)
      }
    } else {
      const zone: EventTarget = svg.closest('[data-gaze-zone]') ?? svg.closest('button, a') ?? svg
      zone.addEventListener('pointerenter', onEnter, { passive: true })
      zone.addEventListener('pointermove', onMove, { passive: true })
      zone.addEventListener('pointerleave', onLeave, { passive: true })
      detachPointerListeners = () => {
        zone.removeEventListener('pointerenter', onEnter)
        zone.removeEventListener('pointermove', onMove)
        zone.removeEventListener('pointerleave', onLeave)
      }
    }

    if (morphRef.current?.active) {
      ticker.wake()
    }

    return () => {
      clearBlinkTimer()
      wakeRef.current = null
      ticker.dispose()
      detachPointerListeners()
    }
  }, [animate, compact, follow, gazeScope, reducedMotion, seedKey])

  const hwParts = showHw ? renderHeadwearSvg(config.hw, geom, tones, mode) : {}
  const cheeks = showFace ? renderCheeksSvg(config.face, faceInk) : {}

  return (
    <svg
      ref={svgRef}
      width={size}
      height={size}
      viewBox="0 0 100 100"
      onClick={
        clickToPoke
          ? () => {
              motionRef.current?.poke(clickToPoke === true ? undefined : clickToPoke)
              wakeRef.current?.()
            }
          : undefined
      }
      className={cn('shrink-0 overflow-visible', clickToPoke && 'cursor-pointer', className)}
      aria-hidden="true"
    >
      <defs>
        <path
          ref={bodyPathRef}
          id={bodyDefId}
          d={geom.bodyPath}
          transform="translate(-50,-52)"
        />
      </defs>

      {outlined && <AvatarOutline id={`${bodyDefId}_layers`} color={tones.main} size={size} />}
      <g id={outlined ? `${bodyDefId}_layers` : undefined}>
        {hwParts.back && (
          <g ref={hwBackRef} transform={initProj.sliceMatrix(HW_BACK_Z, 1)}>
            <g transform="translate(-50,-52)">{hwParts.back}</g>
          </g>
        )}

        {SLAB_SLICES.map(([z, capS], i) => {
          const fill = mode === 'contour-duo' && i < 3 ? tones.b : tones.main
          return (
            <use
              key={i}
              data-avatar-slice=""
              href={`#${bodyDefId}`}
              fill={fill}
              className="transition-[fill] duration-200"
              transform={initProj.sliceMatrix(z, capS)}
            />
          )
        })}

        <g ref={visorRef} transform={initProj.sliceMatrix(VISOR_Z, 0.94)}>
          <path
            ref={visorPathRef}
            d={geom.visorPath}
            fill={visorFill}
            className="transition-[fill] duration-200"
            transform="translate(-50,-52)"
          />
        </g>

        {hwParts.front && (
          <g ref={hwFrontRef} transform={initProj.sliceMatrix(HW_FRONT_Z, 1)}>
            <g transform="translate(-50,-52)">{hwParts.front}</g>
          </g>
        )}
      </g>

      <g ref={facePlaneRef} transform={initProj.sliceMatrix(FACE_Z, 0.94)}>
        <g
          ref={faceAnchorRef}
          transform={`translate(${fx - 50},${fy - 52}) rotate(${geom.face.rot}) scale(${fScale.toFixed(3)})`}
        >
          {cheeks.under}
          <g
            ref={eyeLRef}
            transform={`translate(${-EYE_BASE_X},${EYE_BASE_Y}) scale(${initProj.sLx.toFixed(3)},1)`}
          >
            {renderSingleEyeSvg(config.eyes, -1, faceInk, pupilBg)}
          </g>
          <g
            ref={eyeRRef}
            transform={`translate(${EYE_BASE_X},${EYE_BASE_Y}) scale(${initProj.sRx.toFixed(3)},1)`}
          >
            {renderSingleEyeSvg(config.eyes, 1, faceInk, pupilBg)}
          </g>
          {showMouth && renderMouthSvg(config.mouth, faceInk)}
          {cheeks.over}
        </g>
      </g>
    </svg>
  )
}

export interface FacePartPreviewProps {
  readonly part: 'eyes' | 'mouth' | 'face'
  readonly config: BotAvatarConfig
  readonly isDark: boolean
  readonly width?: number
  readonly height?: number
}

export function FacePartPreview({
  part,
  config,
  isDark,
  width = 58,
  height = 32,
}: FacePartPreviewProps) {
  const pal = PALETTE_MAP[config.color] ?? PALETTE_MAP.purple
  const visorFill = isDark ? pal.dark.softVisor : AVATAR_ART_COLORS.visorLight
  const borderCol = isDark ? pal.dark.main : pal.light.main
  const ink = isDark ? pal.dark.softInk : pal.light.ink
  const cheeks = renderCheeksSvg(config.face, ink)

  return (
    <svg
      width={width}
      height={height}
      viewBox="-25.5 -13.5 51 27"
      className="block size-full shrink-0"
      aria-hidden="true"
    >
      <rect
        x="-24.5"
        y="-12.5"
        width="49"
        height="25"
        rx="12.5"
        fill={visorFill}
        stroke={borderCol}
        strokeWidth="2.1"
      />
      {part === 'eyes' && (
        <g transform="translate(0, 2.0) scale(1.12)">{renderEyesSvg(config.eyes, ink, visorFill)}</g>
      )}
      {part === 'mouth' && (
        <>
          <g opacity="0.2" transform="translate(0, -4.8) scale(0.72)">
            {renderEyesSvg('oval', ink, visorFill)}
          </g>
          {config.mouth === 'none' ? (
            <line
              x1="-4.5"
              y1="5.2"
              x2="4.5"
              y2="5.2"
              stroke={ink}
              strokeWidth="1.7"
              strokeLinecap="round"
              opacity="0.24"
              strokeDasharray="2 3"
            />
          ) : (
            <g transform="translate(0, -4.6) scale(1.36)">{renderMouthSvg(config.mouth, ink)}</g>
          )}
        </>
      )}
      {part === 'face' && (
        <g transform="translate(0, -2.4) scale(1.16)">
          {cheeks.under}
          <g opacity="0.18">
            {renderEyesSvg('oval', ink, visorFill)}
            {renderMouthSvg('smile', ink)}
          </g>
          {cheeks.over}
        </g>
      )}
    </svg>
  )
}
