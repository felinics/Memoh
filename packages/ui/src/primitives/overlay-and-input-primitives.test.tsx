import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { createRef } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { DialogContent, DialogDescription, DialogHeader, DialogRoot, DialogTitle } from './Dialog';
import { PanePlaceholder } from './EmptyState';
import { BorderlessFields } from './field-surface';
import { FileDropOverlay } from './FileDropOverlay';
import { FileSheetIcon, resolveFileSheetKind } from './FileSheetIcon';
import { IconButton } from './IconButton';
import { ScrollArea } from './ScrollArea';
import { Tabs, TabsContent, TabsList, TabsTrigger } from './Tabs';
import { Textarea } from './Textarea';

describe('Composable overlay, file, scroll, tabs, and composer primitives', () => {
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  describe('FileDropOverlay', () => {
    it('renders nothing when inactive and portals to document.body when active with bounds', () => {
      const { container, rerender } = render(<FileDropOverlay active={false} label="Drop files here" />);
      expect(document.querySelector('[data-slot="file-drop-overlay"]')).toBeNull();

      rerender(
        <FileDropOverlay
          active
          label="Drop files here"
          description="Up to 5 files"
          bounds={{ left: 20, top: 40, width: 320, height: 240 }}
        />,
      );

      expect(container.querySelector('[data-slot="file-drop-overlay"]')).toBeNull();
      const overlay = document.body.querySelector<HTMLElement>('[data-slot="file-drop-overlay"]');
      expect(overlay).toBeTruthy();
      expect(overlay?.className).toContain('fixed');
      expect(overlay?.className).toContain('pointer-events-none');
      expect(overlay?.textContent).toContain('Drop files here');
      expect(overlay?.textContent).toContain('Up to 5 files');

      const anchor = overlay?.firstElementChild;
      if (!(anchor instanceof HTMLElement)) {
        throw new Error('Expected HTMLElement anchor inside FileDropOverlay');
      }
      expect(anchor.style.left).toBe('20px');
      expect(anchor.style.top).toBe('40px');
      expect(anchor.style.width).toBe('320px');
      expect(anchor.style.height).toBe('240px');
    });

    it('renders inline inside its container when scoped is true', () => {
      const { container } = render(
        <div className="relative">
          <FileDropOverlay active scoped label="Drop inside pane" />
        </div>,
      );

      const overlay = container.querySelector<HTMLElement>('[data-slot="file-drop-overlay"]');
      expect(overlay).toBeTruthy();
      expect(overlay?.className).toContain('absolute');
      expect(overlay?.className).toContain('inset-0');
    });
  });

  describe('FileSheetIcon and resolveFileSheetKind', () => {
    it('classifies files by MIME type and extension and honors explicit kind overrides', () => {
      expect(resolveFileSheetKind('report.csv', 'text/csv')).toBe('sheet');
      expect(resolveFileSheetKind('budget.xlsx')).toBe('sheet');
      expect(resolveFileSheetKind('payload.json', 'application/json')).toBe('code');
      expect(resolveFileSheetKind('main.go')).toBe('code');
      expect(resolveFileSheetKind('notes.pdf', 'application/pdf')).toBe('document');

      const { container } = render(
        <>
          <FileSheetIcon name="metrics.csv" />
          <FileSheetIcon name="app.tsx" />
          <FileSheetIcon name="guide.pdf" />
          <FileSheetIcon name="guide.pdf" kind="code" className="h-7 w-6" />
        </>,
      );

      const icons = container.querySelectorAll('[data-slot="file-sheet-icon"]');
      expect(icons).toHaveLength(4);
      expect(icons[0]?.getAttribute('data-kind')).toBe('sheet');
      expect(icons[1]?.getAttribute('data-kind')).toBe('code');
      expect(icons[2]?.getAttribute('data-kind')).toBe('document');
      expect(icons[3]?.getAttribute('data-kind')).toBe('code');
      expect(icons[3]?.getAttribute('class')).toContain('h-7');
    });
  });

  describe('Textarea variants and autoResize', () => {
    it('supports composer variant without field chrome, autoResize, and invalid state', () => {
      const ref = createRef<HTMLTextAreaElement>();
      render(
        <BorderlessFields value={true}>
          <Textarea ref={ref} variant="composer" autoResize aria-label="Reply composer" placeholder="Write a reply" />
          <Textarea invalid aria-label="Details field" />
        </BorderlessFields>,
      );

      const composer = screen.getByLabelText('Reply composer');
      expect(ref.current).toBe(composer);
      expect(composer.className).toContain('bg-transparent');
      expect(composer.className).toContain('scroll-thin');
      expect(composer.className).toContain('[field-sizing:content]');
      expect(composer.className).not.toContain('border-control-border');
      expect(composer.className).not.toContain('bg-hover-soft');

      const details = screen.getByLabelText('Details field');
      expect(details.getAttribute('aria-invalid')).toBe('true');
      expect(details.className).toContain('ring-danger');
    });
  });

  describe('ScrollArea', () => {
    it('renders vertical viewport with overscroll-y containment and forwards viewportRef', async () => {
      const viewportRef = createRef<HTMLDivElement>();
      const { container } = render(
        <ScrollArea
          viewportRef={viewportRef}
          overscroll="y"
          targetScrollContainer
          viewportClassName="px-4"
          contentClassName="space-y-2"
        >
          <div>Scrollable item</div>
        </ScrollArea>,
      );

      await act(async () => {});

      const viewport = container.querySelector<HTMLElement>('[data-slot="scroll-area-viewport"]');
      expect(viewport).toBeTruthy();
      expect(viewportRef.current).toBe(viewport);
      expect(viewport?.className).toContain('overscroll-y-contain');
      expect(viewport?.className).toContain('px-4');
      expect(viewport?.getAttribute('data-target-scroll-container')).toBe('true');
      expect(screen.getByText('Scrollable item')).toBeTruthy();
    });

    it('restricts horizontal-only ScrollArea to overscroll-x-contain so ancestor vertical scroll never traps', async () => {
      const { container } = render(
        <ScrollArea orientation="horizontal" overscroll="contain">
          <div>Wide table</div>
        </ScrollArea>,
      );

      await act(async () => {});

      const viewport = container.querySelector<HTMLElement>('[data-slot="scroll-area-viewport"]');
      expect(viewport?.className).toContain('overscroll-x-contain');
      expect(viewport?.className).not.toContain('overscroll-y-contain');
    });
  });

  describe('DialogContent composable primitive', () => {
    it('supports mobilePresentation="fullscreen", showClose, backdropClassName, viewportClassName, and initialFocus', async () => {
      const user = userEvent.setup();
      const onOpenChange = vi.fn<(open: boolean) => void>();
      const focusTargetRef = createRef<HTMLInputElement>();

      render(
        <DialogRoot open onOpenChange={onOpenChange}>
          <DialogContent
            mobilePresentation="fullscreen"
            size="md"
            showClose
            backdropClassName="bg-(--black-base)/90"
            viewportClassName="custom-viewport"
            initialFocus={focusTargetRef}
            className="overflow-hidden md:h-140"
          >
            <DialogHeader>
              <DialogTitle>Composer Dialog</DialogTitle>
              <DialogDescription className="sr-only">Dialog details</DialogDescription>
            </DialogHeader>
            <input ref={focusTargetRef} aria-label="Subject" />
          </DialogContent>
        </DialogRoot>,
      );

      const popup = screen.getByRole('dialog');
      expect(popup.getAttribute('data-mobile-presentation')).toBe('fullscreen');
      expect(popup.getAttribute('data-size')).toBe('md');
      expect(popup.className).toContain('max-w-[440px]');
      expect(popup.className).toContain('max-md:rounded-none');
      expect(popup.className).toContain('max-md:bg-modal');

      const viewport = document.querySelector('[data-slot="dialog-viewport"]');
      expect(viewport?.className).toContain('max-md:items-stretch');
      expect(viewport?.className).toContain('custom-viewport');

      const backdrop = document.querySelector('.ui-dialog-backdrop');
      expect(backdrop?.className).toContain('bg-(--black-base)/90');

      const closeButton = screen.getByRole('button', { name: 'Close' });
      expect(closeButton.getAttribute('title')).toBeNull();
      await user.click(closeButton);
      expect(onOpenChange).toHaveBeenCalledWith(false, expect.anything());

      await waitFor(() => {
        expect(screen.getByRole('heading', { name: 'Composer Dialog' })).toBeTruthy();
      });
    });

    it('uses integer-floored top-anchored viewport class for placement="top"', () => {
      render(
        <DialogRoot open onOpenChange={() => {}}>
          <DialogContent placement="top">
            <DialogHeader>
              <DialogTitle>Command Palette</DialogTitle>
            </DialogHeader>
          </DialogContent>
        </DialogRoot>,
      );

      const viewport = document.querySelector('[data-slot="dialog-viewport"]');
      expect(viewport?.className).toContain('ui-dialog-viewport-top');
      expect(viewport?.className).toContain('items-start');
      expect(viewport?.className).not.toContain('pt-[max(14vh');
    });
  });

  describe('Tabs (underline and pill variants)', () => {
    it('renders underline and pill tab lists with sliding indicators and switches panels', async () => {
      const user = userEvent.setup();
      const onChange = vi.fn<(next: string) => void>();

      const { container } = render(
        <>
          <Tabs defaultValue="first" onValueChange={(next) => onChange(String(next))}>
            <TabsList variant="underline" aria-label="Underline tabs">
              <TabsTrigger value="first">First</TabsTrigger>
              <TabsTrigger value="second">Second</TabsTrigger>
            </TabsList>
            <TabsContent value="first">First panel</TabsContent>
            <TabsContent value="second">Second panel</TabsContent>
          </Tabs>

          <Tabs defaultValue="a">
            <TabsList variant="pill" aria-label="Pill tabs" className="grid w-full grid-cols-2 p-1">
              <TabsTrigger value="a">Alpha</TabsTrigger>
              <TabsTrigger value="b">Beta</TabsTrigger>
            </TabsList>
          </Tabs>
        </>,
      );

      const underlineList = screen.getByRole('tablist', { name: 'Underline tabs' });
      expect(underlineList.getAttribute('data-variant')).toBe('underline');
      expect(underlineList.className).toContain('border-b');
      expect(screen.getByRole('tab', { name: 'First' }).className).toContain('leading-5');

      const pillList = screen.getByRole('tablist', { name: 'Pill tabs' });
      expect(pillList.getAttribute('data-variant')).toBe('pill');
      expect(pillList.className).toContain('rounded-full');
      expect(pillList.className).toContain('bg-segment-track');
      expect(screen.getByRole('tab', { name: 'Alpha' }).className).toContain('leading-5');

      expect(container.querySelectorAll('[data-slot="tabs-indicator"]')).toHaveLength(2);
      expect(screen.getByText('First panel')).toBeTruthy();

      await user.click(screen.getByRole('tab', { name: 'Second' }));
      expect(onChange).toHaveBeenCalledWith('second');
      expect(screen.getByText('Second panel')).toBeTruthy();
    });
  });

  describe('IconButton quiet/size/tip and PanePlaceholder', () => {
    it('supports xs/lg sizes, quiet tone, and tip={false} without native title attribute', () => {
      const onClick = vi.fn<() => void>();
      render(
        <>
          <IconButton label="Copy text" size="xs" quiet tip={false} onClick={onClick}>
            <span>c</span>
          </IconButton>
          <IconButton label="Expand" size="lg" active>
            <span>e</span>
          </IconButton>
        </>,
      );

      const copyBtn = screen.getByRole('button', { name: 'Copy text' });
      expect(copyBtn.className).toContain('size-6');
      expect(copyBtn.className).toContain('text-ink-3');
      expect(copyBtn.getAttribute('title')).toBeNull();
      fireEvent.click(copyBtn);
      expect(onClick).toHaveBeenCalledTimes(1);

      const expandBtn = screen.getByRole('button', { name: 'Expand' });
      expect(expandBtn.className).toContain('size-9');
      expect(expandBtn.className).toContain('bg-hover');
      expect(expandBtn.getAttribute('title')).toBe('Expand');
    });

    it('renders circular rounded-full geometry by default and allows caller className overrides', () => {
      render(
        <>
          <IconButton label="Close panel">
            <span>x</span>
          </IconButton>
          <IconButton label="Compact action" className="rounded-md">
            <span>a</span>
          </IconButton>
        </>,
      );

      const defaultBtn = screen.getByRole('button', { name: 'Close panel' });
      expect(defaultBtn.className.split(/\s+/)).toContain('rounded-full');

      const overriddenBtn = screen.getByRole('button', { name: 'Compact action' });
      expect(overriddenBtn.className.split(/\s+/)).toContain('rounded-md');
      expect(overriddenBtn.className.split(/\s+/)).not.toContain('rounded-full');
    });

    it('renders PanePlaceholder in loading, titled, and simple modes', () => {
      const { container } = render(
        <>
          <PanePlaceholder loading>Loading conversation</PanePlaceholder>
          <PanePlaceholder title="Unavailable" action={<button type="button">Retry</button>}>
            Could not load details.
          </PanePlaceholder>
          <PanePlaceholder>Nothing selected</PanePlaceholder>
        </>,
      );

      expect(container.querySelectorAll('[data-slot="pane-placeholder"]')).toHaveLength(3);
      expect(screen.getByText('Loading conversation')).toBeTruthy();
      expect(screen.getByText('Unavailable')).toBeTruthy();
      expect(screen.getByRole('button', { name: 'Retry' })).toBeTruthy();
      expect(screen.getByText('Nothing selected')).toBeTruthy();
    });
  });
});
