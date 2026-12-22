# `server/domains/site` — Edge Capability Discovery Domain

## Scope & Responsibilities
- Owns public deployment capability discovery (`memoh.site.v1.SiteService/GetSiteMeta`) on the customer-facing plane (`PLANE_CUSTOMER` + `AUTH_REQUIREMENT_PUBLIC`).
- Exposes edition identifier, optional `cell_id` (empty allowed in standalone OSS mode), dynamic `needs_initial_setup` state for single-tenant first-run onboarding, locale configuration, advertised authentication methods and optional OAuth provider display names (`oauth_provider_display_names`), sorted & deduplicated capability `features` contributed by active modules, dynamic orthogonal signup admission switches (`open_signup`, `waitlist_enabled`, `allow_tenant_invite_signup`), and optional public client-side error tracking and captcha configuration.
- Zero database tables, zero external network dependencies, and zero hardcoded capability booleans (`SiteCapabilities.features` is an open string list).

## Package Layout
- `public/`: domain-neutral contracts (`Meta`, `Capabilities`, `ErrorTrackingConfig`, `CaptchaConfig`, `MetaProvider`).
- `config.go` & `module.go`: domain configuration (`DefaultConfig`, `Validate`) and thin `Module` facade implementing `app.PublicMounter`, `app.Closer`, and `public.MetaProvider` without exposing `internal/*` symbols.
- `internal/service/`: capability discovery service, pure metadata normalization/defensive cloning, and OpenTelemetry `site.meta.requests` counter.
- `internal/transport/`: ConnectRPC `SiteServiceHandler` adapter mounting `memoh.site.v1.SiteService`.
