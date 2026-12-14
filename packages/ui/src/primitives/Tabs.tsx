import { Tabs as BaseTabs } from '@base-ui/react/tabs';
import type { ReactNode } from 'react';
import { cn } from './cn';

export interface TabItem<T extends string = string> {
  readonly value: T;
  readonly label: ReactNode;
  readonly disabled?: boolean;
}

export interface SegmentedTabsProps<T extends string = string> {
  readonly value: T;
  readonly onValueChange: (value: T) => void;
  readonly items: readonly TabItem<T>[];
  readonly disabled?: boolean;
  readonly className?: string;
}

export function SegmentedTabs<T extends string = string>({
  value,
  onValueChange,
  items,
  disabled = false,
  className,
}: SegmentedTabsProps<T>) {
  return (
    <BaseTabs.Root
      value={value}
      onValueChange={(next) => {
        if (disabled) return;
        const matched = items.find((item) => item.value === next && !item.disabled);
        if (matched) {
          onValueChange(matched.value);
        }
      }}
      className="inline-flex"
    >
      <BaseTabs.List
        className={cn(
          'inline-flex items-center gap-0.5 rounded-[var(--radius-control)] border border-line bg-segment-track p-0.5',
          disabled && 'opacity-60',
          className,
        )}
      >
        {items.map((item) => {
          const tabDisabled = disabled || Boolean(item.disabled);
          return (
            <BaseTabs.Tab
              key={item.value}
              value={item.value}
              disabled={tabDisabled}
              className={cn(
                'inline-flex h-7 items-center justify-center rounded-[calc(var(--radius-control)-2px)] px-3 text-[12.5px] leading-none font-medium whitespace-nowrap text-segment-label outline-none select-none transition-colors focus-visible:ring-2 focus-visible:ring-accent/40 data-[active]:bg-segment-thumb data-[active]:text-ink data-[active]:ring-1 data-[active]:ring-segment-thumb-border data-[active]:shadow-[var(--segment-thumb-shadow)] data-[active]:focus-visible:ring-2 data-[active]:focus-visible:ring-accent/40 disabled:cursor-not-allowed disabled:opacity-45 data-[disabled]:cursor-not-allowed data-[disabled]:opacity-45',
                tabDisabled
                  ? 'cursor-not-allowed opacity-45'
                  : 'cursor-pointer hover:bg-segment-hover hover:text-segment-label-hover active:bg-segment-press',
              )}
            >
              {item.label}
            </BaseTabs.Tab>
          );
        })}
      </BaseTabs.List>
    </BaseTabs.Root>
  );
}
