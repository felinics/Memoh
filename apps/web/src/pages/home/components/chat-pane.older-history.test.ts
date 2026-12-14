// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createApp, defineComponent, h, KeepAlive, nextTick, reactive, ref, type App } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { PiniaColada } from '@pinia/colada'
import type { UIStreamEventHandler, UITurn, WSClientMessage } from '@/composables/api/useChat'
import { useChatStore } from '@/store/chat-list'

const unread = vi.hoisted(() => {
  for (const name of ['localStorage', 'sessionStorage']) {
    const store = new Map<string, string>()
    Object.defineProperty(globalThis, name, {
      configurable: true,
      value: {
        getItem: (key: string) => store.get(key) ?? null,
        setItem: (key: string, val: string) => { store.set(key, String(val)) },
        removeItem: (key: string) => { store.delete(key) },
        clear: () => { store.clear() },
      },
    })
  }
  globalThis.fetch = vi.fn(async () => new Response(JSON.stringify({ items: [] }), {
    status: 200,
    headers: { 'content-type': 'application/json' },
  })) as typeof fetch
  return {
    entries: {} as Record<string, { attentionAt: string, marked?: boolean }>,
    markRead: vi.fn(),
  }
})

const routeState = vi.hoisted(() => ({
  value: { name: 'bot', params: { botName: 'bot-1' }, query: {} as Record<string, string> },
}))

const api = vi.hoisted(() => ({
  createSession: vi.fn(),
  deleteSession: vi.fn(),
  forkSessionFromTurn: vi.fn(),
  fetchSession: vi.fn(),
  fetchSessions: vi.fn(),
  fetchBots: vi.fn(),
  fetchMessagesUI: vi.fn(),
  executeQuickAction: vi.fn(),
  fetchSafeSkillCatalog: vi.fn(async () => []),
  ensureACPRuntime: vi.fn(),
  fetchACPAgentOptions: vi.fn(),
  setACPRuntimeMode: vi.fn(),
  setACPRuntimeModel: vi.fn(),
  setACPRuntimeReasoning: vi.fn(),
  streamBotSessionsActivityEvents: vi.fn(async () => {}),
  connectWebSocket: vi.fn(),
  locateMessageUI: vi.fn(),
  enqueueSteerQueue: vi.fn(),
  enqueueFollowUpQueue: vi.fn(),
}))

vi.mock('@/store/unread', () => ({
  useUnreadStore: () => unread,
}))

vi.mock('@/composables/api/useChat', async (importOriginal) => {
  const actual = await importOriginal<Record<string, unknown>>()
  const stubbed = Object.fromEntries(
    Object.entries(actual).map(([key, val]) => [
      key,
      typeof val === 'function' ? vi.fn(async () => null) : val,
    ]),
  )
  return {
    ...stubbed,
    ...api,
  }
})

vi.mock('@memohai/sdk', async (importOriginal) => {
  const actual = await importOriginal<Record<string, unknown>>()
  const arrayEndpoints = new Set(['getModels', 'getProviders', 'getAcpProfiles'])
  return Object.fromEntries(
    Object.entries(actual).map(([key, val]) => [
      key,
      typeof val === 'function'
        ? vi.fn(async () => ({
            data: arrayEndpoints.has(key) ? [] : { items: [], targets: [], models: [] },
          }))
        : val,
    ]),
  )
})

vi.mock('vue-router', () => ({
  useRoute: () => routeState.value,
  useRouter: () => ({
    push: vi.fn(),
    replace: vi.fn(),
    currentRoute: ref(routeState.value),
  }),
}))

vi.mock('vue-i18n', async (importOriginal) => {
  const actual = await importOriginal<typeof import('vue-i18n')>()
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => key,
      te: () => true,
      locale: ref('en'),
      availableLocales: ['en', 'zh', 'ja'],
    }),
  }
})

vi.mock('./message-item.vue', async () => {
  const { h } = await import('vue')
  return {
    default: (props: { message: { id: string } }) => h('div', { 'data-test-message': props.message.id }),
  }
})
vi.mock('./composer-dock.vue', () => ({ default: { render: () => null } }))
vi.mock('./chat-scroll-rail.vue', () => ({ default: { render: () => null } }))
vi.mock('./media-gallery-lightbox.vue', () => ({ default: { render: () => null } }))
vi.mock('./chat-fork-dialog.vue', () => ({ default: { render: () => null } }))
vi.mock('./chat-example-suggestions.vue', () => ({ default: { render: () => null } }))
vi.mock('./composer-continue-on.vue', () => ({ default: { render: () => null } }))
vi.mock('./composer-folder-menu.vue', () => ({ default: { render: () => null } }))
vi.mock('./composer-connectors-menu.vue', () => ({ default: { render: () => null } }))
vi.mock('./composer-model-menu.vue', () => ({ default: { render: () => null } }))
vi.mock('./session-info-ring.vue', () => ({ default: { render: () => null } }))
vi.mock('./session-follow-up-queue.vue', () => ({ default: { render: () => null } }))
vi.mock('./codex-goal-bar.vue', () => ({ default: { render: () => null } }))
vi.mock('@/components/file-drop-overlay/index.vue', () => ({ default: { render: () => null } }))

let sentinelObserverCb: ((entries: IntersectionObserverEntry[]) => void) | null = null

vi.stubGlobal('ResizeObserver', class {
  observe() {}
  unobserve() {}
  disconnect() {}
})
vi.stubGlobal('IntersectionObserver', class {
  constructor(cb: (entries: IntersectionObserverEntry[]) => void, init?: IntersectionObserverInit) {
    if (init?.rootMargin === '200px 0px 0px 0px') {
      sentinelObserverCb = cb
    }
  }

  observe() {}
  unobserve() {}
  disconnect() {}
})

import ChatPane from './chat-pane.vue'

function makeTurn(id: string, index: number): UITurn {
  return {
    id,
    turn_id: `turn-${id}`,
    turn_position: index,
    role: 'user',
    text: `message ${index}`,
    timestamp: `2026-12-13T00:00:${String(index).padStart(2, '0')}.000Z`,
  }
}

async function flush() {
  for (let i = 0; i < 6; i += 1) {
    await new Promise(resolve => setTimeout(resolve, 20))
    await nextTick()
  }
}

function attachViewportGeometry(
  root: HTMLElement,
  geometry: { clientHeight: number, scrollHeight: number, scrollTop: number },
) {
  const viewport = root.querySelector('[data-slot="scroll-area-viewport"]') as HTMLElement
  const sentinel = viewport.querySelector('[aria-hidden="true"]') as HTMLElement
  viewport.scrollTo = ((arg1: ScrollToOptions | number, arg2?: number) => {
    if (typeof arg1 === 'number') {
      geometry.scrollTop = arg2 ?? geometry.scrollTop
    } else if (arg1 && typeof arg1.top === 'number') {
      geometry.scrollTop = arg1.top
    }
  }) as typeof viewport.scrollTo
  Object.defineProperty(viewport, 'clientHeight', {
    configurable: true,
    get: () => geometry.clientHeight,
  })
  Object.defineProperty(viewport, 'scrollHeight', {
    configurable: true,
    get: () => geometry.scrollHeight,
  })
  Object.defineProperty(viewport, 'scrollTop', {
    configurable: true,
    get: () => geometry.scrollTop,
    set: (value: number) => {
      geometry.scrollTop = value
    },
  })
  viewport.getBoundingClientRect = () => ({
    top: 0,
    bottom: geometry.clientHeight,
    left: 0,
    right: 800,
    width: 800,
    height: geometry.clientHeight,
    x: 0,
    y: 0,
    toJSON: () => ({}),
  })
  sentinel.getBoundingClientRect = () => {
    const top = 24 - geometry.scrollTop
    return {
      top,
      bottom: top + 1,
      left: 0,
      right: 800,
      width: 800,
      height: 1,
      x: 0,
      y: top,
      toJSON: () => ({}),
    }
  }
  return { viewport, sentinel }
}

describe('ChatPane older-history pagination (#1854)', () => {
  let app: App | null = null
  let host: HTMLDivElement | null = null

  beforeEach(() => {
    vi.clearAllMocks()
    sentinelObserverCb = null
    localStorage.clear()
    sessionStorage.clear()
    localStorage.setItem('token', 'test-token')
    unread.entries = reactive({})
    routeState.value = reactive({ name: 'bot', params: { botName: 'bot-1' }, query: {} })
    vi.spyOn(document, 'hasFocus').mockReturnValue(true)
    vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
    Element.prototype.scrollIntoView = vi.fn()
    Object.defineProperty(window, 'matchMedia', {
      configurable: true,
      value: vi.fn(() => ({
        matches: true,
        addEventListener: vi.fn(),
        removeEventListener: vi.fn(),
      })),
    })

    api.fetchBots.mockResolvedValue([{ id: 'bot-1', status: 'active', name: 'Bot' }])
    api.fetchSessions.mockResolvedValue({
      items: [{ id: 'session-1', bot_id: 'bot-1', title: 'Chat', type: 'chat' }],
      nextCursor: null,
    })
    api.connectWebSocket.mockImplementation((botId: string, handler: UIStreamEventHandler) => ({
      connected: true,
      send: vi.fn((message: WSClientMessage) => {
        if (message.type === 'runtime_subscribe') {
          queueMicrotask(() => {
            handler({
              type: 'runtime_snapshot',
              session_id: message.session_id,
              epoch: 'epoch-1',
              seq: 1,
              snapshot: {
                bot_id: botId,
                session_id: message.session_id,
                epoch: 'epoch-1',
                seq: 1,
                updated_at: '2026-12-13T00:00:10.000Z',
              },
            })
          })
        }
      }),
      abort: vi.fn(),
      forget: vi.fn(),
      bindSession: vi.fn(),
      close: vi.fn(),
      onOpen: null,
      onClose: null,
    }))
  })

  afterEach(() => {
    app?.unmount()
    host?.remove()
    app = null
    host = null
  })

  async function mountKeptAliveChatPane(sessionId: string) {
    const pinia = createPinia()
    setActivePinia(pinia)
    const store = useChatStore(pinia)
    await store.selectBot('bot-1')

    host = document.createElement('div')
    document.body.append(host)
    app = createApp(defineComponent({
      setup() {
        store.bindChatView('chat:1', {
          botId: 'bot-1',
          sessionId,
          viewId: 'chat:1',
        }, true)
        store.focusChatView('chat:1')
        return () => h(KeepAlive, null, [
          h(ChatPane, {
            key: `chat-pane:bot-1:${sessionId}`,
            tabId: 'chat:1',
            sessionId,
            visible: true,
            active: true,
          }),
        ])
      },
    }))
    app.use(pinia).use(PiniaColada)
    app.config.globalProperties.$t = (key: string) => key
    app.mount(host)
    await nextTick()
    return { root: host, store }
  }

  it('loads older messages after a short initial page settles even if the sentinel stayed intersecting', async () => {
    let resolveInitial!: (turns: UITurn[]) => void
    api.fetchMessagesUI
      .mockImplementationOnce(() => new Promise((resolve) => {
        resolveInitial = resolve
      }))
      .mockImplementationOnce(async () => {
        geometry.scrollHeight = 1400
        return [makeTurn('msg-1', 1)]
      })

    const geometry = { clientHeight: 500, scrollHeight: 24, scrollTop: 0 }
    const { root } = await mountKeptAliveChatPane('session-1')
    attachViewportGeometry(root, geometry)

    // Initial observer fires while transcript is empty; no second observer event is ever emitted.
    sentinelObserverCb?.([{ isIntersecting: true } as IntersectionObserverEntry])
    await flush()
    expect(api.fetchMessagesUI).toHaveBeenCalledTimes(1)

    // Short initial page (3 x 200px = 600px in 500px viewport) arrives.
    geometry.scrollHeight = 624
    resolveInitial([makeTurn('msg-2', 2), makeTurn('msg-3', 3), makeTurn('msg-4', 4)])
    await flush()

    expect(api.fetchMessagesUI).toHaveBeenCalledTimes(2)
    expect(api.fetchMessagesUI).toHaveBeenLastCalledWith('bot-1', 'session-1', {
      limit: 30,
      beforeMessageId: 'msg-2',
    })
    expect(root.querySelector('[data-test-message="msg-1"]')).not.toBeNull()
  })

  it('shows a retry banner when loading older messages fails and recovers on manual click', async () => {
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {})
    try {
      let resolveInitial!: (turns: UITurn[]) => void
      api.fetchMessagesUI
        .mockImplementationOnce(() => new Promise((resolve) => {
          resolveInitial = resolve
        }))
        .mockRejectedValueOnce(new Error('older page 500'))
        .mockImplementationOnce(async () => {
          geometry.scrollHeight = 1400
          return [makeTurn('msg-1', 1)]
        })

      const geometry = { clientHeight: 500, scrollHeight: 24, scrollTop: 0 }
      const { root } = await mountKeptAliveChatPane('session-1')
      attachViewportGeometry(root, geometry)

      sentinelObserverCb?.([{ isIntersecting: true } as IntersectionObserverEntry])
      await flush()
      geometry.scrollHeight = 624
      resolveInitial([makeTurn('msg-2', 2), makeTurn('msg-3', 3), makeTurn('msg-4', 4)])
      await flush()

      // First older-page attempt failed -> stops automatically and shows retry banner.
      expect(api.fetchMessagesUI).toHaveBeenCalledTimes(2)
      expect(root.textContent).toContain('common.loadFailed')

      const retryButton = [...root.querySelectorAll('button')]
        .find(btn => btn.textContent?.includes('common.retry'))
      expect(retryButton).toBeDefined()
      retryButton!.click()
      await flush()

      expect(api.fetchMessagesUI).toHaveBeenCalledTimes(3)
      expect(root.textContent).not.toContain('common.loadFailed')
      expect(root.querySelector('[data-test-message="msg-1"]')).not.toBeNull()
    } finally {
      consoleError.mockRestore()
    }
  })
})
