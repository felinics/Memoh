import { Tabs as BaseTabs } from '@base-ui/react/tabs'
import { createContext, useContext, type ReactNode, type Ref } from 'react'
import { cn } from './cn'

export type TabsVariant = 'underline' | 'pill'

const TabsListVariantContext = createContext<TabsVariant>('underline')

export interface TabsProps extends Omit<BaseTabs.Root.Props, 'className'> {
  readonly className?: string
  readonly ref?: Ref<HTMLDivElement>
}

export function Tabs({ className, ref, ...rest }: TabsProps) {
  return <BaseTabs.Root ref={ref} className={cn('flex flex-col', className)} {...rest} />
}

export interface TabsListProps extends Omit<BaseTabs.List.Props, 'className' | 'children'> {
  /** `'underline'` renders a full-width nav rail with sliding bottom bar; `'pill'` renders an enclosed segmented track. */
  readonly variant?: TabsVariant
  readonly className?: string
  readonly children: ReactNode
  readonly ref?: Ref<HTMLDivElement>
}

export function TabsList({
  variant = 'underline',
  className,
  children,
  ref,
  ...rest
}: TabsListProps) {
  return (
    <TabsListVariantContext.Provider value={variant}>
      <BaseTabs.List
        ref={ref}
        data-slot="tabs-list"
        data-variant={variant}
        className={cn(
          'relative inline-flex items-center select-none',
          variant === 'pill'
            ? 'w-fit gap-0.5 rounded-full bg-segment-track p-0.5'
            : 'w-full justify-start gap-5 border-b border-line',
          className,
        )}
        {...rest}
      >
        {children}
        <BaseTabs.Indicator
          data-slot="tabs-indicator"
          style={
            variant === 'pill'
              ? {
                  translate: 'var(--active-tab-left) var(--active-tab-top)',
                  width: 'var(--active-tab-width)',
                  height: 'var(--active-tab-height)',
                }
              : {
                  translate: 'var(--active-tab-left) 0',
                  width: 'var(--active-tab-width)',
                }
          }
          className={cn(
            'ui-tabs-indicator pointer-events-none absolute left-0',
            variant === 'pill'
              ? 'top-0 z-0 rounded-full border border-segment-thumb-border bg-segment-thumb shadow-[var(--segment-thumb-shadow)]'
              : 'bottom-[-1px] h-[2px] rounded-full bg-ink',
          )}
        />
      </BaseTabs.List>
    </TabsListVariantContext.Provider>
  )
}

export interface TabsTriggerProps extends Omit<BaseTabs.Tab.Props, 'className' | 'children'> {
  readonly className?: string
  readonly children: ReactNode
  readonly ref?: Ref<HTMLButtonElement>
}

export function TabsTrigger({ className, children, ref, ...rest }: TabsTriggerProps) {
  const variant = useContext(TabsListVariantContext)

  return (
    <BaseTabs.Tab
      ref={ref}
      data-slot="tabs-trigger"
      className={cn(
        'relative z-[1] inline-flex shrink-0 items-center justify-center gap-1.5 whitespace-nowrap outline-none select-none disabled:pointer-events-none disabled:opacity-40 data-[disabled]:pointer-events-none data-[disabled]:opacity-40 [&_svg]:pointer-events-none [&_svg]:shrink-0',
        variant === 'pill'
          ? 'h-7 rounded-full px-3 text-[13.5px] leading-5 font-[450] tracking-[-0.16px] text-segment-label hover:text-segment-label-hover data-[active]:text-ink focus-visible:shadow-[0_0_0_2px_var(--segment-track),0_0_0_4px_var(--accent)]'
          : '-mb-px h-9 px-0.5 text-[13.5px] leading-5 font-medium text-ink-3 hover:text-ink data-[active]:text-ink focus-visible:rounded-sm focus-visible:ring-2 focus-visible:ring-accent',
        className,
      )}
      {...rest}
    >
      {children}
    </BaseTabs.Tab>
  )
}

export interface TabsContentProps extends Omit<BaseTabs.Panel.Props, 'className' | 'children'> {
  readonly className?: string
  readonly children?: ReactNode
  readonly ref?: Ref<HTMLDivElement>
}

export function TabsContent({ className, children, ref, ...rest }: TabsContentProps) {
  return (
    <BaseTabs.Panel
      ref={ref}
      data-slot="tabs-content"
      className={cn('outline-none', className)}
      {...rest}
    >
      {children}
    </BaseTabs.Panel>
  )
}
