# Authentication and access control

Standalone `memoh-oss` targets individuals and small self-hosted teams. It works without an SMTP server or external identity provider because Argon2id local passwords and first-run web setup are on by default. It also supports WebAuthn passkeys, TOTP MFA, Google, GitHub, and Apple OAuth, and generic customer OIDC (Keycloak, Authelia, Pocket ID, Zitadel). A host composition can inject Email OTP through `server/domains/iam/spi.OutboundMailer`.

For passwordless or SSO-only deployments, set `iam.local_password.enabled: false` and enable generic customer OIDC (`iam.oauth.oidc`), social OAuth, or a host-injected `OutboundMailer`. Startup validation requires at least one primary sign-in method (`local_password`, `email_otp`, or a customer OAuth or OIDC provider). Passkey-only configurations fail startup because a new deployment cannot register its first user with passkeys alone.

All customer and machine authentication runs on the public `:18080` listener. The optional `:19090` internal listener serves only `memoh.iam.authz.v1.AuthzService` for trusted workloads. See the [Self-hosting guide](self-hosting.md) for listener details.

## Capability discovery with SiteService/GetSiteMeta

Clients query `memoh.site.v1.SiteService/GetSiteMeta` to inspect active sign-in methods, tenancy mode, admission switches, and enabled features. The `capabilities` field (`SiteCapabilities`) reflects the live server configuration:

| Field | Values | Meaning |
| --- | --- | --- |
| `tenancy_mode` | `TENANCY_MODE_SINGLE` \| `TENANCY_MODE_MULTI` | Single shared default tenant (OSS default) or multiple isolated tenants (displayed as teams in the customer UI). |
| `open_signup` | `bool` | Mirrors `iam.admission.open_signup`. When `true`, anyone with a verified identity can sign up without an invitation. |
| `allow_tenant_invite_signup` | `bool` | Mirrors `iam.admission.allow_tenant_invite_signup`. When `true`, a valid pending tenant invitation lets a new user sign up while `open_signup` is `false`. |
| `needs_initial_setup` | `bool` | Returns `true` on an uninitialized single-tenant instance waiting for its first owner. Turns `false` permanently after setup, and is always `false` in `multi_tenant` mode. |
| `auth_methods` | `repeated string` | Active customer sign-in methods: `"password"`, `"email_otp"`, `"passkey"`, `"oauth_google"`, `"oauth_github"`, `"oauth_apple"`, and `"oauth_oidc"`. Omits `"email_otp"` when no outbound mailer is configured. Customer OAuth and OIDC entries follow `iam.oauth.display_order` first, then alphabetical order. |
| `primary_auth_method` | `string` | Mirrors `iam.primary_auth_method` when set. Identifies the preferred customer sign-in method promoted on the login page. |
| `webauthn_rp_id` | `string` | Mirrors `iam.webauthn.rp_id` when WebAuthn passkeys are enabled. Empty when WebAuthn is disabled. |
| `oauth_provider_display_names` | `map<string, string>` | Optional custom display labels declared by configured OAuth or OIDC providers, keyed by provider name (such as `"oidc"`). Omitted when empty. |
| `features` | `repeated string` | Sorted runtime feature tags contributed via `server/kernel/app.FeatureProvider`: `iam.email_change`, `iam.google_one_tap`, `iam.invite_email` or `iam.invite_link`, `iam.multi_tenant`, `iam.passkey`, `iam.totp`, and `notifications.in_app`. |
| `require_signup_confirmation` | `bool` | Mirrors `iam.signup.require_signup_confirmation`. When `true`, new OAuth, OIDC, and Email OTP signups pause for explicit confirmation before account creation. |
| `required_legal_documents` | `repeated LegalDocument` | Lists active legal documents (`type`, `version`, and `url`) that new accounts must accept during signup. |

### Primary sign-in method and OAuth display order

Set `iam.primary_auth_method` to promote one enabled customer sign-in method on the login screen. Set `iam.oauth.display_order` to control the order of customer OAuth and OIDC buttons:

```yaml
iam:
  primary_auth_method: "oauth_google" # Optional; must match an enabled entry in auth_methods
  oauth:
    display_order: ["google", "github", "oidc"]
```

Configuration validation enforces two rules at startup:

- `iam.primary_auth_method` (`MEMOH_IAM__PRIMARY_AUTH_METHOD`) must match an active entry in `SiteCapabilities.auth_methods` (`"password"`, `"email_otp"`, `"passkey"`, `"oauth_google"`, `"oauth_github"`, `"oauth_apple"`, or `"oauth_oidc"`). Startup fails if the selected method is disabled.
- `iam.oauth.display_order` accepts unique lowercase provider slugs (`"google"`, `"github"`, `"apple"`, `"oidc"`). Registered providers listed here appear first in order, and any remaining registered providers follow alphabetically.

## Base URLs and origin trust boundaries

Configure your canonical API and frontend origins before you enable external identity providers, passkeys, or CLI device login:

| Config key | Production HTTPS example | Purpose |
| --- | --- | --- |
| `iam.public_base_url` | `https://api.example.com` | Public API origin for customer OAuth and OIDC callbacks, plus email-change cancellation links when a mailer is wired. |
| `iam.frontend_base_url` | `https://app.example.com` | Allowlisted frontend origin for post-login `303 See Other` redirects and the CLI device verification page (`{frontend_base_url}/device`). |
| `edge.trusted_origins` | `["https://app.example.com"]` | Trusted browser origins for credentialed CORS and cross-origin CSRF protection on `:18080`. |

## Local passwords and first-run web setup

Standalone `memoh-oss` enables local password authentication by default. Private-network and zero-SMTP deployments can create their first owner right away:

```yaml
iam:
  tenancy:
    mode: single_tenant
    single_tenant:
      default_tenant_name: "Memoh"
      default_tenant_slug: "default"
  admission:
    open_signup: false
    allow_tenant_invite_signup: true
  local_password:
    enabled: true
    min_length: 12 # minimum allowed: 8
    max_length: 128 # maximum allowed: 1024
```

### First-run web setup

While `capabilities.needs_initial_setup` is `true`, the first user who registers becomes the `OWNER` of the default tenant (named `Memoh` by default). Registration can use `AuthService/RegisterWithPassword`, Email OTP (`AuthService/SendEmailOTP` and `AuthService/VerifyEmailOTP` when an outbound mailer is wired), or any enabled customer OAuth or OIDC provider. The server writes `public.iam_instance_state` under a PostgreSQL transaction advisory lock, so concurrent setup requests produce exactly one owner and one default tenant.

First-run setup ignores the admission switches. After setup completes, `iam.admission.*` controls every later signup.

### Argon2id hashing and secret isolation

Memoh hashes passwords with Argon2id using OWASP parameters (`m=64 MiB`, `t=3`, `p=1`, 16-byte salt, PHC format). It stores them in `public.iam_user_passwords` under `FORCE ROW LEVEL SECURITY`.

Read-only and worker roles (such as `role_worker` and `role_system_ro`) get `SELECT (user_id, updated_at)` grants that exclude `password_hash`. Login verification uses constant-time comparison and a dummy hash to prevent timing enumeration.

### Password lifecycle and MFA integration

Local password RPCs enforce standard session and MFA rules:

- `AuthService/LoginWithPassword` applies rate limits and issues `__Host-memoh_sid` opaque session cookies (or plain-HTTP cookies on private local networks). If login two-step verification is active and the account has TOTP or a usable passkey, it returns `AUTH_OUTCOME_MFA_REQUIRED` and sets an `HttpOnly` MFA ticket cookie. Otherwise, password sign-in issues an `AAL1` session (with an empty `step_up_verified_at` when strong factors exist).
- `AccountService/ChangePassword` requires either the current password (when set) or an active AAL1 step-up window when no strong factor is enrolled. Once a passkey (with WebAuthn enabled) or verified TOTP is enrolled, `ChangePassword` always requires an active AAL2 step-up window (and still verifies `current_password` when provided). Pass `revoke_other_sessions: true` to log out other devices.
- `AccountService/GetMFAStatus` reports `has_password` (masked by `iam.local_password.enabled`) alongside TOTP and passkey enrollment status.
- Password accounts without strong factors can satisfy `AccountService/VerifyStepUp` with their local password, or request an on-demand Email OTP via `AccountService/BeginStepUp` with `preferred_method: "email_otp"` when a mailer is wired.
- When `iam.signup.required_legal_documents` is configured, `AuthService/RegisterWithPassword` requires matching `accepted_agreements` in the same request before hashing the password.

To disable local passwords, set `iam.local_password.enabled: false` alongside OIDC, social OAuth, or a host-injected `OutboundMailer`. When disabled, `RegisterWithPassword`, `LoginWithPassword`, and `ChangePassword` return `iam.auth_method_disabled`.

If a local owner loses their password or loses access to all MFA devices and backup recovery codes, an operator can run `memoh-oss reset-password` or `memoh-oss reset-mfa` to recover the account and revoke all active sessions. See the [Self-hosting guide](self-hosting.md) for commands.

## Browser sessions and sliding renewal

Customer browser sessions use bounded sliding idle renewal capped by an immutable absolute expiry stored on `public.iam_sessions.absolute_expires_at`:

| Config key | Environment variable | Default | Bounds | Purpose |
| --- | --- | --- | --- | --- |
| `iam.session_idle_ttl_hours` | `MEMOH_IAM__SESSION_IDLE_TTL_HOURS` | `168` (7 days) | `1` to `session_max_ttl_hours` | Sliding idle lifetime extended during active browser usage. |
| `iam.session_max_ttl_hours` | `MEMOH_IAM__SESSION_MAX_TTL_HOURS` | `720` (30 days) | `session_idle_ttl_hours` to `8760` | Immutable absolute session lifetime from sign-in. Set equal to `session_idle_ttl_hours` for fixed-lifetime sessions. |
| `iam.step_up_window_minutes` | `MEMOH_IAM__STEP_UP_WINDOW_MINUTES` | `5` | `1` to `60` (and `<= session_idle_ttl_hours * 60`) | Fixed-window recent verification period for sensitive mutations. Never extended by sliding session renewal. |
| `iam.security_alert_ttl_hours` | `MEMOH_IAM__SECURITY_ALERT_TTL_HOURS` | `24` | `1` to `168` | Validity window attached to direct security alert notices such as email-change alerts. |

Sliding renewal enforces five runtime properties:

- **Throttled writes**: Active requests renew `expires_at` at most once per `min(idle / 4, 24h)` (and clamp cleanly to `absolute_expires_at` on the final renewal). Most requests perform zero database writes for session renewal.
- **Response-time deferred cookie sync**: Renewal is deferred until response headers commit and skips `401`, `403`, `5xx`, panic, and `Cache-Control: public` responses with zero database writes. When renewed, the response refreshes the browser session cookie (`__Host-memoh_sid` over TLS, or `memoh_sid` on local plain HTTP while clearing any shadowing `__Host-memoh_sid`) and adds `Cache-Control: no-store`.
- **Passive traffic excluded**: Background polling RPCs (`NotificationService/GetUnreadCount`), session-teardown or rotation RPCs (`Logout`, `DeleteMyAccount`, `RevokeSession`, `ConfirmEmailChange`), inbound webhooks, internal `:19090` `AuthzService/ResolveAccess`, and requests carrying `X-Memoh-Session-Activity: passive` never renew `expires_at`.
- **Immutable absolute cap**: Database column grants exclude `created_at` and `absolute_expires_at` from application updates, and a table `CHECK` constraint enforces `expires_at <= absolute_expires_at`.
- **Expired session negative cache**: Expired and revoked sessions are negative-cached for 15 seconds so repeated stale requests do not hit PostgreSQL. Reversible account suspensions are never negative-cached.

## Signup admission

Two static config switches under `iam.admission` decide who can create an account after first-run setup. There is no runtime override API. Change the YAML file or environment variables and restart `memoh-oss`.

| Config key | Environment variable | Default | Effect |
| --- | --- | --- | --- |
| `iam.admission.open_signup` | `MEMOH_IAM__ADMISSION__OPEN_SIGNUP` | `false` | Anyone with a verified identity can sign up. In `single_tenant` mode, new users join the default tenant as `MEMBER`. |
| `iam.admission.allow_tenant_invite_signup` | `MEMOH_IAM__ADMISSION__ALLOW_TENANT_INVITE_SIGNUP` | `true` | While `open_signup` is `false`, a valid pending tenant invitation lets the invitee create a new account. |

With both defaults, your instance is invite-only. A signup attempt without a matching invitation returns the `AUTH_OUTCOME_INVITE_REQUIRED` outcome. If you set both switches to `false`, only existing users can sign in, and new accounts can come only from `memoh-oss` first-run setup.

## Pre-signup confirmation and legal agreements

By default, `memoh-oss` creates a new account immediately after verifying an identity (`iam.signup.require_signup_confirmation: false`). Enable pre-signup confirmation when you want new users to review their details or accept legal documents before the server writes a user row.

Add an optional `signup` block under `iam:` to enable confirmation and list required legal documents:

```yaml
iam:
  signup:
    require_signup_confirmation: true
    required_legal_documents:
      - type: "terms_of_service"
        version: "2026-12-01"
        url: "https://example.com/legal/terms"
      - type: "privacy_policy"
        version: "2026-12-01"
        url: "https://example.com/legal/privacy"
  signup_ticket_ttl_minutes: 15
  routes:
    signup_complete_path: "/signup/complete"
```

Configure pre-signup confirmation with four settings:

| Config key | Environment variable | Default | Effect |
| --- | --- | --- | --- |
| `iam.signup.require_signup_confirmation` | `MEMOH_IAM__SIGNUP__REQUIRE_SIGNUP_CONFIRMATION` | `false` | Pauses new OAuth, OIDC, and Email OTP signups for explicit confirmation before creating an account. |
| `iam.signup.required_legal_documents` | YAML list | `[]` | Legal documents (`type`, `version`, and `url`) that every new account must accept. Startup fails if this list is non-empty while `require_signup_confirmation` is `false`. |
| `iam.signup_ticket_ttl_minutes` | `MEMOH_IAM__SIGNUP_TICKET_TTL_MINUTES` | `15` | Pending signup ticket lifetime in minutes (`1` to `60`). |
| `iam.routes.signup_complete_path` | `MEMOH_IAM__ROUTES__SIGNUP_COMPLETE_PATH` | `"/signup/complete"` | Relative frontend route used for post-OAuth `303 See Other` redirects during pre-signup confirmation. |

Pre-signup confirmation enforces five runtime rules:

- Each document `type` must be unique and match `^[a-z][a-z0-9_]{1,63}$`. Each `version` must be non-empty and at most 64 characters. Each `url` must use a relative `/` path (not `//`) or `https://`. Plain `http://` URLs are allowed only outside strict TLS.
- You can set `require_signup_confirmation: true` with an empty `required_legal_documents` list. New users still explicitly confirm account creation for their verified email before the server writes a user row.
- When confirmation is enabled, `AuthService/VerifyEmailOTP` returns `AUTH_OUTCOME_SIGNUP_REQUIRED` and OAuth callbacks redirect to `iam.routes.signup_complete_path`. Both set an `HttpOnly`, `SameSite=Lax` cookie (`__Host-memoh_signup_ticket` over HTTPS, or `memoh_signup_ticket` on local plain HTTP). The server never returns the ticket in JSON bodies or URL parameters.
- Clients complete or cancel the ceremony over `POST` with `AuthService/GetPendingSignup`, `AuthService/CompleteSignup`, and `AuthService/CancelPendingSignup`. `CompleteSignup` validates inputs and checks `accepted_agreements` against the live server document list before consuming the ticket. If document versions change mid-signup, `CompleteSignup` returns `iam.legal_acceptance_required` without consuming the ticket. Refetch `GetPendingSignup` and resubmit.
- Completed signups write each accepted document to `public.iam_legal_acceptances` inside the account creation transaction. Database triggers block updates and deletes on this table, and account deletion tombstones `public.iam_users` while retaining pseudonymized acceptance records.

## Tenant invitations

Invitation delivery depends on whether a host outbound mailer is configured:

| Delivery mode | When active | Behavior | `SiteCapabilities.features` tag |
| --- | --- | --- | --- |
| `INVITATION_DELIVERY_MODE_MANUAL_LINK` | No `OutboundMailer` wired (standalone `memoh-oss`) | `TenantService/CreateTenantInvitation` and `TenantService/ResendTenantInvitation` store only the SHA-256 hash of the token in PostgreSQL, skip email enqueueing, and return a one-time relative `manual_invite_path` (`/teams/invites/...`). Copy it and share it out of band. | `"iam.invite_link"` |
| `INVITATION_DELIVERY_MODE_EMAIL` | Host-injected `OutboundMailer` configured | Enqueues transactional email atomically inside the database transaction and returns an empty `manual_invite_path`. | `"iam.invite_email"` |

Invitees can redeem the token during `AuthService/RegisterWithPassword`, customer OAuth or OIDC signup, or Email OTP signup. Signed-in users redeem it with `TenantService/AcceptTenantInvitation` or `memoh team invite accept`.

## Email OTP with a host OutboundMailer

Email OTP turns on automatically when a host composition injects a `server/domains/iam/spi.OutboundMailer` implementation and sets `iam.otp_pepper` (or derives it from `security.secret_key`). Without an outbound mailer, `SiteService/GetSiteMeta` omits `"email_otp"` from `auth_methods`, `/auth/email-change/cancel` is not mounted, and email-dependent flows return `iam.email_delivery_unavailable`.

Configure OTP lifetime and rate limits under `iam:`:

```yaml
iam:
  otp_ttl_minutes: 10
  otp_max_attempts: 5
  public_rate_limit_per_ip: 30
  public_rate_limit_per_email: 5
  routes:
    login_magic_path: "/login/magic"
```

Memoh protects OTP codes, supports one-click magic links for sign-in, and keeps domain boundaries separate:

- OTP codes are HMAC-hashed with `iam.otp_pepper` and are never stored in plaintext or logged.
- For `LOGIN` challenges, `AuthService/SendEmailOTP` also creates a single-use magic link token (`mc_mlk_*`) and stores its `SHA-256` hash on the same `iam_otp_challenges` row. It passes `{frontend_base_url}{iam.routes.login_magic_path}#mc_mlk_<token>` to `OutboundMailer.PrepareAuthOTP`. Step-up challenges never include a magic link.
- Configure `iam.routes.login_magic_path` (`MEMOH_IAM__ROUTES__LOGIN_MAGIC_PATH`, default `"/login/magic"`) if your frontend serves the confirmation view at a custom relative path.
- The `/login/magic` view strips the URL fragment on load and calls `POST AuthService/VerifyEmailMagicLink` only after an explicit click. Link-scanning email gateways cannot consume tokens on `GET`.
- Completing either `AuthService/VerifyEmailOTP` or `AuthService/VerifyEmailMagicLink` atomically consumes the shared challenge row and invalidates the other proof.
- `OutboundMailer.PrepareAuthOTP` returns a `server/kernel/jobs.BatchItem` that IAM enqueues inside its database transaction without importing `server/domains/notifications`.

## Passkeys and TOTP MFA

Passkey sign-in requires user verification and always issues an `AAL2` session. Login two-step verification for other methods (password, Email OTP, and OAuth or OIDC) is configured separately:

- **First passkey**: Adding a first passkey in the web portal when no strong factor exists adds direct passkey sign-in only. Clients that omit the explicit setting keep login two-step verification enabled. Existing strong-factor protection stays enabled, and adding more passkeys does not overwrite the setting.
- **TOTP enrollment**: Binding and confirming TOTP explicitly enables login two-step verification.
- **Independent toggle**: Accounts with a usable strong factor can turn login two-step verification on or off after recent local `AAL2` verification. Turning it off keeps bound authenticators and recovery codes. Turning it on issues 10 recovery codes if none remain.

The web sign-in form supports explicit passkey sign-in and enables browser passkey autofill (WebAuthn Conditional UI) on supported browsers whenever an email form is displayed directly (Conditional UI stays off on method-chooser landing screens so choosing email sign-in is not intercepted).

Passkey registration, sign-in, MFA, and step-up support local platform authenticators and cross-device options (phone QR over CTAP `hybrid` or roaming security keys):

- Registration leaves `authenticatorAttachment` unset and sends `residentKey: "required"` with `requireResidentKey: true`. Desktops without built-in biometrics can enroll and verify using a nearby phone or security key.
- To add a passkey on a new phone, open Account Security on a computer that still has a passkey. Select **Add passkey**, choose to save it on a phone when the OS supports it, and scan the QR code with the phone. Do not scan in reverse from the computer.
- Bound assertion challenges (`allowCredentials`) and registration exclusions (`excludeCredentials`) normalize stored `transports` before sending options. Empty lists omit the `transports` field, and legacy `cable` maps to `hybrid`. Credentials with `internal`, `hybrid`, or backup eligibility emit both `internal` and `hybrid`, preventing `["internal"]`-only records from hiding QR prompts. Device-bound roaming keys (such as `usb` and `nfc`) keep their original hardware transports.
- Canceling a browser passkey prompt consumes none of the 5 MFA ticket attempts and records no step-up failure.

WebAuthn passkeys stay disabled in `memoh-oss` until you configure `rp_id`, `rp_display_name`, and `rp_origins`, because WebAuthn requires HTTPS or `localhost`. When WebAuthn is disabled, passkey ceremonies return `iam.auth_method_disabled` and enrolled passkeys stop gating MFA or step-up while remaining deletable. TOTP MFA is advertised via `iam.totp` in `SiteCapabilities.features` whenever `iam.totp_encryption_key` is configured (or derived from `security.secret_key`).

Configure WebAuthn and TOTP settings under `iam:`:

```yaml
iam:
  webauthn:
    rp_id: "example.com"
    rp_display_name: "Memoh"
    rp_origins:
      - "https://app.example.com"
    related_origins:
      - "https://portal.example.org"
  totp_issuer: "Memoh"
  # Provision iam.totp_encryption_key (32+ bytes) via MEMOH_IAM__TOTP_ENCRYPTION_KEY_FILE,
  # or omit it to derive a domain-separated key from security.secret_key via HKDF.
  step_up_window_minutes: 5
```

### Related origin requests and well-known endpoints

Configure `iam.webauthn.related_origins` when passkeys for `iam.webauthn.rp_id` must work across additional domains. Startup requires WebAuthn to be enabled and accepts only bare HTTPS origins (plain HTTP works only on loopback or in `private_network` mode). Memoh deduplicates entries, limits the list to 5 unique registrable domain (`eTLD+1`) labels, and merges related origins into accepted WebAuthn origins.

`memoh-oss` mounts public discovery endpoints on `:18080`. If you serve the web app and API behind one reverse proxy, route `/.well-known/` to `:18080`:

| Endpoint | When mounted | Behavior |
| --- | --- | --- |
| `GET /.well-known/webauthn` | WebAuthn enabled and `iam.webauthn.related_origins` is non-empty | Returns `200 OK` JSON `{"origins": [...]}` with `Cache-Control: public, max-age=300`. |
| `GET /.well-known/passkey-endpoints` | WebAuthn enabled | Returns `200 OK` JSON `{"enroll": "...", "manage": "..."}` pointing to `{frontend_base_url}/settings/account#account.security.passkeys` with `Cache-Control: public, max-age=3600`. |
| `GET /.well-known/change-password` | `iam.local_password.enabled` is `true` | Returns a `302 Found` redirect to `{frontend_base_url}/settings/account#account.security.password`. Not mounted when local passwords are disabled. |

To support browser password managers and the WebAuthn Signal API, `AccountService/ListPasskeys` exposes each passkey's `credential_id`, `aaguid`, and the account's `webauthn_user_id` alongside `SiteCapabilities.webauthn_rp_id`. When `AuthService/FinishPasskeyLogin` verifies a valid challenge for an unknown or deleted credential, it returns `iam.passkey_not_found` so browsers can remove stale passkeys.

MFA and step-up verification follow six rules:

- Accounts with a usable passkey or verified TOTP always need a local strong factor for step-up and first-time matched-email OAuth linking. Turning off login two-step verification or delegating generic OIDC never relaxes this rule. Accounts without strong factors may use a password or Email OTP, and fresh interactive OAuth or OIDC sign-ins still receive an initial `AAL1` step-up window (`iam.step_up_window_minutes`).
- When a strong-factor account signs in without local MFA, the session stays `AAL1` with an empty `step_up_verified_at`. Within the login MFA challenge window (`iam.factor_challenge_ttl_minutes`, default `5` minutes), that fresh `AAL1` session can submit one recovery code on Account Security to gain a short `AAL2` window. Once the window expires, sign in again. Recovery codes never replace general step-up verification.
- TOTP secrets are encrypted at rest with AES-256-GCM using `iam.totp_encryption_key` (or a key derived from `security.secret_key` via HKDF). Rotate keys without downtime using `iam.totp_key_id` and `iam.previous_totp_keys`; backup recovery code verification checks `iam.otp_pepper` (when set) as well as active and previous TOTP keys so key rotation and enabling SMTP never invalidate existing codes.
- Enrolling the first strong factor (passkey or TOTP) atomically issues 10 one-time hashed recovery codes when none remain (returned with `Cache-Control: no-store`). Additional strong factors keep existing unused codes, turning login two-step verification on issues codes if none remain, and removing the last strong factor purges unused codes. Accounts with any strong factor can regenerate codes after step-up.
- Users cannot remove their final usable primary login factor (`iam.anti_lockout`). TOTP alone does not count as a primary login factor, disabled WebAuthn passkeys and unregistered OAuth providers are excluded from anti-lockout checks, and passkey-only accounts must retain at least two passkeys so losing a single device cannot make backup recovery codes unreachable. If an account still loses every MFA factor and recovery code, an operator can reset MFA with `memoh-oss reset-mfa -email user@example.com`.
- If a tenant's sole `OWNER` is permanently unreachable, an operator can transfer ownership to another active tenant member with `memoh-oss transfer-tenant-owner -tenant <tenant_id_or_slug> -email new_owner@example.com` (omit `-tenant` in `single_tenant` mode to target the default tenant).

## Customer OAuth and generic OIDC

Standalone `memoh-oss` supports Google, GitHub, and Apple OAuth alongside a generic customer OIDC slot (`iam.oauth.oidc`). The generic OIDC slot works with Keycloak, Authelia, Pocket ID, Zitadel, and any provider exposing standard OpenID Connect discovery (`/.well-known/openid-configuration`).

Register the exact callback URI and HTTP method in each provider console:

| Provider | Config block | `auth_methods` entry | Callback URI | Notes |
| --- | --- | --- | --- | --- |
| Generic OIDC | `iam.oauth.oidc` | `"oauth_oidc"` | `GET {public_base_url}/auth/v1/oauth/oidc/callback` | Uses standard OIDC discovery and defaults to `openid`, `email`, and `profile` scopes. |
| Google | `iam.oauth.google` | `"oauth_google"` | `GET {public_base_url}/auth/v1/oauth/google/callback` | Standard OIDC (`openid`, `email`, and `profile`). |
| GitHub | `iam.oauth.github` | `"oauth_github"` | `GET {public_base_url}/auth/v1/oauth/github/callback` | Requests `read:user` and `user:email` scopes. |
| Apple | `iam.oauth.apple` | `"oauth_apple"` | `POST {public_base_url}/auth/v1/oauth/apple/callback` | Requires HTTPS (`response_mode=form_post`) and a PKCS#8 P-256 private key. |

Enable one or more providers under `iam.oauth:`:

```yaml
iam:
  oauth:
    oidc:
      enabled: true
      display_name: "Authelia" # Optional; defaults to "OIDC"
      skip_local_mfa: false # Optional; requires oidc.enabled
      issuer_url: "https://idp.example.com/realms/main"
      client_id: "memoh-web"
      # Inject client_secret via MEMOH_IAM__OAUTH__OIDC__CLIENT_SECRET_FILE
      scopes: ["openid", "email", "profile"]
    google:
      enabled: true
      one_tap_enabled: false # Optional; enables Google One Tap (FedCM)
      issuer_url: "https://accounts.google.com"
      client_id: "your_google_client_id"
      # Inject client_secret via MEMOH_IAM__OAUTH__GOOGLE__CLIENT_SECRET_FILE
    github:
      enabled: true
      client_id: "your_github_client_id"
      # Inject client_secret via MEMOH_IAM__OAUTH__GITHUB__CLIENT_SECRET_FILE
    apple:
      enabled: true
      client_id: "com.example.memoh.web"
      team_id: "your_apple_team_id"
      key_id: "your_apple_key_id"
      # Inject private_key_pem via MEMOH_IAM__OAUTH__APPLE__PRIVATE_KEY_PEM_FILE
```

Set `iam.oauth.oidc.display_name` (or `MEMOH_IAM__OAUTH__OIDC__DISPLAY_NAME`) to customize the generic OIDC label on sign-in and account views. When omitted, clients display `OIDC`. Memoh trims non-empty values, enforces at most 64 characters with no control characters, and advertises them in `SiteCapabilities.oauth_provider_display_names` under `"oidc"`.

### Delegating login MFA to generic OIDC

Set `iam.oauth.oidc.skip_local_mfa` (`MEMOH_IAM__OAUTH__OIDC__SKIP_LOCAL_MFA`) to `true` only for an administrator-controlled identity provider. It defaults to `false` and requires `iam.oauth.oidc.enabled: true`.

- **Scope**: Skips local login two-step verification only for accounts already linked to this generic OIDC provider.
- **Upstream assurance**: Honors delegation even when the provider checks a password only. Memoh ignores upstream `amr` claims.
- **Unchanged boundaries**: Strong-factor accounts still receive `AAL1` with an empty `step_up_verified_at`. Other sign-in methods, first-time matched-email linking, and step-up stay unchanged, and accounts without strong factors keep their short interactive `AAL1` step-up window.

Keep two OAuth security behaviors in mind:

- When an OAuth or OIDC login matches an existing strong-factor account, Memoh always defers linking until local MFA passes. Deferring the link prevents pre-MFA account takeover.
- Apple posts callbacks cross-site using a `SameSite=None; Secure` ceremony cookie (`__Secure-memoh_oauth_ctx`, whose `Max-Age` matches `iam.oauth_state_ttl_minutes`, default `10` minutes), so Apple sign-in requires HTTPS. Issued customer sessions always use `SameSite=Lax` (`__Host-memoh_sid`).

### Google One Tap (FedCM)

Set `iam.oauth.google.one_tap_enabled: true` (or `MEMOH_IAM__OAUTH__GOOGLE__ONE_TAP_ENABLED=true`) together with `iam.oauth.google.enabled: true` to enable Google One Tap on the customer sign-in page. Startup fails if `one_tap_enabled` is `true` while Google OAuth is disabled.

When enabled, `SiteCapabilities.features` advertises `"iam.google_one_tap"` and login runs two ConnectRPC calls:

1. `AuthService/BeginGoogleOneTap` sets a browser-bound `HttpOnly`, `SameSite=Lax` cookie (`__Host-memoh_one_tap_nonce` over HTTPS, or `memoh_one_tap_nonce` on local plain HTTP). It returns the Google `client_id` and `SHA-256` `nonce`.
2. `AuthService/CompleteGoogleOneTap` verifies the Google ID token signature, audience, issuer, expiry, and `nonce`. It clears the nonce cookie on every attempt, responds with `Cache-Control: no-store`, and applies the same admission, pre-signup confirmation, and MFA checks as redirect OAuth.

For local development, `mise run dev` starts a local Dex mock OIDC server at `http://127.0.0.1:18095/default` with a pre-configured customer development client (`memoh-customer-dev`) defined in [`deploy/dev/mock-oidc/config.template.yaml`](../deploy/dev/mock-oidc/config.template.yaml).

## Machine credentials

Memoh supports static machine tokens for scripts, CI jobs, and `memoh`.

### Personal access tokens and tenant API keys

Choose the credential type that fits your workload:

| Credential type | Prefix | Scope and lifetime |
| --- | --- | --- |
| Personal access token | `mc_pat_live_*` | User-scoped. Effective permissions on a tenant equal the intersection of the user's tenant role permissions and the token's scopes. Default TTL is `iam.pat_default_ttl_days` (90 days). Maximum is `iam.pat_max_ttl_days` (365 days). |
| Tenant API key | `mc_tk_live_*` | Tenant-scoped non-human credential bound to one tenant and an explicit permission allowlist. |

Set `iam.pat_rotation_grace_minutes` (default `5`) to keep the previous secret valid briefly during key rotation. Set `0` for immediate cutover.

Send credentials in HTTP request headers:

```http
Authorization: Bearer your_access_token
X-Memoh-Tenant-ID: tnt_your_tenant_id
```

In `single_tenant` mode, `X-Memoh-Tenant-ID` is optional. Omitting it resolves to the default tenant under `FORCE ROW LEVEL SECURITY` and membership checks.

### RFC 8628 device authorization flow

Custom clients without a local browser callback can use the same flow as `memoh auth login`:

1. Call `memoh.iam.v1.AuthService/StartDeviceAuthorization` and display the returned `user_code` and verification URL (`{frontend_base_url}/device`).
2. Poll `memoh.iam.v1.AuthService/PollDeviceToken` at the returned `interval` (default `5s`).
3. Keep polling on `iam.device_authorization_pending`. Add `5s` to the interval on `429 iam.device_slow_down`. Stop immediately on `iam.device_access_denied` or `iam.device_expired_token`.
4. After the user approves the request on the device page, `PollDeviceToken` returns the plaintext `mc_pat_live_*` token once. Store it in the OS keychain or a `0600` file.

## CLI sign-in with memoh

### Workspace approval

For first access, [approve a workspace in the portal](self-hosting.md#approve-a-workspace-in-the-portal). `memoh setup` signs you in or reuses your matching native session and binds the workspace. It does not open a second authorization page. Approval grants a personal session, not a workspace-only credential.

Use an interactive terminal, including a controlling PTY over SSH or Linux `--foreground` mode. Check the device, directory, team, sharing scope and session permissions on the original page. Compare its read-only fingerprint with the terminal. This visual check cannot authenticate the hardware. Deny any mismatch and start again.

Only the initiating browser session can approve, even for shared workspaces. Another administrator cannot approve for you. The server never substitutes a default team. Until confirmation, a new session can only connect the exact workspace, confirm or revoke itself. After five minutes without confirmation, the server revokes only the new session and its binding, never a reused session.

During replacement, your previous service keeps running until approval. If interrupted, follow the [recovery instructions](self-hosting.md#recover-an-interrupted-setup) rather than repeating the claim.

### Standalone native sign-in

Use `memoh config login` when you want a native CLI session without enrolling a workspace. Follow the verification URL and short code in your terminal. Review the account and team on `/device` before approving. This independent flow uses device authorization with PKCE. It is not a step in workspace setup.

### Personal access tokens and profiles

Use `memoh` in your own terminal to manage accounts and teams on the public `:18080` API.
The CLI still writes `$XDG_CONFIG_HOME/memoh/config.json` atomically with mode `0600`.
If you omit `XDG_CONFIG_HOME`, it uses `~/.config/memoh/config.json`. The default profile name is `default`.

In a [managed workspace terminal](#use-agent-commands), the same executable runs restricted commands only. It does not read this profile or allow sign-in.

### Global flags and environment variables

Override profile settings for one command with flags or environment variables:

| Flag | Environment variable | Default | Purpose |
| --- | --- | --- | --- |
| `--server` | `MEMOH_SERVER` | `http://127.0.0.1:18080` | Target Memoh API origin. |
| `--token` | `MEMOH_TOKEN` | From active profile | Bearer credential (`mc_pat_*` or `mc_tk_*`). |
| `--team` | `MEMOH_TEAM` | From active profile | Tenant ID (`tnt_*`) sent in `X-Memoh-Tenant-ID`. Optional in `single_tenant` mode. |
| `--profile` | `MEMOH_PROFILE` | `default` | Named profile in `config.json`. |
| `--output` | `MEMOH_OUTPUT` | `table` | Output format, for example `table` or `json` (shorthand `--json`). |

### Sign-in methods

Sign in with one of five modes:

| Command | Method | Use when |
| --- | --- | --- |
| `memoh auth login` | RFC 8628 device flow. Opens `{frontend_base_url}/device?code=...` in your browser. Approve the request there to mint and save a personal access token. | You have a browser on this machine or another device. |
| `memoh auth login --no-browser` | Prints the verification URL and user code without opening a browser. | You work over SSH or on a headless host. |
| `memoh auth login --prompt` | Prompts for a local password and saves a personal access token. Pass `--email your_email` to skip the email prompt. | You sign in with a local password without a browser. |
| `memoh auth login --prompt --otp` | Prompts for an email code and saves a personal access token. Requires a host `OutboundMailer`. Pass `--email your_email` to skip the email prompt. | You sign in with Email OTP without a browser. |
| `memoh auth set-token --stdin` | Verifies and saves an existing `mc_pat_*` token in the active profile. | You run the CLI in CI or another automated job. |

Use `--name token_label`, `--scopes scope_list`, or `--scoped-tenant-id tnt_your_tenant_id` to label or scope tokens during `memoh auth login`.
The same scope flag applies to `memoh token create`. To bind an existing token, you can also use `memoh auth login --token your_pat_token`.

To check or end your login:

- `memoh auth whoami` identifies the signed-in user.
- `memoh auth status` shows the current login status.
- `memoh auth logout` signs you out.

### Everyday commands and output

`memoh` covers account, team, credential, and inbox tasks:

| Command group | Subcommands |
| --- | --- |
| `memoh team` | `list`, `get` (alias `current`), `switch`, `create`, `members`, and `invite create`, `invite list`, `invite resend`, `invite revoke`, `invite accept` |
| `memoh token` | `list`, `create`, `rotate`, `revoke` for personal access tokens (`mc_pat_*`) |
| `memoh team-key` | `list`, `create`, `rotate`, `revoke` for team API keys (`mc_tk_*`) |
| `memoh inbox` | `list`, `unread`, `read`, `read-all`, `delete`, `prefs` |
| `memoh site` | `meta` prints `SiteService/GetSiteMeta` capabilities |
| `memoh version` | Prints the CLI build version |

Table output adapts to your terminal and honors `NO_COLOR`. Command names, `--team`, `MEMOH_TEAM`, help, and the `memoh team switch` view use "team" like the web portal.
Generic table headers, RPC flags, profiles, and JSON output keep API names such as `TENANT.ID`, `--scoped-tenant-id`, and `tenant_id`.
List commands page with `--limit`, `--page-token`, or `--all`. Errors print the server error code with `request_id` and `trace_id` for log correlation.

### Exit codes

`memoh` exits with BSD sysexits-style codes so scripts can branch on the outcome:

| Exit code | Meaning |
| --- | --- |
| `0` | Success. |
| `1` | General or canceled failure. |
| `64` | Usage error, such as an unknown flag or missing argument. |
| `65` | Invalid data, not found, or rejected precondition (`InvalidArgument`, `FailedPrecondition`, `AlreadyExists`, `OutOfRange`, `NotFound`). |
| `69` | Server unavailable or internal server error (`Unavailable`, `Internal`, `Unimplemented`, `DataLoss`). |
| `75` | Temporary failure (`ResourceExhausted`, `Aborted`, `DeadlineExceeded`). Retry later. |
| `77` | Authentication or permission error (`Unauthenticated`, `PermissionDenied`). |
| `78` | Local configuration error, or you are not signed in. |

## Use agent commands

Run `memoh tool list` inside the [managed terminal](self-hosting.md#check-tools-inside-a-workspace-command) to discover commands for that execution.
The CLI gets a restricted credential from `memohd` over local IPC.
Neither a management profile nor a personal token can replace it.

Direct starts offer only discovery and help. Agent commands require an agent start, the original chat binding, and the member's current permissions.
Use the web app for private conversation content. Other workspace members can see terminal output, including shell echoes.
