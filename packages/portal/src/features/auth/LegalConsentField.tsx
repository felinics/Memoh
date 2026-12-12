import { Fragment, useId } from 'react';
import { useI18n } from '#shared/i18n';
import { Checkbox } from '#shared/ui';
import { isSafeLegalDocumentUrl, resolveLegalDocumentLabel, type LegalDocumentDescriptor } from './legalDocuments';

export interface LegalConsentFieldProps {
  readonly documents: readonly LegalDocumentDescriptor[];
  readonly checked: boolean;
  readonly onCheckedChange: (checked: boolean) => void;
  readonly disabled?: boolean;
}

const DOCUMENTS_PLACEHOLDER = '{documents}';

function formatListSeparator(
  index: number,
  total: number,
  separators: {
    readonly signupConsentListSeparator: string;
    readonly signupConsentListPairConjunction: string;
    readonly signupConsentListLastConjunction: string;
  },
): string {
  if (total === 2 && index === 1) {
    return separators.signupConsentListPairConjunction;
  }
  if (index === total - 1) {
    return separators.signupConsentListLastConjunction;
  }
  return separators.signupConsentListSeparator;
}

/**
 * Clickwrap consent control rendering an explicit unchecked-by-default checkbox alongside
 * server-provided legal document links. Links sit outside <label> elements so opening a
 * document in a new tab never inadvertently toggles consent.
 */
export function LegalConsentField({ documents, checked, onCheckedChange, disabled = false }: LegalConsentFieldProps) {
  const { m } = useI18n();
  const checkboxId = useId();
  const labelId = useId();

  if (documents.length === 0) {
    return null;
  }

  const template = m.auth.signupConsentTemplate;
  const placeholderIdx = template.indexOf(DOCUMENTS_PLACEHOLDER);
  const before = placeholderIdx >= 0 ? template.slice(0, placeholderIdx) : template;
  const after = placeholderIdx >= 0 ? template.slice(placeholderIdx + DOCUMENTS_PLACEHOLDER.length) : '';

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
      <span id={labelId} className="text-[12.5px] leading-relaxed text-ink-2">
        {before && (
          <label htmlFor={checkboxId} className="cursor-pointer">
            {before}
          </label>
        )}
        {documents.map((doc, index) => {
          const label = resolveLegalDocumentLabel(doc.type, m.auth.legalDocTypes);
          const safeUrl = isSafeLegalDocumentUrl(doc.url) ? doc.url.trim() : null;
          return (
            <Fragment key={`${doc.type}:${doc.version}`}>
              {index > 0 && (
                <label htmlFor={checkboxId} className="cursor-pointer">
                  {formatListSeparator(index, documents.length, m.auth)}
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
