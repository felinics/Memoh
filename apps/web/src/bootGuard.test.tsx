import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { runInThisContext } from 'node:vm';
import { afterEach, describe, expect, it } from 'vitest';

const INDEX_HTML_PATH = resolve(import.meta.dirname, '../index.html');
const INDEX_HTML = readFileSync(INDEX_HTML_PATH, 'utf8');

type BootGuardWindow = Window & {
  __memohClearBootGuard?: () => void;
};

function parseIndexHtml(): {
  headGuardScript: string;
  bodyCopyScript: string;
  styleText: string;
  rootEl: HTMLElement;
  splashEl: HTMLElement;
} {
  const parsed = new DOMParser().parseFromString(INDEX_HTML, 'text/html');
  const headScripts = Array.from(parsed.head.querySelectorAll('script'));
  const guardScript = headScripts.find((el) => el.textContent?.includes('__memohClearBootGuard'));
  if (!guardScript?.textContent) {
    throw new Error('Boot guard inline <script> not found in oss/apps/web/index.html');
  }

  const bodyScripts = Array.from(parsed.body.querySelectorAll('script'));
  const copyScript = bodyScripts.find((el) => el.textContent?.includes('data-boot-text'));
  if (!copyScript?.textContent) {
    throw new Error('Localized boot copy <script> not found in oss/apps/web/index.html');
  }

  const root = parsed.body.querySelector('#root');
  const splash = parsed.body.querySelector('#boot-splash');
  if (!(root instanceof HTMLElement) || !(splash instanceof HTMLElement)) {
    throw new Error('#root or #boot-splash not found in oss/apps/web/index.html');
  }

  const styleText = Array.from(parsed.head.querySelectorAll('style'))
    .map((el) => el.textContent ?? '')
    .join('\n');

  return {
    headGuardScript: guardScript.textContent,
    bodyCopyScript: copyScript.textContent,
    styleText,
    rootEl: document.importNode(root, true),
    splashEl: document.importNode(splash, true),
  };
}

function executeInlineScript(scriptSource: string): void {
  const runner = runInThisContext(
    `(function (window, document, Element, Node, ErrorEvent, localStorage, navigator) {\n${scriptSource}\n})`,
  ) as (
    win: Window,
    doc: Document,
    elCtor: typeof Element,
    nodeCtor: typeof Node,
    errEventCtor: typeof ErrorEvent,
    storage: Storage,
    nav: Navigator,
  ) => void;
  runner(window, document, window.Element, window.Node, window.ErrorEvent, window.localStorage, window.navigator);
}

function installBootGuard({ mountBody = true }: { mountBody?: boolean } = {}): {
  rootEl: HTMLElement;
  splashEl: HTMLElement;
  detailEl: HTMLElement;
  styleText: string;
  bodyCopyScript: string;
  mountSplashBody: () => void;
} {
  const { headGuardScript, bodyCopyScript, styleText, rootEl, splashEl } = parseIndexHtml();
  const mountSplashBody = () => {
    document.body.append(rootEl, splashEl);
  };
  if (mountBody) {
    mountSplashBody();
  }

  executeInlineScript(headGuardScript);

  const detailEl = splashEl.querySelector('#boot-splash-detail');
  if (!(detailEl instanceof HTMLElement)) {
    throw new Error('#boot-splash-detail not found inside #boot-splash');
  }

  return { rootEl, splashEl, detailEl, styleText, bodyCopyScript, mountSplashBody };
}

function dispatchUnhandledRejection(reason: unknown): void {
  const event = new Event('unhandledrejection');
  Object.defineProperty(event, 'reason', { value: reason, configurable: true });
  window.dispatchEvent(event);
}

describe('OSS portal progressive boot splash and pre-mount boot guard (index.html)', () => {
  afterEach(() => {
    (window as BootGuardWindow).__memohClearBootGuard?.();
    localStorage.removeItem('memoh:locale');
    document.body.innerHTML = '';
  });

  it('ships progressive cold-boot splash choreography, reduced-motion styling, and localized zh/ja copy', () => {
    const { splashEl, styleText, bodyCopyScript } = installBootGuard();

    expect(splashEl.getAttribute('role')).toBe('status');
    expect(splashEl.getAttribute('aria-live')).toBe('polite');
    expect(splashEl.querySelector('.boot-splash-mark')).not.toBeNull();
    expect(splashEl.querySelector('.boot-splash-track .boot-splash-seg')).not.toBeNull();
    expect(splashEl.querySelector('.boot-splash-connecting')?.textContent).toBe('Loading Memoh…');
    expect(splashEl.querySelector('.boot-splash-slow')?.textContent).toContain('Taking longer than usual');

    expect(styleText).toContain('animation: boot-splash-in 180ms cubic-bezier(0.16, 1, 0.3, 1) 200ms forwards');
    expect(styleText).toContain('animation: boot-splash-in 240ms ease-out 800ms forwards');
    expect(styleText).toContain('animation: boot-splash-sweep 1.2s linear infinite');
    expect(styleText).toContain('.boot-splash.is-leaving');
    expect(styleText).toContain('@media (prefers-reduced-motion: reduce)');

    localStorage.setItem('memoh:locale', 'zh-CN');
    executeInlineScript(bodyCopyScript);

    const zhConnecting = splashEl.querySelector('[data-boot-text="connecting"]')?.textContent ?? '';
    const zhSlowTitle = splashEl.querySelector('[data-boot-text="slowTitle"]')?.textContent ?? '';
    const zhSlowBody = splashEl.querySelector('[data-boot-text="slowBody"]')?.textContent ?? '';
    const zhFailedTitle = splashEl.querySelector('[data-boot-text="failedTitle"]')?.textContent ?? '';

    expect(zhConnecting).not.toBe('Loading Memoh…');
    expect(zhConnecting).toContain('Memoh');
    expect(/[\u4e00-\u9fff]/.test(zhConnecting)).toBe(true);
    expect(/[\u4e00-\u9fff]/.test(zhSlowTitle)).toBe(true);
    expect(/[\u4e00-\u9fff]/.test(zhSlowBody)).toBe(true);
    expect(/[\u4e00-\u9fff]/.test(zhFailedTitle)).toBe(true);
  });

  it('activates #boot-splash.is-failed on entry module script load error and ignores unrelated elements', () => {
    const { splashEl, detailEl } = installBootGuard();

    const img = document.createElement('img');
    img.src = '/avatar.png';
    document.body.append(img);
    img.dispatchEvent(new Event('error', { bubbles: false }));
    expect(splashEl.classList.contains('is-failed')).toBe(false);

    const moduleScript = document.createElement('script');
    moduleScript.type = 'module';
    moduleScript.src = '/assets/index-entry.js';
    document.head.append(moduleScript);
    moduleScript.dispatchEvent(new Event('error', { bubbles: false }));
    moduleScript.remove();

    expect(splashEl.classList.contains('is-failed')).toBe(true);
    expect(splashEl.getAttribute('role')).toBe('alert');
    expect(splashEl.getAttribute('aria-live')).toBe('assertive');
    expect(detailEl.textContent).toContain('Failed to load');
    expect(detailEl.textContent).toContain('/assets/index-entry.js');
  });

  it('captures pre-body stylesheet load error and reveals #boot-splash once parsed', () => {
    const { splashEl, detailEl, mountSplashBody } = installBootGuard({ mountBody: false });

    const link = document.createElement('link');
    link.rel = 'stylesheet';
    link.href = '/assets/index-style.css';
    document.head.append(link);
    link.dispatchEvent(new Event('error', { bubbles: false }));
    link.remove();

    expect(splashEl.classList.contains('is-failed')).toBe(false);

    mountSplashBody();
    document.dispatchEvent(new Event('DOMContentLoaded'));

    expect(splashEl.classList.contains('is-failed')).toBe(true);
    expect(detailEl.textContent).toContain('Failed to load');
    expect(detailEl.textContent).toContain('/assets/index-style.css');
  });

  it('captures window ErrorEvent after DOMContentLoaded when #root is empty', () => {
    const { splashEl, detailEl } = installBootGuard();

    document.dispatchEvent(new Event('DOMContentLoaded'));

    window.dispatchEvent(
      new ErrorEvent('error', {
        message: 'ResizeObserver loop completed with undelivered notifications.',
      }),
    );
    expect(splashEl.classList.contains('is-failed')).toBe(false);

    window.dispatchEvent(
      new ErrorEvent('error', {
        message:
          "Uncaught SyntaxError: The requested module '/assets/react.js' does not provide an export named 'useSyncExternalStore'",
        filename: 'https://portal.example.invalid/assets/index.js',
        lineno: 42,
      }),
    );

    expect(splashEl.classList.contains('is-failed')).toBe(true);
    expect(splashEl.getAttribute('role')).toBe('alert');
    expect(splashEl.getAttribute('aria-live')).toBe('assertive');
    expect(detailEl.textContent).toContain('useSyncExternalStore');
    expect(detailEl.textContent).toContain('https://portal.example.invalid/assets/index.js:42');
  });

  it('captures unhandledrejection when #root is empty, truncating long details safely via textContent', () => {
    const { splashEl, detailEl } = installBootGuard();

    const payload = `<img src=x onerror=alert(1)> ${'bootstrap-failure '.repeat(40)}`;
    dispatchUnhandledRejection(new Error(payload));

    expect(splashEl.classList.contains('is-failed')).toBe(true);
    expect(detailEl.childElementCount).toBe(0);
    expect(detailEl.textContent).toContain('<img src=x onerror=alert(1)>');
    expect((detailEl.textContent ?? '').length).toBeLessThanOrEqual(400);
  });

  it('stops capturing errors after window.__memohClearBootGuard() is called', () => {
    const { splashEl } = installBootGuard();
    const win = window as BootGuardWindow;

    expect(typeof win.__memohClearBootGuard).toBe('function');
    win.__memohClearBootGuard?.();
    expect(win.__memohClearBootGuard).toBeUndefined();

    window.dispatchEvent(
      new ErrorEvent('error', {
        message: 'Post-mount uncaught error',
      }),
    );
    dispatchUnhandledRejection('Post-mount rejection');

    expect(splashEl.classList.contains('is-failed')).toBe(false);
  });

  it('does not hijack an already-mounted app when #root has child elements', () => {
    const { rootEl, splashEl } = installBootGuard();

    rootEl.append(document.createElement('main'));

    window.dispatchEvent(
      new ErrorEvent('error', {
        message: 'Late runtime error after mount',
      }),
    );
    dispatchUnhandledRejection(new Error('Late rejection after mount'));

    expect(splashEl.classList.contains('is-failed')).toBe(false);
  });
});
