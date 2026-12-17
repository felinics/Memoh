export type AvatarColorId =
  | 'purple'
  | 'blue'
  | 'teal'
  | 'lime'
  | 'amber'
  | 'orange'
  | 'coral'
  | 'pink'
  | 'indigo'
  | 'sky'
  | 'brown'
  | 'slate';

export interface AvatarPalette {
  readonly id: AvatarColorId;
  /** Light-mode analogous hue pair: a (luminous upper hue), b (vivid primary hue), ink (face). */
  readonly light: {
    readonly a: string;
    readonly b: string;
    readonly main: string;
    readonly ink: string;
  };
  /** Dark-mode analogous hue pair calibrated for dark rail + soft low-glare visor + dark ink. */
  readonly dark: {
    readonly a: string;
    readonly b: string;
    readonly main: string;
    readonly softVisor: string;
    readonly softInk: string;
  };
  /** Chat UI accent colors synchronized with [data-bot-accent]. */
  readonly ui: {
    readonly dot: string;
    readonly send: string;
    readonly mineDark: string;
    readonly mineLight: string;
  };
}

export const AVATAR_ART_COLORS = {
  visorLight: '#ffffff',
  blush: '#ff7fa3',
  hatInk: '#2b2838',
  hatInkLight: '#433f54',
  sproutStem: '#3aa860',
  sproutLeafLight: '#7be08e',
  sproutLeafDark: '#35a65b',
  haloOuter: '#ebae24',
  haloInner: '#fff0b5',
  beanieRim: '#f2eff8',
  bowTail: '#e35277',
  bowWing: '#ff6b91',
  bowKnot: '#d93f68',
  catInnerEar: '#ffffff',
} as const;

export const AVATAR_PALETTES: readonly AvatarPalette[] = [
  {
    id: 'purple',
    light: { a: '#b86bff', b: '#6b42f5', main: '#8a58ff', ink: '#4d26bd' },
    dark: { a: '#ad6cf5', b: '#6945e0', main: '#8558eb', softVisor: '#e2dcf4', softInk: '#271a4a' },
    ui: { dot: '#8b62f5', send: '#7b52e8', mineDark: '#6544be', mineLight: '#764ee0' },
  },
  {
    id: 'blue',
    light: { a: '#5cb0ff', b: '#2f5ef0', main: '#427cf5', ink: '#1d3fa3' },
    dark: { a: '#62aef5', b: '#3963e0', main: '#4a80eb', softVisor: '#dbe5f4', softInk: '#162752' },
    ui: { dot: '#3e7bfa', send: '#2f78e4', mineDark: '#2864be', mineLight: '#2f6fe8' },
  },
  {
    id: 'teal',
    light: { a: '#4ce0c0', b: '#1e90a3', main: '#32b8ab', ink: '#105c5c' },
    dark: { a: '#52d1b6', b: '#268d9e', main: '#3bb5a8', softVisor: '#daecea', softInk: '#123838' },
    ui: { dot: '#4fae9b', send: '#2e8b77', mineDark: '#2c7e6d', mineLight: '#2c8d79' },
  },
  {
    id: 'lime',
    light: { a: '#a4e642', b: '#43b34b', main: '#72c936', ink: '#295c0f' },
    dark: { a: '#9bd948', b: '#48ab50', main: '#76c441', softVisor: '#e3edd9', softInk: '#1c380e' },
    ui: { dot: '#6ab82e', send: '#569c22', mineDark: '#47821b', mineLight: '#569c22' },
  },
  {
    id: 'amber',
    light: { a: '#ffd042', b: '#eb8023', main: '#f2a329', ink: '#7a4204' },
    dark: { a: '#f2c446', b: '#de7d28', main: '#e69f32', softVisor: '#f0e8d8', softInk: '#3d2308' },
    ui: { dot: '#df9928', send: '#c78016', mineDark: '#a6690f', mineLight: '#c78016' },
  },
  {
    id: 'orange',
    light: { a: '#ff9d4a', b: '#e64d42', main: '#f27438', ink: '#852e0d' },
    dark: { a: '#f59950', b: '#d9554a', main: '#e67840', softVisor: '#f1e3da', softInk: '#421a0c' },
    ui: { dot: '#e67439', send: '#cc5e25', mineDark: '#a84c1d', mineLight: '#cc5e25' },
  },
  {
    id: 'coral',
    light: { a: '#ff8075', b: '#de3b6b', main: '#f0565c', ink: '#8a1a2d' },
    dark: { a: '#f5847a', b: '#d14770', main: '#e65e64', softVisor: '#f0e0e2', softInk: '#42131d' },
    ui: { dot: '#e5484d', send: '#d13b40', mineDark: '#ad3236', mineLight: '#d93d43' },
  },
  {
    id: 'pink',
    light: { a: '#ff87be', b: '#c744b5', main: '#e65c9c', ink: '#7d1d56' },
    dark: { a: '#f28ab9', b: '#bd50ad', main: '#de669e', softVisor: '#f0dfe8', softInk: '#401430' },
    ui: { dot: '#df5c97', send: '#c4437e', mineDark: '#a13466', mineLight: '#c4437e' },
  },
  {
    id: 'indigo',
    light: { a: '#9e7aff', b: '#495eeb', main: '#6966ed', ink: '#262b8c' },
    dark: { a: '#987af2', b: '#5164de', main: '#716ee6', softVisor: '#e0e0f4', softInk: '#1b1d4d' },
    ui: { dot: '#6765e6', send: '#504dc9', mineDark: '#413ea6', mineLight: '#504dc9' },
  },
  {
    id: 'sky',
    light: { a: '#4fd4ff', b: '#297deb', main: '#389ef0', ink: '#104a8a' },
    dark: { a: '#59cbf0', b: '#3684de', main: '#44a0e6', softVisor: '#dbe9f4', softInk: '#122e4d' },
    ui: { dot: '#3898e6', send: '#227cc7', mineDark: '#1c65a3', mineLight: '#227cc7' },
  },
  {
    id: 'brown',
    light: { a: '#dea168', b: '#9e5840', main: '#b8764f', ink: '#522c17' },
    dark: { a: '#d49b68', b: '#9c5d47', main: '#b57b57', softVisor: '#ece3dc', softInk: '#361f11' },
    ui: { dot: '#a8744e', send: '#8f5e39', mineDark: '#754b2c', mineLight: '#8f5e39' },
  },
  {
    id: 'slate',
    light: { a: '#a4aec7', b: '#687591', main: '#828ba3', ink: '#363c4f' },
    dark: { a: '#a0aabf', b: '#69758f', main: '#848da3', softVisor: '#e0e2eb', softInk: '#222633' },
    ui: { dot: '#7a7d8c', send: '#636675', mineDark: '#505361', mineLight: '#636675' },
  },
];

function buildPaletteMap(palettes: readonly AvatarPalette[]): Readonly<Record<AvatarColorId, AvatarPalette>> {
  const byId = new Map<AvatarColorId, AvatarPalette>();
  for (const palette of palettes) {
    byId.set(palette.id, palette);
  }
  const get = (id: AvatarColorId): AvatarPalette => {
    const entry = byId.get(id);
    if (!entry) {
      throw new Error(`Missing avatar palette: ${id}`);
    }
    return entry;
  };
  return {
    purple: get('purple'),
    teal: get('teal'),
    coral: get('coral'),
    blue: get('blue'),
    lime: get('lime'),
    amber: get('amber'),
    orange: get('orange'),
    pink: get('pink'),
    indigo: get('indigo'),
    sky: get('sky'),
    brown: get('brown'),
    slate: get('slate'),
  };
}

export const PALETTE_MAP: Readonly<Record<AvatarColorId, AvatarPalette>> = buildPaletteMap(AVATAR_PALETTES);
