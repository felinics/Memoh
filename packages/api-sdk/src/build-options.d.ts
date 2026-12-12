export declare const MEMOH_VITE_SOURCEMAP_BUILD_OPTIONS: {
  readonly sourcemap: "hidden";
};

export declare const MEMOH_SENTRY_BUNDLE_DEFINES: {
  readonly __SENTRY_DEBUG__: "false";
  readonly __SENTRY_TRACING__: "false";
};

export interface MemohSentryBundleDefineOptions {
  readonly release?: string;
}

export interface MemohSentryBundleDefines {
  readonly __SENTRY_DEBUG__: "false";
  readonly __SENTRY_TRACING__: "false";
  readonly __SENTRY_RELEASE__?: string;
}

export declare function createMemohSentryBundleDefines(
  options?: MemohSentryBundleDefineOptions,
): MemohSentryBundleDefines;
