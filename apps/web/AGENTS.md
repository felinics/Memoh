# Memoh 1.5 Web (`apps/web`) 工程规范

`@memohai/web` 是 Memoh 1.5 的唯一 React 19 + Vite 产品前端（`private: true`，严禁配置 `exports`）。

## 1. 目录归属与单向依赖

上层只能向下层调用，严禁逆向依赖（由根 `eslint.config.mjs` 硬门禁强制）。不建全局 `stores/`、`components/`、`hooks/`、`utils/`。

| 目录 | 职责与状态归属 | 允许依赖 |
|---|---|---|
| `src/application/` | 最顶层总装台：`wide/` 宽屏三栏、`compact/` 窄屏单屏、唯一路由表与守卫、应用级瞬态（`layout` / `shortcuts` Zustand） | 下方全部层 + `@memohai/{ui,core}` |
| `src/pages/` | 自包含独立页面（`chat/` `bot-settings/` `settings/` `auth/` `plans/`），不假设容器形态（弹窗/右栏/全屏由 `application/` 决定） | `modules/` `editions/` `embeds/` `shared/` `data/` `infra/` `@memohai/{ui,core}` |
| `src/modules/` | 仅放真正重型的核心业务域（`chat/` `bots/`）；草稿与高频流缓冲 Zustand 就地放 `modules/chat/` | `embeds/` `shared/` `data/` `infra/` `@memohai/{ui,core}` |
| `src/editions/` | 版本注册扩展层（`oss/`），通过显式 `Edition` 接口注册路由、导航与插槽 | `pages/` `modules/` `embeds/` `shared/` `data/` `infra/` `@memohai/{ui,core}` |
| `src/embeds/` | 强制 `React.lazy` 懒加载的特殊嵌入件（xterm / noVNC / echarts / monaco） | `shared/` `data/` `infra/` `@memohai/{ui,core}` |
| `src/shared/` | M2 业务复用层（详见第 4 节） | `data/` `infra/` `@memohai/{ui,core}` |
| `src/data/` | **全库唯一允许 import `@memohai/sdk` 的出口**：双平面请求头、统一错误解包、401 去重、WS/SSE、TanStack Query Hooks | `infra/` `@memohai/{sdk,core}` |
| `src/infra/` | 纯技术胶水（`BrowserHost`、Paraglide i18n、Sentry、文件拖拽守卫、Tab 隔离存储），不含业务语义 | `@memohai/core` |

横向基建包边界：
- `packages/core`（`@memohai/core`）：纯 TS 内核（`host` / `commands` / `chat-engine`），**严禁依赖 `react` / `react-dom` / DOM**。
- `packages/ui`（`@memohai/ui`）：Base UI + Tailwind v4 原语与容器壳，**严禁依赖业务代码、`@memohai/sdk`、TanStack Query、Zustand**。

## 2. `editions/` 纯注册制

- 默认构建 `editions/oss/`。
- 所有版本差异必须通过 `src/editions/types.ts` 定义的 `Edition` 显式接口注册（路由、设置导航、侧栏插槽、鉴权提供者、文案覆盖），由 `src/editions/index.ts` 按构建变量导出 `activeEdition`。

## 3. React Compiler 与 `useEffect` 红线

- 已启用 `babel-plugin-react-compiler` 与 `eslint-plugin-react-hooks` 编译器规则：**默认禁止手写 `useMemo`、`useCallback`、`React.memo`**（确有实测瓶颈须附注释说明）。
- 遵循 *You Might Not Need an Effect*：
  - 严禁用 `useEffect` 拉取服务端数据（一律走 `src/data/` 的 TanStack Query）；
  - 严禁用 `useEffect` 同步派生状态或响应用户事件；
  - `useEffect` 仅用于同步外部系统（WS/SSE、DOM/ResizeObserver、xterm/noVNC、定时器），且必须返回清理函数。
- 高频流式增量写 `modules/chat/` 细粒度 Zustand store，不在每个 chunk 刷 TanStack Query 缓存；流结束后再回写/失效 Query。
- Base UI 一律使用 `render` prop，禁用 Radix `asChild`；样式只消费 `@memohai/ui/tokens` 语义 Token，严禁在业务代码硬编码 `#hex` / `rgb()`。

## 4. M2 复用规则（防止过早抽象与垃圾桶膨胀）

- **Rule of Two（M2）**：单处使用的业务组件/Hook 必须就地共置在对应 `pages/` 或 `modules/` 子目录；**只有出现 ≥2 个独立消费方且带业务语义时**，才允许提炼进 `src/shared/`。
- 无业务语义的通用原语/布局壳归 `packages/ui`；无 UI 依赖的跨端纯算法归 `packages/core`。

## 5. URL 规范与 UI 目标直达

- **主入口**：`/`、`/@:handle`、`/@:handle/:session`（自动生成的 `bot-<uuid>` 占位名在地址栏省略 `bot-` 前缀；新对话拿到 `sessionId` 后 `replace`，历史切换用 `push`）。
- **全局浮层**：`#settings`、`#settings/<section>`、`#settings/<section>/<subpath...>`，叠在保活会话之上，不破坏底层路径与实时流。不将未拍板的工作台局部面板态塞入 URL。
- **独立全屏流程**：`/login`、`/onboarding`、`/connect/provider`、`/oauth/mcp/callback`。
- **外部兼容层**：路由表底部保留 `/providers/connect`、`/bot/*`、`/chat/*` 与旧 `/settings/*` 兼容入口。
- **全量 UI 目标与直达（`?target=<key.path>`）**：
  - 统一使用小写点分严格路径（`<domain>.<area>.<target>`），动态实体走独立参数而非拼入 Key。
  - 页面与分区使用 `<TargetScope>` 声明层级前缀，子交互节点声明短语义名（运行时自动拼接全路径）；需要可直达的 Tab / 浮层 / 步骤状态受控于路由或目标状态，不锁死在内部黑盒 state。
  - **时间轴演进**：精确目标未命中时按**最长前缀向上逐级回退**（前端保留搭配 Toast 提示的能力）；跨大域迁移使用少量**前缀级 `moved` 映射**；构建期从源码自动产出 静态目标清单 `ui-targets.json`。
  - **安全底线**：直达仅允许导航、滚动定位与打开待确认界面，严禁自动触发破坏性或写操作提交。

## 6. 仓库洁净与边界纪律

- 所有代码、文档与注释内严禁出现无关外部产品名称，默认不写冗余注释。
- 严禁未经确认私自添加需求外的功能、默认兜底或隐式行为。
