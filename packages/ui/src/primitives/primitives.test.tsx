import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { createRef } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { Avatar } from './Avatar';
import { Checkbox } from './Checkbox';
import { FieldStack } from './FieldStack';
import { Input } from './Input';
import { InputOTP } from './InputOTP';
import { Menu, MenuContent, MenuItem } from './Menu';
import { NumberField } from './NumberField';
import { Popover, PopoverContent, PopoverTrigger } from './Popover';
import { SecretInput } from './SecretInput';
import { Separator } from './Separator';
import { Skeleton } from './Skeleton';
import { Switch } from './Switch';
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
    it('renders 6 segmented slots by default and supports typing, paste, backspace, and arrow navigation', async () => {
      const user = userEvent.setup();
      const onChange = vi.fn<(value: string) => void>();
      const onComplete = vi.fn<(value: string) => void>();

      render(<InputOTP maxLength={6} onChange={onChange} onComplete={onComplete} aria-invalid="true" />);

      const slots = screen.getAllByRole('textbox');
      expect(slots).toHaveLength(6);
      expect(slots[0]?.getAttribute('aria-invalid')).toBe('true');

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
    it('marks the active tab with data-active and semantic thumb classes without baseline gap', async () => {
      const user = userEvent.setup();
      const onValueChange = vi.fn<(value: 'system' | 'light' | 'dark') => void>();
      const items = [
        { value: 'system', label: 'System' },
        { value: 'light', label: 'Light' },
        { value: 'dark', label: 'Dark' },
      ] as const;

      const { container, rerender } = render(
        <SegmentedTabs value="light" onValueChange={onValueChange} items={items} />,
      );

      const root = container.firstElementChild;
      expect(root?.classList.contains('inline-flex')).toBe(true);

      const systemTab = screen.getByRole('tab', { name: 'System' });
      const lightTab = screen.getByRole('tab', { name: 'Light' });
      const darkTab = screen.getByRole('tab', { name: 'Dark' });

      expect(lightTab.hasAttribute('data-active')).toBe(true);
      expect(lightTab.getAttribute('aria-selected')).toBe('true');
      expect(systemTab.hasAttribute('data-active')).toBe(false);
      expect(systemTab.getAttribute('aria-selected')).toBe('false');
      expect(darkTab.hasAttribute('data-active')).toBe(false);
      expect(darkTab.getAttribute('aria-selected')).toBe('false');

      expect(lightTab.className).toContain('data-[active]:bg-segment-thumb');
      expect(lightTab.className).toContain('data-[active]:text-ink');
      expect(lightTab.className).toContain('data-[active]:ring-1');
      expect(lightTab.className).toContain('data-[active]:ring-segment-thumb-border');
      expect(lightTab.className).toContain('data-[active]:shadow-[var(--segment-thumb-shadow)]');
      expect(lightTab.className).toContain('leading-none');
      expect(lightTab.className).not.toContain('data-[selected]');

      await user.click(darkTab);
      expect(onValueChange).toHaveBeenCalledWith('dark');

      rerender(<SegmentedTabs value="dark" onValueChange={onValueChange} items={items} />);
      expect(darkTab.hasAttribute('data-active')).toBe(true);
      expect(darkTab.getAttribute('aria-selected')).toBe('true');
      expect(lightTab.hasAttribute('data-active')).toBe(false);
      expect(lightTab.getAttribute('aria-selected')).toBe('false');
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

  describe('Switch and Checkbox disabled affordances', () => {
    it('applies data-disabled cursor and opacity classes to Switch and blocks toggling', async () => {
      const user = userEvent.setup();
      const onCheckedChange = vi.fn<(checked: boolean) => void>();
      render(<Switch checked disabled ariaLabel="Required alerts" onCheckedChange={onCheckedChange} />);

      const sw = screen.getByRole('switch', { name: 'Required alerts' });
      expect(sw.hasAttribute('data-disabled')).toBe(true);
      expect(sw.getAttribute('aria-disabled')).toBe('true');
      expect(sw.className).toContain('data-[disabled]:cursor-not-allowed');
      expect(sw.className).toContain('data-[disabled]:opacity-45');
      expect(sw.className).toContain('cursor-not-allowed');
      expect(sw.className).not.toContain('cursor-pointer');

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

  describe('MenuItem press feedback', () => {
    it('adds an enabled-only press background, using the danger tint for danger items', async () => {
      render(
        <Menu open>
          <MenuContent>
            <MenuItem>Rename</MenuItem>
            <MenuItem danger>Delete</MenuItem>
            <MenuItem disabled>Archive</MenuItem>
          </MenuContent>
        </Menu>,
      );

      const rename = await screen.findByRole('menuitem', { name: 'Rename' });
      expect(rename.className).toContain('[&:active:not([data-disabled])]:bg-press');
      expect(rename.className).not.toContain('bg-danger/15');

      const remove = screen.getByRole('menuitem', { name: 'Delete' });
      expect(remove.className).toContain('[&:active:not([data-disabled])]:bg-danger/15');
      expect(remove.className).not.toContain(':bg-press');

      const archive = screen.getByRole('menuitem', { name: 'Archive' });
      expect(archive.hasAttribute('data-disabled')).toBe(true);
      expect(archive.className).toContain('data-[disabled]:pointer-events-none');
      expect(archive.className).toContain('data-[disabled]:opacity-40');
    });
  });
});
