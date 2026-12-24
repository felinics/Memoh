import { UiLabelsProvider } from '@memoh/ui';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { getMessages, setActiveLocale, setPortalLocale } from '#shared/i18n';
import { AVATAR_MAX_INPUT_BYTES, AvatarEditor, type AvatarEditorProps, type AvatarUploadPayload } from './AvatarEditor';

const PNG_MAGIC = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d]);
const JPEG_MAGIC = new Uint8Array([0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 0x4a, 0x46, 0x49, 0x46, 0x00, 0x01]);
const GIF_MAGIC = new Uint8Array([0x47, 0x49, 0x46, 0x38, 0x39, 0x61, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00]);
const WEBP_MAGIC = new Uint8Array([0x52, 0x49, 0x46, 0x46, 0x24, 0x00, 0x00, 0x00, 0x57, 0x45, 0x42, 0x50]);
const AVIF_MAGIC = new Uint8Array([
  0x00, 0x00, 0x00, 0x18, 0x66, 0x74, 0x79, 0x70, 0x6d, 0x69, 0x66, 0x31, 0x00, 0x00, 0x00, 0x00, 0x6d, 0x69, 0x61,
  0x66, 0x61, 0x76, 0x69, 0x66,
]);
const HEIC_MAGIC = new Uint8Array([
  0x00, 0x00, 0x00, 0x18, 0x66, 0x74, 0x79, 0x70, 0x68, 0x65, 0x69, 0x63, 0x00, 0x00, 0x00, 0x00, 0x6d, 0x69, 0x66,
  0x31, 0x68, 0x65, 0x69, 0x63,
]);
const EXPORTED_PNG = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0xde, 0xad, 0xbe, 0xef]);

function makeFile(name: string, type: string, bytes: Uint8Array<ArrayBuffer> = PNG_MAGIC): File {
  return new File([bytes], name, { type });
}

function getFileInput(dialog: HTMLElement): HTMLInputElement {
  const input = dialog.querySelector<HTMLInputElement>('[data-slot="avatar-file-input"]');
  if (!input) throw new Error('avatar file input not found');
  return input;
}

function renderEditor(props: Partial<AvatarEditorProps> = {}) {
  const onUpload =
    props.onUpload ?? vi.fn<(payload: AvatarUploadPayload) => Promise<void>>().mockResolvedValue(undefined);
  const view = render(
    <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
      <AvatarEditor name="Alice Example" onUpload={onUpload} {...props} />
    </UiLabelsProvider>,
  );
  return { ...view, onUpload };
}

describe('AvatarEditor', () => {
  let urlCounter = 0;
  let createObjectURLSpy: ReturnType<typeof vi.spyOn>;
  let revokeObjectURLSpy: ReturnType<typeof vi.spyOn>;
  let bitmapCloseSpy: ReturnType<typeof vi.fn<() => void>>;
  let drawImageSpy: ReturnType<typeof vi.fn<(...args: unknown[]) => void>>;
  let createImageBitmapMock: ReturnType<typeof vi.fn<(source: unknown, opts?: unknown) => Promise<ImageBitmap>>>;
  const originalCreateImageBitmap = globalThis.createImageBitmap;

  beforeEach(() => {
    setActiveLocale('en-US');
    urlCounter = 0;
    createObjectURLSpy = vi.spyOn(URL, 'createObjectURL').mockImplementation(() => {
      urlCounter += 1;
      return `blob:https://memoh.local/avatar-${urlCounter}`;
    });
    revokeObjectURLSpy = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => undefined);

    bitmapCloseSpy = vi.fn<() => void>();
    createImageBitmapMock = vi.fn<(source: unknown, opts?: unknown) => Promise<ImageBitmap>>().mockResolvedValue({
      width: 800,
      height: 400,
      close: bitmapCloseSpy,
    } as unknown as ImageBitmap);
    Object.defineProperty(globalThis, 'createImageBitmap', {
      configurable: true,
      writable: true,
      value: createImageBitmapMock,
    });

    drawImageSpy = vi.fn<(...args: unknown[]) => void>();
    vi.spyOn(HTMLCanvasElement.prototype, 'getContext').mockReturnValue({
      imageSmoothingEnabled: true,
      imageSmoothingQuality: 'high',
      drawImage: drawImageSpy,
    } as unknown as CanvasRenderingContext2D);
    vi.spyOn(HTMLCanvasElement.prototype, 'toBlob').mockImplementation((callback) => {
      callback(new Blob([EXPORTED_PNG], { type: 'image/png' }));
    });
  });

  afterEach(() => {
    cleanup();
    setActiveLocale('en-US');
    vi.restoreAllMocks();
    Object.defineProperty(globalThis, 'createImageBitmap', {
      configurable: true,
      writable: true,
      value: originalCreateImageBitmap,
    });
  });

  it('renders a plain non-interactive Avatar with zero edit overlay when editable=false or disabled=true', () => {
    const { container, rerender } = renderEditor({
      src: '/avatars/u/alice.png',
      editable: false,
      shape: 'circle',
    });

    expect(screen.queryByRole('button')).toBeNull();
    const img = container.querySelector('img');
    expect(img?.getAttribute('src')).toBe('/avatars/u/alice.png');
    expect(container.querySelector('svg')).toBeNull();

    rerender(
      <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
        <AvatarEditor
          name="Acme Corp"
          src="/avatars/t/acme.png"
          shape="square"
          editable
          disabled
          onUpload={vi.fn<() => Promise<void>>()}
        />
      </UiLabelsProvider>,
    );

    expect(screen.queryByRole('button')).toBeNull();
    expect(container.querySelector('[data-slot="avatar"]')?.getAttribute('data-shape')).toBe('square');
    expect(container.querySelector('img')?.getAttribute('src')).toBe('/avatars/t/acme.png');
  });

  it('applies semantic circle/square shapes, avoids duplicate trigger accessible names, and opens a compact sheet dialog', async () => {
    const user = userEvent.setup();
    const { rerender } = renderEditor({ shape: 'circle', triggerLabel: 'Change avatar', src: '/avatars/u/alice.png' });

    const circleTrigger = screen.getByRole('button', { name: 'Change avatar' });
    expect(circleTrigger.getAttribute('data-shape')).toBe('circle');
    expect(circleTrigger.querySelector('img')?.getAttribute('alt')).toBe('');

    rerender(
      <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
        <AvatarEditor
          name="Acme Corp"
          shape="square"
          dialogTitle="Change team avatar"
          triggerLabel="Change team avatar"
          onUpload={vi.fn<() => Promise<void>>()}
        />
      </UiLabelsProvider>,
    );

    const squareTrigger = screen.getByRole('button', { name: 'Change team avatar' });
    expect(squareTrigger.getAttribute('data-shape')).toBe('square');

    await user.click(squareTrigger);
    const dialog = await screen.findByRole('dialog');
    expect(dialog.getAttribute('data-mobile-presentation')).toBe('sheet');
    expect(within(dialog).getByText('Change team avatar')).toBeTruthy();
    expect(
      within(dialog).getByText('PNG, JPEG, GIF, WebP, or AVIF · Max 12 MiB · Animated images use the first frame'),
    ).toBeTruthy();
    expect(within(dialog).queryByRole('button', { name: 'Remove' })).toBeNull();
    expect(within(dialog).getByRole<HTMLButtonElement>('button', { name: 'Save' }).disabled).toBe(true);
    // Only the visible button exposes "Choose image" in the accessibility tree (file input uses className="hidden").
    expect(within(dialog).getAllByRole('button', { name: 'Choose image' })).toHaveLength(1);
    const input = getFileInput(dialog);
    expect(input.className).toContain('hidden');
    expect(input.accept).toContain('image/avif');
  });

  it('decodes selected/dropped images into the crop stage, supports zoom & keyboard panning, and cleans up resources on replace/close/unmount', async () => {
    const user = userEvent.setup();
    const { unmount } = renderEditor({ src: '/avatars/u/old.png', shape: 'circle' });

    await user.click(screen.getByRole('button', { name: 'Change avatar' }));
    const dialog = await screen.findByRole('dialog');

    const firstFile = makeFile('first.png', 'image/png', PNG_MAGIC);
    fireEvent.change(getFileInput(dialog), { target: { files: [firstFile] } });

    const stage = await waitFor(() => {
      const el = dialog.querySelector<HTMLElement>('[data-slot="avatar-crop-stage"]');
      expect(el).toBeTruthy();
      return el!;
    });
    expect(stage.getAttribute('data-shape')).toBe('circle');
    expect(createImageBitmapMock).toHaveBeenCalledWith(firstFile, { imageOrientation: 'from-image' });
    expect(createObjectURLSpy).toHaveBeenCalledTimes(1);
    expect(stage.querySelector('img')?.getAttribute('src')).toBe('blob:https://memoh.local/avatar-1');
    expect(within(dialog).getByRole<HTMLButtonElement>('button', { name: 'Save' }).disabled).toBe(false);

    // Zoom in via button and keyboard pan adjusts transform safely.
    await user.click(within(dialog).getByRole('button', { name: 'Zoom in' }));
    const zoomSlider = within(dialog).getByRole<HTMLInputElement>('slider', { name: 'Zoom' });
    expect(Number(zoomSlider.value)).toBeGreaterThan(1);

    fireEvent.keyDown(stage, { key: 'ArrowRight' });
    fireEvent.keyDown(stage, { key: '0' });
    expect(Number(zoomSlider.value)).toBe(1);

    // Dropping a second image onto the crop stage releases the first bitmap and object URL.
    const secondFile = makeFile('dropped.webp', 'image/webp', WEBP_MAGIC);
    fireEvent.dragOver(stage, { dataTransfer: { files: [secondFile] } });
    expect(stage.getAttribute('data-dragging-file')).toBe('true');
    fireEvent.drop(stage, { dataTransfer: { files: [secondFile] } });

    await waitFor(() => {
      expect(revokeObjectURLSpy).toHaveBeenCalledWith('blob:https://memoh.local/avatar-1');
      expect(bitmapCloseSpy).toHaveBeenCalledTimes(1);
      expect(stage.querySelector('img')?.getAttribute('src')).toBe('blob:https://memoh.local/avatar-2');
    });

    // Closing revokes active object URL and closes bitmap.
    await user.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => {
      expect(screen.queryByRole('dialog')).toBeNull();
    });
    expect(revokeObjectURLSpy).toHaveBeenCalledWith('blob:https://memoh.local/avatar-2');
    expect(bitmapCloseSpy).toHaveBeenCalledTimes(2);

    // Reopen, load file, and unmount to verify unmount cleanup.
    await user.click(screen.getByRole('button', { name: 'Change avatar' }));
    const reopened = await screen.findByRole('dialog');
    fireEvent.change(getFileInput(reopened), { target: { files: [firstFile] } });
    await waitFor(() => {
      expect(reopened.querySelector('[data-slot="avatar-crop-stage"]')).toBeTruthy();
    });

    unmount();
    expect(revokeObjectURLSpy).toHaveBeenCalledWith('blob:https://memoh.local/avatar-3');
    expect(bitmapCloseSpy).toHaveBeenCalledTimes(3);
  });

  it('rejects unsupported MIME, corrupted magic bytes, empty files, >12 MiB files, and unreadable files with distinct errors', async () => {
    const user = userEvent.setup();
    const onUpload = vi.fn<(payload: AvatarUploadPayload) => Promise<void>>().mockResolvedValue(undefined);
    renderEditor({ onUpload });

    await user.click(screen.getByRole('button', { name: 'Change avatar' }));
    const dialog = await screen.findByRole('dialog');
    const fileInput = getFileInput(dialog);

    // 1. Unsupported MIME type.
    const svgFile = makeFile('vector.svg', 'image/svg+xml', new TextEncoder().encode('<svg/>'));
    fireEvent.change(fileInput, { target: { files: [svgFile] } });
    expect(
      await within(dialog).findByText('Unsupported or corrupted image. Choose a PNG, JPEG, GIF, WebP, or AVIF file.'),
    ).toBeTruthy();

    // 2. Spoofed MIME (declared image/png, actually plain text) caught by magic-byte sniffing.
    const fakePng = makeFile('spoofed.png', 'image/png', new TextEncoder().encode('not-a-png-file-at-all'));
    fireEvent.change(fileInput, { target: { files: [fakePng] } });
    expect(
      await within(dialog).findByText('Unsupported or corrupted image. Choose a PNG, JPEG, GIF, WebP, or AVIF file.'),
    ).toBeTruthy();
    expect(dialog.querySelector('[data-slot="avatar-crop-stage"]')).toBeNull();

    // 2b. Non-AVIF ISO BMFF (HEIC spoofed as image/avif) rejected by ftyp brand sniffing.
    const fakeAvif = makeFile('spoofed.avif', 'image/avif', HEIC_MAGIC);
    fireEvent.change(fileInput, { target: { files: [fakeAvif] } });
    expect(
      await within(dialog).findByText('Unsupported or corrupted image. Choose a PNG, JPEG, GIF, WebP, or AVIF file.'),
    ).toBeTruthy();
    expect(dialog.querySelector('[data-slot="avatar-crop-stage"]')).toBeNull();

    // 3. Empty 0-byte file.
    fireEvent.change(fileInput, { target: { files: [makeFile('empty.png', 'image/png', new Uint8Array(0))] } });
    expect(await within(dialog).findByText('Selected file is empty. Choose a valid image.')).toBeTruthy();

    // 4. Oversized > 12 MiB file.
    const oversized = new File([new Uint8Array(AVATAR_MAX_INPUT_BYTES + 1)], 'huge.png', { type: 'image/png' });
    fireEvent.change(fileInput, { target: { files: [oversized] } });
    expect(await within(dialog).findByText('Image exceeds the 12 MiB size limit.')).toBeTruthy();

    // 5. Unreadable file slice surfaces distinct read error (not empty file error).
    const unreadable = makeFile('disk-fail.png', 'image/png', PNG_MAGIC);
    vi.spyOn(unreadable, 'slice').mockReturnValue({
      arrayBuffer: () => Promise.reject(new Error('I/O failure')),
    } as unknown as Blob);
    fireEvent.change(fileInput, { target: { files: [unreadable] } });
    expect(await within(dialog).findByText('Could not read this image file. Choose another image.')).toBeTruthy();

    // Choose button binds aria-invalid and aria-describedby to both format hint and alert error.
    const chooseBtn = within(dialog).getByRole('button', { name: 'Choose image' });
    const alertEl = within(dialog).getByRole('alert');
    expect(chooseBtn.getAttribute('aria-invalid')).toBe('true');
    expect(chooseBtn.getAttribute('aria-describedby')).toContain(alertEl.id);
    expect(onUpload).not.toHaveBeenCalled();
  });

  it('exports cropped 256x256 PNG via Canvas on Save, locks dismissal while pending, stays open on error, and aborts safely on unmount', async () => {
    const user = userEvent.setup();
    let resolveUpload!: () => void;
    const onUpload = vi
      .fn<(payload: AvatarUploadPayload) => Promise<void>>()
      .mockRejectedValueOnce(new Error('upload failed'))
      .mockImplementationOnce(
        () =>
          new Promise<void>((resolve) => {
            resolveUpload = resolve;
          }),
      );

    renderEditor({ src: '/avatars/u/existing.png', onUpload, onDelete: vi.fn<() => Promise<void>>() });

    await user.click(screen.getByRole('button', { name: 'Change avatar' }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.change(getFileInput(dialog), { target: { files: [makeFile('photo.jpg', 'image/jpeg', JPEG_MAGIC)] } });
    await waitFor(() => {
      expect(dialog.querySelector('[data-slot="avatar-crop-stage"]')).toBeTruthy();
    });

    // First Save rejects: dialog remains open in crop state with exported PNG verified.
    await user.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => {
      expect(onUpload).toHaveBeenCalledTimes(1);
    });
    const firstArg = onUpload.mock.calls[0]?.[0];
    expect(firstArg?.contentType).toBe('image/png');
    expect(Array.from(firstArg?.imageData ?? [])).toEqual(Array.from(EXPORTED_PNG));
    // Verify drawImage received centered 400x400 source crop of 800x400 image exported to 256x256.
    expect(drawImageSpy).toHaveBeenCalledWith(expect.anything(), 200, 0, 400, 400, 0, 0, 256, 256);
    expect(screen.getByRole('dialog')).toBeTruthy();

    // Retry while pending locks Cancel, Choose another image, and Escape dismissal.
    await user.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => {
      expect(within(dialog).getByRole<HTMLButtonElement>('button', { name: 'Cancel' }).disabled).toBe(true);
      expect(within(dialog).getByRole<HTMLButtonElement>('button', { name: 'Choose another image' }).disabled).toBe(
        true,
      );
      expect(within(dialog).getByRole<HTMLButtonElement>('button', { name: 'Save' }).getAttribute('data-loading')).toBe(
        'true',
      );
    });

    await user.keyboard('{Escape}');
    expect(screen.getByRole('dialog')).toBeTruthy();

    resolveUpload();
    await waitFor(() => {
      expect(screen.queryByRole('dialog')).toBeNull();
    });
  });

  it('aborts pending image decode cleanly on unmount without calling onUpload or leaking bitmaps', async () => {
    const user = userEvent.setup();
    let resolveBitmap!: (value: ImageBitmap) => void;
    const lateClose = vi.fn<() => void>();
    createImageBitmapMock.mockImplementationOnce(
      () =>
        new Promise<ImageBitmap>((resolve) => {
          resolveBitmap = resolve;
        }),
    );

    const onUpload = vi.fn<(payload: AvatarUploadPayload) => Promise<void>>();
    const { unmount } = renderEditor({ onUpload });

    await user.click(screen.getByRole('button', { name: 'Change avatar' }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.change(getFileInput(dialog), { target: { files: [makeFile('slow.png', 'image/png', PNG_MAGIC)] } });

    await waitFor(() => {
      expect(createImageBitmapMock).toHaveBeenCalledTimes(1);
    });

    unmount();
    resolveBitmap({ width: 400, height: 400, close: lateClose } as unknown as ImageBitmap);

    await waitFor(() => {
      expect(lateClose).toHaveBeenCalledTimes(1);
    });
    expect(revokeObjectURLSpy).toHaveBeenCalledWith('blob:https://memoh.local/avatar-1');
    expect(onUpload).not.toHaveBeenCalled();
  });

  it('shows Remove only when a saved src exists, calls onDelete, and keeps dialog open on delete error', async () => {
    const user = userEvent.setup();
    const onDelete = vi
      .fn<() => Promise<void>>()
      .mockRejectedValueOnce(new Error('delete failed'))
      .mockResolvedValueOnce(undefined);

    renderEditor({ src: '/avatars/u/saved.png', onDelete });

    await user.click(screen.getByRole('button', { name: 'Change avatar' }));
    const dialog = await screen.findByRole('dialog');
    const removeButton = within(dialog).getByRole('button', { name: 'Remove' });

    await user.click(removeButton);
    await waitFor(() => {
      expect(onDelete).toHaveBeenCalledTimes(1);
    });
    expect(screen.getByRole('dialog')).toBeTruthy();

    await user.click(removeButton);
    await waitFor(() => {
      expect(onDelete).toHaveBeenCalledTimes(2);
      expect(screen.queryByRole('dialog')).toBeNull();
    });
  });

  it('applies data-sentry-unmask only to static controls while keeping user avatar media masked', async () => {
    const user = userEvent.setup();
    renderEditor({ src: '/avatars/u/private-user.png', name: 'Secret User', onDelete: vi.fn<() => Promise<void>>() });

    await user.click(screen.getByRole('button', { name: 'Change avatar' }));
    const dialog = await screen.findByRole('dialog');

    expect(within(dialog).getByText('Change avatar').closest('[data-sentry-unmask]')).toBeTruthy();
    expect(within(dialog).getByRole('button', { name: 'Remove' }).hasAttribute('data-sentry-unmask')).toBe(true);
    expect(within(dialog).getByRole('button', { name: 'Cancel' }).hasAttribute('data-sentry-unmask')).toBe(true);
    expect(within(dialog).getByRole('button', { name: 'Save' }).hasAttribute('data-sentry-unmask')).toBe(true);

    fireEvent.change(getFileInput(dialog), { target: { files: [makeFile('secret.png', 'image/png', PNG_MAGIC)] } });
    const stage = await waitFor(() => {
      const el = dialog.querySelector<HTMLElement>('[data-slot="avatar-crop-stage"]');
      expect(el).toBeTruthy();
      return el!;
    });

    const previewImg = stage.querySelector('img');
    expect(previewImg).toBeTruthy();
    expect(previewImg?.hasAttribute('data-sentry-unblock')).toBe(false);
    expect(previewImg?.closest('[data-sentry-unmask]')).toBeNull();
  });

  it('clears selection, releases resources, and surfaces invalid image error when the crop preview img fires error', async () => {
    const user = userEvent.setup();
    renderEditor({ src: '/avatars/u/saved.png' });

    await user.click(screen.getByRole('button', { name: 'Change avatar' }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.change(getFileInput(dialog), {
      target: { files: [makeFile('broken-preview.png', 'image/png', PNG_MAGIC)] },
    });

    const stage = await waitFor(() => {
      const el = dialog.querySelector<HTMLElement>('[data-slot="avatar-crop-stage"]');
      expect(el).toBeTruthy();
      return el!;
    });
    const previewImg = stage.querySelector('img');
    expect(previewImg).toBeTruthy();

    fireEvent.error(previewImg!);

    await waitFor(() => {
      expect(dialog.querySelector('[data-slot="avatar-crop-stage"]')).toBeNull();
      expect(
        within(dialog).getByText('Unsupported or corrupted image. Choose a PNG, JPEG, GIF, WebP, or AVIF file.'),
      ).toBeTruthy();
    });
    expect(within(dialog).getByRole<HTMLButtonElement>('button', { name: 'Save' }).disabled).toBe(true);
    expect(revokeObjectURLSpy).toHaveBeenCalledWith('blob:https://memoh.local/avatar-1');
    expect(bitmapCloseSpy).toHaveBeenCalledTimes(1);
  });

  it('renders a static PNG first-frame snapshot for GIF uploads in the crop stage and revokes it on close', async () => {
    const user = userEvent.setup();
    const onUpload = vi.fn<(payload: AvatarUploadPayload) => Promise<void>>().mockResolvedValue(undefined);
    renderEditor({ onUpload });

    await user.click(screen.getByRole('button', { name: 'Change avatar' }));
    const dialog = await screen.findByRole('dialog');

    const gifFile = makeFile('wave.gif', 'image/gif', GIF_MAGIC);
    fireEvent.change(getFileInput(dialog), { target: { files: [gifFile] } });

    const stage = await waitFor(() => {
      const el = dialog.querySelector<HTMLElement>('[data-slot="avatar-crop-stage"]');
      expect(el).toBeTruthy();
      return el!;
    });

    expect(createObjectURLSpy).toHaveBeenCalledTimes(1);
    const previewBlob: unknown = createObjectURLSpy.mock.calls[0]?.[0];
    if (!(previewBlob instanceof Blob)) {
      throw new Error('Expected static preview Blob');
    }
    expect(previewBlob).not.toBe(gifFile);
    expect(previewBlob.type).toBe('image/png');
    expect(stage.querySelector('img')?.getAttribute('src')).toBe('blob:https://memoh.local/avatar-1');

    await user.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => {
      expect(onUpload).toHaveBeenCalledTimes(1);
      expect(screen.queryByRole('dialog')).toBeNull();
    });
    expect(onUpload.mock.calls[0]?.[0]?.contentType).toBe('image/png');
    expect(revokeObjectURLSpy).toHaveBeenCalledWith('blob:https://memoh.local/avatar-1');
    expect(bitmapCloseSpy).toHaveBeenCalledTimes(1);
  });

  it('renders a static PNG first-frame snapshot for AVIF uploads, exports 256x256 PNG on Save, and cleans up resources', async () => {
    const user = userEvent.setup();
    const onUpload = vi.fn<(payload: AvatarUploadPayload) => Promise<void>>().mockResolvedValue(undefined);
    renderEditor({ onUpload });

    await user.click(screen.getByRole('button', { name: 'Change avatar' }));
    const dialog = await screen.findByRole('dialog');

    const avifFile = makeFile('avatar.avif', 'image/avif', AVIF_MAGIC);
    fireEvent.change(getFileInput(dialog), { target: { files: [avifFile] } });

    const stage = await waitFor(() => {
      const el = dialog.querySelector<HTMLElement>('[data-slot="avatar-crop-stage"]');
      expect(el).toBeTruthy();
      return el!;
    });

    expect(createObjectURLSpy).toHaveBeenCalledTimes(1);
    const previewBlob: unknown = createObjectURLSpy.mock.calls[0]?.[0];
    if (!(previewBlob instanceof Blob)) {
      throw new Error('Expected static preview Blob');
    }
    expect(previewBlob).not.toBe(avifFile);
    expect(previewBlob.type).toBe('image/png');
    expect(stage.querySelector('img')?.getAttribute('src')).toBe('blob:https://memoh.local/avatar-1');

    await user.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => {
      expect(onUpload).toHaveBeenCalledTimes(1);
      expect(screen.queryByRole('dialog')).toBeNull();
    });
    expect(onUpload.mock.calls[0]?.[0]?.contentType).toBe('image/png');
    expect(drawImageSpy).toHaveBeenLastCalledWith(expect.anything(), 200, 0, 400, 400, 0, 0, 256, 256);
    expect(revokeObjectURLSpy).toHaveBeenCalledWith('blob:https://memoh.local/avatar-1');
    expect(bitmapCloseSpy).toHaveBeenCalledTimes(1);
  });

  it('displays localized avatar format hints including AVIF and first-frame guidance across en-US, zh-CN, and ja-JP', async () => {
    const user = userEvent.setup();
    await setPortalLocale('zh-CN');
    await setPortalLocale('ja-JP');
    await setPortalLocale('en-US');

    const enHint = getMessages('en-US').avatar_formatHint();
    const zhHint = getMessages('zh-CN').avatar_formatHint();
    const jaHint = getMessages('ja-JP').avatar_formatHint();

    expect(enHint).toContain('PNG, JPEG, GIF, WebP, or AVIF');
    expect(enHint).toContain('first frame');
    expect(zhHint).toContain('PNG');
    expect(zhHint).toContain('GIF');
    expect(zhHint).toContain('WebP');
    expect(zhHint).toContain('AVIF');
    expect(zhHint).toMatch(/[\u4e00-\u9fff]/);
    expect(zhHint).not.toBe(enHint);
    expect(jaHint).toContain('PNG');
    expect(jaHint).toContain('GIF');
    expect(jaHint).toContain('WebP');
    expect(jaHint).toContain('AVIF');
    expect(jaHint).toMatch(/[\u3040-\u30ff]/);
    expect(jaHint).not.toBe(enHint);

    setActiveLocale('zh-CN');
    renderEditor();
    await user.click(screen.getByRole('button', { name: getMessages('zh-CN').avatar_change() }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText(zhHint)).toBeTruthy();
  });
});
