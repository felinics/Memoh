import { cn } from './cn';

export type FileSheetKind = 'document' | 'code' | 'sheet';

const CODE_EXTENSIONS = new Set([
  'ts',
  'tsx',
  'js',
  'jsx',
  'mjs',
  'cjs',
  'go',
  'py',
  'rs',
  'java',
  'kt',
  'swift',
  'c',
  'cpp',
  'h',
  'hpp',
  'cs',
  'rb',
  'php',
  'json',
  'jsonc',
  'yaml',
  'yml',
  'toml',
  'xml',
  'html',
  'css',
  'scss',
  'sh',
  'bash',
  'zsh',
  'sql',
  'graphql',
  'proto',
  'dockerfile',
]);

const SHEET_EXTENSIONS = new Set(['csv', 'tsv', 'xlsx', 'xls', 'ods', 'numbers']);

export function resolveFileSheetKind(name?: string, mimeType?: string): FileSheetKind {
  if (mimeType) {
    const lowerMime = mimeType.toLowerCase();
    if (
      lowerMime.includes('spreadsheet') ||
      lowerMime.includes('excel') ||
      lowerMime === 'text/csv' ||
      lowerMime === 'text/tab-separated-values'
    ) {
      return 'sheet';
    }
    if (
      lowerMime.includes('javascript') ||
      lowerMime.includes('typescript') ||
      lowerMime.includes('json') ||
      lowerMime.includes('xml') ||
      lowerMime.includes('yaml') ||
      lowerMime.includes('sql') ||
      lowerMime.includes('x-sh')
    ) {
      return 'code';
    }
  }

  const ext = name?.split('.').pop()?.toLowerCase() ?? '';
  if (SHEET_EXTENSIONS.has(ext)) return 'sheet';
  if (CODE_EXTENSIONS.has(ext)) return 'code';
  return 'document';
}

export interface FileSheetIconProps {
  readonly name?: string;
  readonly mimeType?: string;
  readonly kind?: FileSheetKind;
  readonly className?: string;
}

/**
 * Standalone 34x40px paper-sheet SVG icon rendered directly inside file cards with no outer box.
 * Uses CSS tokens so dark mode renders a borderless sheet with translucent bars and light mode renders a hairline border.
 */
export function FileSheetIcon({ name, mimeType, kind, className }: FileSheetIconProps) {
  const resolvedKind = kind ?? resolveFileSheetKind(name, mimeType);

  return (
    <svg
      data-slot="file-sheet-icon"
      data-kind={resolvedKind}
      viewBox="0 0 36 42"
      fill="none"
      className={cn('h-[40px] w-[34px] shrink-0', className)}
      aria-hidden="true"
    >
      <rect
        x="1"
        y="1"
        width="34"
        height="40"
        rx="7.5"
        fill="var(--file-sheet)"
        stroke="var(--file-sheet-edge)"
        strokeWidth="1.25"
      />
      {resolvedKind === 'sheet' ? (
        <>
          <rect x="7" y="9.5" width="22" height="3.5" rx="1.75" fill="var(--file-sheet-bar-strong)" />
          <rect x="7" y="16" width="9.5" height="3.2" rx="1.6" fill="var(--file-sheet-bar)" />
          <rect x="19.5" y="16" width="9.5" height="3.2" rx="1.6" fill="var(--file-sheet-bar)" />
          <rect x="7" y="22.2" width="9.5" height="3.2" rx="1.6" fill="var(--file-sheet-bar)" />
          <rect x="19.5" y="22.2" width="9.5" height="3.2" rx="1.6" fill="var(--file-sheet-bar)" />
          <rect x="7" y="28.4" width="9.5" height="3.2" rx="1.6" fill="var(--file-sheet-bar)" />
          <rect x="19.5" y="28.4" width="9.5" height="3.2" rx="1.6" fill="var(--file-sheet-bar)" />
        </>
      ) : resolvedKind === 'code' ? (
        <>
          <rect x="7.5" y="10" width="10" height="3.2" rx="1.6" fill="var(--file-sheet-bar-strong)" />
          <rect x="11" y="16.4" width="17.5" height="3.2" rx="1.6" fill="var(--file-sheet-bar)" />
          <rect x="11" y="22.8" width="13.5" height="3.2" rx="1.6" fill="var(--file-sheet-bar)" />
          <rect x="7.5" y="29.2" width="9" height="3.2" rx="1.6" fill="var(--file-sheet-bar)" />
        </>
      ) : (
        <>
          <rect x="7.5" y="10" width="10" height="3.3" rx="1.65" fill="var(--file-sheet-bar-strong)" />
          <rect x="7.5" y="16.4" width="21" height="3.3" rx="1.65" fill="var(--file-sheet-bar)" />
          <rect x="7.5" y="22.8" width="18.5" height="3.3" rx="1.65" fill="var(--file-sheet-bar)" />
          <rect x="7.5" y="29.2" width="12.5" height="3.3" rx="1.65" fill="var(--file-sheet-bar)" />
        </>
      )}
    </svg>
  );
}
