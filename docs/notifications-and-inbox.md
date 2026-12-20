# Personal inbox, preferences, and localization

Memoh ships with a self-hosted personal in-app inbox and a 4NF per-channel preference engine (`server/domains/notifications`). It stores personal alerts and user preferences in PostgreSQL 18 under actor-scoped `FORCE ROW LEVEL SECURITY`, with no outbound email, SMTP, or site-wide banner coupling.

## Scope and boundaries

The `server/domains/notifications` module enforces three design boundaries:

- Personal in-app inbox (`public.notif_inbox_items`). Stores actor-isolated alerts and notices (`InboxItemID` prefix `ntfi_`). Supports optional `scope_tenant_id`, idempotent `dedup_key`, relative `action_path` validation, keyset pagination, and read-state filters (`READ_STATE_FILTER_UNSPECIFIED` for all, `READ_STATE_FILTER_UNREAD`, and `READ_STATE_FILTER_READ`).
- 4NF per-channel preferences (`public.notif_preferences`). Stores atomic single-channel override rows keyed by `(user_id, scope_tenant_id, category, channel)` using PostgreSQL 18 `UNIQUE NULLS NOT DISTINCT`. Account-global defaults use `scope_tenant_id IS NULL`, and updating one channel never alters sibling channels or their inheritance state.
- Account-scoped API only. `memoh-oss` exposes only `memoh.notifications.v1.NotificationService` (8 account-scoped RPCs) and advertises `"notifications.in_app"` in `SiteService/GetSiteMeta` (`capabilities.features`) via `server/kernel/app.FeatureProvider`. Outbound transactional email and site-wide announcements stay decoupled behind `server/domains/iam/spi.OutboundMailer` and `server/domains/notifications/spi.Extension`.

## Customer ConnectRPC API

All 8 RPCs in `memoh.notifications.v1.NotificationService` run on the public `:18080` listener with `PLANE_CUSTOMER`, `AUTH_SCOPE_ACCOUNT`, and `allow_machine: true`. Read RPCs require `notifications:inbox:read` and mutating RPCs require `notifications:inbox:write` (granted to customer browser sessions and unscoped personal access tokens; tenant-scoped PATs and tenant API keys are rejected):

| RPC | Purpose |
| --- | --- |
| `GetUnreadCount` | Returns the unread inbox badge count, either account-wide or filtered by `scope_tenant_id`. |
| `ListInboxItems` | Returns a keyset-paginated inbox page filtered by `read_state`, `categories`, `severities`, and `scope_tenant_id`. Re-renders templated rows into the caller's active locale with snapshot fallback. |
| `MarkInboxItemRead` | Marks one owned inbox item as read (`read_at = now()`) and returns the item rendered for the caller's active locale. |
| `MarkAllInboxRead` | Marks all unread inbox items as read, globally or within one `scope_tenant_id`. |
| `DeleteInboxItem` | Deletes one owned personal inbox item. |
| `GetPreferences` | Resolves effective per-channel toggles, category defaults, and `inherited` flags across all registered categories and channels. |
| `UpdatePreferences` | Applies up to 64 atomic `ChannelPreferencePatch` entries (`oneof action { bool enabled; bool reset_to_default; }`) to `OPT_OUT_POLICY_CONFIGURABLE` categories. |
| `ResetPreferences` | Deletes persisted preference overrides at the requested scope, for all categories or one category. |

The `memoh` CLI wraps these RPCs with `memoh inbox list`, `unread`, `read`, `read-all`, `delete`, and `prefs`. See [CLI sign-in with memoh](authentication.md#cli-sign-in-with-memoh).

## Preference inheritance and security rules

Personal inbox items and preferences enforce five rules:

1. Required categories (`OPT_OUT_POLICY_REQUIRED`) cannot be disabled. Mutations on `SECURITY` or `SERVICE_MANDATORY` fail with `notifications.mandatory_category`. Configurable categories (`ACCOUNT`, `TENANT`, `SYSTEM`, and `OPERATIONAL`) use `OPT_OUT_POLICY_CONFIGURABLE` and enable `in_app` by default.
2. Each channel inherits independently. Resolution checks the tenant override, then the global override (`scope_tenant_id IS NULL`), then the category and channel default. Each channel tracks its own `inherited` flag.
3. Tenant scope verification fails closed. Any preference read or write with a non-null `scope_tenant_id` verifies active membership in that tenant first. Missing membership dependencies fail the request rather than bypassing checks.
4. User erasure removes notification rows. Consuming `iam.user.deleted.v1` idempotently deletes the user's rows in `public.notif_inbox_items` and `public.notif_preferences`.
5. Security alerts write to the inbox without mail. Consuming `iam.security.alert.v1` creates localized personal inbox alerts independently of any external email transport.

## Plain-text inbox templates and runtime overrides

Built-in inbox templates use pure Go `text/template` and `server/kernel/i18n` JSON message catalogs. No HTML compiler, CSS inliner, or Node.js runtime is required.

### Hybrid render-at-read and snapshot fallback

Templated inbox items adapt when a user changes their UI language later, while staying readable if a template changes or retires:

1. Templated writes (`CreateTemplatedInboxItem`) render an initial localized `title`, `body`, and `locale` snapshot at write time. They also persist `template_id` and the JSON object `template_params`, enforced by `chk_notif_inbox_items_template_pair` (`CHECK ((template_id IS NULL) = (template_params IS NULL))`).
2. Free-text writes (`CreateInboxItem`) store `template_id = NULL` and `template_params = NULL`, keeping only `locale`, `title`, and `body`.
3. Read operations (`ListInboxItems` and `MarkInboxItemRead`) resolve the caller's active BCP 47 locale from `Accept-Language`, then the user profile locale, then `i18n.default_locale`. For rows with template metadata, the server re-renders via `InboxTemplateSpec.RenderFromJSON` and replaces `title`, `body`, and `locale` in the response.
4. If a template ID is retired or rendering fails, the server logs `notifications_inbox_render_at_read_fallback` with zero PII (`inbox_item_id`, `template_id`, `requested_locale`, `error`). It then returns the stored snapshot (`title`, `body`, `locale`) without failing the RPC.

Two built-in inbox templates ship with `memoh-oss`:

| Template ID | Payload type | Purpose |
| --- | --- | --- |
| `inbox.security_alert.v1` | `SecurityAlertInboxPayload` | Localized account security alerts for MFA, passkeys, OAuth identity changes, and email address changes. |
| `inbox.system_notice.v1` | `SystemNoticeInboxPayload` | Localized system and lifecycle inbox notices. |

### Configuration and override layout

Configure pagination, application brand name, and optional filesystem overrides under `notifications:` in YAML (or `MEMOH_NOTIFICATIONS__*` environment variables):

```yaml
notifications:
  default_page_size: 50 # default: 50
  max_page_size: 200 # default: 200
  app_name: "Memoh"
  templates_override_dir: "/etc/memoh/inbox-overrides"
  locale_override_dir: "/etc/memoh/locales"
```

Place override files under `templates_override_dir` as `template_id.title.tmpl` and `template_id.body.tmpl`, or per locale under `locale_tag/template_id.title.tmpl` and `locale_tag/template_id.body.tmpl`. Per-locale files take precedence over root-level files:

```text
/etc/memoh/inbox-overrides/
├── en-US/
│   ├── inbox.security_alert.v1.title.tmpl
│   └── inbox.security_alert.v1.body.tmpl
└── fr-FR/
    ├── inbox.security_alert.v1.title.tmpl
    └── inbox.security_alert.v1.body.tmpl
```

Override loading enforces two safety checks:

- `memoh-oss` opens override directories with `os.OpenRoot` to prevent path traversal, and falls back to embedded defaults for omitted files.
- At startup, `memoh-oss` parses templates with `missingkey=error` and smoke-renders all registered templates across all compiled locales. Missing placeholders, missing sample payloads, or invalid syntax fail startup immediately.

## Adding new locales

Memoh negotiates locales with BCP 47 and RFC 4647 matching. Locale precedence depends on the operation:

| Flow | Resolution order |
| --- | --- |
| Write-time snapshots and general user requests | 1. Explicit request locale. 2. Persisted user profile locale. 3. Request `Accept-Language` header. 4. Configured `i18n.default_locale` (`en-US` by default). |
| Read-time inbox re-rendering (`ListInboxItems`, `MarkInboxItemRead`) | 1. Request `Accept-Language` header (so UI language switches re-render historical items immediately). 2. Persisted user profile locale. 3. Configured `i18n.default_locale` (`en-US` by default). |

Memoh includes 4 built-in locales (`en-US`, `zh-CN`, `zh-HK`, and `ja-JP`). Follow these steps to add another locale (for example, `fr-FR`) without recompiling:

1. Add the canonical BCP 47 tag to `i18n.supported_locales`:

   ```yaml
   i18n:
     default_locale: "en-US"
     supported_locales: ["en-US", "zh-CN", "zh-HK", "ja-JP", "fr-FR"]
   ```

2. Place a JSON message catalog file named `fr-FR.json` under `notifications.locale_override_dir`.
3. Optionally place per-locale `*.title.tmpl` and `*.body.tmpl` overrides under `notifications.templates_override_dir/fr-FR/`.
4. Restart `memoh-oss` and confirm that startup smoke rendering completes without errors.

## Host extension interfaces

Host compositions embedding `github.com/felinics/memoh/v2` can extend notifications and IAM without modifying OSS packages:

| Interface | Extension point | Capabilities |
| --- | --- | --- |
| `server/domains/notifications/spi.Extension` | `server/bootstrap.Extension.Notifications` | Registers extra plain-text `InboxTemplatePack` and `InboxTemplateSpec` definitions (supporting optional `DecodeJSON` or default `map[string]any` decoding via `RenderFromJSON`), `CategorySpec` entries, and 4NF `PreferenceChannel` entries. Modules adding outbound channels also implement `server/kernel/app.FeatureProvider` to advertise their tags alongside `"notifications.in_app"`. |
| `server/domains/iam/spi.OutboundMailer` | `server/bootstrap.Extension.IAM.Mailer` | Injects a transactional mailer that returns `server/kernel/jobs.BatchItem` values enqueued atomically inside IAM database transactions. |
