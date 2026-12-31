import type { LucideIcon, LucideProps } from 'lucide-react'
import { createElement } from 'react'
import {
  Blocks,
  Box,
  Calendar,
  Check,
  CircleUserRound,
  Copy,
  CreditCard,
  Moon,
  Search,
  Sun,
  UsersRound,
  X,
  createLucideIcon,
  SlidersHorizontal,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  Gauge,
  BookOpen,
  Info,
  Mail,
} from 'lucide-react'

export type { LucideIcon, LucideProps }

// Keep the default visual weight consistent across authored and Lucide glyphs.
function withUiStroke(Icon: LucideIcon, defaultWidth = 1.75) {
  function UiStrokeIcon({ strokeWidth = defaultWidth, ...props }: LucideProps) {
    return createElement(Icon, { strokeWidth, ...props })
  }
  UiStrokeIcon.displayName = Icon.displayName
  return UiStrokeIcon
}

// Heroicons cog-8-tooth; path data preserved from optimized/24/outline.
// MIT license: ./LICENSE.heroicons. Host components choose the rendered size.
export const SettingsIcon = withUiStroke(createLucideIcon('Settings', [
  ['path', { key: 'outer', d: 'M10.343 3.94c.09-.542.56-.94 1.11-.94h1.093c.55 0 1.02.398 1.11.94l.149.894c.07.424.384.764.78.93.398.164.855.142 1.205-.108l.737-.527a1.125 1.125 0 0 1 1.45.12l.773.774c.39.389.44 1.002.12 1.45l-.527.737c-.25.35-.272.806-.107 1.204.165.397.505.71.93.78l.893.15c.543.09.94.559.94 1.109v1.094c0 .55-.397 1.02-.94 1.11l-.894.149c-.424.07-.764.383-.929.78-.165.398-.143.854.107 1.204l.527.738c.32.447.269 1.06-.12 1.45l-.774.773a1.125 1.125 0 0 1-1.449.12l-.738-.527c-.35-.25-.806-.272-1.203-.107-.398.165-.71.505-.781.929l-.149.894c-.09.542-.56.94-1.11.94h-1.094c-.55 0-1.019-.398-1.11-.94l-.148-.894c-.071-.424-.384-.764-.781-.93-.398-.164-.854-.142-1.204.108l-.738.527c-.447.32-1.06.269-1.45-.12l-.773-.774a1.125 1.125 0 0 1-.12-1.45l.527-.737c.25-.35.272-.806.108-1.204-.165-.397-.506-.71-.93-.78l-.894-.15c-.542-.09-.94-.56-.94-1.109v-1.094c0-.55.398-1.02.94-1.11l.894-.149c.424-.07.765-.383.93-.78.165-.398.143-.854-.108-1.204l-.526-.738a1.125 1.125 0 0 1 .12-1.45l.773-.773a1.125 1.125 0 0 1 1.45-.12l.737.527c.35.25.807.272 1.204.107.397-.165.71-.505.78-.929l.15-.894Z' }],
  ['path', { key: 'inner', d: 'M15 12a3 3 0 1 1-6 0 3 3 0 0 1 6 0Z' }],
]))

// Download into a rounded tray. The open silhouette spans 18 units so it
// remains legible in a 12px slot, with the shared 1.75-unit stroke weight.
export const UpdateIcon = withUiStroke(createLucideIcon('Update', [
  ['path', { key: 'tray', d: 'M3 15v1c0 3.6 1.4 5 5 5h8c3.6 0 5-1.4 5-5v-1' }],
  ['path', { key: 'arrow', d: 'M12 3v12m-4.5-4.5L12 15l4.5-4.5' }],
]))

// Adapted from Lucide Monitor (ISC). Inset geometry and a shorter base reduce
// the closed silhouette's visual weight without scaling the shared stroke.
export const ComputerIcon = withUiStroke(createLucideIcon('Computer', [
  ['rect', { key: 'screen', width: '18', height: '12.6', x: '3', y: '3.9', rx: '1.8' }],
  ['path', { key: 'stand', d: 'M9 20.1h6M12 16.5v3.6' }],
]))

// Same r=10 outline as Lucide's CircleUserRound / Info, so stacked circles in
// the settings nav share one diameter and left edge. Inner lines stop at the
// circle perimeter matching Memoh 1.0's appearance-icon.vue.
export const AppearanceIcon = withUiStroke(createLucideIcon('Appearance', [
  ['circle', { key: 'outer', cx: '12', cy: '12', r: '10' }],
  ['line', { key: 'split', x1: '12', y1: '2', x2: '12', y2: '22' }],
  ['line', { key: 'bar-1', x1: '12', y1: '8.11', x2: '20.22', y2: '8.11' }],
  ['line', { key: 'bar-2', x1: '12', y1: '12', x2: '21.44', y2: '12' }],
  ['line', { key: 'bar-3', x1: '12', y1: '15.89', x2: '20.22', y2: '15.89' }],
]))

// Upward arrow inside the shared r=10 circle; arrowhead uses strokeWidth 2
// against the 1.75 shaft so it remains legible at 16px.
export const UpgradeIcon = withUiStroke(createLucideIcon('Upgrade', [
  ['circle', { key: 'ring', cx: '12', cy: '12', r: '10' }],
  ['path', { key: 'shaft', d: 'M8.75 15.25 15.25 8.75', transform: 'rotate(-45 12 12)' }],
  ['path', { key: 'head', d: 'M10.5 8.75h4.75v4.75', strokeWidth: '2', transform: 'rotate(-45 12 12)' }],
]))

export const ExpandIcon = withUiStroke(ChevronDown)

export const BackIcon = withUiStroke(ChevronLeft)
export const ForwardIcon = withUiStroke(ChevronRight)

// A full arrow distinguishes a step in a flow from the navigation chevrons.
const stepArrow = 'M21.8 12.5H3.7M11.8 5.3l-7.55 6.4a1.05 1.05 0 0 0 0 1.6l7.55 6.4'
export const PreviousStepIcon = withUiStroke(createLucideIcon('PreviousStep', [
  ['path', { key: 'arrow', d: stepArrow }],
]))
// Match the heavier label of the primary action at the 16px control size.
export const NextStepIcon = withUiStroke(createLucideIcon('NextStep', [
  ['path', { key: 'arrow', d: 'M4 12h16m-7-7 7 7-7 7' }],
]), 2.5)

// The lower-right notch shifts the visual weight toward the paint wells.
// Leave room at the top left to keep the silhouette centered in small slots.
export const CustomizeIcon = withUiStroke(createLucideIcon('Customize', [
  ['path', { key: 'palette', d: 'M13.1 3.7C7.4 3.7 3.3 7.9 3.3 13.3c0 5.1 4.1 9.2 9.3 9.2 2.1 0 3.3-1.4 2.5-3.2l-.4-.9c-.7-1.6.1-2.8 1.9-2.8h2c2.5 0 4-1.7 4-4.1 0-4.2-4.4-7.8-9.5-7.8Z' }],
  ['circle', { key: 'a', cx: '8', cy: '14.8', r: '1.35', fill: 'currentColor', stroke: 'none' }],
  ['circle', { key: 'b', cx: '9', cy: '10.1', r: '1.35', fill: 'currentColor', stroke: 'none' }],
  ['circle', { key: 'c', cx: '13.5', cy: '8.1', r: '1.35', fill: 'currentColor', stroke: 'none' }],
  ['circle', { key: 'd', cx: '17.9', cy: '10.5', r: '1.35', fill: 'currentColor', stroke: 'none' }],
]))

export const RandomIcon = withUiStroke(createLucideIcon('Random', [
  ['rect', { key: 'die', x: '3.2', y: '3.2', width: '17.6', height: '17.6', rx: '4.8', transform: 'rotate(-14 12 12)' }],
  ['circle', { key: 'tl', cx: '7.4', cy: '9.2', r: '1.4', fill: 'currentColor', stroke: 'none' }],
  ['circle', { key: 'tr', cx: '14.8', cy: '7.4', r: '1.4', fill: 'currentColor', stroke: 'none' }],
  ['circle', { key: 'center', cx: '12', cy: '12', r: '1.4', fill: 'currentColor', stroke: 'none' }],
  ['circle', { key: 'bl', cx: '9.2', cy: '16.6', r: '1.4', fill: 'currentColor', stroke: 'none' }],
  ['circle', { key: 'br', cx: '16.6', cy: '14.8', r: '1.4', fill: 'currentColor', stroke: 'none' }],
]))

export const PresetsIcon = withUiStroke(createLucideIcon('Presets', [
  ['rect', { key: 'tl', x: '2.9', y: '2.9', width: '7.2', height: '7.2', rx: '2.3' }],
  ['circle', { key: 'tr', cx: '17.5', cy: '6.5', r: '3.6' }],
  ['circle', { key: 'bl', cx: '6.5', cy: '17.5', r: '3.6' }],
  ['rect', { key: 'br', x: '13.9', y: '13.9', width: '7.2', height: '7.2', rx: '2.3' }],
]))

// Account-menu set (sidebar footer): plain lucide glyphs lifted to the shared
// 1.75 stroke so the menu matches surfaces built from this module.
// Usage is the same gauge the settings sidebar uses for its Usage page, so the
// menu entry and the page it leads to carry one mark.
export const UsageIcon = withUiStroke(Gauge)
// Support groups the help surfaces (feedback, about, documentation).
export const SupportIcon = withUiStroke(BookOpen)
export const FeedbackIcon = withUiStroke(Mail)
export const InfoIcon = withUiStroke(Info)

// Lucide LogOut (ISC): coordinates scaled 0.875 about the frame center
// (18u → 15.75u span — the door-plus-arrow silhouette filled the 24-unit
// frame edge to edge and read a size up from its row siblings), then
// mirrored horizontally (x → 24 − x) so the door opens left and the arrow
// exits left. Geometry changes, stroke stays 1.75.
export const LogoutIcon = withUiStroke(createLucideIcon('Logout', [
  ['path', { key: 'arrow-head', d: 'M8.5 16.375l-4.375-4.375 4.375-4.375' }],
  ['path', { key: 'arrow-shaft', d: 'M4.125 12H14.625' }],
  ['path', { key: 'door', d: 'M14.625 19.875H18.125a1.75 1.75 0 0 0 1.75-1.75V5.875a1.75 1.75 0 0 0-1.75-1.75h-3.5' }],
]))

// Soft, heavily rounded compose mark for starting a new chat session. Replaces
// lucide SquarePen (sharp corners and a long protruding pencil) with a generous
// r=4.75 open squircle and a compact rounded-cap pen tucked inside the opening.
export const ComposeIcon = withUiStroke(createLucideIcon('Compose', [
  ['path', { key: 'box', d: 'M11.5 3.75H8.5A4.75 4.75 0 0 0 3.75 8.5v7A4.75 4.75 0 0 0 8.5 20.25h7a4.75 4.75 0 0 0 4.75-4.75v-3' }],
  ['path', { key: 'pen', d: 'M16.7 4.9a1.7 1.7 0 0 1 2.4 2.4l-5.4 5.4-3 1.2q-1.2.6-.6-.6l1.2-3Z' }],
]))

// Bot configuration. Keep the section symbols distinct from the gear that
// opens settings and the plain monitor used to pick a remote computer.
export const ModelIcon = withUiStroke(createLucideIcon('Model', [
  ['path', { key: 'shell', d: 'M11 2.55a2 2 0 0 1 2 0l7 4a2 2 0 0 1 1 1.74v7.42a2 2 0 0 1-1 1.74l-7 4a2 2 0 0 1-2 0l-7-4a2 2 0 0 1-1-1.74V8.29a2 2 0 0 1 1-1.74Z' }],
  ['circle', { key: 'core', cx: '12', cy: '12', r: '3.5' }],
]))

export const ChannelsIcon = withUiStroke(createLucideIcon('Channels', [
  ['path', { key: 'front', d: 'M2.5 17l1.1-3.45A6.4 6.4 0 0 1 2 9.5C2 5.9 5.3 3 9.5 3S17 5.9 17 9.5 13.7 16 9.5 16c-1 0-2-.17-2.9-.5Z' }],
  ['path', { key: 'back', d: 'M10.5 19.8a8.7 8.7 0 0 0 6.75-.05l4.25 1.4-1.1-3.7a6.1 6.1 0 0 0 .4-7.65' }],
]))

export const McpIcon = withUiStroke(createLucideIcon('Mcp', [
  ['path', { key: 'links', d: 'm9.5 6.75 3-3a5.5 5.5 0 0 1 7.75 7.75l-3 3m-2.75 2.75-3 3a5.5 5.5 0 0 1-7.75-7.75l3-3' }],
  ['path', { key: 'join', d: 'M8.5 15.5l7-7' }],
]))

export const AgentIcon = withUiStroke(createLucideIcon('Agent', [
  ['circle', { key: 'head', cx: '12', cy: '8', r: '5' }],
  ['path', { key: 'shoulders', d: 'M3 21a9 8 0 0 1 18 0' }],
]))

export const AppsIcon = withUiStroke(createLucideIcon('Apps', [
  ['path', { key: 'tiles', d: 'M10.5 3h-5A2.5 2.5 0 0 0 3 5.5v13A2.5 2.5 0 0 0 5.5 21h13a2.5 2.5 0 0 0 2.5-2.5v-5H10.5ZM3 13.5h7.5V21' }],
  ['circle', { key: 'module', cx: '18', cy: '6', r: '3.5' }],
]))

export const SkillsIcon = withUiStroke(createLucideIcon('Skills', [
  ['path', { key: 'pages', d: 'M12 6C9 4 5.5 3.8 2 4.7v14.6C5.5 18.4 9 18.6 12 20.6c3-2 6.5-2.2 10-1.3V4.7C18.5 3.8 15 4 12 6Z' }],
  ['path', { key: 'spine', d: 'M12 6v14.6' }],
]))

export const MemoryIcon = withUiStroke(createLucideIcon('Memory', [
  ['rect', { key: 'note', x: '6.5', y: '2.5', width: '15', height: '15', rx: '2.5' }],
  ['path', { key: 'lines', d: 'M11 8h6M11 12h3' }],
  ['path', { key: 'stack', d: 'M2.5 7.5V19A2.5 2.5 0 0 0 5 21.5h11.5' }],
]))

export const BotComputerIcon = withUiStroke(createLucideIcon('BotComputer', [
  ['rect', { key: 'display', x: '2.5', y: '3.5', width: '19', height: '13', rx: '2.5' }],
  ['path', { key: 'base', d: 'M2.5 12.25h19M12 16.5V21M8.5 21h7' }],
]))

export const AccessIcon = withUiStroke(createLucideIcon('Access', [
  ['path', { key: 'shackle', d: 'M7 9.5v-2a5 5 0 0 1 10 0v2' }],
  ['rect', { key: 'lock', x: '4', y: '9.5', width: '16', height: '11.5', rx: '2.5' }],
  ['path', { key: 'keyhole', d: 'M12 14v2.5' }],
]))

export const ScheduleIcon = withUiStroke(createLucideIcon('Schedule', [
  ['circle', { key: 'dial', cx: '12', cy: '12', r: '10' }],
  ['path', { key: 'hands', d: 'M12 6.25V12l4.25 2.5' }],
]))

export const AdjustmentsIcon = withUiStroke(SlidersHorizontal)

// Personal settings glyphs also feed the native template images.
export const ProviderIcon = withUiStroke(Box)
export const SupermarketIcon = withUiStroke(Blocks)
export const TeamIcon = withUiStroke(UsersRound)
export const PaymentCardIcon = withUiStroke(CreditCard)
export const AccountIcon = withUiStroke(CircleUserRound)
export const SearchIcon = withUiStroke(Search)
export const CloseIcon = withUiStroke(X)
export const CheckIcon = withUiStroke(Check)
export const CopyIcon = withUiStroke(Copy)
export const CalendarIcon = withUiStroke(Calendar)
export const LightIcon = withUiStroke(Sun)
export const DarkIcon = withUiStroke(Moon)
