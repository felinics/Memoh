import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { createRef } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { Avatar } from './Avatar';
import { Badge } from './Badge';
import { Button } from './Button';
import { CalloutBanner } from './CalloutBanner';
import { Checkbox } from './Checkbox';
import { EmptyState } from './EmptyState';
import { BorderlessFields } from './field-surface';
import { FieldStack } from './FieldStack';
import { returnFocusOnKeyboard } from './focus';
import { GroupedCard } from './GroupedCard';
import { InlineCopyText } from './InlineCopyText';
import { Input, Textarea } from './Input';
import { InputOTP } from './InputOTP';
import { Menu, MenuContent, MenuItem, MenuSubmenu, MenuSubmenuContent, MenuSubmenuTrigger } from './Menu';
import { NumberField } from './NumberField';
import { Popover, PopoverContent, PopoverTrigger } from './Popover';
import { SecretInput } from './SecretInput';
import { Select, selectQuietTriggerClass } from './Select';
import { Separator } from './Separator';
import { Skeleton } from './Skeleton';
import { SurfaceCard } from './SurfaceCard';
import { Switch, SwitchTrack } from './Switch';
import { SegmentedTabs } from './Tabs';
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from './Tooltip';
import { DEFAULT_UI_LABELS, UiLabelsProvider } from './ui-labels';

describe('Stage 2 @memoh/ui primitives', () => {
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  describe('Avatar', () => {
    it('renders two-letter initials from display name and falls back when image fails to load', () => {
      const { rerender } = render(<Avatar name="Ada Lovelace" size="lg" />);
      const fallbackAvatar = screen.getByRole('img', { name: 'Ada Lovelace' });
      expect(fallbackAvatar.textContent).toBe('AL');

      rerender(<Avatar name="Grace Hopper" src="https://example.test/avatar.png" />);
      const img = screen.getByRole('img', { name: 'Grace Hopper' });
      expect(img.tagName).toBe('IMG');

      fireEvent.error(img);
      const recovered = screen.getByRole('img', { name: 'Grace Hopper' });
      expect(recovered.tagName).toBe('SPAN');
      expect(recovered.textContent).toBe('GH');
    });

    it('renders question mark when name and src are missing', () => {
      const { container } = render(<Avatar size="xs" />);
      expect(container.querySelector('[data-slot="avatar"]')?.textContent).toBe('?');
    });

    it('extracts email local-part initial and falls back to question mark for punctuation-only names', () => {
      const { rerender, container } = render(<Avatar name="b@b.com" />);
      expect(screen.getByRole('img', { name: 'b@b.com' }).textContent).toBe('B');

      rerender(<Avatar name="---" />);
      expect(container.querySelector('[data-slot="avatar"]')?.textContent).toBe('?');
    });
  });

  describe('FieldStack', () => {
    it('renders label, required indicator, description, hint, and FieldError alert', () => {
      render(
        <FieldStack
          label="Email address"
          htmlFor="email-field"
          description="Used for sign-in and account recovery."
          hint="Use your work email."
          error="Please enter a valid email."
          errorId="email-field-error"
          required
        >
          <Input id="email-field" aria-invalid="true" aria-describedby="email-field-error" />
        </FieldStack>,
      );

      expect(screen.getByLabelText('Email address')).toBeTruthy();
      expect(screen.getByText('Used for sign-in and account recovery.')).toBeTruthy();
      expect(screen.getByText('Use your work email.')).toBeTruthy();

      const alert = screen.getByRole('alert');
      expect(alert.id).toBe('email-field-error');
      expect(alert.textContent).toBe('Please enter a valid email.');
    });
  });

  describe('SecretInput', () => {
    it('toggles visibility using localized UiLabelsProvider labels and forwards React 19 ref', () => {
      const inputRef = createRef<HTMLInputElement>();

      render(
        <UiLabelsProvider labels={{ showSecret: 'Reveal password', hideSecret: 'Mask password' }}>
          <SecretInput ref={inputRef} aria-label="Password" defaultValue="s3cr3t!" aria-invalid="true" />
        </UiLabelsProvider>,
      );

      expect(inputRef.current).toBeInstanceOf(HTMLInputElement);
      expect(inputRef.current?.type).toBe('password');
      expect(inputRef.current?.getAttribute('aria-invalid')).toBe('true');

      const showButton = screen.getByRole('button', { name: 'Reveal password' });
      expect(showButton.getAttribute('aria-pressed')).toBe('false');

      fireEvent.click(showButton);
      expect(inputRef.current?.type).toBe('text');
      const hideButton = screen.getByRole('button', { name: 'Mask password' });
      expect(hideButton.getAttribute('aria-pressed')).toBe('true');

      fireEvent.click(hideButton);
      expect(inputRef.current?.type).toBe('password');
    });

    it('lets explicit showLabel and hideLabel props override provider defaults', () => {
      render(
        <UiLabelsProvider labels={{ showSecret: 'Provider show', hideSecret: 'Provider hide' }}>
          <SecretInput aria-label="Token" showLabel="Show token" hideLabel="Hide token" />
        </UiLabelsProvider>,
      );

      const toggle = screen.getByRole('button', { name: 'Show token' });
      fireEvent.click(toggle);
      expect(screen.getByRole('button', { name: 'Hide token' })).toBeTruthy();
    });
  });

  describe('InputOTP', () => {
    it('renders 6 numeric slots with one-time-code autocomplete on slot 0 and supports paste, backspace, and arrow navigation', async () => {
      const user = userEvent.setup();
      const onChange = vi.fn<(value: string) => void>();
      const onComplete = vi.fn<(value: string) => void>();

      render(<InputOTP maxLength={6} onChange={onChange} onComplete={onComplete} aria-invalid="true" />);

      const slots = screen.getAllByRole('textbox');
      expect(slots).toHaveLength(6);
      expect(slots[0]?.getAttribute('aria-invalid')).toBe('true');
      expect(slots[0]?.getAttribute('inputmode')).toBe('numeric');
      expect(slots[0]?.getAttribute('autocomplete')).toBe('one-time-code');
      expect(slots[1]?.getAttribute('inputmode')).toBe('numeric');
      expect(slots[1]?.getAttribute('autocomplete')).toBe('off');

      await user.click(slots[0]);
      await user.paste('123456');

      await waitFor(() => {
        expect(onComplete).toHaveBeenCalledWith('123456');
      });
      expect(onChange).toHaveBeenLastCalledWith('123456');

      await user.keyboard('{Backspace}');
      expect(onChange).toHaveBeenLastCalledWith('12345');

      await user.keyboard('{ArrowLeft}');
      expect(document.activeElement).toBe(slots[3]);
    });

    it('renders separatorAfter groups and omits numeric inputMode for alphanumeric codes', () => {
      const { container } = render(<InputOTP length={6} separatorAfter={3} validationType="alphanumeric" />);

      const groups = container.querySelectorAll('[data-slot="input-otp-group"]');
      const separator = container.querySelector('[data-slot="input-otp-separator"]');
      const slots = screen.getAllByRole('textbox');

      expect(groups).toHaveLength(2);
      expect(separator).toBeTruthy();
      expect(slots).toHaveLength(6);
      expect(slots[0]?.getAttribute('autocomplete')).toBe('one-time-code');
      expect(slots[3]?.getAttribute('autocomplete')).toBe('off');
      expect(slots[0]?.getAttribute('inputmode')).toBeNull();
    });
  });

  describe('NumberField', () => {
    it('renders prefix/suffix, forwards input ref, and updates value via steppers', () => {
      const inputRef = createRef<HTMLInputElement>();
      const onValueChange = vi.fn<(value: number | null) => void>();

      render(
        <NumberField
          ref={inputRef}
          aria-label="Top-up amount"
          prefix="$"
          suffix="USD"
          defaultValue={10}
          min={5}
          max={100}
          step={5}
          onValueChange={onValueChange}
        />,
      );

      expect(inputRef.current).toBeInstanceOf(HTMLInputElement);
      expect(screen.getByText('$')).toBeTruthy();
      expect(screen.getByText('USD')).toBeTruthy();

      const buttons = screen.getAllByRole('button');
      expect(buttons).toHaveLength(2);
      fireEvent.click(buttons[1]);
      expect(onValueChange).toHaveBeenCalledWith(15);
    });
  });

  describe('Tooltip', () => {
    it('renders composable TooltipProvider + Tooltip + TooltipTrigger + TooltipContent on open', async () => {
      render(
        <TooltipProvider delay={0}>
          <Tooltip defaultOpen>
            <TooltipTrigger render={<button type="button">Hover target</button>} />
            <TooltipContent>Helpful explanation</TooltipContent>
          </Tooltip>
        </TooltipProvider>,
      );

      expect(await screen.findByText('Helpful explanation')).toBeTruthy();
    });

    it('supports shorthand Tooltip with label and shortcut', async () => {
      render(
        <TooltipProvider delay={0}>
          <Tooltip defaultOpen label="Open settings" shortcut="Ctrl+,">
            <button type="button">Settings</button>
          </Tooltip>
        </TooltipProvider>,
      );

      expect(await screen.findByText('Open settings')).toBeTruthy();
      expect(screen.getByText('Ctrl+,')).toBeTruthy();
    });
  });

  describe('Popover, Separator, and Skeleton', () => {
    it('opens PopoverContent when PopoverTrigger is clicked', async () => {
      render(
        <Popover>
          <PopoverTrigger render={<button type="button">More info</button>} />
          <PopoverContent>Popover body text</PopoverContent>
        </Popover>,
      );

      fireEvent.click(screen.getByRole('button', { name: 'More info' }));
      expect(await screen.findByText('Popover body text')).toBeTruthy();
    });

    it('renders Separator and Skeleton slots with expected defaults', () => {
      const { container } = render(
        <>
          <Separator orientation="horizontal" />
          <Skeleton className="h-4 w-24" />
        </>,
      );

      expect(screen.getByRole('separator')).toBeTruthy();
      const skeleton = container.querySelector('[data-slot="skeleton"]');
      expect(skeleton?.getAttribute('aria-hidden')).toBe('true');
      expect(DEFAULT_UI_LABELS.searchPlaceholder).toBe('Search');
      expect(DEFAULT_UI_LABELS.emptySearch).toBe('No results.');
      expect(DEFAULT_UI_LABELS.back).toBe('Back');
      expect(DEFAULT_UI_LABELS.clear).toBe('Clear');
    });
  });

  describe('SegmentedTabs', () => {
    it('renders borderless full-pill track with sliding thumb indicator, size/fullWidth variants, and tab selection', async () => {
      const user = userEvent.setup();
      const onValueChange = vi.fn<(value: 'system' | 'light' | 'dark') => void>();
      const items = [
        { value: 'system', label: 'System' },
        { value: 'light', label: 'Light' },
        { value: 'dark', label: 'Dark' },
      ] as const;

      const { container, rerender } = render(
        <SegmentedTabs value="light" onValueChange={onValueChange} items={items} size="lg" fullWidth />,
      );

      const root = container.firstElementChild;
      expect(root?.className).toContain('w-full');

      const tablist = screen.getByRole('tablist');
      expect(tablist.className).toContain('rounded-full');
      expect(tablist.className).toContain('bg-segment-track');
      expect(tablist.className).not.toContain('border-line');
      expect(tablist.className).toContain('grid');
      expect(tablist.className).toContain('w-full');

      const thumb = container.querySelector<HTMLElement>('[data-slot="segmented-thumb"]');
      expect(thumb).toBeTruthy();
      expect(thumb?.className).toContain('rounded-full');
      expect(thumb?.className).toContain('bg-segment-thumb');
      expect(thumb?.className).toContain('duration-[250ms,250ms,160ms]');
      expect(thumb?.className).toContain('motion-reduce:transition-none');
      expect(thumb?.style.opacity).toBe('1');

      const systemTab = screen.getByRole('tab', { name: 'System' });
      const lightTab = screen.getByRole('tab', { name: 'Light' });
      const darkTab = screen.getByRole('tab', { name: 'Dark' });

      expect(lightTab.hasAttribute('data-active')).toBe(true);
      expect(lightTab.getAttribute('aria-selected')).toBe('true');
      expect(lightTab.className).toContain('h-8');
      expect(lightTab.className).toContain('font-[450]');
      expect(systemTab.hasAttribute('data-active')).toBe(false);
      expect(darkTab.hasAttribute('data-active')).toBe(false);

      await user.click(darkTab);
      expect(onValueChange).toHaveBeenCalledWith('dark');

      rerender(<SegmentedTabs value="dark" onValueChange={onValueChange} items={items} size="sm" />);
      expect(darkTab.hasAttribute('data-active')).toBe(true);
      expect(darkTab.getAttribute('aria-selected')).toBe('true');
      expect(darkTab.className).toContain('h-6');
      expect(darkTab.className).toContain('leading-4');
      expect(lightTab.hasAttribute('data-active')).toBe(false);
    });

    it('degrades safely when ResizeObserver is unavailable and respects prefers-reduced-motion', () => {
      const originalResizeObserver = globalThis.ResizeObserver;
      Object.defineProperty(globalThis, 'ResizeObserver', {
        configurable: true,
        writable: true,
        value: undefined,
      });
      const matchMediaSpy = vi.spyOn(window, 'matchMedia').mockImplementation(
        (query: string) =>
          ({
            matches: query === '(prefers-reduced-motion: reduce)',
            media: query,
            onchange: null,
            addListener: () => {},
            removeListener: () => {},
            addEventListener: () => {},
            removeEventListener: () => {},
            dispatchEvent: () => false,
          }) as MediaQueryList,
      );

      try {
        const { container } = render(
          <SegmentedTabs
            value="a"
            onValueChange={() => {}}
            items={[
              { value: 'a', label: 'First' },
              { value: 'b', label: 'Second' },
            ]}
          />,
        );
        const thumb = container.querySelector<HTMLElement>('[data-slot="segmented-thumb"]');
        expect(thumb?.style.transition).toBe('none');
      } finally {
        matchMediaSpy.mockRestore();
        Object.defineProperty(globalThis, 'ResizeObserver', {
          configurable: true,
          writable: true,
          value: originalResizeObserver,
        });
      }
    });

    it('renders explicit disabled visuals and blocks clicks when disabled', async () => {
      const user = userEvent.setup();
      const onValueChange = vi.fn<(value: 'a' | 'b') => void>();
      render(
        <SegmentedTabs
          value="a"
          disabled
          onValueChange={onValueChange}
          items={[
            { value: 'a', label: 'Tab A' },
            { value: 'b', label: 'Tab B' },
          ]}
        />,
      );

      const tabB = screen.getByRole('tab', { name: 'Tab B' });
      expect(tabB.hasAttribute('data-disabled')).toBe(true);
      expect(tabB.className).toContain('cursor-not-allowed');
      expect(tabB.className).toContain('opacity-45');

      await user.click(tabB);
      expect(onValueChange).not.toHaveBeenCalled();
    });
  });

  describe('Select (Base UI popover)', () => {
    it('opens custom popover listbox and emits clean string value on selection without native select', async () => {
      const user = userEvent.setup();
      const onValueChange = vi.fn<(value: string) => void>();

      const { container } = render(
        <Select
          aria-label="Language"
          variant="quiet"
          value="en-US"
          onValueChange={onValueChange}
          options={[
            { value: 'en-US', label: 'English' },
            { value: 'zh-CN', label: 'Chinese' },
            { value: 'ja-JP', label: 'Japanese', disabled: true },
          ]}
        />,
      );

      expect(container.querySelector('select')).toBeNull();
      const trigger = screen.getByRole('combobox', { name: 'Language' });
      expect(trigger.getAttribute('data-slot')).toBe('select');
      expect(trigger.getAttribute('data-variant')).toBe('quiet');
      expect(trigger.className).toContain('h-7');
      expect(trigger.className).toContain('leading-5');
      expect(trigger.className).toContain('rounded-full');
      expect(trigger.className).toContain('hover:bg-hover');
      expect(trigger.textContent).toContain('English');

      await user.click(trigger);

      const chineseOption = await screen.findByRole('option', { name: 'Chinese' });
      const japaneseOption = screen.getByRole('option', { name: 'Japanese' });
      expect(japaneseOption.hasAttribute('data-disabled')).toBe(true);

      await user.click(chineseOption);
      expect(onValueChange).toHaveBeenCalledTimes(1);
      expect(onValueChange).toHaveBeenCalledWith('zh-CN');
    });

    it('defaults to quiet pill trigger, exports selectQuietTriggerClass, and renders field variant with control radius and invalid state', () => {
      expect(selectQuietTriggerClass).toContain('rounded-full');
      expect(selectQuietTriggerClass).toContain('h-7');
      expect(selectQuietTriggerClass).toContain('leading-5');

      render(
        <>
          <Select aria-label="Filter" value="all" onValueChange={() => {}} options={[{ value: 'all', label: 'All' }]} />
          <Select
            variant="field"
            aria-label="Team"
            aria-invalid="true"
            placeholder="Select a team"
            value=""
            onValueChange={() => {}}
            options={[{ value: 'team_1', label: 'Core' }]}
          />
        </>,
      );

      const defaultTrigger = screen.getByRole('combobox', { name: 'Filter' });
      expect(defaultTrigger.getAttribute('data-variant')).toBe('quiet');
      expect(defaultTrigger.className).toContain('rounded-full');

      const trigger = screen.getByRole('combobox', { name: 'Team' });
      expect(trigger.getAttribute('data-variant')).toBe('field');
      expect(trigger.textContent).toContain('Select a team');
      expect(trigger.className).toContain('rounded-control');
      expect(trigger.className).not.toContain('max-md:rounded-full');
      expect(trigger.className).not.toContain('max-md:px-4');
      expect(trigger.className).toContain('leading-5');
      expect(trigger.className).toContain('max-md:leading-6');
      expect(trigger.className).toContain('border-danger');
      expect(trigger.querySelector('[data-placeholder]')).toBeTruthy();
    });
  });

  describe('Switch, SwitchTrack, and Checkbox affordances', () => {
    it('renders 1.5 Switch dimensions (h-5 w-8), thumb shadow, 110ms token, and disabled affordances', async () => {
      const user = userEvent.setup();
      const onCheckedChange = vi.fn<(checked: boolean) => void>();
      const { container } = render(
        <>
          <Switch checked disabled ariaLabel="Required alerts" onCheckedChange={onCheckedChange} />
          <SwitchTrack checked />
        </>,
      );

      const sw = screen.getByRole('switch', { name: 'Required alerts' });
      expect(sw.hasAttribute('data-disabled')).toBe(true);
      expect(sw.getAttribute('aria-disabled')).toBe('true');
      expect(sw.className).toContain('h-5');
      expect(sw.className).toContain('w-8');
      expect(sw.className).toContain('data-[disabled]:cursor-not-allowed');
      expect(sw.className).toContain('data-[disabled]:opacity-45');
      expect(sw.className).toContain('cursor-not-allowed');
      expect(sw.className).not.toContain('cursor-pointer');

      const thumb = sw.firstElementChild;
      expect(thumb?.className).toContain('size-4');
      expect(thumb?.className).toContain('shadow-[var(--switch-thumb-shadow)]');
      expect(thumb?.className).toContain('duration-[var(--switch-dur)]');
      expect(thumb?.className).toContain('translate-x-3');

      const track = container.querySelector('[data-slot="switch-track"]');
      expect(track?.className).toContain('h-5');
      expect(track?.className).toContain('w-8');

      await user.click(sw);
      expect(onCheckedChange).not.toHaveBeenCalled();
    });

    it('applies data-disabled cursor and opacity classes to Checkbox and blocks toggling', async () => {
      const user = userEvent.setup();
      const onCheckedChange = vi.fn<(checked: boolean) => void>();
      render(<Checkbox checked disabled ariaLabel="Locked scope" onCheckedChange={onCheckedChange} />);

      const cb = screen.getByRole('checkbox', { name: 'Locked scope' });
      expect(cb.hasAttribute('data-disabled')).toBe(true);
      expect(cb.getAttribute('aria-disabled')).toBe('true');
      expect(cb.className).toContain('data-[disabled]:cursor-not-allowed');
      expect(cb.className).toContain('data-[disabled]:opacity-45');
      expect(cb.className).toContain('cursor-not-allowed');
      expect(cb.className).not.toContain('cursor-pointer');

      await user.click(cb);
      expect(onCheckedChange).not.toHaveBeenCalled();
    });
  });

  describe('Badge', () => {
    it('renders borderless neutral badge by default and supports surface, status tones, and sm size', () => {
      render(
        <>
          <Badge>Default</Badge>
          <Badge tone="surface" size="sm">
            Surface
          </Badge>
          <Badge tone="ok">Active</Badge>
        </>,
      );

      const neutral = screen.getByText('Default');
      expect(neutral.className).toContain('bg-selected');
      expect(neutral.className).toContain('text-ink-2');
      expect(neutral.className).toContain('h-5');
      expect(neutral.className).toContain('px-1.5');
      expect(neutral.className).toContain('text-[11px]');
      expect(neutral.className).not.toContain('border-card-border');

      const surface = screen.getByText('Surface');
      expect(surface.className).toContain('border-card-border');
      expect(surface.className).toContain('bg-surface');
      expect(surface.className).toContain('h-6');

      const ok = screen.getByText('Active');
      expect(ok.className).toContain('bg-status-ok/14');
      expect(ok.className).toContain('text-status-ok');
    });
  });

  describe('Menu and MenuSubmenu', () => {
    it('applies concentric menu-pad, 34px/14px items, hover-soft highlight, icon ink/90, and keyboard-only focus return', async () => {
      render(
        <Menu open>
          <MenuContent>
            <MenuItem icon={<span data-testid="rename-icon">*</span>}>Rename</MenuItem>
            <MenuItem danger>Delete</MenuItem>
            <MenuItem disabled>Archive</MenuItem>
          </MenuContent>
        </Menu>,
      );

      const rename = await screen.findByRole('menuitem', { name: /Rename/ });
      const popup = rename.closest('[role="menu"]');
      expect(popup?.className).toContain('p-[var(--menu-pad)]');
      expect(popup?.className).toContain('menu-panel');
      expect(rename.className).toContain('h-[34px]');
      expect(rename.className).toContain('text-[14px]');
      expect(rename.className).toContain('leading-5');
      expect(rename.className).toContain('data-[highlighted]:bg-hover-soft');
      expect(rename.className).toContain('[&:active:not([data-disabled])]:bg-press');
      expect(screen.getByTestId('rename-icon').parentElement?.className).toContain('text-ink/90');

      const remove = screen.getByRole('menuitem', { name: 'Delete' });
      expect(remove.className).toContain('[&:active:not([data-disabled])]:bg-danger/20');
      expect(remove.className).not.toContain(':bg-press');

      const archive = screen.getByRole('menuitem', { name: 'Archive' });
      expect(archive.hasAttribute('data-disabled')).toBe(true);
      expect(archive.className).toContain('data-[disabled]:pointer-events-none');
      expect(archive.className).toContain('data-[disabled]:opacity-45');

      expect(returnFocusOnKeyboard('keyboard')).toBe(true);
      expect(returnFocusOnKeyboard('mouse')).toBe(false);
      expect(returnFocusOnKeyboard('touch')).toBe(false);
    });

    it('applies identical 1.5 metrics to MenuSubmenuTrigger and MenuSubmenuContent', async () => {
      const user = userEvent.setup();
      const onSelect = vi.fn<() => void>();

      render(
        <Menu open>
          <MenuContent>
            <MenuSubmenu>
              <MenuSubmenuTrigger icon={<span data-testid="ws-icon">#</span>}>Workspaces</MenuSubmenuTrigger>
              <MenuSubmenuContent className="max-h-72 w-64 overflow-y-auto">
                <MenuItem onClick={onSelect}>Beta Lab</MenuItem>
              </MenuSubmenuContent>
            </MenuSubmenu>
          </MenuContent>
        </Menu>,
      );

      const submenuTrigger = await screen.findByRole('menuitem', { name: /Workspaces/ });
      expect(submenuTrigger.querySelector('svg')).toBeTruthy();
      expect(submenuTrigger.className).toContain('h-[34px]');
      expect(submenuTrigger.className).toContain('text-[14px]');
      expect(submenuTrigger.className).toContain('data-[highlighted]:bg-hover-soft');
      expect(submenuTrigger.className).toContain('data-[popup-open]:bg-hover-soft');
      expect(screen.getByTestId('ws-icon').parentElement?.className).toContain('text-ink/90');

      await user.click(submenuTrigger);
      const nestedItem = await screen.findByRole('menuitem', { name: 'Beta Lab' });
      const submenuPopup = nestedItem.closest('[role="menu"]');
      expect(submenuPopup?.className).toContain('p-[var(--menu-pad)]');
      expect(submenuPopup?.className).toContain('max-h-72');
      expect(submenuPopup?.className).toContain('overflow-y-auto');

      await user.click(nestedItem);
      expect(onSelect).toHaveBeenCalledTimes(1);
    });
  });

  describe('Button 1.5 shape, surface, sizing, and focus ring', () => {
    it('defaults to pill shape, uses secondary token surface, font-[450], 1.5 sizes, and ring-offset-2 focus ring', () => {
      render(
        <>
          <Button>Cancel</Button>
          <Button variant="primary" size="lg">
            Save
          </Button>
          <Button variant="danger" shape="rounded" size="sm" disabled>
            Delete
          </Button>
          <Button size="xs">Compact</Button>
        </>,
      );

      const secondaryBtn = screen.getByRole('button', { name: 'Cancel' });
      expect(secondaryBtn.className).toContain('rounded-full');
      expect(secondaryBtn.className).toContain('font-[450]');
      expect(secondaryBtn.className).toContain('bg-[color:var(--secondary-btn-bg,var(--raised))]');
      expect(secondaryBtn.className).toContain('px-4.5');
      expect(secondaryBtn.className).toContain('text-[14px]');
      expect(secondaryBtn.className).toContain('leading-5');
      expect(secondaryBtn.className).toContain('focus-visible:ring-offset-2');
      expect(secondaryBtn.className).toContain('focus-visible:ring-offset-page');

      const saveBtn = screen.getByRole('button', { name: 'Save' });
      expect(saveBtn.className).toContain('rounded-full');
      expect(saveBtn.className).toContain('px-5');
      expect(saveBtn.className).toContain('text-[14.5px]');
      expect(saveBtn.className).toContain('leading-5');
      expect(saveBtn.className).toContain('hover:bg-action-hover');
      expect(saveBtn.className).toContain('active:bg-action-press');
      expect(saveBtn.className).toContain('disabled:pointer-events-none');
      expect(saveBtn.className).toContain('data-[disabled]:opacity-40');

      const deleteBtn = screen.getByRole('button', { name: 'Delete' });
      expect(deleteBtn.className).toContain('rounded-control');
      expect(deleteBtn.className).toContain('px-3.5');
      expect(deleteBtn.className).toContain('text-[13.5px]');
      expect(deleteBtn.className).toContain('leading-5');
      expect(deleteBtn.className).toContain('hover:bg-action-hover');
      expect(deleteBtn.className).toContain('active:bg-action-press');
      expect(deleteBtn.hasAttribute('disabled')).toBe(true);

      const compactBtn = screen.getByRole('button', { name: 'Compact' });
      expect(compactBtn.className).toContain('h-7');
      expect(compactBtn.className).toContain('text-[12.5px]');
      expect(compactBtn.className).toContain('leading-4');
    });
  });

  describe('CalloutBanner', () => {
    it('renders neutral surface cards across all tones with solid icons for warning/danger/ok and none for info/neutral', () => {
      const { container } = render(
        <>
          <CalloutBanner tone="neutral">Neutral notice</CalloutBanner>
          <CalloutBanner tone="info">Informational notice</CalloutBanner>
          <CalloutBanner tone="ok">Action succeeded</CalloutBanner>
          <CalloutBanner tone="warning" data-test-banner="warn">
            Check configuration
          </CalloutBanner>
          <CalloutBanner tone="danger">Request failed</CalloutBanner>
        </>,
      );

      const banners = container.querySelectorAll('[data-slot="callout-banner"]');
      expect(banners).toHaveLength(5);

      for (const banner of banners) {
        expect(banner.className).toContain('border-card-border');
        expect(banner.className).toContain('bg-surface');
        expect(banner.className).toContain('text-ink');
        expect(banner.className).not.toContain('bg-danger/8');
        expect(banner.className).not.toContain('bg-status-warning/10');
        expect(banner.className).toContain('py-3');
        expect(banner.className).toContain('items-center');
      }

      expect(banners[0]?.querySelector('svg')).toBeNull();
      expect(banners[0]?.getAttribute('role')).toBe('status');

      expect(banners[1]?.querySelector('svg')).toBeNull();
      expect(banners[1]?.getAttribute('role')).toBe('status');

      expect(banners[2]?.querySelector('svg')?.getAttribute('class')).toContain('text-status-ok');
      expect(banners[2]?.getAttribute('role')).toBe('status');

      expect(banners[3]?.querySelector('svg')?.getAttribute('class')).toContain('text-status-warning');
      expect(banners[3]?.getAttribute('role')).toBe('status');
      expect(banners[3]?.getAttribute('data-test-banner')).toBe('warn');

      expect(banners[4]?.querySelector('svg')?.getAttribute('class')).toContain('text-danger');
      expect(banners[4]?.getAttribute('role')).toBe('alert');
    });

    it('switches to multi-line top alignment when title+body or details are provided, and supports clickable mode', () => {
      const onClick = vi.fn<() => void>();
      const { container } = render(
        <>
          <CalloutBanner
            tone="danger"
            title="Sync failed"
            description="Could not reach upstream server."
            details={<span>req_123</span>}
          />
          <CalloutBanner tone="warning" title="Review required" onClick={onClick} />
        </>,
      );

      const alertBanner = screen.getByRole('alert');
      expect(alertBanner.className).toContain('py-3.5');
      expect(alertBanner.className).toContain('items-start');
      expect(alertBanner.textContent).toContain('req_123');

      const clickBanner = screen.getByRole('button', { name: /Review required/i });
      expect(clickBanner.getAttribute('data-slot')).toBe('callout-banner');
      expect(clickBanner.className).toContain('hover:bg-hover-layer');
      expect(clickBanner.className).toContain('active:bg-press-layer');
      expect(clickBanner.className).toContain('py-3');
      fireEvent.click(clickBanner);
      expect(onClick).toHaveBeenCalledTimes(1);

      expect(container.querySelectorAll('[data-slot="callout-banner"]')).toHaveLength(2);
    });
  });

  describe('InlineCopyText', () => {
    it('copies value on click, reveals copied state with aria-live announcement, and uses UiLabelsProvider defaults', async () => {
      const writeText = vi.fn<(text: string) => Promise<void>>().mockResolvedValue(undefined);
      Object.defineProperty(navigator, 'clipboard', {
        configurable: true,
        value: { writeText },
      });
      const onCopyResult = vi.fn<(copied: boolean) => void>();

      render(
        <UiLabelsProvider labels={{ copy: 'Copy ID', copied: 'ID copied' }}>
          <InlineCopyText value="req_abc_123" onCopyResult={onCopyResult}>
            req_abc_123
          </InlineCopyText>
        </UiLabelsProvider>,
      );

      const button = screen.getByRole('button', { name: 'Copy ID' });
      expect(button.getAttribute('data-slot')).toBe('inline-copy-text');
      expect(button.className).toContain('relative');
      expect(button.className).toContain('font-mono');
      expect(button.className).toContain('text-ink-3');

      const copySvg = button.querySelector('svg');
      expect(copySvg?.getAttribute('class')).toContain('opacity-0');
      expect(copySvg?.getAttribute('class')).toContain('[@media(hover:none)]:opacity-60');

      const liveRegion = button.querySelector('[aria-live="polite"]');
      expect(liveRegion?.textContent).toBe('');

      fireEvent.click(button);

      await waitFor(() => {
        expect(writeText).toHaveBeenCalledWith('req_abc_123');
      });
      expect(onCopyResult).toHaveBeenCalledWith(true);
      expect(button.getAttribute('data-copied')).toBe('');
      expect(button.getAttribute('aria-label')).toBe('ID copied');
      expect(liveRegion?.textContent).toBe('ID copied');
    });
  });

  describe('EmptyState', () => {
    it('renders borderless by default and allows opt-in bordered surface mode', () => {
      const { container } = render(
        <>
          <EmptyState title="No items" description="Nothing to show yet." />
          <EmptyState bordered size="sm" title="Compact empty" />
        </>,
      );

      const nodes = container.querySelectorAll('[data-slot="empty-state"]');
      expect(nodes).toHaveLength(2);
      expect(nodes[0]?.className).not.toContain('border-card-border');
      expect(nodes[0]?.className).not.toContain('bg-surface');
      expect(nodes[0]?.className).toContain('py-12');

      expect(nodes[1]?.className).toContain('border-card-border');
      expect(nodes[1]?.className).toContain('bg-surface');
      expect(nodes[1]?.className).toContain('py-8');
    });
  });

  describe('GroupedCard and SurfaceCard', () => {
    it('applies inset-ring framing, tones, and grouped-card-rows dividerInset', () => {
      const { container } = render(
        <>
          <GroupedCard as="ul" dividerInset="14px" tone="inset">
            <li>Row A</li>
            <li>Row B</li>
          </GroupedCard>
          <GroupedCard bordered tone="rail">
            <div>Rail item</div>
          </GroupedCard>
          <SurfaceCard>Card content</SurfaceCard>
          <SurfaceCard padding="none">Flush content</SurfaceCard>
        </>,
      );

      const cards = container.querySelectorAll<HTMLElement>('[data-slot="grouped-card"]');
      expect(cards).toHaveLength(2);
      expect(cards[0]?.tagName).toBe('UL');
      expect(cards[0]?.className).toContain('inset-ring');
      expect(cards[0]?.className).toContain('overflow-hidden');
      expect(cards[0]?.className).toContain('grouped-card-rows');
      expect(cards[0]?.className).toContain('bg-inset');
      expect(cards[0]?.style.getPropertyValue('--divider-inset')).toBe('14px');

      expect(cards[1]?.className).toContain('inset-ring-line');
      expect(cards[1]?.className).toContain('bg-rail');

      const surfaceCards = container.querySelectorAll('[data-slot="surface-card"]');
      expect(surfaceCards).toHaveLength(2);
      expect(surfaceCards[0]?.className).toContain('inset-ring-card-border');
      expect(surfaceCards[0]?.className).toContain('p-4');
      expect(surfaceCards[1]?.className).toContain('p-0');
    });
  });

  describe('BorderlessFields context', () => {
    it('applies borderless surface unconditionally regardless of placeholder, while keeping quiet Select transparent', () => {
      const { container } = render(
        <>
          <Input aria-label="Bordered input" placeholder="Outside" />
          <BorderlessFields value={true}>
            <Input aria-label="Borderless input" placeholder="Display name" />
            <Input aria-label="Borderless invalid" placeholder="Email" aria-invalid="true" />
            <Input aria-label="No placeholder" />
            <Textarea aria-label="Borderless notes" />
            <SecretInput aria-label="Borderless secret" />
            <Select
              variant="field"
              aria-label="Borderless select"
              value="en"
              onValueChange={() => {}}
              options={[{ value: 'en', label: 'English' }]}
            />
            <Select
              aria-label="Quiet select"
              variant="quiet"
              value="en"
              onValueChange={() => {}}
              options={[{ value: 'en', label: 'English' }]}
            />
            <NumberField aria-label="Borderless number" defaultValue={10} />
          </BorderlessFields>
        </>,
      );

      const bordered = screen.getByLabelText('Bordered input');
      expect(bordered.className).toContain('border-control-border');
      expect(bordered.className).not.toContain('border-0');

      const borderlessInput = screen.getByLabelText('Borderless input');
      expect(borderlessInput.className).toContain('border-0');
      expect(borderlessInput.className).toContain('bg-hover-soft');

      const invalidInput = screen.getByLabelText('Borderless invalid');
      expect(invalidInput.className).toContain('border-0');
      expect(invalidInput.className).toContain('ring-1');
      expect(invalidInput.className).toContain('ring-danger');

      const noPlaceholder = screen.getByLabelText('No placeholder');
      expect(noPlaceholder.className).toContain('border-0');
      expect(noPlaceholder.className).toContain('bg-hover-soft');

      const notes = screen.getByLabelText('Borderless notes');
      expect(notes.className).toContain('border-0');

      const secretWrap = container.querySelector('[data-slot="secret-input"]');
      expect(secretWrap?.className).toContain('border-0');

      const selectEl = screen.getByRole('combobox', { name: 'Borderless select' });
      expect(selectEl.className).toContain('border-0');
      expect(selectEl.className).toContain('bg-hover-soft');

      const quietSelectEl = screen.getByRole('combobox', { name: 'Quiet select' });
      expect(quietSelectEl.className).toContain('rounded-full');
      expect(quietSelectEl.className).not.toContain('bg-hover-soft');

      const numberWrap = container.querySelector('[data-slot="number-field"]');
      expect(numberWrap?.className).toContain('border-0');
    });
  });
});
