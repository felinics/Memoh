import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { dirname, resolve } from 'node:path';

const JS_TS_ID_RE = /\.[cm]?[jt]sx?(?:\?|$)/;

interface AstIdentifierLike {
  readonly type: 'Identifier';
  readonly name: string;
}

interface AstLiteralLike {
  readonly type: 'Literal';
  readonly value: unknown;
}

interface AstImportSpecifierLike {
  readonly type: 'ImportSpecifier';
  readonly imported: AstIdentifierLike | AstLiteralLike;
  readonly local: AstIdentifierLike;
}

interface AstImportDeclarationLike {
  readonly type: 'ImportDeclaration';
  readonly start: number;
  readonly end: number;
  readonly source: AstLiteralLike;
  readonly specifiers: readonly (AstImportSpecifierLike | { readonly type: string })[];
}

interface AstProgramLike {
  readonly body: readonly ({ readonly type: string } | AstImportDeclarationLike)[];
}

interface TransformContextLike {
  parse(input: string): AstProgramLike;
}

export interface DirectIconTransformPlugin {
  readonly name: string;
  transform(this: TransformContextLike, code: string, id: string): { code: string; map: null } | null;
}

function getImportedName(spec: AstImportSpecifierLike): string | null {
  if (spec.imported.type === 'Identifier') return spec.imported.name;
  if (spec.imported.type === 'Literal' && typeof spec.imported.value === 'string') return spec.imported.value;
  return null;
}

function loadLucideIconMap(anchorUrl: string): Map<string, string> {
  const map = new Map<string, string>();
  try {
    const req = createRequire(anchorUrl);
    const pkgDir = dirname(req.resolve('lucide-react/package.json'));
    const barrel = readFileSync(resolve(pkgDir, 'dist/esm/lucide-react.mjs'), 'utf8');
    for (const match of barrel.matchAll(/^export\s+\{([^}]+)\}\s+from\s+["']\.\/icons\/([^"']+)\.mjs["'];$/gm)) {
      const iconFile = match[2];
      if (!iconFile) continue;
      const specifier = `lucide-react/icons/${iconFile}`;
      for (const part of (match[1] ?? '').split(',')) {
        const named = part.trim().match(/^default\s+as\s+(\w+)$/);
        if (named?.[1]) {
          map.set(named[1], specifier);
        }
      }
    }
  } catch {
    // Package layout changed; fall back to the root barrel transparently.
  }
  return map;
}

/**
 * Rewrites named `lucide-react` barrel imports to direct per-icon subpaths after TS stripping
 * using Rollup/Vite's AST parser so isolated Vitest files avoid evaluating 2000+ unused icon modules.
 * Structurally typed to avoid importing `vite` across pnpm workspace boundaries.
 */
export function createDirectLucideIconsPlugin(anchorUrl: string): DirectIconTransformPlugin {
  const iconMap = loadLucideIconMap(anchorUrl);
  return {
    name: 'direct-lucide-icons',
    transform(code, id) {
      if (iconMap.size === 0 || !JS_TS_ID_RE.test(id) || !code.includes('lucide-react') || code.includes('vi.mock')) {
        return null;
      }
      let ast: AstProgramLike;
      try {
        ast = this.parse(code);
      } catch {
        return null;
      }

      const edits: Array<{ start: number; end: number; replacement: string }> = [];
      for (const node of ast.body) {
        if (node.type !== 'ImportDeclaration') continue;
        const decl = node as AstImportDeclarationLike;
        if (decl.source.value !== 'lucide-react' || decl.specifiers.length === 0) continue;
        if (!decl.specifiers.every((spec): spec is AstImportSpecifierLike => spec.type === 'ImportSpecifier')) {
          continue;
        }

        const directLines: string[] = [];
        const fallbackSpecs: string[] = [];
        for (const spec of decl.specifiers) {
          const imported = getImportedName(spec);
          const local = spec.local.name;
          const specifier = imported ? iconMap.get(imported) : undefined;
          if (specifier) {
            directLines.push(`import ${local} from '${specifier}';`);
          } else if (imported) {
            fallbackSpecs.push(imported === local ? imported : `${imported} as ${local}`);
          }
        }
        if (directLines.length === 0) continue;
        if (fallbackSpecs.length > 0) {
          directLines.push(`import { ${fallbackSpecs.join(', ')} } from 'lucide-react';`);
        }
        edits.push({ start: decl.start, end: decl.end, replacement: directLines.join('\n') });
      }

      if (edits.length === 0) return null;
      let rewritten = code;
      for (let i = edits.length - 1; i >= 0; i -= 1) {
        const edit = edits[i];
        if (!edit) continue;
        rewritten = `${rewritten.slice(0, edit.start)}${edit.replacement}${rewritten.slice(edit.end)}`;
      }
      return { code: rewritten, map: null };
    },
  };
}
