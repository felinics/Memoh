// @ts-check
import tseslint from 'typescript-eslint'
import reactHooks from 'eslint-plugin-react-hooks'
import boundaries from 'eslint-plugin-boundaries'

const BASE_RESTRICTED_IMPORTS = [
  {
    group: ['reka-ui', 'reka-ui/*', '@fortawesome/*'],
    message: 'Memoh 1.5 已移除 Vue/reka-ui 与 FontAwesome，请使用 @memohai/ui 与 lucide-react / @memohai/icon。',
  },
  {
    group: ['@radix-ui', '@radix-ui/*'],
    message: 'Memoh 1.5 使用 Base UI（经由 @memohai/ui 封装），全仓严禁导入 @radix-ui/*。',
  },
]

const HEAVY_EMBED_RESTRICTED_IMPORT = {
  group: [
    '@xterm/*',
    '@novnc/*',
    'monaco-editor',
    'monaco-editor/*',
    'echarts',
    'echarts/*',
  ],
  message: '重型嵌入库（@xterm/* / @novnc/* / monaco-editor / echarts）仅允许在 apps/web/src/embeds/ 内通过 React.lazy 封装导入。',
}

const WEB_BASE_RESTRICTED_IMPORTS = [
  ...BASE_RESTRICTED_IMPORTS,
  {
    group: ['lucide-react'],
    importNames: ['Loader', 'Loader2', 'LoaderCircle', 'LoaderPinwheel'],
    message: '加载指示统一使用 @memohai/ui 的 Spinner 或 Button.loading，已有进度反馈时不再叠加。',
  },
  {
    group: ['@base-ui/react', '@base-ui/*'],
    message: '严禁 apps/web 直接导入 @base-ui/*，唯一出口为 packages/ui。',
  },
]

const SDK_RESTRICTED_IMPORT = {
  group: ['@memohai/sdk', '@memohai/sdk/*'],
  message: '严禁业务层直接 import @memohai/sdk，唯一出口为 apps/web/src/data/。',
}

const FETCH_RESTRICTED_GLOBAL = {
  name: 'fetch',
  message: '严禁业务层裸用全局 fetch，请通过 apps/web/src/data/ 统一数据层发起请求。',
}

const PARAGLIDE_MESSAGES_RESTRICTED_IMPORT = {
  group: ['@/paraglide/messages', '@/paraglide/messages/*'],
  message: '严禁业务代码直接导入 @/paraglide/messages，请通过 @/infra/i18n 的 useMessages()（组件内）或 getMessages()（非 React 逻辑）读取响应式文案。',
}

/** @param {string[]} layers */
const layerPatterns = layers => layers.flatMap(layer => [
  `@/${layer}`,
  `@/${layer}/*`,
  `**/${layer}`,
  `**/${layer}/**`,
])

/**
 * @param {{
 *   allowSdk?: boolean,
 *   allowHeavyEmbeds?: boolean,
 *   allowParaglide?: boolean,
 *   extra?: Array<{ group: string[], message: string, importNames?: string[] }>,
 * }} [options]
 */
const webRestrictedImports = ({
  allowSdk = false,
  allowHeavyEmbeds = false,
  allowParaglide = false,
  extra = [],
} = {}) => ['error', {
  patterns: [
    ...WEB_BASE_RESTRICTED_IMPORTS,
    ...(allowSdk ? [] : [SDK_RESTRICTED_IMPORT]),
    ...(allowHeavyEmbeds ? [] : [HEAVY_EMBED_RESTRICTED_IMPORT]),
    ...(allowParaglide ? [] : [PARAGLIDE_MESSAGES_RESTRICTED_IMPORT]),
    ...extra,
  ],
}]

const INFRA_REVERSE_RESTRICTED_IMPORT = {
  group: [
    ...layerPatterns(['application', 'pages', 'modules', 'editions', 'embeds', 'shared', 'data']),
    '@memohai/ui',
    '@memohai/ui/*',
  ],
  message: '违反单向层依赖：infra/ 为纯技术胶水，严禁引用 data/、@memohai/ui 或上层业务目录。',
}

const PARAGLIDE_DYNAMIC_INDEX_SYNTAX = {
  selector: 'MemberExpression[computed=true][object.name="m"]',
  message: '严禁对 Paraglide m 使用动态计算下标索引（如 m[key]），必须静态调用 m.xxx() 以保证编译期校验与 tree-shaking。',
}

// Prevent both hand-rolled frames and overrides that reserve space around full-width rows.
const CARD_FRAME_SYNTAX = {
  selector: [
    String.raw`JSXAttribute[name.name="className"] Literal[value=/rounded-card|--phone-card-radius/][value=/(^|\s|:)border(\s|$)/][value=/border-card-border/]`,
    String.raw`JSXOpeningElement[name.name="GroupedCard"] > JSXAttribute[name.name="className"] Literal[value=/(^|\s|:)border(\s|$)/]`,
    String.raw`JSXOpeningElement[name.name="SettingsSection"] > JSXAttribute[name.name="cardClassName"] Literal[value=/(^|\s|:)border(\s|$)/]`,
  ].join(', '),
  message: '分组卡片请复用 @memohai/ui 的 GroupedCard 或 SettingsSection，普通卡片使用 SurfaceCard。占位边框会让整行悬停底色留边。',
}

const VITE_EDITION_SYNTAX = [
  {
    selector: 'MemberExpression[property.name="VITE_EDITION"]',
    message: '严禁直接读取 VITE_EDITION，仅允许在 src/editions/index.ts 与 src/infra/browser-host.ts 中访问。',
  },
  {
    selector: 'MemberExpression[computed=true][property.value="VITE_EDITION"]',
    message: '严禁直接读取 VITE_EDITION，仅允许在 src/editions/index.ts 与 src/infra/browser-host.ts 中访问。',
  },
]

export default [
  {
    ignores: [
      '**/node_modules/**',
      '**/dist/**',
      '**/out/**',
      '**/cache/**',
      '**/target/**',
      '**/.toolkit/**',
      'packages/sdk/src/**',
      'packages/icons/**',
      'apps/desktop/**',
      'apps/web/src/paraglide/**',
    ],
  },
  ...tseslint.configs.recommended,

  // Base TS/JS style rules across active 1.5 workspaces.
  {
    files: [
      'packages/core/**/*.{js,jsx,ts,tsx}',
      'packages/ui/**/*.{js,jsx,ts,tsx}',
      'packages/config/**/*.{js,jsx,ts,tsx}',
      'packages/runtime/**/*.{js,jsx,ts,tsx}',
      'apps/web/**/*.{js,jsx,ts,tsx}',
    ],
    languageOptions: {
      parserOptions: {
        ecmaVersion: 2022,
        sourceType: 'module',
      },
    },
    rules: {
      quotes: ['error', 'single'],
      semi: ['error', 'never'],
      '@typescript-eslint/no-unused-vars': ['error', {
        argsIgnorePattern: '^_',
        varsIgnorePattern: '^_',
        destructuredArrayIgnorePattern: '^_',
      }],
      'no-restricted-imports': ['error', {
        patterns: [
          ...BASE_RESTRICTED_IMPORTS,
          HEAVY_EMBED_RESTRICTED_IMPORT,
        ],
      }],
    },
  },

  // React 19 + React Compiler rules on React workspaces (apps/web + packages/ui).
  {
    ...reactHooks.configs.flat['recommended-latest'],
    files: [
      'apps/web/src/**/*.{ts,tsx}',
      'packages/ui/src/**/*.{ts,tsx}',
    ],
  },

  // Architecture boundary graph enforced via eslint-plugin-boundaries.
  {
    files: [
      'packages/core/src/**/*.{ts,tsx}',
      'packages/ui/src/**/*.{ts,tsx}',
      'apps/web/src/**/*.{ts,tsx}',
    ],
    plugins: {
      boundaries,
    },
    settings: {
      'boundaries/elements': [
        { type: 'core', pattern: 'packages/core/src/**/*' },
        { type: 'ui', pattern: 'packages/ui/src/**/*' },
        { type: 'web-application', pattern: 'apps/web/src/application/**/*' },
        { type: 'web-pages', pattern: 'apps/web/src/pages/**/*' },
        { type: 'web-modules', pattern: 'apps/web/src/modules/**/*' },
        { type: 'web-editions', pattern: 'apps/web/src/editions/**/*' },
        { type: 'web-embeds', pattern: 'apps/web/src/embeds/**/*' },
        { type: 'web-shared', pattern: 'apps/web/src/shared/**/*' },
        { type: 'web-data', pattern: 'apps/web/src/data/**/*' },
        { type: 'web-infra', pattern: 'apps/web/src/infra/**/*' },
      ],
      'boundaries/ignore': [
        'apps/web/src/paraglide/**/*',
      ],
    },
    rules: {
      'boundaries/dependencies': ['error', {
        default: 'disallow',
        policies: [
          {
            from: { element: { type: 'core' } },
            allow: { to: { element: { type: 'core' } } },
          },
          {
            from: { element: { type: 'ui' } },
            allow: { to: { element: { type: 'ui' } } },
          },
          {
            from: { element: { type: 'web-infra' } },
            allow: { to: { element: { types: ['web-infra', 'core'] } } },
          },
          {
            from: { element: { type: 'web-data' } },
            allow: { to: { element: { types: ['web-data', 'web-infra', 'core'] } } },
          },
          {
            from: { element: { type: 'web-shared' } },
            allow: { to: { element: { types: ['web-shared', 'web-data', 'web-infra', 'core', 'ui'] } } },
          },
          {
            from: { element: { type: 'web-embeds' } },
            allow: { to: { element: { types: ['web-embeds', 'web-shared', 'web-data', 'web-infra', 'core', 'ui'] } } },
          },
          {
            from: { element: { type: 'web-modules' } },
            allow: { to: { element: { types: ['web-modules', 'web-embeds', 'web-shared', 'web-data', 'web-infra', 'core', 'ui'] } } },
          },
          {
            from: { element: { type: 'web-pages' } },
            allow: { to: { element: { types: ['web-pages', 'web-modules', 'web-editions', 'web-embeds', 'web-shared', 'web-data', 'web-infra', 'core', 'ui'] } } },
          },
          {
            from: { element: { type: 'web-editions' } },
            allow: { to: { element: { types: ['web-editions', 'web-pages', 'web-modules', 'web-embeds', 'web-shared', 'web-data', 'web-infra', 'core', 'ui'] } } },
          },
          {
            from: { element: { type: 'web-application' } },
            allow: {
              to: {
                element: {
                  types: [
                    'web-application',
                    'web-pages',
                    'web-modules',
                    'web-editions',
                    'web-embeds',
                    'web-shared',
                    'web-data',
                    'web-infra',
                    'core',
                    'ui',
                  ],
                },
              },
            },
          },
        ],
      }],
    },
  },

  // Hard Guardrail 1: @memohai/sdk is ONLY allowed inside apps/web/src/data/ (entry + application layer).
  {
    files: [
      'apps/web/src/*.{ts,tsx}',
      'apps/web/src/application/**/*.{ts,tsx}',
    ],
    rules: {
      'no-restricted-imports': webRestrictedImports(),
    },
  },

  // Hard Guardrail 2: packages/ui must have zero business, SDK, Query, Router, Zustand, or i18n deps.
  {
    files: ['packages/ui/src/**/*.{ts,tsx}'],
    rules: {
      'no-restricted-imports': ['error', {
        patterns: [
          ...BASE_RESTRICTED_IMPORTS,
          HEAVY_EMBED_RESTRICTED_IMPORT,
          {
            group: [
              '@memohai/sdk',
              '@memohai/sdk/*',
              '@memohai/core',
              '@memohai/core/*',
              '@memohai/web',
              '@memohai/web/*',
              '@tanstack/react-query',
              '@tanstack/react-router',
              'zustand',
              'zustand/*',
              '@inlang/paraglide-js',
              '@/*',
            ],
            message: 'packages/ui 严禁依赖业务代码、@memohai/sdk、TanStack Query/Router、Zustand 或 Paraglide。',
          },
        ],
      }],
    },
  },

  // Hard Guardrail 3: packages/core must be pure TS with zero React / DOM UI deps.
  {
    files: ['packages/core/src/**/*.{ts,tsx}'],
    rules: {
      'no-restricted-imports': ['error', {
        patterns: [
          ...BASE_RESTRICTED_IMPORTS,
          HEAVY_EMBED_RESTRICTED_IMPORT,
          {
            group: [
              'react',
              'react/*',
              'react-dom',
              'react-dom/*',
              '@memohai/ui',
              '@memohai/ui/*',
              '@memohai/web',
              '@memohai/web/*',
              '@base-ui/*',
              '@tanstack/react-*',
              'lucide-react',
              'motion',
              'motion/*',
              'sonner',
              'streamdown',
            ],
            message: 'packages/core 是零 React 纯 TS 内核，严禁依赖 react / react-dom 或任何 UI 框架包。',
          },
        ],
      }],
    },
  },

  // Hard Guardrail 4a-4f: enforce unidirectional 8-layer imports (covers `@/*` aliases,
  // extensionless TS imports, and `@memohai/ui` which eslint-plugin-boundaries cannot resolve without a TS resolver).
  {
    files: [
      'apps/web/src/pages/**/*.{ts,tsx}',
      'apps/web/src/editions/**/*.{ts,tsx}',
    ],
    rules: {
      'no-restricted-imports': webRestrictedImports({
        extra: [{
          group: layerPatterns(['application']),
          message: '违反单向层依赖：pages/ 与 editions/ 严禁逆向引用 application/。',
        }],
      }),
    },
  },
  {
    files: ['apps/web/src/modules/**/*.{ts,tsx}'],
    rules: {
      'no-restricted-imports': webRestrictedImports({
        extra: [{
          group: layerPatterns(['application', 'pages', 'editions']),
          message: '违反单向层依赖：modules/ 严禁逆向引用 application/、pages/ 或 editions/。',
        }],
      }),
    },
  },
  {
    files: ['apps/web/src/embeds/**/*.{ts,tsx}'],
    rules: {
      'no-restricted-imports': webRestrictedImports({
        allowHeavyEmbeds: true,
        extra: [{
          group: layerPatterns(['application', 'pages', 'modules', 'editions']),
          message: '违反单向层依赖：embeds/ 严禁逆向引用上层目录（application/pages/modules/editions）。',
        }],
      }),
    },
  },
  {
    files: ['apps/web/src/shared/**/*.{ts,tsx}'],
    rules: {
      'no-restricted-imports': webRestrictedImports({
        extra: [{
          group: layerPatterns(['application', 'pages', 'modules', 'editions', 'embeds']),
          message: '违反单向层依赖：shared/ 严禁逆向引用上层目录（application/pages/modules/editions/embeds）。',
        }],
      }),
    },
  },
  {
    files: ['apps/web/src/data/**/*.{ts,tsx}'],
    rules: {
      'no-restricted-imports': webRestrictedImports({
        allowSdk: true,
        extra: [{
          group: [
            ...layerPatterns(['application', 'pages', 'modules', 'editions', 'embeds', 'shared']),
            '@memohai/ui',
            '@memohai/ui/*',
          ],
          message: '违反单向层依赖：data/ 严禁逆向引用 UI 或上层业务目录。',
        }],
      }),
    },
  },
  {
    files: ['apps/web/src/infra/**/*.{ts,tsx}'],
    rules: {
      'no-restricted-imports': webRestrictedImports({
        extra: [INFRA_REVERSE_RESTRICTED_IMPORT],
      }),
    },
  },
  {
    files: ['apps/web/src/infra/i18n.ts'],
    rules: {
      'no-restricted-imports': webRestrictedImports({
        allowParaglide: true,
        extra: [INFRA_REVERSE_RESTRICTED_IMPORT],
      }),
    },
  },

  // Hard Guardrail 5a: ban bare global fetch outside data/ and infra/.
  {
    files: ['apps/web/src/**/*.{ts,tsx}'],
    ignores: [
      'apps/web/src/data/**/*.{ts,tsx}',
      'apps/web/src/infra/**/*.{ts,tsx}',
    ],
    rules: {
      'no-restricted-globals': ['error', FETCH_RESTRICTED_GLOBAL],
    },
  },

  // Hard Guardrail 5b: lock desktop reuse redline in business layers (pages, modules, shared, editions).
  {
    files: [
      'apps/web/src/pages/**/*.{ts,tsx}',
      'apps/web/src/modules/**/*.{ts,tsx}',
      'apps/web/src/shared/**/*.{ts,tsx}',
      'apps/web/src/editions/**/*.{ts,tsx}',
    ],
    rules: {
      'no-restricted-globals': [
        'error',
        FETCH_RESTRICTED_GLOBAL,
        { name: 'localStorage', message: '业务层禁止直碰 localStorage，请通过 @/infra/tab-storage 或数据层持久化接口。' },
        { name: 'sessionStorage', message: '业务层禁止直碰 sessionStorage，请通过 @/infra/tab-storage 或数据层持久化接口。' },
        { name: 'Notification', message: '业务层禁止直碰 Notification，请通过 @/infra/browser-host 的 HostBridge.notify()。' },
        { name: 'location', message: '业务层禁止直碰 location，请使用 TanStack Router 或 @/infra/browser-host。' },
      ],
      'no-restricted-properties': [
        'error',
        { object: 'window', property: 'location', message: '业务层禁止直碰 window.location，请使用 TanStack Router 或 @/infra/browser-host。' },
        { object: 'globalThis', property: 'location', message: '业务层禁止直碰 globalThis.location，请使用 TanStack Router 或 @/infra/browser-host。' },
        { object: 'window', property: 'open', message: '业务层禁止直碰 window.open，请使用 @/infra/browser-host 的 HostBridge.openExternal()。' },
        { object: 'globalThis', property: 'open', message: '业务层禁止直碰 globalThis.open，请使用 @/infra/browser-host 的 HostBridge.openExternal()。' },
        { object: 'window', property: 'history', message: '业务层禁止直碰 window.history，请使用 TanStack Router。' },
        { object: 'globalThis', property: 'history', message: '业务层禁止直碰 globalThis.history，请使用 TanStack Router。' },
        { object: 'window', property: 'localStorage', message: '业务层禁止直碰 window.localStorage，请通过 @/infra/tab-storage。' },
        { object: 'globalThis', property: 'localStorage', message: '业务层禁止直碰 globalThis.localStorage，请通过 @/infra/tab-storage。' },
        { object: 'window', property: 'sessionStorage', message: '业务层禁止直碰 window.sessionStorage，请通过 @/infra/tab-storage。' },
        { object: 'globalThis', property: 'sessionStorage', message: '业务层禁止直碰 globalThis.sessionStorage，请通过 @/infra/tab-storage。' },
        { object: 'window', property: 'Notification', message: '业务层禁止直碰 window.Notification，请通过 @/infra/browser-host 的 HostBridge.notify()。' },
        { object: 'globalThis', property: 'Notification', message: '业务层禁止直碰 globalThis.Notification，请通过 @/infra/browser-host 的 HostBridge.notify()。' },
      ],
    },
  },

  // Hard Guardrail 6a: ban dynamic Paraglide m[key] indexing across apps/web/src.
  {
    files: ['apps/web/src/**/*.{ts,tsx}'],
    rules: {
      'no-restricted-syntax': ['error', PARAGLIDE_DYNAMIC_INDEX_SYNTAX],
    },
  },

  // Hard Guardrail 6b: ban VITE_EDITION outside editions/index.ts and infra/browser-host.ts.
  {
    files: [
      'apps/web/src/pages/**/*.{ts,tsx}',
      'apps/web/src/modules/**/*.{ts,tsx}',
      'apps/web/src/shared/**/*.{ts,tsx}',
      'apps/web/src/application/**/*.{ts,tsx}',
      'apps/web/src/embeds/**/*.{ts,tsx}',
      'apps/web/src/editions/**/*.{ts,tsx}',
    ],
    ignores: [
      'apps/web/src/editions/index.ts',
    ],
    rules: {
      'no-restricted-syntax': [
        'error',
        PARAGLIDE_DYNAMIC_INDEX_SYNTAX,
        CARD_FRAME_SYNTAX,
        ...VITE_EDITION_SYNTAX,
      ],
    },
  },
]
