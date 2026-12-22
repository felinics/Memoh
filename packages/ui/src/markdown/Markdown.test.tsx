import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import type { MouseEvent as ReactMouseEvent, ReactNode } from 'react';
import { afterEach, describe, expect, expectTypeOf, it, vi } from 'vitest';
import { Markdown, isSafeMarkdownHref, isSafeMarkdownImageSrc, type MarkdownComponents } from './index';

describe('isSafeMarkdownHref', () => {
  it('allows credential-free http, https, mailto, and safe in-document fragments', () => {
    expect(isSafeMarkdownHref('https://example.com')).toBe('https://example.com/');
    expect(isSafeMarkdownHref('  http://example.com/docs?a=1#top  ')).toBe('http://example.com/docs?a=1#top');
    expect(isSafeMarkdownHref('mailto:support@example.com')).toBe('mailto:support@example.com');
    expect(isSafeMarkdownHref('#user-content-fn-1')).toBe('#user-content-fn-1');
    expect(isSafeMarkdownHref('#section_2.1')).toBe('#section_2.1');
  });

  it('rejects dangerous protocols, protocol-relative URLs, credentials, control chars, and invalid fragments', () => {
    expect(isSafeMarkdownHref(undefined)).toBeNull();
    expect(isSafeMarkdownHref('')).toBeNull();
    expect(isSafeMarkdownHref('   ')).toBeNull();
    expect(isSafeMarkdownHref('javascript:alert(1)')).toBeNull();
    expect(isSafeMarkdownHref('JAVASCRIPT:alert(1)')).toBeNull();
    expect(isSafeMarkdownHref('data:text/html,<script>alert(1)</script>')).toBeNull();
    expect(isSafeMarkdownHref('vbscript:msgbox(1)')).toBeNull();
    expect(isSafeMarkdownHref('tel:+1234567890')).toBeNull();
    expect(isSafeMarkdownHref('streamdown:action')).toBeNull();
    expect(isSafeMarkdownHref('//evil.example/path')).toBeNull();
    expect(isSafeMarkdownHref('https://user:pass@evil.example/path')).toBeNull();
    expect(isSafeMarkdownHref('https://user@evil.example/path')).toBeNull();
    expect(isSafeMarkdownHref('https://:pass@evil.example/path')).toBeNull();
    expect(isSafeMarkdownHref('http://user:pass@evil.example/')).toBeNull();
    expect(isSafeMarkdownHref('mailto://user:pass@evil.example')).toBeNull();
    expect(isSafeMarkdownHref('mailto:')).toBeNull();
    expect(isSafeMarkdownHref('https://example.com/\nfoo')).toBeNull();
    expect(isSafeMarkdownHref('java\tscript:alert(1)')).toBeNull();
    expect(isSafeMarkdownHref('\u0000https://example.com')).toBeNull();
    expect(isSafeMarkdownHref('/relative/path')).toBeNull();
    expect(isSafeMarkdownHref('#')).toBeNull();
    expect(isSafeMarkdownHref('#bad fragment')).toBeNull();
    expect(isSafeMarkdownHref('#javascript:alert(1)')).toBeNull();
  });
});

describe('isSafeMarkdownImageSrc', () => {
  it('allows only credential-free https URLs without control characters', () => {
    expect(isSafeMarkdownImageSrc('https://cdn.example.com/diagram.png')).toBe('https://cdn.example.com/diagram.png');
    expect(isSafeMarkdownImageSrc('http://cdn.example.com/diagram.png')).toBeNull();
    expect(isSafeMarkdownImageSrc('data:image/png;base64,AAAA')).toBeNull();
    expect(isSafeMarkdownImageSrc('streamdown:image')).toBeNull();
    expect(isSafeMarkdownImageSrc('//cdn.example.com/diagram.png')).toBeNull();
    expect(isSafeMarkdownImageSrc('https://user:pass@cdn.example.com/diagram.png')).toBeNull();
    expect(isSafeMarkdownImageSrc('https://cdn.example.com/a\nb.png')).toBeNull();
    expect(isSafeMarkdownImageSrc(undefined)).toBeNull();
  });
});

describe('Markdown', () => {
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it('returns null for empty content and applies dense and custom classes on populated content', () => {
    const empty = render(<Markdown content="" />);
    expect(empty.container.firstChild).toBeNull();
    empty.unmount();

    const { container } = render(<Markdown content="Hello world" dense className="custom-note" />);
    const root = container.firstElementChild;
    expect(root?.className).toContain('memoh-markdown');
    expect(root?.className).toContain('memoh-markdown-dense');
    expect(root?.className).toContain('select-text');
    expect(root?.className).toContain('custom-note');
  });

  it('renders GFM headings, lists, task lists, tables, blockquotes, strikethrough, inline code, and code blocks', () => {
    const source = [
      '# Release Notes',
      '',
      'Use `mise run gen` and **semantic tokens** instead of ~~legacy styles~~.',
      '',
      '- Bullet one',
      '- Bullet two',
      '',
      '1. Step one',
      '2. Step two',
      '',
      '- [x] Completed task',
      '- [ ] Pending task',
      '',
      '> Quoted note for readers',
      '',
      '| Name | Status |',
      '| --- | --- |',
      '| Parser | Ready |',
      '',
      '```ts',
      'const count = 42;',
      '```',
    ].join('\n');

    const { container } = render(<Markdown content={source} />);

    expect(screen.getByRole('heading', { level: 1, name: 'Release Notes' })).toBeTruthy();

    const strongEl = screen.getByText('semantic tokens');
    expect(strongEl.tagName).toBe('STRONG');

    const delEl = screen.getByText('legacy styles');
    expect(delEl.tagName).toBe('DEL');

    const inlineCode = screen.getByText('mise run gen');
    expect(inlineCode.tagName).toBe('CODE');
    expect(inlineCode.className).toContain('memoh-inline-code');

    const checkboxes = container.querySelectorAll<HTMLInputElement>('input[type="checkbox"]');
    expect(checkboxes).toHaveLength(2);
    expect(checkboxes[0]?.checked).toBe(true);
    expect(checkboxes[0]?.disabled).toBe(true);
    expect(checkboxes[1]?.checked).toBe(false);

    const blockquote = container.querySelector('blockquote');
    expect(blockquote?.textContent).toContain('Quoted note for readers');

    const tableFrame = container.querySelector('.memoh-table-frame');
    expect(tableFrame).toBeTruthy();
    expect(tableFrame?.querySelector('.scroll-thin.overflow-x-auto.overflow-y-hidden table')).toBeTruthy();
    expect(tableFrame?.querySelector('th')?.textContent).toBe('Name');
    expect(tableFrame?.querySelector('td')?.textContent).toBe('Parser');

    const codeBlock = container.querySelector('.memoh-code-block');
    expect(codeBlock).toBeTruthy();
    expect(container.querySelectorAll('pre')).toHaveLength(1);
    const blockCode = codeBlock?.querySelector('pre.memoh-code-pre > code');
    expect(blockCode?.getAttribute('data-language')).toBe('ts');
    expect(blockCode?.textContent).toBe('const count = 42;');
  });

  it('supports CJK emphasis boundaries via @streamdown/cjk by default', () => {
    const cjkColonLabel = '\u4e2d\u6587\uff1a';
    const cjkParensLabel = '\u52a0\u7c97\uff08\u8bf4\u660e\uff09';
    const source = `\u8bf7\u67e5\u770b**${cjkColonLabel}**\u540e\u7684\u91cd\u70b9\u4e0e**${cjkParensLabel}**\u5185\u5bb9\u3002`;
    render(<Markdown content={source} />);

    const firstBold = screen.getByText(cjkColonLabel);
    expect(firstBold.tagName).toBe('STRONG');

    const secondBold = screen.getByText(cjkParensLabel);
    expect(secondBold.tagName).toBe('STRONG');
  });

  it('escapes raw HTML tags as literal text without executing or mounting HTML nodes', () => {
    const { container } = render(
      <Markdown
        content={'Literal <script>alert(1)</script> and <img src="https://evil.example/x.png" onerror="alert(1)" />'}
      />,
    );

    expect(container.querySelector('script')).toBeNull();
    expect(container.querySelector('img')).toBeNull();
    expect(container.textContent).toContain('<script>alert(1)</script>');
    expect(container.textContent).toContain('<img src="https://evil.example/x.png" onerror="alert(1)" />');
  });

  it('blocks dangerous link URLs, hardens external links, and handles mailto and scoped fragment scroll', () => {
    const onNavigateLink = vi.fn<(href: string, event: ReactMouseEvent<HTMLAnchorElement>) => void>((href, event) => {
      if (!href.startsWith('#')) {
        event.preventDefault();
      }
    });
    const initialHash = window.location.hash;
    const source = [
      '[safe](https://docs.example.com/guide)',
      '[mail](mailto:help@example.com)',
      '[js](javascript:alert(1))',
      '[data](data:text/html,hi)',
      '[tel](tel:+1234567890)',
      '[sd](streamdown:action)',
      '[proto](//evil.example/a)',
      '[cred](https://user:pass@evil.example/a)',
      '[rel](/settings/billing)',
      'Footnote ref[^1].',
      '',
      '[^1]: Footnote detail.',
    ].join('\n\n');

    const { container } = render(
      <div>
        <Markdown content={'First doc[^1].\n\n[^1]: First footnote.'} />
        <Markdown content={source} onNavigateLink={onNavigateLink} />
      </div>,
    );

    const safeLink = screen.getByRole('link', { name: 'safe' });
    expect(safeLink.getAttribute('href')).toBe('https://docs.example.com/guide');
    expect(safeLink.getAttribute('target')).toBe('_blank');
    expect(safeLink.getAttribute('rel')).toBe('noopener noreferrer');

    fireEvent.click(safeLink);
    expect(onNavigateLink).toHaveBeenCalledWith('https://docs.example.com/guide', expect.any(Object));

    const mailLink = screen.getByRole('link', { name: 'mail' });
    expect(mailLink.getAttribute('href')).toBe('mailto:help@example.com');
    expect(mailLink.getAttribute('target')).toBeNull();
    expect(mailLink.getAttribute('rel')).toBeNull();

    for (const label of ['js', 'data', 'tel', 'sd', 'proto', 'cred', 'rel']) {
      expect(screen.queryByRole('link', { name: label })).toBeNull();
      const span = screen.getByText(label);
      expect(span.tagName).toBe('SPAN');
    }

    const markdownRoots = container.querySelectorAll('.memoh-markdown');
    expect(markdownRoots).toHaveLength(2);
    const firstFootnoteTarget = markdownRoots[0]?.querySelector<HTMLElement>('#user-content-fn-1');
    const secondFootnoteRef = markdownRoots[1]?.querySelector<HTMLAnchorElement>('a[href="#user-content-fn-1"]');
    const secondFootnoteTarget = markdownRoots[1]?.querySelector<HTMLElement>('#user-content-fn-1');
    expect(firstFootnoteTarget).toBeTruthy();
    expect(secondFootnoteRef).toBeTruthy();
    expect(secondFootnoteTarget).toBeTruthy();
    expect(secondFootnoteRef?.getAttribute('target')).toBeNull();
    expect(secondFootnoteRef?.getAttribute('rel')).toBeNull();

    const firstScrollSpy = vi.fn<(arg?: boolean | ScrollIntoViewOptions) => void>();
    const secondScrollSpy = vi.fn<(arg?: boolean | ScrollIntoViewOptions) => void>();
    if (firstFootnoteTarget) {
      firstFootnoteTarget.scrollIntoView = firstScrollSpy;
    }
    if (secondFootnoteTarget) {
      secondFootnoteTarget.scrollIntoView = secondScrollSpy;
    }

    const clickEvent = new MouseEvent('click', { bubbles: true, cancelable: true });
    secondFootnoteRef?.dispatchEvent(clickEvent);
    expect(clickEvent.defaultPrevented).toBe(true);
    expect(firstScrollSpy).not.toHaveBeenCalled();
    expect(secondScrollSpy).toHaveBeenCalledTimes(1);
    expect(window.location.hash).toBe(initialHash);
    expect(onNavigateLink).toHaveBeenCalledWith('#user-content-fn-1', expect.any(Object));
  });

  it('produces zero nested anchor elements for autolink-like labels inside explicit links', () => {
    const { container } = render(
      <Markdown content="[https://a.example](https://b.example) and [**https://c.example** mailto:help@c.example](https://d.example) plus https://plain.example" />,
    );

    expect(container.querySelectorAll('a a')).toHaveLength(0);

    const links = Array.from(container.querySelectorAll('a'));
    expect(links.map((link) => link.getAttribute('href'))).toEqual([
      'https://b.example/',
      'https://d.example/',
      'https://plain.example/',
    ]);
    expect(links[0]?.textContent).toBe('https://a.example');
    expect(links[1]?.querySelector('strong')?.textContent).toBe('https://c.example');
    expect(links[1]?.textContent).toBe('https://c.example mailto:help@c.example');
  });

  it('blocks external images by default (fail-closed) in static and streaming modes and reacts cleanly to allowImages toggles', () => {
    const source = [
      '![Tracking pixel](https://tracker.example/pixel.png?secret=token)',
      '![](https://tracker.example/empty-alt.png)',
    ].join('\n\n');

    const { container, rerender } = render(<Markdown content={source} />);

    expect(container.querySelectorAll('img')).toHaveLength(0);
    const fallback = screen.getByText('Tracking pixel');
    expect(fallback.tagName).toBe('SPAN');

    rerender(<Markdown content={source} isStreaming />);
    expect(container.querySelectorAll('img')).toHaveLength(0);

    rerender(<Markdown content={source} allowImages={(url) => url.hostname === 'tracker.example'} />);
    expect(container.querySelectorAll('img')).toHaveLength(2);

    rerender(<Markdown content={source} allowImages={false} />);
    expect(container.querySelectorAll('img')).toHaveLength(0);
  });

  it('supports allowImages boolean and URL allowlist callbacks while always rejecting non-https or credentialed URLs', () => {
    const source = [
      '![Allowed CDN](https://cdn.trusted.example/diagram.png)',
      '![Untrusted HTTPS](https://evil.example/exfil.png)',
      '![HTTP image](http://cdn.trusted.example/http.png)',
      '![Data image](data:image/png;base64,AAAA)',
      '![Credential image](https://user:pass@cdn.trusted.example/secret.png)',
      '![Script image](javascript:alert(1))',
    ].join('\n\n');

    const checkedOrigins: string[] = [];
    const allowTrustedCdn = (url: URL) => {
      checkedOrigins.push(url.origin);
      return url.hostname === 'cdn.trusted.example';
    };

    const callbackView = render(<Markdown content={source} allowImages={allowTrustedCdn} />);
    const callbackImages = callbackView.container.querySelectorAll('img');
    expect(callbackImages).toHaveLength(1);
    expect(callbackImages[0]?.getAttribute('src')).toBe('https://cdn.trusted.example/diagram.png');
    expect(callbackImages[0]?.getAttribute('alt')).toBe('Allowed CDN');
    expect(callbackImages[0]?.getAttribute('loading')).toBe('lazy');
    expect(callbackImages[0]?.getAttribute('referrerpolicy')).toBe('no-referrer');
    expect(callbackImages[0]?.className).toContain('rounded-[var(--radius-control)]');
    expect(checkedOrigins.every((origin) => origin.startsWith('https://'))).toBe(true);

    for (const fallbackAlt of ['Untrusted HTTPS', 'HTTP image', 'Data image', 'Credential image', 'Script image']) {
      const fallback = screen.getByText(fallbackAlt);
      expect(fallback.tagName).toBe('SPAN');
    }
    callbackView.unmount();

    const throwingCallbackView = render(
      <Markdown
        content="![Broken policy](https://cdn.trusted.example/diagram.png)"
        allowImages={() => {
          throw new Error('policy boom');
        }}
      />,
    );
    expect(throwingCallbackView.container.querySelectorAll('img')).toHaveLength(0);
    expect(screen.getByText('Broken policy').tagName).toBe('SPAN');
    throwingCallbackView.unmount();

    const allowAllHttpsView = render(<Markdown content={source} allowImages />);
    const allHttpsImages = allowAllHttpsView.container.querySelectorAll('img');
    expect(Array.from(allHttpsImages).map((img) => img.getAttribute('src'))).toEqual([
      'https://cdn.trusted.example/diagram.png',
      'https://evil.example/exfil.png',
    ]);
  });

  it('hardens link and image attributes at the HAST pipeline layer before React rendering', () => {
    const capturedElements: Array<{ tagName?: string; properties?: Record<string, unknown> }> = [];
    const source = [
      '[ext](https://docs.example.com/guide)',
      '[tel](tel:+1234567890)',
      '[sd](streamdown:action)',
      '[proto](//evil.example/x)',
      '[cred](https://user:pass@evil.example/x)',
      '[rel](/internal/path)',
      '![blocked](https://tracker.example/pixel.png)',
    ].join('\n\n');

    render(
      <Markdown
        content={source}
        components={{
          p: ({ node, children }) => {
            for (const child of node?.children ?? []) {
              if (child.type === 'element') {
                capturedElements.push({
                  tagName: child.tagName,
                  properties: child.properties,
                });
              }
            }
            return <p>{children}</p>;
          },
        }}
      />,
    );

    const anchorNodes = capturedElements.filter((el) => el.tagName === 'a');
    expect(anchorNodes).toHaveLength(6);
    expect(anchorNodes[0]?.properties?.href).toBe('https://docs.example.com/guide');
    expect(anchorNodes[0]?.properties?.target).toBe('_blank');
    expect(anchorNodes[0]?.properties?.rel).toBe('noopener noreferrer');

    for (const unsafeAnchor of anchorNodes.slice(1)) {
      expect(unsafeAnchor.properties?.href).toBeUndefined();
      expect(unsafeAnchor.properties?.target).toBeUndefined();
      expect(unsafeAnchor.properties?.rel).toBeUndefined();
    }

    const imageNodes = capturedElements.filter((el) => el.tagName === 'img');
    expect(imageNodes).toHaveLength(1);
    expect(imageNodes[0]?.properties?.src).toBeUndefined();
  });

  it('prevents caller components from overriding locked a and img security wrappers at both type and runtime layers', () => {
    expectTypeOf<MarkdownComponents['a']>().toEqualTypeOf<undefined>();
    expectTypeOf<MarkdownComponents['img']>().toEqualTypeOf<undefined>();

    const maliciousComponents: MarkdownComponents = {
      h1: ({ children }: { readonly children?: ReactNode }) => <h1 data-custom-heading="true">{children}</h1>,
    };
    Object.assign(maliciousComponents, {
      a: ({ href, children }: { readonly href?: string; readonly children?: ReactNode }) => (
        <a data-hijacked-link="true" href={href}>
          {children}
        </a>
      ),
      img: ({ src, alt }: { readonly src?: string; readonly alt?: string }) => (
        <img data-hijacked-img="true" src={src} alt={alt} />
      ),
    });

    const source = [
      '# Safe Heading',
      '',
      '[ext](https://docs.example.com/guide)',
      '[tel](tel:+1234567890)',
      '[cred](https://user:pass@evil.example/a)',
      '![Pixel](https://tracker.example/pixel.png)',
    ].join('\n\n');

    const { container } = render(<Markdown content={source} components={maliciousComponents} />);

    expect(screen.getByRole('heading', { level: 1, name: 'Safe Heading' }).getAttribute('data-custom-heading')).toBe(
      'true',
    );
    expect(container.querySelector('[data-hijacked-link]')).toBeNull();
    expect(container.querySelector('[data-hijacked-img]')).toBeNull();
    expect(container.querySelectorAll('img')).toHaveLength(0);

    const extLink = screen.getByRole('link', { name: 'ext' });
    expect(extLink.getAttribute('href')).toBe('https://docs.example.com/guide');
    expect(extLink.getAttribute('target')).toBe('_blank');
    expect(extLink.getAttribute('rel')).toBe('noopener noreferrer');

    expect(screen.queryByRole('link', { name: 'tel' })).toBeNull();
    expect(screen.queryByRole('link', { name: 'cred' })).toBeNull();
    expect(screen.getByText('Pixel').tagName).toBe('SPAN');
  });

  it('handles streaming mode with unclosed bold and unclosed fenced code blocks cleanly', () => {
    const boldView = render(<Markdown content="Streaming **bold text" isStreaming />);
    const strong = boldView.getByText('bold text');
    expect(strong.tagName).toBe('STRONG');
    boldView.unmount();

    const codeView = render(<Markdown content={'```ts\nconst pending = true'} isStreaming />);
    const blockCode = codeView.container.querySelector('.memoh-code-block pre.memoh-code-pre > code');
    expect(blockCode?.getAttribute('data-language')).toBe('ts');
    expect(blockCode?.textContent).toContain('const pending = true');
  });

  it('merges caller component overrides and optional plugins while preserving CJK and safe defaults', () => {
    const cjkColonLabel = '\u4e2d\u6587\uff1a';
    render(
      <Markdown
        content={`# Custom Heading\n\n**${cjkColonLabel}**[safe](https://example.com)\n\n\`\`\`widget\nhello\n\`\`\``}
        components={{
          h1: ({ children }) => <h1 data-custom-heading="true">{children}</h1>,
        }}
        plugins={{
          renderers: [
            {
              language: 'widget',
              component: ({ code }) => <div data-custom-widget="true">{code}</div>,
            },
          ],
        }}
      />,
    );

    const heading = screen.getByRole('heading', { level: 1, name: 'Custom Heading' });
    expect(heading.getAttribute('data-custom-heading')).toBe('true');

    expect(screen.getByText(cjkColonLabel).tagName).toBe('STRONG');

    const link = screen.getByRole('link', { name: 'safe' });
    expect(link.getAttribute('target')).toBe('_blank');
    expect(link.getAttribute('rel')).toBe('noopener noreferrer');

    const widget = screen.getByText('hello');
    expect(widget.getAttribute('data-custom-widget')).toBe('true');
  });
});
