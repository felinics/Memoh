import type { SiteCapabilities } from '@memoh/api-sdk';
import { CalloutBanner, CopyButton, Select, Spinner, cn } from '@memoh/ui';
import { useLocation, useNavigate } from '@tanstack/react-router';
import { ArrowLeft, ChevronDown, KeyRound, Lock, Mail, ShieldAlert, UserCog, Users } from 'lucide-react';
import { useState, type MouseEvent, type ReactNode } from 'react';
import { parseAuthCapabilities, type ParsedAuthCapabilities } from '#shared/auth/capabilities';
import { formatAuthMethodLabel } from '#shared/auth/labels';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import {
  OSS_LOGIN_HELP_TOPICS,
  ossPortalHref,
  parseLoginHelpSearch,
  searchStrToRecord,
  type LoginHelpTopic,
} from '#shared/deeplink/catalog';
import { sanitizeReturnTo } from '#shared/deeplink/safeReturnTo';
import { SUPPORTED_LOCALES, markPreLoginLocaleOverride, normalizeLocale, useLocale, useMessages } from '#shared/i18n';
import { supportsWebAuthn } from '#shared/lib/webauthn';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { AuthShell } from './AuthShell';

const OSS_RESET_MFA_COMMAND = 'memoh-oss reset-mfa --email <email>';
const OSS_TRANSFER_OWNER_COMMAND = 'memoh-oss transfer-tenant-owner --tenant <tenant_id_or_slug> --email <email>';

export interface LoginHelpSlotContext {
  readonly capabilities: SiteCapabilities | undefined;
  readonly authCapabilities: ParsedAuthCapabilities;
  readonly siteMetaLoading: boolean;
  readonly siteMetaError: boolean;
  readonly returnTo: string;
}

export type LoginHelpSlotContent = ReactNode | ((ctx: LoginHelpSlotContext) => ReactNode);

export interface LoginHelpTopicSlot {
  /** Replaces the default self-hosted operator or administrator recovery block for this topic. */
  readonly escalation?: LoginHelpSlotContent;
  /** Additional host-composed guidance rendered beneath the core diagnostic steps for this topic. */
  readonly extra?: LoginHelpSlotContent;
}

export type LoginHelpTopicSlots = Partial<Readonly<Record<LoginHelpTopic, LoginHelpTopicSlot>>>;

export interface LoginHelpPageProps {
  /** Optional host-composed per-topic guidance slots (Composition over Plugins). */
  readonly topicSlots?: LoginHelpTopicSlots;
  /** Optional host-composed notice rendered above the diagnostic topic list. */
  readonly topSlot?: LoginHelpSlotContent;
  /** Optional host-composed guidance rendered below the diagnostic topic list. */
  readonly footerSlot?: LoginHelpSlotContent;
}

function resolveSlot(content: LoginHelpSlotContent | undefined, ctx: LoginHelpSlotContext): ReactNode {
  if (content === undefined) return null;
  return typeof content === 'function' ? content(ctx) : content;
}

function isPlainLeftClick(event: MouseEvent<HTMLAnchorElement>): boolean {
  return (
    !event.defaultPrevented &&
    event.button === 0 &&
    !event.metaKey &&
    !event.ctrlKey &&
    !event.shiftKey &&
    !event.altKey
  );
}

interface CliHintBoxProps {
  readonly heading: string;
  readonly description: string;
  readonly command: string;
  readonly copyLabel: string;
  readonly copiedLabel: string;
}

function CliHintBox({ heading, description, command, copyLabel, copiedLabel }: CliHintBoxProps) {
  return (
    <div className="flex flex-col gap-2 pt-1">
      <p data-sentry-unmask="" className="text-[12.5px] font-medium text-ink">
        {heading}
      </p>
      <p data-sentry-unmask="" className="text-[12.5px] leading-relaxed text-ink-2">
        {description}
      </p>
      <div className="login-help-code flex items-center justify-between gap-2 px-3 py-2">
        <code data-sentry-unmask="" className="min-w-0 flex-1 overflow-x-auto font-mono text-[12px] text-ink">
          {command}
        </code>
        <CopyButton value={command} copyLabel={copyLabel} copiedLabel={copiedLabel} className="shrink-0" />
      </div>
    </div>
  );
}

function renderTopicIcon(topic: LoginHelpTopic): ReactNode {
  switch (topic) {
    case 'otp':
      return <Mail size={16} strokeWidth={1.75} aria-hidden="true" className="shrink-0 text-ink-3" />;
    case 'mfa':
      return <KeyRound size={16} strokeWidth={1.75} aria-hidden="true" className="shrink-0 text-ink-3" />;
    case 'email-change':
      return <ShieldAlert size={16} strokeWidth={1.75} aria-hidden="true" className="shrink-0 text-ink-3" />;
    case 'team-suspended':
      return <Users size={16} strokeWidth={1.75} aria-hidden="true" className="shrink-0 text-ink-3" />;
    case 'owner-unreachable':
      return <UserCog size={16} strokeWidth={1.75} aria-hidden="true" className="shrink-0 text-ink-3" />;
    case 'account-access':
    default:
      return <Lock size={16} strokeWidth={1.75} aria-hidden="true" className="shrink-0 text-ink-3" />;
  }
}

/**
 * Public zero-enumeration sign-in diagnostic wizard (/login/help).
 * Driven solely by public SiteService/GetSiteMeta capabilities and client-side selection;
 * never performs account, email, or MFA status lookup RPCs.
 */
export function LoginHelpPage({ topicSlots, topSlot, footerSlot }: LoginHelpPageProps = {}) {
  const m = useMessages();
  const { locale, setLocale } = useLocale();
  const location = useLocation();
  const navigate = useNavigate();
  const siteMetaQuery = useSiteMetaQuery();

  const parsedSearch = parseLoginHelpSearch(searchStrToRecord(location.searchStr));
  const queryTopic = parsedSearch.topic;
  const returnTo = sanitizeReturnTo(parsedSearch.return_to);
  const backToLoginHref = ossPortalHref.login(returnTo !== '/' ? { return_to: returnTo } : undefined);

  const [trackedQueryTopic, setTrackedQueryTopic] = useState<LoginHelpTopic | undefined>(queryTopic);
  const [expandedTopic, setExpandedTopic] = useState<LoginHelpTopic | null>(queryTopic ?? null);
  if (trackedQueryTopic !== queryTopic) {
    setTrackedQueryTopic(queryTopic);
    setExpandedTopic(queryTopic ?? null);
  }

  const capabilities = siteMetaQuery.data?.capabilities;
  const authCaps = parseAuthCapabilities(capabilities, supportsWebAuthn());
  const slotContext: LoginHelpSlotContext = {
    capabilities,
    authCapabilities: authCaps,
    siteMetaLoading: siteMetaQuery.isPending,
    siteMetaError: siteMetaQuery.isError,
    returnTo,
  };

  const enabledMethodLabels = (capabilities?.authMethods ?? []).map((method) =>
    formatAuthMethodLabel(method, m, authCaps.oauthProviderDisplayNames),
  );
  const formattedEnabledMethods = enabledMethodLabels.join(m.auth_helpMethodSeparator());

  const languageSwitcher = (
    <Select
      variant="quiet"
      aria-label={m.appearance_languageLabel()}
      value={locale}
      data-sentry-unmask=""
      options={SUPPORTED_LOCALES.map((item) => ({ value: item.code, label: item.label }))}
      onValueChange={(value) => {
        const next = normalizeLocale(value);
        if (next === locale) return;
        setLocale(next);
        markPreLoginLocaleOverride(next);
      }}
    />
  );

  function getTopicTitle(topic: LoginHelpTopic): string {
    switch (topic) {
      case 'otp':
        return m.auth_helpTopicOtpTitle();
      case 'mfa':
        return m.auth_helpTopicMfaTitle();
      case 'email-change':
        return m.auth_helpTopicEmailChangeTitle();
      case 'team-suspended':
        return m.auth_helpTopicTenantSuspendedTitle();
      case 'owner-unreachable':
        return m.auth_helpTopicOwnerUnreachableTitle();
      case 'account-access':
      default:
        return m.auth_helpTopicAccountAccessTitle();
    }
  }

  function renderTopicBody(topic: LoginHelpTopic): ReactNode {
    const slot = topicSlots?.[topic];
    const customEscalation = resolveSlot(slot?.escalation, slotContext);
    const extraContent = resolveSlot(slot?.extra, slotContext);

    switch (topic) {
      case 'otp': {
        return (
          <>
            <ol className="flex list-decimal flex-col gap-1.5 pl-4">
              <li data-sentry-unmask="">{m.auth_helpTopicOtpStepCheck()}</li>
              <li data-sentry-unmask="">{m.auth_helpTopicOtpStepRetry()}</li>
            </ol>

            {siteMetaQuery.isPending && !capabilities ? (
              <div className="flex items-center gap-2 text-[12.5px] text-ink-3">
                <Spinner size="sm" />
                <span data-sentry-unmask="">{m.common_loading()}</span>
              </div>
            ) : capabilities ? (
              <div className="flex flex-col gap-2">
                {!authCaps.supportsEmailOtp && (
                  <CalloutBanner tone="info">
                    <span data-sentry-unmask="">{m.auth_helpTopicOtpDisabledNote()}</span>
                  </CalloutBanner>
                )}
                {enabledMethodLabels.length > 0 && (
                  <p data-sentry-unmask="" className="text-[12.5px] text-ink-3">
                    {m.auth_helpEnabledMethodsLabel({ methods: formattedEnabledMethods })}
                  </p>
                )}
                {!authCaps.openSignup && !authCaps.needsInitialSetup && !customEscalation && !extraContent && (
                  <p data-sentry-unmask="" className="text-[12.5px] text-ink-2">
                    {m.auth_helpTopicOtpRestrictedSignupNote()}
                  </p>
                )}
              </div>
            ) : null}

            {customEscalation}
            {extraContent}
          </>
        );
      }

      case 'mfa': {
        return (
          <>
            <ol className="flex list-decimal flex-col gap-1.5 pl-4">
              <li data-sentry-unmask="">{m.auth_helpTopicMfaStepCrossDevice()}</li>
              <li data-sentry-unmask="">{m.auth_helpTopicMfaStepBackupFactor()}</li>
              <li data-sentry-unmask="">{m.auth_helpTopicMfaStepRecoveryCode()}</li>
            </ol>

            {customEscalation ?? (
              <CliHintBox
                heading={m.auth_helpSelfHostedAdminHeading()}
                description={m.auth_helpTopicMfaSelfHostedHint()}
                command={OSS_RESET_MFA_COMMAND}
                copyLabel={m.common_copy()}
                copiedLabel={m.common_copied()}
              />
            )}

            {extraContent}
          </>
        );
      }

      case 'email-change': {
        return (
          <>
            <ol className="flex list-decimal flex-col gap-1.5 pl-4">
              <li data-sentry-unmask="">{m.auth_helpTopicEmailChangeStepAlert()}</li>
              <li data-sentry-unmask="">{m.auth_helpTopicEmailChangeStepCancel()}</li>
              <li data-sentry-unmask="">{m.auth_helpTopicEmailChangeStepSecure()}</li>
            </ol>
            {customEscalation}
            {extraContent}
          </>
        );
      }

      case 'team-suspended': {
        return (
          <>
            <p data-sentry-unmask="">{m.auth_helpTopicTenantSuspendedStepSignIn()}</p>
            {customEscalation ?? <p data-sentry-unmask="">{m.auth_helpTopicTenantSuspendedSelfHostedHint()}</p>}
            {extraContent}
          </>
        );
      }

      case 'owner-unreachable': {
        return (
          <>
            <p data-sentry-unmask="">{m.auth_helpTopicOwnerUnreachableStepCheck()}</p>
            {customEscalation ?? (
              <CliHintBox
                heading={m.auth_helpSelfHostedAdminHeading()}
                description={m.auth_helpTopicOwnerUnreachableSelfHostedHint()}
                command={OSS_TRANSFER_OWNER_COMMAND}
                copyLabel={m.common_copy()}
                copiedLabel={m.common_copied()}
              />
            )}
            {extraContent}
          </>
        );
      }

      case 'account-access':
      default: {
        return (
          <>
            <p data-sentry-unmask="">{m.auth_helpTopicAccountAccessStepVerifyMethod()}</p>
            {capabilities && enabledMethodLabels.length > 0 && (
              <p data-sentry-unmask="" className="text-[12.5px] text-ink-3">
                {m.auth_helpEnabledMethodsLabel({ methods: formattedEnabledMethods })}
              </p>
            )}
            {customEscalation ?? <p data-sentry-unmask="">{m.auth_helpTopicAccountAccessSelfHostedHint()}</p>}
            {extraContent}
          </>
        );
      }
    }
  }

  const resolvedTopSlot = resolveSlot(topSlot, slotContext);
  const resolvedFooterSlot = resolveSlot(footerSlot, slotContext);

  return (
    <AuthShell
      headline={m.auth_helpTitle()}
      subtitle={m.auth_helpSubtitle()}
      topRight={languageSwitcher}
      busy={siteMetaQuery.isPending}
      maxWidthClassName="max-w-[520px]"
    >
      <div className="flex w-full flex-col gap-3.5">
        {siteMetaQuery.isError && (
          <InlineRefreshErrorBanner
            error={siteMetaQuery.error}
            fallback={m.auth_siteMetaLoadError()}
            onRetry={() => void siteMetaQuery.refetch()}
            retrying={siteMetaQuery.isFetching}
            className="w-full"
          />
        )}

        <CalloutBanner
          tone="warning"
          title={<span data-sentry-unmask="">{m.auth_helpAntiPhishingTitle()}</span>}
          description={<span data-sentry-unmask="">{m.auth_helpAntiPhishingBody()}</span>}
        />

        {resolvedTopSlot}

        <div className="login-help-list w-full" data-testid="login-help-topics">
          {OSS_LOGIN_HELP_TOPICS.map((topic) => {
            const expanded = expandedTopic === topic;
            const triggerId = `login-help-trigger-${topic}`;
            const panelId = `login-help-panel-${topic}`;
            return (
              <div key={topic} className="login-help-item" data-help-topic={topic}>
                <button
                  id={triggerId}
                  type="button"
                  aria-expanded={expanded}
                  aria-controls={panelId}
                  onClick={() => setExpandedTopic((current) => (current === topic ? null : topic))}
                  className="login-help-trigger flex w-full cursor-pointer items-center justify-between gap-3 px-4 py-3.5 text-left"
                >
                  <span className="flex min-w-0 items-center gap-2.5">
                    {renderTopicIcon(topic)}
                    <span data-sentry-unmask="" className="text-[13.5px] leading-snug font-medium text-ink">
                      {getTopicTitle(topic)}
                    </span>
                  </span>
                  <ChevronDown
                    size={16}
                    strokeWidth={1.75}
                    aria-hidden="true"
                    className={cn(
                      'shrink-0 text-ink-3 motion-safe:transition-transform motion-safe:duration-150',
                      expanded && 'rotate-180',
                    )}
                  />
                </button>

                {expanded && (
                  <section
                    id={panelId}
                    aria-labelledby={triggerId}
                    className="flex flex-col gap-2.5 px-4 pt-0.5 pb-4 text-[13px] leading-relaxed text-ink-2"
                  >
                    {renderTopicBody(topic)}
                  </section>
                )}
              </div>
            );
          })}
        </div>

        {resolvedFooterSlot}

        <div className="flex items-center justify-center pt-1">
          <a
            href={backToLoginHref}
            data-sentry-unmask=""
            onClick={(event) => {
              if (isPlainLeftClick(event)) {
                event.preventDefault();
                void navigate({ href: backToLoginHref });
              }
            }}
            className="login-quiet-btn inline-flex items-center justify-center gap-1.5"
          >
            <ArrowLeft size={14} aria-hidden="true" />
            <span>{m.auth_backToLogin()}</span>
          </a>
        </div>
      </div>
    </AuthShell>
  );
}
