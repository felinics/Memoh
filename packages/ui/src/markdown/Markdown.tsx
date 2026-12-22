import { cjk } from '@streamdown/cjk';
import {
  Streamdown,
  defaultComponents,
  defaultRehypePlugins,
  type ExtraProps,
  type StreamdownProps,
} from 'streamdown/core';
import { createContext, memo, useContext, useMemo, type ComponentPropsWithoutRef, type MouseEvent } from 'react';
import { cn, prefersReducedMotion } from '../primitives/cn';
import './markdown.css';

export type MarkdownImagePolicy = boolean | ((url: URL) => boolean);

type StripIndexSignature<T> = {
  [K in keyof T as string extends K ? never : number extends K ? never : symbol extends K ? never : K]: T[K];
};

export type MarkdownComponents = Omit<StripIndexSignature<NonNullable<StreamdownProps['components']>>, 'a' | 'img'> & {
  readonly a?: never;
  readonly img?: never;
};

export interface MarkdownProps {
  readonly content: string;
  readonly isStreaming?: boolean;
  readonly dense?: boolean;
  readonly className?: string;
  readonly allowImages?: MarkdownImagePolicy;
  readonly components?: MarkdownComponents;
  readonly plugins?: StreamdownProps['plugins'];
  readonly onNavigateLink?: (href: string, event: MouseEvent<HTMLAnchorElement>) => void;
}

interface MarkdownRuntimeContextValue {
  readonly plugins: NonNullable<StreamdownProps['plugins']>;
  readonly allowImages: MarkdownImagePolicy;
  readonly onNavigateLink?: (href: string, event: MouseEvent<HTMLAnchorElement>) => void;
}

interface SanitizeSchemaLike {
  readonly protocols?: Readonly<Record<string, readonly string[]>>;
  readonly [key: string]: unknown;
}

interface HastNodeLike {
  readonly type?: string;
  readonly tagName?: string;
  properties?: Record<string, unknown>;
  readonly children?: readonly HastNodeLike[];
}

const DEFAULT_PLUGINS: NonNullable<StreamdownProps['plugins']> = { cjk };
const LINK_SAFETY_DISABLED: NonNullable<StreamdownProps['linkSafety']> = { enabled: false };

const SAFE_HASH_ID_RE = /^#[\p{L}\p{N}._%-]+$/u;
const CODE_LANGUAGE_RE = /(?:^|\s)language-([^\s]+)/;

const MarkdownRuntimeContext = createContext<MarkdownRuntimeContextValue>({
  plugins: DEFAULT_PLUGINS,
  allowImages: false,
});
const MarkdownLinkContext = createContext(false);

function hasControlChars(value: string): boolean {
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code <= 0x1f || code === 0x7f) {
      return true;
    }
  }
  return false;
}

/**
 * Validates and normalizes a Markdown link target.
 * Allows only `https:`, `http:`, `mailto:` (without embedded credentials or control characters)
 * plus safe in-document `#id` fragment anchors.
 */
export function isSafeMarkdownHref(rawHref: string | undefined): string | null {
  if (typeof rawHref !== 'string' || hasControlChars(rawHref)) {
    return null;
  }

  const trimmed = rawHref.trim();
  if (!trimmed || trimmed.startsWith('//')) {
    return null;
  }

  if (trimmed.startsWith('#')) {
    return SAFE_HASH_ID_RE.test(trimmed) ? trimmed : null;
  }

  let parsed: URL;
  try {
    parsed = new URL(trimmed);
  } catch {
    return null;
  }

  if (parsed.protocol === 'https:' || parsed.protocol === 'http:') {
    if (parsed.username || parsed.password || !parsed.hostname) {
      return null;
    }
    return parsed.href;
  }

  if (parsed.protocol === 'mailto:') {
    if (
      parsed.username ||
      parsed.password ||
      parsed.hostname ||
      trimmed.slice('mailto:'.length).startsWith('//') ||
      parsed.pathname.trim().length === 0
    ) {
      return null;
    }
    return parsed.href;
  }

  return null;
}

function parseSafeMarkdownImageUrl(rawSrc: string | undefined): URL | null {
  if (typeof rawSrc !== 'string' || hasControlChars(rawSrc)) {
    return null;
  }

  const trimmed = rawSrc.trim();
  if (!trimmed || trimmed.startsWith('//')) {
    return null;
  }

  let parsed: URL;
  try {
    parsed = new URL(trimmed);
  } catch {
    return null;
  }

  if (parsed.protocol !== 'https:' || parsed.username || parsed.password || !parsed.hostname) {
    return null;
  }

  return parsed;
}

/**
 * Validates and normalizes a Markdown image source URL.
 * Allows only credential-free `https:` URLs without control characters.
 */
export function isSafeMarkdownImageSrc(rawSrc: string | undefined): string | null {
  const parsed = parseSafeMarkdownImageUrl(rawSrc);
  return parsed ? parsed.href : null;
}

function resolveAllowedMarkdownImageSrc(rawSrc: string | undefined, allowImages: MarkdownImagePolicy): string | null {
  if (!allowImages) {
    return null;
  }

  const parsed = parseSafeMarkdownImageUrl(rawSrc);
  if (!parsed) {
    return null;
  }

  const safeHref = parsed.href;
  if (allowImages === true) {
    return safeHref;
  }

  try {
    return Object.is(allowImages(new URL(safeHref)), true) ? safeHref : null;
  } catch {
    return null;
  }
}

function readStringProperty(properties: Record<string, unknown>, key: string): string | undefined {
  const value = properties[key];
  return typeof value === 'string' ? value : undefined;
}

function hardenHastTree(node: HastNodeLike, insideAnchor = false): void {
  let nextInsideAnchor = insideAnchor;

  if (node.type === 'element' && node.properties) {
    const props = node.properties;
    if (node.tagName === 'a') {
      const safeHref = insideAnchor ? null : isSafeMarkdownHref(readStringProperty(props, 'href'));
      if (safeHref) {
        props.href = safeHref;
        if (safeHref.startsWith('https:') || safeHref.startsWith('http:')) {
          props.target = '_blank';
          props.rel = 'noopener noreferrer';
        } else {
          delete props.target;
          delete props.rel;
        }
      } else {
        delete props.href;
        delete props.target;
        delete props.rel;
      }
      nextInsideAnchor = true;
    } else if (node.tagName === 'img') {
      const safeSrc = isSafeMarkdownImageSrc(readStringProperty(props, 'src'));
      delete props.srcSet;
      delete props.longDesc;
      if (safeSrc) {
        props.src = safeSrc;
        props.loading = 'lazy';
        props.referrerPolicy = 'no-referrer';
      } else {
        delete props.src;
      }
    } else {
      delete props.href;
      delete props.src;
      delete props.srcSet;
      delete props.longDesc;
      delete props.action;
      delete props.formAction;
      if ('cite' in props) {
        const safeCite = isSafeMarkdownHref(readStringProperty(props, 'cite'));
        if (safeCite) {
          props.cite = safeCite;
        } else {
          delete props.cite;
        }
      }
    }
  }

  if (Array.isArray(node.children)) {
    for (const child of node.children) {
      hardenHastTree(child, nextInsideAnchor);
    }
  }
}

function rehypeHardenMarkdownNodes() {
  return (tree: HastNodeLike) => {
    hardenHastTree(tree);
  };
}

type RehypePluginEntry = NonNullable<StreamdownProps['rehypePlugins']>[number];
type RehypePluginFunction = Extract<RehypePluginEntry, (...args: never[]) => unknown>;
type RehypePluginTuple = [RehypePluginFunction, ...unknown[]];

function isSanitizeSchemaLike(value: unknown): value is SanitizeSchemaLike {
  return typeof value === 'object' && value !== null;
}

function isRehypePluginTuple(value: RehypePluginEntry): value is RehypePluginTuple {
  return Array.isArray(value) && value.length >= 2 && typeof value[0] === 'function';
}

function createHardenedSanitizePlugin(): RehypePluginEntry {
  const baseSanitize = defaultRehypePlugins.sanitize;
  if (!isRehypePluginTuple(baseSanitize)) {
    return baseSanitize;
  }

  const plugin = baseSanitize[0];
  const rawSchema = baseSanitize[1];
  if (!isSanitizeSchemaLike(rawSchema)) {
    return baseSanitize;
  }

  const tightenedSchema: SanitizeSchemaLike = {
    ...rawSchema,
    protocols: {
      ...rawSchema.protocols,
      href: ['http', 'https', 'mailto'],
      src: ['https'],
      cite: ['http', 'https'],
      longDesc: ['https'],
    },
  };

  return [plugin, tightenedSchema];
}

const SAFE_REHYPE_PLUGINS: NonNullable<StreamdownProps['rehypePlugins']> = [
  createHardenedSanitizePlugin(),
  defaultRehypePlugins.undoubleClobberPrefix,
  rehypeHardenMarkdownNodes,
];

function createMarkdownUrlTransform(allowImages: MarkdownImagePolicy): NonNullable<StreamdownProps['urlTransform']> {
  return (url, key, node) => {
    if (node.tagName === 'a' && key === 'href') {
      return isSafeMarkdownHref(url) ?? undefined;
    }
    if (node.tagName === 'img' && key === 'src') {
      return resolveAllowedMarkdownImageSrc(url, allowImages) ?? undefined;
    }
    if (key === 'cite') {
      return isSafeMarkdownHref(url) ?? undefined;
    }
    return undefined;
  };
}

const BLOCK_IMAGES_URL_TRANSFORM = createMarkdownUrlTransform(false);
const ALLOW_HTTPS_IMAGES_URL_TRANSFORM = createMarkdownUrlTransform(true);

function scrollToHashTarget(anchor: HTMLAnchorElement, hashHref: string): void {
  const container = anchor.closest('.memoh-markdown');
  if (!container) return;

  const rawId = hashHref.slice(1);
  if (!rawId) return;

  let decodedId = rawId;
  try {
    decodedId = decodeURIComponent(rawId);
  } catch {
    decodedId = rawId;
  }

  const prefixedId = decodedId.startsWith('user-content-') ? decodedId : `user-content-${decodedId}`;
  let target: HTMLElement | null = null;
  for (const candidate of container.querySelectorAll<HTMLElement>('[id]')) {
    if (candidate.id === decodedId || candidate.id === rawId || candidate.id === prefixedId) {
      target = candidate;
      break;
    }
  }

  if (!target || typeof target.scrollIntoView !== 'function') return;
  target.scrollIntoView({
    behavior: prefersReducedMotion() ? 'auto' : 'smooth',
    block: 'nearest',
  });
}

function shouldDelegateBlockCode(plugins: NonNullable<StreamdownProps['plugins']>, language: string): boolean {
  if (plugins.code) {
    return true;
  }
  if (plugins.mermaid && language === plugins.mermaid.language) {
    return true;
  }
  if (
    plugins.renderers?.some((renderer) =>
      Array.isArray(renderer.language) ? renderer.language.includes(language) : renderer.language === language,
    )
  ) {
    return true;
  }
  return false;
}

type AnchorComponentProps = ComponentPropsWithoutRef<'a'> & ExtraProps;
type StrongComponentProps = ComponentPropsWithoutRef<'strong'> & ExtraProps;
type TableComponentProps = ComponentPropsWithoutRef<'table'> & ExtraProps;
type CodeComponentProps = ComponentPropsWithoutRef<'code'> & ExtraProps & { readonly 'data-block'?: string };
type ImageComponentProps = ComponentPropsWithoutRef<'img'> & ExtraProps;

function MarkdownAnchor({
  node: _node,
  href,
  children,
  target: _target,
  rel: _rel,
  onClick,
  ...rest
}: AnchorComponentProps) {
  const { onNavigateLink } = useContext(MarkdownRuntimeContext);
  const isInsideLink = useContext(MarkdownLinkContext);
  const safeHref = isInsideLink ? null : isSafeMarkdownHref(href);

  if (!safeHref) {
    return (
      <span>
        <MarkdownLinkContext.Provider value={true}>{children}</MarkdownLinkContext.Provider>
      </span>
    );
  }

  const isHashLink = safeHref.startsWith('#');
  const isExternal = safeHref.startsWith('https:') || safeHref.startsWith('http:');

  const handleClick = (event: MouseEvent<HTMLAnchorElement>) => {
    onClick?.(event);
    onNavigateLink?.(safeHref, event);
    if (isHashLink && !event.defaultPrevented) {
      event.preventDefault();
      scrollToHashTarget(event.currentTarget, safeHref);
    }
  };

  if (isExternal) {
    return (
      <a {...rest} href={safeHref} target="_blank" rel="noopener noreferrer" onClick={handleClick}>
        <MarkdownLinkContext.Provider value={true}>{children}</MarkdownLinkContext.Provider>
      </a>
    );
  }

  return (
    <a {...rest} href={safeHref} onClick={handleClick}>
      <MarkdownLinkContext.Provider value={true}>{children}</MarkdownLinkContext.Provider>
    </a>
  );
}

function MarkdownStrong({ node: _node, children, ...rest }: StrongComponentProps) {
  return <strong {...rest}>{children}</strong>;
}

function MarkdownTable({ node: _node, children, ...rest }: TableComponentProps) {
  return (
    <div className="memoh-table-frame">
      <div className="scroll-thin overflow-x-auto overflow-y-hidden">
        <table {...rest}>{children}</table>
      </div>
    </div>
  );
}

function MarkdownCode({ node, className, children, ...rest }: CodeComponentProps) {
  const { plugins } = useContext(MarkdownRuntimeContext);
  if (!('data-block' in rest)) {
    return (
      <code className={cn('memoh-inline-code', className)} {...rest}>
        {children}
      </code>
    );
  }

  const language = CODE_LANGUAGE_RE.exec(className ?? '')?.[1] ?? '';
  if (shouldDelegateBlockCode(plugins, language)) {
    const DefaultCode = defaultComponents.code;
    return (
      <DefaultCode node={node} className={className} {...rest}>
        {children}
      </DefaultCode>
    );
  }

  const codeContent = typeof children === 'string' ? children.replace(/\n$/, '') : children;
  return (
    <div className="memoh-code-block">
      <pre className="memoh-code-pre">
        <code data-language={language || undefined}>{codeContent}</code>
      </pre>
    </div>
  );
}

function MarkdownImage({
  node: _node,
  src,
  alt,
  className,
  loading: _loading,
  referrerPolicy: _referrerPolicy,
  ...rest
}: ImageComponentProps) {
  const { allowImages } = useContext(MarkdownRuntimeContext);
  const safeSrc = resolveAllowedMarkdownImageSrc(src, allowImages);
  if (!safeSrc) {
    return <span>{alt || ''}</span>;
  }

  return (
    <img
      {...rest}
      src={safeSrc}
      alt={alt ?? ''}
      loading="lazy"
      referrerPolicy="no-referrer"
      className={cn('my-2 block max-w-full rounded-[var(--radius-control)]', className)}
    />
  );
}

const DEFAULT_COMPONENTS: NonNullable<StreamdownProps['components']> = {
  a: MarkdownAnchor,
  strong: MarkdownStrong,
  table: MarkdownTable,
  code: MarkdownCode,
  img: MarkdownImage,
};

/**
 * Shared safe Markdown renderer backed by `streamdown/core` and `@streamdown/cjk`.
 * Raw HTML is always escaped as literal text, links are restricted to safe protocols or scoped
 * in-document anchors, and external images are blocked by default unless explicitly enabled via
 * `allowImages`.
 */
export const Markdown = memo(function Markdown({
  content,
  isStreaming = false,
  dense = false,
  className,
  allowImages = false,
  components,
  plugins,
  onNavigateLink,
}: MarkdownProps) {
  const mergedPlugins = useMemo<NonNullable<StreamdownProps['plugins']>>(
    () => (plugins ? { cjk, ...plugins } : DEFAULT_PLUGINS),
    [plugins],
  );

  const mergedComponents = useMemo<NonNullable<StreamdownProps['components']>>(
    () =>
      components
        ? {
            ...DEFAULT_COMPONENTS,
            ...components,
            a: MarkdownAnchor,
            img: MarkdownImage,
          }
        : DEFAULT_COMPONENTS,
    [components],
  );

  const urlTransform = useMemo<NonNullable<StreamdownProps['urlTransform']>>(() => {
    if (allowImages === false) {
      return BLOCK_IMAGES_URL_TRANSFORM;
    }
    if (allowImages === true) {
      return ALLOW_HTTPS_IMAGES_URL_TRANSFORM;
    }
    return createMarkdownUrlTransform(allowImages);
  }, [allowImages]);

  const runtimeContextValue = useMemo<MarkdownRuntimeContextValue>(
    () => ({
      plugins: mergedPlugins,
      allowImages,
      onNavigateLink,
    }),
    [mergedPlugins, allowImages, onNavigateLink],
  );

  if (!content) {
    return null;
  }

  return (
    <MarkdownRuntimeContext.Provider value={runtimeContextValue}>
      <Streamdown
        className={cn('memoh-markdown select-text', dense && 'memoh-markdown-dense', className)}
        controls={false}
        linkSafety={LINK_SAFETY_DISABLED}
        mode={isStreaming ? 'streaming' : 'static'}
        isAnimating={isStreaming}
        parseIncompleteMarkdown={isStreaming}
        plugins={mergedPlugins}
        rehypePlugins={SAFE_REHYPE_PLUGINS}
        urlTransform={urlTransform}
        components={mergedComponents}
      >
        {content}
      </Streamdown>
    </MarkdownRuntimeContext.Provider>
  );
});
