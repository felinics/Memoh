import { Checkbox } from '@memoh/ui';
import { Fragment, useId } from 'react';
import { useMessages } from '#shared/i18n';
import { isSafeLegalDocumentUrl, resolveLegalDocumentLabel, type LegalDocumentDescriptor } from './legalDocuments';

export interface LegalConsentFieldProps {
  readonly documents: readonly LegalDocumentDescriptor[];
  readonly checked: boolean;
  readonly onCheckedChange: (checked: boolean) => void;
  readonly disabled?: boolean;
}

const DOCUMENTS_SENTINEL = '__MEMOH_LEGAL_DOCUMENTS__';

function formatListSeparator(
  index: number,
  total: number,
  separators: {
    readonly separator: string;
    readonly pairConjunction: string;
    readonly lastConjunction: string;
  },
): string {
  if (total === 2 && index === 1) {
    return separators.pairConjunction;
  }
  if (index === total - 1) {
    return separators.lastConjunction;
  }
  return separators.separator;
}

/**
 * Clickwrap consent control rendering an explicit unchecked-by-default checkbox alongside
 * server-provided legal document links. Links sit outside <label> elements so opening a
 * document in a new tab never inadvertently toggles consent.
 */
export function LegalConsentField({ documents, checked, onCheckedChange, disabled = false }: LegalConsentFieldProps) {
  const m = useMessages();
  const checkboxId = useId();
  const labelId = useId();

  if (documents.length === 0) {
    return null;
  }

  const renderedTemplate = m.auth_signupConsentTemplate({ documents: DOCUMENTS_SENTINEL });
  const sentinelIdx = renderedTemplate.indexOf(DOCUMENTS_SENTINEL);
  const before = sentinelIdx >= 0 ? renderedTemplate.slice(0, sentinelIdx) : renderedTemplate;
  const after = sentinelIdx >= 0 ? renderedTemplate.slice(sentinelIdx + DOCUMENTS_SENTINEL.length) : '';

  const localizedLegalDocTypes: Readonly<Record<string, string>> = {
    terms_of_service: m.auth_legalDocTypes_terms_of_service(),
    acceptable_use_policy: m.auth_legalDocTypes_acceptable_use_policy(),
    privacy_policy: m.auth_legalDocTypes_privacy_policy(),
    data_processing_addendum: m.auth_legalDocTypes_data_processing_addendum(),
    cookie_policy: m.auth_legalDocTypes_cookie_policy(),
  };

  const separators = {
    separator: m.auth_signupConsentListSeparator(),
    pairConjunction: m.auth_signupConsentListPairConjunction(),
    lastConjunction: m.auth_signupConsentListLastConjunction(),
  };

  return (
    <div className="flex items-start gap-2.5 pt-0.5 text-left">
      <Checkbox
        id={checkboxId}
        checked={checked}
        onCheckedChange={onCheckedChange}
        disabled={disabled}
        required
        ariaLabelledBy={labelId}
        className="login-checkbox mt-0.5"
      />
      <span id={labelId} data-sentry-unmask="" className="text-[12.5px] leading-relaxed text-ink-2">
        {before && (
          <label htmlFor={checkboxId} className="cursor-pointer">
            {before}
          </label>
        )}
        {documents.map((doc, index) => {
          const label = resolveLegalDocumentLabel(doc.type, localizedLegalDocTypes);
          const safeUrl = isSafeLegalDocumentUrl(doc.url) ? doc.url.trim() : null;
          return (
            <Fragment key={`${doc.type}:${doc.version}`}>
              {index > 0 && (
                <label htmlFor={checkboxId} className="cursor-pointer">
                  {formatListSeparator(index, documents.length, separators)}
                </label>
              )}
              {safeUrl ? (
                <a href={safeUrl} target="_blank" rel="noopener noreferrer" className="login-notice-link">
                  {label}
                </a>
              ) : (
                <span className="font-medium text-ink">{label}</span>
              )}
            </Fragment>
          );
        })}
        {after && (
          <label htmlFor={checkboxId} className="cursor-pointer">
            {after}
          </label>
        )}
      </span>
    </div>
  );
}
