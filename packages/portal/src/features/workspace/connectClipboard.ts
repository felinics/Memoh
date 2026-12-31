export type ClipboardWriteResult = 'copied' | 'unavailable' | 'aborted' | 'failed';

/**
 * Writes a secret string to the system clipboard using the browser Clipboard API without ever rendering it into
 * the DOM or falling back to hidden textareas or `document.execCommand`.
 *
 * When `ClipboardItem` + `navigator.clipboard.write` are available, the write call begins synchronously inside the
 * click handler so user activation survives async preflight checks inside `produce`.
 */
export async function writePrivateClipboard(
  produce: () => Promise<string>,
  signal: AbortSignal,
): Promise<ClipboardWriteResult> {
  if (signal.aborted) return 'aborted';
  if (typeof navigator === 'undefined' || !navigator.clipboard) {
    return 'unavailable';
  }

  const clipboard = navigator.clipboard;
  if (typeof clipboard.write === 'function' && typeof ClipboardItem === 'function') {
    let aborted = false;
    const blobPromise = new Promise<Blob>((resolve, reject) => {
      const onAbort = () => {
        aborted = true;
        reject(new Error('clipboard_aborted'));
      };
      if (signal.aborted) {
        onAbort();
        return;
      }
      signal.addEventListener('abort', onAbort, { once: true });
      void produce()
        .then((value) => {
          signal.removeEventListener('abort', onAbort);
          if (aborted || signal.aborted) {
            reject(new Error('clipboard_aborted'));
            return;
          }
          if (!value) {
            reject(new Error('clipboard_empty'));
            return;
          }
          resolve(new Blob([value], { type: 'text/plain' }));
        })
        .catch(() => {
          signal.removeEventListener('abort', onAbort);
          reject(new Error(signal.aborted ? 'clipboard_aborted' : 'clipboard_failed'));
        });
    });
    // Prevent an unhandled rejection if the clipboard host drops the pending item on abort or failure.
    void blobPromise.catch(() => undefined);

    try {
      await clipboard.write([new ClipboardItem({ 'text/plain': blobPromise })]);
      return signal.aborted || aborted ? 'aborted' : 'copied';
    } catch {
      return signal.aborted || aborted ? 'aborted' : 'failed';
    }
  }

  if (typeof clipboard.writeText !== 'function') {
    return 'unavailable';
  }

  try {
    const value = await produce();
    if (signal.aborted) return 'aborted';
    if (!value) return 'failed';
    await clipboard.writeText(value);
    return signal.aborted ? 'aborted' : 'copied';
  } catch {
    return signal.aborted ? 'aborted' : 'failed';
  }
}
