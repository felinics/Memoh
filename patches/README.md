# Dependency patches

This directory contains pnpm patches that are applied during install. Treat each
patch as a local upstream delta: keep it small, documented, and removable.

## @novnc/novnc@1.7.0.patch

`clipboardPasteFrom` replaces unsupported Unicode with `?` on legacy servers and
returns no result. Cloud must not send a paste chord after silently corrupting
text. The patch returns success/failure and rejects non-Latin-1 characters before
writing a legacy ClientCutText frame. Negotiated Extended Clipboard retains
upstream Notify/Request/Provide behavior: announce before the paste chord, and
provide text when requested. Do not send unsolicited Provide regardless of the
server's advertised maximum size (which can be zero).

The caller bounds UTF-8 input to 48 KiB. Remove when upstream exposes an equivalent
lossless, result-bearing clipboard API. On upgrade, verify against the deployed
Kibotos x11vnc stack. TigerVNC evidence does not establish x11vnc support.

Protocol reference: https://github.com/rfbproto/rfbproto/blob/master/rfbproto.rst#extended-clipboard-pseudo-encoding

## monaco-editor@0.52.2.patch

Closing a file immediately after focusing the editor or moving the cursor can
dispose the word highlighter before its 50 ms delay expires. Its pending promise
then rejects with an unhandled cancellation. Both listeners now use Monaco's
existing error handler, which ignores cancellation and reports other errors.

Remove when upstream handles both cancellations. Verify by saving and closing
immediately after focus and cursor movement, then check word highlighting on
a reopened file.
