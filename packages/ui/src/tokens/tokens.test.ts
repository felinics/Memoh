// @vitest-environment node
/// <reference types="node" />
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, expect, it } from 'vitest';

const tokensCss = readFileSync(resolve(import.meta.dirname, 'tokens.css'), 'utf8');
const fontsLatinCss = readFileSync(resolve(import.meta.dirname, 'fonts-latin.css'), 'utf8');
const misansVfCss = readFileSync(resolve(import.meta.dirname, 'misans-vf.css'), 'utf8');

function extractFontFaceBlocks(css: string): string[] {
  return css.match(/@font-face\s*\{[^}]*\}/g) ?? [];
}

function extractRuleBodies(css: string, selector: string): string[] {
  const escaped = selector.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const pattern = new RegExp(`(?:^|[\\s}])` + escaped + `\\s*\\{([^}]*)\\}`, 'g');
  return Array.from(css.matchAll(pattern), (match) => match[1] ?? '');
}

function extractDeclarations(ruleBody: string, property: string): string[] {
  const escaped = property.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const pattern = new RegExp(`(?<=^|[;{])\\s*` + escaped + `\\s*:\\s*([^;]+);`, 'g');
  return Array.from(ruleBody.matchAll(pattern), (match) => (match[1] ?? '').trim());
}

function parseUnicodeRanges(block: string): readonly (readonly [number, number])[] {
  const decl = extractDeclarations(block, 'unicode-range')[0];
  if (!decl) return [];
  return decl.split(',').map((raw) => {
    const token = raw.trim().toUpperCase();
    if (!token.startsWith('U+')) {
      throw new Error(`Unexpected unicode-range token: ${raw}`);
    }
    const spec = token.slice(2);
    if (spec.includes('?')) {
      return [parseInt(spec.replaceAll('?', '0'), 16), parseInt(spec.replaceAll('?', 'F'), 16)] as const;
    }
    const [startHex, endHex] = spec.split('-');
    const start = parseInt(startHex ?? '', 16);
    const end = endHex ? parseInt(endHex, 16) : start;
    return [start, end] as const;
  });
}

function rangesOverlap(
  ranges: readonly (readonly [number, number])[],
  targetStart: number,
  targetEnd: number,
): boolean {
  return ranges.some(([start, end]) => start <= targetEnd && end >= targetStart);
}

function rangesCover(ranges: readonly (readonly [number, number])[], codePoint: number): boolean {
  return ranges.some(([start, end]) => codePoint >= start && codePoint <= end);
}

describe('Typography metrics and overlay subpixel alignment tokens', () => {
  it('declares Inter-matched metric overrides on every MiSans VF unicode-range slice', () => {
    const blocks = extractFontFaceBlocks(misansVfCss);
    expect(blocks.length).toBeGreaterThan(0);

    for (const block of blocks) {
      expect(extractDeclarations(block, 'font-family')).toContain("'MiSans'");
      expect(extractDeclarations(block, 'size-adjust')).toContain('96%');
      expect(extractDeclarations(block, 'ascent-override')).toContain('100.92%');
      expect(extractDeclarations(block, 'descent-override')).toContain('25.13%');
      expect(extractDeclarations(block, 'line-gap-override')).toContain('0%');
    }
  });

  it('declares zero-network local CJK fallback faces contiguously covering 100..900 without stealing Latin ranges', () => {
    const blocks = extractFontFaceBlocks(fontsLatinCss).filter((block) =>
      extractDeclarations(block, 'font-family').includes("'Memoh CJK Fallback'"),
    );
    expect(blocks.length).toBeGreaterThan(0);

    const bands: { readonly min: number; readonly max: number }[] = [];

    for (const block of blocks) {
      const src = extractDeclarations(block, 'src')[0] ?? '';
      expect(src).toContain('local(');
      expect(src).not.toContain('url(');
      expect(extractDeclarations(block, 'size-adjust')).toContain('96%');
      expect(extractDeclarations(block, 'ascent-override')).toContain('100.92%');
      expect(extractDeclarations(block, 'descent-override')).toContain('25.13%');
      expect(extractDeclarations(block, 'line-gap-override')).toContain('0%');

      const weightDecl = extractDeclarations(block, 'font-weight')[0] ?? '';
      const weightParts = weightDecl.split(/\s+/).map(Number);
      expect(weightParts).toHaveLength(2);
      const [min = Number.NaN, max = Number.NaN] = weightParts;
      expect(min).toBeLessThanOrEqual(max);
      bands.push({ min, max });

      const ranges = parseUnicodeRanges(block);
      expect(ranges.length).toBeGreaterThan(0);
      expect(rangesOverlap(ranges, 0x0000, 0x00ff)).toBe(false);
      expect(rangesOverlap(ranges, 0x2000, 0x206f)).toBe(false);
      expect(rangesCover(ranges, 0x4e2d)).toBe(true);
      expect(rangesCover(ranges, 0x3042)).toBe(true);
      expect(rangesCover(ranges, 0xff0c)).toBe(true);
    }

    bands.sort((a, b) => a.min - b.min);
    expect(bands[0]?.min).toBe(100);
    expect(bands.at(-1)?.max).toBe(900);
    for (let i = 1; i < bands.length; i += 1) {
      expect(bands[i]?.min).toBe((bands[i - 1]?.max ?? 0) + 1);
    }
  });

  it('prepends Memoh CJK Fallback before PingFang SC in sans and mono font stacks', () => {
    const sans = extractDeclarations(tokensCss, '--ui-font-sans')[0] ?? '';
    const mono = extractDeclarations(tokensCss, '--ui-font-mono')[0] ?? '';

    expect(sans).toMatch(/'MiSans',\s*'Memoh CJK Fallback',\s*'PingFang SC'/);
    expect(mono).toMatch(/'MiSans',\s*'Memoh CJK Fallback',\s*'PingFang SC'/);
    expect(sans).toContain("'Microsoft YaHei UI'");
    expect(mono).toContain("'Microsoft YaHei UI'");
  });

  it('floors desktop modal and top-anchored dialog viewport offsets after progressive fallbacks and promotes dialog popups', () => {
    const modalBodies = extractRuleBodies(tokensCss, '.ui-modal-viewport');
    expect(modalBodies.length).toBeGreaterThanOrEqual(2);
    for (const body of modalBodies) {
      const paddingTops = extractDeclarations(body, 'padding-top');
      expect(paddingTops.length).toBeGreaterThanOrEqual(2);
      expect(paddingTops[0]).not.toContain('round(');
      expect(paddingTops.at(-1)).toMatch(/^round\(\s*down,[\s\S]*,\s*1px\s*\)$/);
    }

    const dialogTopBodies = extractRuleBodies(tokensCss, '.ui-dialog-viewport-top');
    expect(dialogTopBodies).toHaveLength(1);
    const dialogTopPaddingTops = extractDeclarations(dialogTopBodies[0] ?? '', 'padding-top');
    expect(dialogTopPaddingTops.length).toBeGreaterThanOrEqual(2);
    expect(dialogTopPaddingTops[0]).not.toContain('round(');
    expect(dialogTopPaddingTops.at(-1)).toMatch(/^round\(\s*down,[\s\S]*14vh[\s\S]*,\s*1px\s*\)$/);

    const dialogPopupBodies = extractRuleBodies(tokensCss, '.ui-dialog-popup');
    expect(dialogPopupBodies.some((body) => extractDeclarations(body, 'will-change').includes('transform'))).toBe(true);
  });
});
