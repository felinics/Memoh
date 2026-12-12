import { Tabs as BaseTabs } from '@base-ui/react/tabs';
import type { ReactNode } from 'react';
import { cn } from './cn';

export interface TabItem<T extends string = string> {
  readonly value: T;
  readonly label: ReactNode;
}

export interface SegmentedTabsProps<T extends string = string> {
  readonly value: T;
  readonly onValueChange: (value: T) => void;
  readonly items: readonly TabItem<T>[];
  readonly className?: string;
}

export function SegmentedTabs<T extends string = string>({
  value,
  onValueChange,
  items,
  className,
}: SegmentedTabsProps<T>) {
  return (
    <BaseTabs.Root
      value={value}
      onValueChange={(next) => {
        const matched = items.find((item) => item.value === next);
        if (matched) {
          onValueChange(matched.value);
        }
      }}
      className="inline-flex"
    >
      <BaseTabs.List
        className={cn(
          'inline-flex items-center gap-0.5 rounded-[var(--radius-control)] border border-line bg-segment-track p-0.5',
          className,
        )}
      >
        {items.map((item) => (
          <BaseTabs.Tab
            key={item.value}
            value={item.value}
            className="inline-flex h-7 cursor-pointer items-center justify-center rounded-[calc(var(--radius-control)-2px)] px-3 text-[12.5px] leading-none font-medium whitespace-nowrap text-segment-label outline-none select-none transition-colors hover:bg-segment-hover hover:text-segment-label-hover active:bg-segment-press focus-visible:ring-2 focus-visible:ring-accent/40 data-[active]:bg-segment-thumb data-[active]:text-ink data-[active]:ring-1 data-[active]:ring-segment-thumb-border data-[active]:shadow-[var(--segment-thumb-shadow)] data-[active]:focus-visible:ring-2 data-[active]:focus-visible:ring-accent/40"
          >
            {item.label}
          </BaseTabs.Tab>
        ))}
      </BaseTabs.List>
    </BaseTabs.Root>
  );
}
