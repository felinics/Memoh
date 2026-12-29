import { create } from '@bufbuild/protobuf';
import { ChatAttachmentSchema } from '@memoh/api-sdk';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { ChatAttachmentList, ComposerAttachmentStrip } from './ChatMedia';

const TINY_PNG_DATA_URL =
  'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII=';

beforeEach(() => {
  setActiveLocale('en-US');
  setActiveTenantId('tenant-1');
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

it('renders user image and file attachments, lightbox preview, and composer staged strip', () => {
  const onRemove = vi.fn<(id: string) => void>();
  render(
    <div>
      <ChatAttachmentList
        attachments={[
          create(ChatAttachmentSchema, {
            kind: 'image',
            mimeType: 'image/png',
            name: 'shot.png',
            url: TINY_PNG_DATA_URL,
            sizeBytes: 512n,
          }),
          create(ChatAttachmentSchema, {
            kind: 'file',
            mimeType: 'application/pdf',
            name: 'spec.pdf',
            sizeBytes: 1536n,
          }),
        ]}
      />
      <ComposerAttachmentStrip
        items={[
          {
            id: 'att-1',
            name: 'notes.md',
            kind: 'file',
            mimeType: 'text/markdown',
            sizeBytes: 256,
            uploading: false,
          },
        ]}
        onRemove={onRemove}
      />
    </div>,
  );
  expect(screen.getByText('spec.pdf')).toBeTruthy();
  expect(screen.getByText('1.5 KB')).toBeTruthy();
  expect(screen.getByText('notes.md')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Enlarge shot.png' }));
  expect(screen.getByRole('dialog', { name: 'shot.png' })).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Fit' })).toBeTruthy();
  expect(screen.getByRole('button', { name: '100%' })).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Close' }));
  expect(screen.queryByRole('dialog')).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Remove notes.md' }));
  expect(onRemove).toHaveBeenCalledWith('att-1');
});
