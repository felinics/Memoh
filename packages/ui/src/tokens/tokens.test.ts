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

  it('declares zero-network local CJK, ZH, and JP fallback faces contiguously covering 100..900 without stealing Latin ranges', () => {
    for (const family of ["'Memoh CJK Fallback'", "'Memoh CJK Fallback ZH'", "'Memoh JP Fallback'"]) {
      const blocks = extractFontFaceBlocks(fontsLatinCss).filter((block) =>
        extractDeclarations(block, 'font-family').includes(family),
      );
      expect(blocks.length).toBeGreaterThanOrEqual(3);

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
    }
  });

  it('aligns :lang(zh) light and dark optical weights to distinct Memoh CJK Fallback ZH bands and isolates :lang(ja) to Memoh JP Fallback', () => {
    const parseWeightBands = (family: string) =>
      extractFontFaceBlocks(fontsLatinCss)
        .filter((block) => extractDeclarations(block, 'font-family').includes(family))
        .map((block) => {
          const [min = Number.NaN, max = Number.NaN] = (extractDeclarations(block, 'font-weight')[0] ?? '')
            .split(/\s+/)
            .map(Number);
          return { min, max, src: extractDeclarations(block, 'src')[0] ?? '' };
        })
        .toSorted((a, b) => a.min - b.min);

    const findBandIndex = (bands: readonly { readonly min: number; readonly max: number }[], weight: number) =>
      bands.findIndex((band) => weight >= band.min && weight <= band.max);

    const extractWeight = (selector: string): number => {
      const body = extractRuleBodies(tokensCss, selector)[0] ?? '';
      return Number(extractDeclarations(body, 'font-weight')[0] ?? Number.NaN);
    };

    const zhBands = parseWeightBands("'Memoh CJK Fallback ZH'");
    expect(zhBands).toHaveLength(3);

    // Light :lang(zh) normal < medium < semibold/bold must resolve to distinct fallback bands.
    const zhLightNormal = extractWeight(':root:not(.dark):lang(zh) .font-normal');
    const zhLightMedium = extractWeight(':root:not(.dark):lang(zh) .font-medium');
    const zhLightSemibold = extractWeight(':root:not(.dark):lang(zh) .font-semibold');
    const zhLightBold = extractWeight(':root:not(.dark):lang(zh) .font-bold');

    expect(findBandIndex(zhBands, zhLightNormal)).toBe(0);
    expect(findBandIndex(zhBands, zhLightMedium)).toBe(1);
    expect(findBandIndex(zhBands, zhLightSemibold)).toBe(2);
    expect(findBandIndex(zhBands, zhLightBold)).toBe(2);

    // Dark :lang(zh) normal < medium < semibold/bold must also resolve to distinct fallback bands.
    const zhDarkNormal = extractWeight('html.dark:lang(zh) .font-normal');
    const zhDarkMedium = extractWeight('html.dark:lang(zh) .font-medium');
    const zhDarkSemibold = extractWeight('html.dark:lang(zh) .font-semibold');
    const zhDarkBold = extractWeight('html.dark:lang(zh) .font-bold');

    expect(findBandIndex(zhBands, zhDarkNormal)).toBe(0);
    expect(findBandIndex(zhBands, zhDarkMedium)).toBe(1);
    expect(findBandIndex(zhBands, zhDarkSemibold)).toBe(2);
    expect(findBandIndex(zhBands, zhDarkBold)).toBe(2);

    // Windows Microsoft YaHei UI has no intermediate Medium weight, so bands 1 and 2 must select Bold.
    expect(zhBands[0]?.src).toContain("local('Microsoft YaHei UI')");
    expect(zhBands[1]?.src).toContain("local('Microsoft YaHei UI Bold')");
    expect(zhBands[2]?.src).toContain("local('Microsoft YaHei UI Bold')");

    // :lang(ja) uses standard optical weights mapped cleanly across Memoh JP Fallback bands without Simplified Chinese fonts.
    const jpBands = parseWeightBands("'Memoh JP Fallback'");
    expect(jpBands).toHaveLength(3);
    expect(findBandIndex(jpBands, extractWeight(':root:not(.dark) .font-normal'))).toBe(0);
    expect(findBandIndex(jpBands, extractWeight(':root:not(.dark) .font-medium'))).toBe(1);
    expect(findBandIndex(jpBands, extractWeight(':root:not(.dark) .font-semibold'))).toBe(2);
    expect(findBandIndex(jpBands, extractWeight(':root:not(.dark) .font-bold'))).toBe(2);
    for (const band of jpBands) {
      expect(band.src).not.toContain('PingFangSC');
      expect(band.src).not.toContain('Microsoft YaHei');
      expect(band.src).not.toContain('Noto Sans CJK SC');
    }

    const rootSans = extractDeclarations(extractRuleBodies(tokensCss, ':root')[0] ?? '', '--ui-font-sans')[0] ?? '';
    const rootMono = extractDeclarations(extractRuleBodies(tokensCss, ':root')[0] ?? '', '--ui-font-mono')[0] ?? '';
    expect(rootSans).toMatch(/'MiSans',\s*'Memoh CJK Fallback',\s*'PingFang SC'/);
    expect(rootMono).toMatch(/'MiSans',\s*'Memoh CJK Fallback',\s*'PingFang SC'/);

    const zhBody = extractRuleBodies(tokensCss, ':root:lang(zh)')[0] ?? '';
    expect(extractDeclarations(zhBody, '--ui-font-sans')[0] ?? '').toMatch(
      /'MiSans',\s*'Memoh CJK Fallback ZH',\s*'PingFang SC'/,
    );
    expect(extractDeclarations(zhBody, '--ui-font-mono')[0] ?? '').toMatch(
      /'MiSans',\s*'Memoh CJK Fallback ZH',\s*'PingFang SC'/,
    );

    const jaBody = extractRuleBodies(tokensCss, ':root:lang(ja)')[0] ?? '';
    const jaSans = extractDeclarations(jaBody, '--ui-font-sans')[0] ?? '';
    const jaMono = extractDeclarations(jaBody, '--ui-font-mono')[0] ?? '';
    expect(jaSans).toContain("'Memoh JP Fallback'");
    expect(jaMono).toContain("'Memoh JP Fallback'");
    expect(jaSans).not.toContain("'MiSans'");
    expect(jaSans).not.toContain("'Memoh CJK Fallback'");
    expect(jaMono).not.toContain("'MiSans'");
    expect(jaMono).not.toContain("'Memoh CJK Fallback'");
  });

  it('floors desktop modal and top-anchored dialog viewport offsets using shared modal CSS variables and scopes will-change to active transitions', () => {
    const rootBody = extractRuleBodies(tokensCss, ':root')[0] ?? '';
    expect(extractDeclarations(rootBody, '--modal-shell-max-h')).toContain('760px');
    expect(extractDeclarations(rootBody, '--modal-shell-edge-y')).toContain('24px');

    const modalBodies = extractRuleBodies(tokensCss, '.ui-modal-viewport');
    expect(modalBodies.length).toBeGreaterThanOrEqual(2);
    for (const body of modalBodies) {
      const paddingTops = extractDeclarations(body, 'padding-top');
      expect(paddingTops.length).toBeGreaterThanOrEqual(2);
      expect(paddingTops[0]).not.toContain('round(');
      expect(paddingTops.at(-1)).toMatch(/^round\(\s*down,[\s\S]*,\s*1px\s*\)$/);
    }
    const desktopModalBody = modalBodies.at(-1) ?? '';
    expect(desktopModalBody).toContain('var(--modal-shell-max-h)');
    expect(desktopModalBody).toContain('var(--modal-shell-edge-y)');
    expect(desktopModalBody).not.toContain('760px');
    expect(extractDeclarations(desktopModalBody, 'padding-bottom')).toContain(
      'calc(var(--modal-shell-edge-y) + var(--desktop-modal-inset-y, 0px))',
    );

    const dialogTopBodies = extractRuleBodies(tokensCss, '.ui-dialog-viewport-top');
    expect(dialogTopBodies).toHaveLength(1);
    const dialogTopPaddingTops = extractDeclarations(dialogTopBodies[0] ?? '', 'padding-top');
    expect(dialogTopPaddingTops.length).toBeGreaterThanOrEqual(2);
    expect(dialogTopPaddingTops[0]).not.toContain('round(');
    expect(dialogTopPaddingTops.at(-1)).toMatch(/^round\(\s*down,[\s\S]*14vh[\s\S]*,\s*1px\s*\)$/);

    // Resting dialog popups, bottom sheets, and side drawers must not hold permanent will-change layers.
    for (const selector of ['.ui-dialog-popup', '.ui-bottom-sheet', '.ui-side-drawer']) {
      const restingBodies = extractRuleBodies(tokensCss, selector);
      expect(restingBodies.length).toBeGreaterThan(0);
      for (const body of restingBodies) {
        expect(extractDeclarations(body, 'will-change')).toEqual([]);
      }
    }

    const dialogTransitionBodies = extractRuleBodies(
      tokensCss,
      '.ui-dialog-popup:is([data-starting-style], [data-ending-style])',
    );
    expect(dialogTransitionBodies).toHaveLength(1);
    expect(extractDeclarations(dialogTransitionBodies[0] ?? '', 'will-change')).toContain('transform, opacity');
  });
});
