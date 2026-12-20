# Security Policy

## Reporting a Vulnerability

Please **do not** report security vulnerabilities through public GitHub issues, discussions, or pull requests.

Instead, report suspected vulnerabilities privately using **GitHub Security Advisories** ("Report a vulnerability" in the repository's Security tab) or by contacting the maintainers at `security@memoh.ai`.

When reporting, please include:

- A clear description of the vulnerability and its potential impact.
- Step-by-step reproduction instructions, proof-of-concept payloads, or affected endpoints/RPCs.
- Affected version or commit SHA and relevant deployment configuration (with secrets redacted).

### Automated Scanner & AI-Generated Reports Policy

- Every report must include a **verified, reproducible proof-of-concept (PoC)** and **confirmed affected file paths, symbols, or endpoints** tested against `main` or a tagged release.
- Unverified automated scanner dumps or AI/LLM-generated vulnerability reports that lack a working reproduction against real code paths (for example, hallucinated endpoints, non-existent configuration flags, or speculative claims contradicted by existing defenses) will be closed without engagement. Repeated low-effort automated spam reports may result in repository blocks.
- If you use AI tools while researching an issue, you must independently reproduce and verify the exploit path before reporting and disclose any automated tooling used.

### Response Targets

- **Acknowledgement**: within 2 business days.
- **Initial triage & severity assessment**: within 5 business days.
- **Coordinated disclosure**: we will work with you on remediation, release timing, and credit once a fix is verified.

## Supported Versions

Security fixes are backported to the active `main` branch and the latest tagged release line.

| Release Line | Supported |
| --- | --- |
| `main` (v2.x) | Yes |
| Older pre-release snapshots | No |

## Security Architecture Baseline

Memoh is built around defense-in-depth defaults for self-hosted deployments:

- **Flexible AuthN & Strong MFA**: Self-hosted deployments support local Argon2id passwords (isolated in `public.iam_user_passwords`), WebAuthn Passkeys, and verified OAuth/OIDC, with uniform strong-factor MFA enforcement across Passkeys and TOTP.
- **Physical Plane Isolation**: Customer and machine traffic (`:18080`) and optional internal workload RPCs (`:19090`) bind separate listeners with fail-closed method authorization annotations (`memoh.common.v1.method_auth`).
- **Database Least Privilege**: All runtime PostgreSQL roles are created `NOSUPERUSER NOBYPASSRLS`. Tenant tables enforce `ENABLE` + `FORCE ROW LEVEL SECURITY` bound to transaction-local `app.tenant_id`.
- **Fail-Closed Production Startup**: Non-development environments reject placeholder development secrets and disable diagnostic endpoints (`pprof`, gRPC reflection) by default; opt-in `strict_tls` transport mode enforces HTTPS outside loopback along with encrypted PostgreSQL, Redis, and object storage connections.
- **Transport Cryptography**: Runs on Go 1.27 TLS 1.3 with hybrid post-quantum key exchange (`X25519MLKEM768`) enabled by default for modern peers.
- **Zero-PII Logging**: Structured logs and OpenTelemetry telemetry pass through allowlist scrubbers so credentials, session tokens, and sensitive user fields never reach log sinks.
