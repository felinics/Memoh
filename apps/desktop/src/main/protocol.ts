import { protocol, session } from 'electron'
import { readFile } from 'node:fs/promises'
import { extname, join, resolve, sep } from 'node:path'
import { fetchDesktopAPI } from './api-transport'


export const APP_SCHEME = 'memoh-app'
export const APP_ORIGIN = `${APP_SCHEME}://app`

// 主进程里的源比较必须走这里,不能用 new URL().origin:Node 的 WHATWG URL
// 只把 http/https/ws/ftp/file 当 special scheme,对 memoh-app 一律返回
// origin "null"——按 standard:true 注册只是 Chromium 侧的认知,Node 侧不知道。
// 渲染层(Chromium URL)无此问题。protocol+host 拼装与 scheme 无关。
export function originOf(raw: string): string {
  try {
    const u = new URL(raw)
    return u.host ? `${u.protocol}//${u.host}` : u.origin
  } catch {
    return ''
  }
}

export function registerAppSchemePrivileges(): void {
  protocol.registerSchemesAsPrivileged([
    {
      scheme: APP_SCHEME,
      privileges: {
        standard: true,
        secure: true,
        supportFetchAPI: true,
        stream: true,
      },
    },
  ])
}

const UPSTREAM_IDLE_TIMEOUT_MS = 120_000

// 在飞转发请求的 AbortController 全集。存在的理由:Electron 42 的
// protocol.handle 在渲染层取消请求(页面卸载、fetch abort)时不会触发
// request.signal(见 forwardApiRequest 内注释)——整页流转(Cmd+R、
// 登录/登出的 location.replace、深链 reloadApp)会把旧页面的长流式请求
// 永远挂在上游连接上。events SSE 每 20s 一次心跳,下面的空闲看门狗永远
// 不触发,泄漏是永久的;HTTP/1.1 每 host 仅 6 个连接槽,几次整页流转后
// 全部占满,新页面的 REST 请求集体永久 pending(WS 走独立池不受影响)。
// 单窗口壳下,主框架开始一次新文档导航时,所有在飞请求必然属于上一页面
// 生命周期——由 index.ts 的 did-start-navigation 钩子调用本函数统一回收。
const liveUpstreamControllers = new Set<AbortController>()

export function abortLiveUpstreamRequests(reason = 'page navigation'): void {
  // 先整体出集再 abort:abort 会同步触发流错误处理,其中的 settle() 会
  // 再次操作这个集合,边遍历边删虽合法但易误读。
  const all = [...liveUpstreamControllers]
  liveUpstreamControllers.clear()
  for (const controller of all) {
    controller.abort(new Error(`memoh-app upstream aborted: ${reason}`))
  }
}

// 转发之后不能原样保留的响应头:upstream.body 在这里读到的已经是 fetch
// 透明解码后的字节(gzip/br 等 Content-Encoding 由网络层自动处理),但
// upstream.headers 仍然如实反映线上原始响应头。如果把这些头原样透传给
// 重新构造的 Response,下游会按声明的编码/长度去解一遍已经解码过的字节,
// 导致资源损坏或加载失败——这是反向代理的标准坑,按惯例剥离。
const STALE_RESPONSE_HEADERS = ['content-encoding', 'content-length', 'transfer-encoding']

// 空闲(而非总时长)超时:每收到一次数据就把计时器重置,只有"真的连续
// UPSTREAM_IDLE_TIMEOUT_MS 毫秒都没有任何新字节"才 abort。长驱动的 SSE/
// 长轮询只要还在吐字节就不会被误伤,卡死的连接则会在一个空闲周期内被回收,
// 不需要用户手动关闭窗口才能解套。
function createIdleWatchdog(controller: AbortController, ms: number): { poke: () => void; clear: () => void } {
  let timer: NodeJS.Timeout | undefined
  const poke = (): void => {
    if (timer) clearTimeout(timer)
    timer = setTimeout(() => controller.abort(new Error(`memoh-app upstream idle for ${ms}ms`)), ms)
  }
  const clear = (): void => {
    if (timer) clearTimeout(timer)
    timer = undefined
  }
  poke()
  return { poke, clear }
}

function watchRequestBody(
  body: ReadableStream<Uint8Array>,
  onActivity: () => void,
): ReadableStream<Uint8Array> {
  const reader = body.getReader()
  return new ReadableStream<Uint8Array>({
    async pull(ctrl) {
      try {
        const { done, value } = await reader.read()
        if (done) {
          onActivity()
          ctrl.close()
          return
        }
        onActivity()
        ctrl.enqueue(value)
      } catch (error) {
        ctrl.error(error)
      }
    },
    async cancel(reason) {
      await reader.cancel(reason).catch(() => {})
    },
  })
}

// 把渲染层送来的路径拼到上游部署根上,越界则返回 null。
export function resolveUpstreamTarget(baseUrl: string, pathname: string, search: string): string | null {
  const upstream = new URL(baseUrl)
  // baseUrl 是部署根(见 index.ts upstreamBaseUrl),子路径部署时它带路径前缀。
  const basePath = upstream.pathname.replace(/\/$/, '')
  const resolved = new URL(`${basePath}${pathname}${search}`, upstream.origin)
  if (resolved.origin !== upstream.origin) return null
  if (!resolved.pathname.startsWith(`${basePath}/api/`)) return null
  return resolved.toString()
}

async function forwardApiRequest(request: Request, baseUrl: string): Promise<Response> {
  const url = new URL(request.url)
  const target = resolveUpstreamTarget(baseUrl, url.pathname, url.search)
  if (!target) return new Response('forbidden', { status: 403 })

  const headers = new Headers(request.headers)
  // 转发目标是另一个 host,原始 Host 头会让上游按错误的虚拟主机去路由/校验。
  // Cookie/Origin/Fetch Metadata 由主进程 API transport 统一处理。
  headers.delete('host')

  const controller = new AbortController()
  liveUpstreamControllers.add(controller)
  // request.signal 在当前 Electron 42 的 protocol.handle 实现下不会触发
  // abort 事件(已知平台限制,spike 里验证过);仍然挂上监听是面向未来的
  // 兼容——上游修好后这段代码不需要再动。页面生命周期结束时的回收走
  // abortLiveUpstreamRequests(见上方集合注释)。
  request.signal.addEventListener('abort', () => controller.abort(request.signal.reason))

  const watchdog = createIdleWatchdog(controller, UPSTREAM_IDLE_TIMEOUT_MS)
  // 请求彻底终结(完成/失败/流关闭)时出集,避免集合只涨不落。
  const settle = (): void => {
    watchdog.clear()
    liveUpstreamControllers.delete(controller)
  }

  try {
    // duplex: 'half' 只在真的带请求体时才需要声明(GET/HEAD 的 body 恒为
    // null)。TypeScript 的 RequestInit 类型还没收录这个字段,这里用变量
    // 而非对象字面量传参,绕开多余属性检查而不必整体断言成 any。
    const requestBody = request.body
      ? watchRequestBody(request.body, watchdog.poke)
      : null
    const init: RequestInit & { duplex?: 'half' } = {
      method: request.method,
      headers,
      body: requestBody,
      signal: controller.signal,
    }
    if (requestBody) init.duplex = 'half'

    const upstream = await fetchDesktopAPI(baseUrl, target, init)
    watchdog.poke()

    const forwardedHeaders = new Headers(upstream.headers)
    for (const name of [...STALE_RESPONSE_HEADERS, 'set-cookie', 'set-cookie2']) forwardedHeaders.delete(name)

    if (!upstream.body) {
      settle()
      return new Response(null, { status: upstream.status, statusText: upstream.statusText, headers: forwardedHeaders })
    }

    // SSE/Range/流式响应不需要额外缓冲——ses.fetch 返回的 Response 本身
    // 就是流式的(实测直接 return 不会被整体缓冲)。这里只是在每个数据块
    // 之间插入空闲监控,读取节奏本身原样透传。
    const reader = upstream.body.getReader()
    const body = new ReadableStream<Uint8Array>({
      async pull(ctrl) {
        try {
          const { done, value } = await reader.read()
          if (done) {
            settle()
            ctrl.close()
            return
          }
          watchdog.poke()
          ctrl.enqueue(value)
        } catch (error) {
          settle()
          ctrl.error(error)
        }
      },
      cancel(reason) {
        // 必须 abort controller,而不是只 reader.cancel():Electron 42 下
        // reader.cancel() 不会关闭 ses.fetch 的上游 TCP(实测 renderer
        // abort 后连接保持 ESTABLISHED 直到进程退出)。settle() 又已把
        // controller 移出追踪集,此后 abortLiveUpstreamRequests 也找不到
        // 它——同文档内的取消(chat 切 tab 时 useRetryingStream 的 abort)
        // 会不断遗留既不关闭也不可回收的连接,无需整页跳转即可耗尽
        // HTTP/1.1 每 host 6 个连接槽。abort 会同步走 pull 的 catch →
        // settle(),出集与看门狗清理仍然发生。
        controller.abort(reason instanceof Error ? reason : new Error(`renderer cancelled: ${String(reason)}`))
        // abort 只在有在飞 read() 时才会经 pull 的 catch 走到 settle();
        // 空档期取消(两次数据块之间)没有 pending read,这里显式收尾。
        // settle 幂等,双路径各自触发无害。
        settle()
      },
    })

    return new Response(body, {
      status: upstream.status,
      statusText: upstream.statusText,
      headers: forwardedHeaders,
    })
  } catch (error) {
    settle()
    const message = error instanceof Error ? error.message : String(error)
    return new Response(`memoh-app proxy error: ${message}`, { status: 502 })
  }
}

const MIME_TYPES: Record<string, string> = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'text/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.json': 'application/json; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
  '.jpg': 'image/jpeg',
  '.webp': 'image/webp',
  '.woff2': 'font/woff2',
  '.wasm': 'application/wasm',
  '.map': 'application/json; charset=utf-8',
  '.ico': 'image/x-icon',
  '.txt': 'text/plain; charset=utf-8',
  '.mp4': 'video/mp4',
  '.webm': 'video/webm',
}
// 表外的扩展名(实测产物里出现的 .woff/.ttf 等)不当成 404,给一个通用
// 兜底类型——静态资源加载失败通常比一个不精确的 Content-Type 更糟。
const DEFAULT_MIME_TYPE = 'application/octet-stream'

// 整页文档请求(主框架导航、reload)带 text/html 的 Accept;脚本、样式、
// fetch 的 Accept 是 */* 或具体类型(Electron 42 实测)。
function isDocumentRequest(request: Request): boolean {
  return (request.headers.get('accept') ?? '').includes('text/html')
}

// 壳整页加载的只有这些地址:源根(loadRendererEntry)、入口文件、登出时的
// location.replace('/login')(登录页由路由守卫接管)。渲染层是 memory
// history,文档地址不参与路由。
const DOCUMENT_ENTRY_PATHS = new Set(['/', '/index.html', '/login'])

// 渲染层读取被带到的原地址时用的 query 名,见 renderer/src/chat/router.ts。
const NOT_FOUND_QUERY = 'notFound'

// 窗口被整页带到其他地址时(如聊天里的相对路径链接 docs/summary.md),重定向回
// 源根并带上原地址,由渲染层显示 404 页。不能在原地址上直接返回 index.html:
// 产物用相对路径引用资源(./assets/…),在 /docs/summary.md 下会解析成
// /docs/assets/…,入口脚本 404,窗口白屏。
function redirectToNotFound(pathname: string): Response {
  let readable = pathname
  try {
    readable = decodeURIComponent(pathname)
  } catch {
    // 非法的百分号序列(如 100%.md)原样展示。
  }
  const target = `${APP_ORIGIN}/?${NOT_FOUND_QUERY}=${encodeURIComponent(readable)}`
  return new Response(null, { status: 302, headers: { Location: target } })
}

async function serveStaticFile(pathname: string, rendererDir: string): Promise<Response> {
  try {
    const root = resolve(rendererDir)
    const decodedPath = decodeURIComponent(pathname).replace(/^\/+/, '')
    const requested = resolve(root, decodedPath)

    // 目录穿越防护:resolve() 会折叠 ../,但折叠后的结果必须仍落在 dist
    // 根目录内,否则类似 /../../../etc/passwd 的请求会读到渲染目录之外。
    if (requested !== root && !requested.startsWith(root + sep)) {
      return new Response('forbidden', { status: 403 })
    }

    // Vite 产物里的真实文件都带扩展名,没有扩展名的路径回退到 index.html。
    // 走到这里的文档请求只有入口地址(/login 等),其他地址已在
    // installAppProtocol 里重定向到 404 页。
    const hasExtension = extname(requested) !== ''
    const filePath = hasExtension ? requested : join(root, 'index.html')

    let data: Buffer
    try {
      data = await readFile(filePath)
    } catch {
      // 带扩展名但文件缺失是真实的 404(比如过期的哈希 chunk 引用),不能
      // 静默回退成 index.html——那样会把一次 JS/CSS 请求错误地喂成 HTML。
      // 没有扩展名却连 index.html 都读不到,说明 renderer 目录根本没打包
      // 进来(开发期误配置),按 500 报出而不是伪装成一个正常的 404。
      return new Response(hasExtension ? 'not found' : 'renderer not staged', {
        status: hasExtension ? 404 : 500,
      })
    }

    const contentType = MIME_TYPES[extname(filePath).toLowerCase()] ?? DEFAULT_MIME_TYPE
    // Buffer<ArrayBufferLike> 的生成类型和 DOM 的 BodyInit(要求 Uint8Array<ArrayBuffer>)
    // 在新版 TS 下不再直接兼容;fs 读出来的 buffer 本来就是普通 ArrayBuffer,
    // 这里只是告诉类型系统这一点(不拷贝数据),而不是绕开类型检查本身。
    return new Response(new Uint8Array(data.buffer as ArrayBuffer, data.byteOffset, data.byteLength), {
      status: 200,
      headers: { 'Content-Type': contentType },
    })
  } catch (error) {
    const message = error instanceof Error ? error.message : String(error)
    return new Response(`memoh-app static error: ${message}`, { status: 500 })
  }
}

// protocol.handle's Request loses the Chromium initiator/Origin, even for a
// foreign page's no-cors request with no-referrer. Gate on the browser-owned
// frame security origins before reaching that handler, not on request headers
// or webContents' top-level URL (which would trust an untrusted child frame).
export function shouldBlockAppAPIRequest(details: {
  url: string
  frame?: { origin: string; top: { origin: string } | null } | null
}): boolean {
  if (!details.url.startsWith(`${APP_SCHEME}:`)) return false
  try {
    const url = new URL(details.url)
    if (!url.pathname.startsWith('/api/')) return false
    return originOf(details.url) !== APP_ORIGIN
      || details.frame?.origin !== APP_ORIGIN
      || details.frame.top?.origin !== APP_ORIGIN
  } catch {
    // A detached frame can throw while reading its origin. Never trust it.
    return true
  }
}

export function installAppProtocol(options: {
  baseUrl: string | (() => string)
  rendererDir: string
}): void {
  const { baseUrl, rendererDir } = options
  const resolveBaseUrl = typeof baseUrl === 'function' ? baseUrl : () => baseUrl
  // Electron supports only one listener per webRequest event. This module owns
  // onBeforeRequest; future consumers must compose here rather than replace it.
  session.defaultSession.webRequest.onBeforeRequest((details, callback) => {
    callback({ cancel: shouldBlockAppAPIRequest(details) })
  })
  protocol.handle(APP_SCHEME, async (request) => {
    let hostname: string
    let pathname: string
    try {
      const url = new URL(request.url)
      hostname = url.hostname
      pathname = url.pathname
    } catch {
      return new Response('bad request', { status: 400 })
    }
    // app 之外的 host 理论上不会出现(scheme 只由本进程签发的 URL 使用),
    // 但仍然挡掉,而不是当成任意 host 的静态根去解析。
    if (hostname !== 'app') {
      return new Response('not found', { status: 404 })
    }
    if (pathname.startsWith('/api/')) {
      return forwardApiRequest(request, resolveBaseUrl())
    }
    if (isDocumentRequest(request) && !DOCUMENT_ENTRY_PATHS.has(pathname)) {
      return redirectToNotFound(pathname)
    }
    return serveStaticFile(pathname, rendererDir)
  })
}
