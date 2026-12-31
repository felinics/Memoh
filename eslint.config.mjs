// @ts-check
import tseslint from 'typescript-eslint'
import reactHooks from 'eslint-plugin-react-hooks'
import boundaries from 'eslint-plugin-boundaries'

const BASE_RESTRICTED_IMPORTS = [
  {
    group: ['reka-ui', 'reka-ui/*', '@fortawesome/*'],
    message: 'Vue/reka-ui and FontAwesome were removed in Memoh 1.5; use @memohai/ui and lucide-react / @memohai/icon.',
  },
  {
    group: ['@radix-ui', '@radix-ui/*'],
    message: 'Memoh 1.5 uses Base UI via @memohai/ui; do not import @radix-ui/*.',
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
  message: 'Heavy embeds (@xterm/*, @novnc/*, monaco-editor, echarts) may only be imported lazily inside apps/web/src/embeds/.',
}

const WEB_BASE_RESTRICTED_IMPORTS = [
  ...BASE_RESTRICTED_IMPORTS,
  {
    group: ['lucide-react'],
    importNames: ['Loader', 'Loader2', 'LoaderCircle', 'LoaderPinwheel'],
    message: 'Use Spinner or Button.loading from @memohai/ui for loading indicators.',
  },
  {
    group: ['@base-ui/react', '@base-ui/*'],
    message: 'Do not import @base-ui/* directly in apps/web; use packages/ui.',
  },
]

const SDK_RESTRICTED_IMPORT = {
  group: ['@memohai/sdk', '@memohai/sdk/*'],
  message: 'Do not import @memohai/sdk outside apps/web/src/data/.',
}

const FETCH_RESTRICTED_GLOBAL = {
  name: 'fetch',
  message: 'Do not use raw global fetch; go through apps/web/src/data/.',
}

const PARAGLIDE_MESSAGES_RESTRICTED_IMPORT = {
  group: ['@/paraglide/messages', '@/paraglide/messages/*'],
  message: 'Do not import @/paraglide/messages directly; use useMessages() or getMessages() from @/infra/i18n.',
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
  message: 'Layer violation: infra/ must not depend on data/, @memohai/ui, or upper layers.',
}

const PARAGLIDE_DYNAMIC_INDEX_SYNTAX = {
  selector: 'MemberExpression[computed=true][object.name="m"]',
  message: 'Do not index Paraglide messages dynamically (m[key]); call m.xxx() statically.',
}

// Prevent both hand-rolled frames and overrides that reserve space around full-width rows.
const CARD_FRAME_SYNTAX = {
  selector: [
    String.raw`JSXAttribute[name.name="className"] Literal[value=/rounded-card|--phone-card-radius/][value=/(^|\s|:)border(\s|$)/][value=/border-card-border/]`,
    String.raw`JSXOpeningElement[name.name="GroupedCard"] > JSXAttribute[name.name="className"] Literal[value=/(^|\s|:)border(\s|$)/]`,
    String.raw`JSXOpeningElement[name.name="SettingsSection"] > JSXAttribute[name.name="cardClassName"] Literal[value=/(^|\s|:)border(\s|$)/]`,
  ].join(', '),
  message: 'Use GroupedCard, SettingsSection, or SurfaceCard from @memohai/ui instead of custom card borders.',
}

const VITE_EDITION_SYNTAX = [
  {
    selector: 'MemberExpression[property.name="VITE_EDITION"]',
    message: 'Do not read VITE_EDITION outside src/editions/index.ts and src/infra/browser-host.ts.',
  },
  {
    selector: 'MemberExpression[computed=true][property.value="VITE_EDITION"]',
    message: 'Do not read VITE_EDITION outside src/editions/index.ts and src/infra/browser-host.ts.',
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
            message: 'packages/ui must not depend on app code, @memohai/sdk, TanStack Query/Router, Zustand, or Paraglide.',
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
            message: 'packages/core is a pure TS kernel and must not depend on react, react-dom, or UI packages.',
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
          message: 'Layer violation: pages/ and editions/ must not import from application/.',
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
          message: 'Layer violation: modules/ must not import from application/, pages/, or editions/.',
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
          message: 'Layer violation: embeds/ must not import from application/, pages/, modules/, or editions/.',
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
          message: 'Layer violation: shared/ must not import from application/, pages/, modules/, editions/, or embeds/.',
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
          message: 'Layer violation: data/ must not import from UI or upper layers.',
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
        { name: 'localStorage', message: 'Do not access localStorage directly; use @/infra/tab-storage.' },
        { name: 'sessionStorage', message: 'Do not access sessionStorage directly; use @/infra/tab-storage.' },
        { name: 'Notification', message: 'Do not access Notification directly; use HostBridge.notify() from @/infra/browser-host.' },
        { name: 'location', message: 'Do not access location directly; use TanStack Router or @/infra/browser-host.' },
      ],
      'no-restricted-properties': [
        'error',
        { object: 'window', property: 'location', message: 'Do not access window.location directly; use TanStack Router or @/infra/browser-host.' },
        { object: 'globalThis', property: 'location', message: 'Do not access globalThis.location directly; use TanStack Router or @/infra/browser-host.' },
        { object: 'window', property: 'open', message: 'Do not access window.open directly; use HostBridge.openExternal() from @/infra/browser-host.' },
        { object: 'globalThis', property: 'open', message: 'Do not access globalThis.open directly; use HostBridge.openExternal() from @/infra/browser-host.' },
        { object: 'window', property: 'history', message: 'Do not access window.history directly; use TanStack Router.' },
        { object: 'globalThis', property: 'history', message: 'Do not access globalThis.history directly; use TanStack Router.' },
        { object: 'window', property: 'localStorage', message: 'Do not access window.localStorage directly; use @/infra/tab-storage.' },
        { object: 'globalThis', property: 'localStorage', message: 'Do not access globalThis.localStorage directly; use @/infra/tab-storage.' },
        { object: 'window', property: 'sessionStorage', message: 'Do not access window.sessionStorage directly; use @/infra/tab-storage.' },
        { object: 'globalThis', property: 'sessionStorage', message: 'Do not access globalThis.sessionStorage directly; use @/infra/tab-storage.' },
        { object: 'window', property: 'Notification', message: 'Do not access window.Notification directly; use HostBridge.notify() from @/infra/browser-host.' },
        { object: 'globalThis', property: 'Notification', message: 'Do not access globalThis.Notification directly; use HostBridge.notify() from @/infra/browser-host.' },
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
