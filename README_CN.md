# Memoh

[English](README.md)

Memoh 是一个可自托管的开源平台，提供身份认证、租户访问控制与个人站内信通知能力，面向个人与小型自托管团队。单一 `memoh-oss` 二进制仅需 **PostgreSQL 18** 即可启动（Redis 可选），在同一个公网监听端口（`:18080`）上同时服务浏览器、`memoh` CLI 与机器凭证。默认以单租户模式运行，可按需开启多租户模式与内网工作负载 RPC 监听（`:19090`）。

## 核心能力

- **自托管与灵活登录**：内置 Argon2id 本地密码与首次启动 Owner 初始化（无需 SMTP 或外部 IdP），同时支持 WebAuthn 通行密钥（Passkey）、TOTP 验证器与恢复码、Google / GitHub / Apple OAuth、客户通用 OIDC（Keycloak、Authelia、Pocket ID、Zitadel）、可选宿主注入邮箱 OTP（`iam/spi.OutboundMailer`）及可复制的租户邀请链接（`MANUAL_LINK`）。
- **静态注册准入**：两个配置开关（`iam.admission.open_signup`、`iam.admission.allow_tenant_invite_signup`）在首位 Owner 注册后默认将实例收紧为仅限邀请注册。
- **不降级 RLS 的单租户与多租户**：默认运行于单一共享默认租户（`public.iam_instance_state`，默认显示名为 `Memoh`），全程坚守 PostgreSQL 18 `FORCE ROW LEVEL SECURITY` 与最小权限角色（零 `BYPASSRLS`），可零数据迁移切换至多租户模式。
- **零 Redis 与零配置文件启动**：可仅凭 `MEMOH_*` 环境变量启动（只需 `MEMOH_DB__DSN` 与 `MEMOH_SECURITY__SECRET_KEY`），经 HKDF 派生子密钥；`redis.addrs` 为空时降级为进程内存限流。
- **`memoh` CLI 与机器凭证**：基于浏览器的 RFC 8628 设备登录、作用域受限的个人访问令牌（`mc_pat_*`）、租户 API Key（`mc_tk_*`）、轮换宽限期、`--output table|json` 输出与 sysexits 风格退出码。CLI 构建于仅依赖标准库的 `cli/clikit` 工具包之上。
- **个人站内信与 4NF 渠道偏好**：基于 `FORCE RLS` 隔离的个人收件箱（`public.notif_inbox_items`）、单渠道偏好继承（`public.notif_preferences`）、纯文本 `text/template` + `server/kernel/i18n` 多语言、运行时覆写与开放的 `spi.Extension` 扩展点。
- **强类型接口契约**：基于 ConnectRPC v2 与 Protobuf（`memoh.*`），离线确定性生成 Go 与 TypeScript SDK（`@memoh/api-sdk`）。

## 快速自托管（Docker Compose）

通过 [`deploy/compose.yaml`](deploy/compose.yaml) 仅需两个容器（`memoh-oss` 与 PostgreSQL 18，无需 Redis、SMTP 或配置文件）即可启动：

```sh
export POSTGRES_PASSWORD="$(openssl rand -hex 24)"
export MEMOH_SECRET_KEY="$(openssl rand -hex 32)"
docker compose -f deploy/compose.yaml up -d
```

打开前端并完成首次初始化以创建 Owner 账号。`strict_tls`、自定义域名、可选 Redis、多租户切换与 `memoh-oss reset-password` 应急重置请见 [Self-hosting guide](docs/self-hosting.md)。

## 快速上手 memoh CLI

安装 CLI 并通过浏览器登录：

```sh
go install github.com/felinics/memoh/v2/cli/memoh@latest
memoh --server http://127.0.0.1:18080 auth login
memoh auth whoami
memoh team list --output json
```

`memoh auth login` 会打开前端的 `/device` 授权确认页，并将凭据以 `0600` 权限写入 `$XDG_CONFIG_HOME/memoh/config.json`。连接远端实例时通过 `--server` 或 `MEMOH_SERVER` 指定地址（默认 `http://127.0.0.1:18080`）。无图形界面的主机可加 `--no-browser`；终端内密码登录用 `--prompt`，邮箱 OTP 登录用 `--prompt --otp`，并可传 `--scoped-tenant-id` 将签发令牌限定到单个租户；在 CI 中可用 `memoh auth set-token --stdin`（或 `memoh auth login --token`）绑定已有的 `mc_pat_*` 令牌。全部命令、环境变量与退出码见 [CLI sign-in with memoh](docs/authentication.md#cli-sign-in-with-memoh)。

## 本地开发快速启动

前置依赖：**[mise](https://mise.jdx.dev/)**（按 [`mise.toml`](mise.toml) 安装锁定版本的 Go 1.27、Node.js 26、pnpm、Buf、sqlc、golangci-lint v2、Air 与 govulncheck）及 **Docker 与 Compose**。

```sh
mise install
mise run up
```

`mise run up` 会启动预置最小权限角色的 PostgreSQL 18、Redis 8、Mailpit（`http://127.0.0.1:18025`）、RustFS S3（`http://127.0.0.1:19000`，控制台 `:19001`）与 Mock OIDC（`http://127.0.0.1:18095/default`），随后执行数据库迁移与幂等开发数据注入，并通过 Air 热重载运行 `memoh-oss`。传入 `OBS=1` 可同时启动 Grafana OTEL-LGTM，传入 `WATCH=0` 可关闭热重载。

常用开发命令：

```sh
mise run up:all         # 一键启动本地依赖、种子数据、Air 后端与客户 Web 门户（:3000）
mise run web            # 启动客户 Web 门户开发服务器（默认 http://localhost:3000）
mise run dev:urls       # 查看本地全部服务端点（自动适配 .worktree.env）
mise run dev:totp       # 计算 admin-2 或任意粘贴 Base32 / otpauth:// 的实时 6 位 TOTP 码
mise run dev:otp        # 从本地 Mailpit 提取最新 6 位 Email OTP（可指定邮箱）
mise run seed           # 写入确定性的本地开发数据，含本地密码、TOTP MFA 与租户邀请链接（PROFILE=rich|minimal，JSON=1）
mise run sim            # 运行本地 devsim 认证引导与安全仿真场景
mise run gen            # 重生成 Protobuf、Web SDK、sqlc 与配置 JSON Schema
mise run check          # 运行静态检查、生成物漂移校验、前端校验、编译与竞态测试
mise run worktree:env   # 为并行 Git worktree 在 .worktree.env 生成无冲突隔离端口
mise run dev:down       # 停止本地依赖容器
```

## 文档导航（英文主文档）

- **[Self-hosting guide](docs/self-hosting.md)**：双容器 Docker Compose 快速部署、纯环境变量零文件启动、`private_network` 与 `strict_tls`、监听端口、可选 Redis、单租户与多租户模式、应急密码重置与 PostgreSQL 18 加固。
- **[Authentication and access control](docs/authentication.md)**：`SiteService/GetSiteMeta` 能力发现、本地密码与首次初始化、注册准入、`MANUAL_LINK` 邀请、客户通用 OIDC、Passkey、TOTP MFA、宿主注入邮箱 OTP、机器凭证与 `memoh` CLI。
- **[Personal inbox, preferences, and localization](docs/notifications-and-inbox.md)**：个人收件箱、单渠道偏好继承、纯文本模板、运行时覆写与新增语言。

## 社区、Agent 与安全

- **[Contributing guide](CONTRIBUTING.md)**：开发流程、测试要求与 PR 检查清单。
- **[Agent guide](AGENTS.md)**：仓库结构速查、架构红线与 L0/L1/L2 `mise` 校验命令。
- **[Security policy](SECURITY.md)**：安全漏洞披露流程与安全基线。
