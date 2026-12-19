// Descriptions use the same rhythm for shorthand props and composed RowLabels.
// In a custom, responsive heading only the visible label should contribute height.
export function settingsRowSize(layout: 'standard' | 'summary' | 'responsive' | 'stacked' = 'standard') {
  return [
    'px-3.5 py-2',
    'max-md:min-h-[52px] max-md:px-4 max-md:py-3',
    layout === 'summary' ? 'md:min-h-16 md:py-2.5' : 'md:min-h-14',
    layout === 'stacked' && 'md:py-3.5',
    layout === 'standard' && 'md:has-[.settings-row-caption]:min-h-[72px] md:has-[.settings-row-caption]:py-3.5',
    layout === 'responsive' && 'md:[&_.settings-row-caption]:min-h-14 md:[&_.settings-row-caption]:py-1.5',
  ];
}

export const settingsRowDivider =
  'settings-row-divider pointer-events-none absolute top-0 right-3.5 h-px bg-line [[data-settings-divider=false]+_&]:hidden';
