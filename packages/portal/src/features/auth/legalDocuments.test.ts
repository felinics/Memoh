import { describe, expect, it } from 'vitest';
import {
  buildLegalAgreementsSignature,
  isSafeLegalDocumentUrl,
  resolveLegalDocumentLabel,
  toAcceptedAgreements,
} from './legalDocuments';

describe('legalDocuments helpers', () => {
  it('allows safe https, http, and clean same-origin relative URLs', () => {
    expect(isSafeLegalDocumentUrl('https://example.com/legal/terms')).toBe(true);
    expect(isSafeLegalDocumentUrl('http://localhost:8080/legal/privacy')).toBe(true);
    expect(isSafeLegalDocumentUrl('/legal/aup')).toBe(true);
    expect(isSafeLegalDocumentUrl('  /legal/terms?lang=en#v1  ')).toBe(true);
  });

  it('rejects empty, javascript:, data:, protocol-relative, backslash, and control-char URLs', () => {
    expect(isSafeLegalDocumentUrl('')).toBe(false);
    expect(isSafeLegalDocumentUrl('   ')).toBe(false);
    expect(isSafeLegalDocumentUrl(null)).toBe(false);
    expect(isSafeLegalDocumentUrl(undefined)).toBe(false);
    expect(isSafeLegalDocumentUrl('javascript:alert(1)')).toBe(false);
    expect(isSafeLegalDocumentUrl('JAVASCRIPT:alert(1)')).toBe(false);
    expect(isSafeLegalDocumentUrl('data:text/html,<h1>x</h1>')).toBe(false);
    expect(isSafeLegalDocumentUrl('//evil.example/terms')).toBe(false);
    expect(isSafeLegalDocumentUrl('/\\evil.example/terms')).toBe(false);
    expect(isSafeLegalDocumentUrl('https://example.com/terms\nInjected')).toBe(false);
  });

  it('resolves known neutral document types and gracefully humanizes unknown types', () => {
    const labels = {
      terms_of_service: 'Terms of Service',
      acceptable_use_policy: 'Acceptable Use Policy',
      privacy_policy: 'Privacy Policy',
    };

    expect(resolveLegalDocumentLabel('terms_of_service', labels)).toBe('Terms of Service');
    expect(resolveLegalDocumentLabel(' PRIVACY_POLICY ', labels)).toBe('Privacy Policy');
    expect(resolveLegalDocumentLabel('community_guidelines', labels)).toBe('Community Guidelines');
    expect(resolveLegalDocumentLabel('custom-sla_v2', labels)).toBe('Custom Sla V2');
    expect(resolveLegalDocumentLabel('toString', labels)).toBe('Tostring');
    expect(resolveLegalDocumentLabel('   ', labels)).toBe('Legal Document');
  });

  it('maps accepted agreements and builds deterministic version signatures', () => {
    const docs = [
      { type: 'terms_of_service', version: '2026-12-01', url: 'https://example.com/terms' },
      { type: 'privacy_policy', version: '2026-12-01', url: 'https://example.com/privacy' },
    ];
    expect(toAcceptedAgreements(docs)).toEqual([
      { type: 'terms_of_service', version: '2026-12-01' },
      { type: 'privacy_policy', version: '2026-12-01' },
    ]);
    expect(buildLegalAgreementsSignature(docs)).toBe('terms_of_service@2026-12-01|privacy_policy@2026-12-01');
  });
});
