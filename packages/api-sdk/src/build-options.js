export const MEMOH_VITE_SOURCEMAP_BUILD_OPTIONS = Object.freeze({
  sourcemap: "hidden",
});

export const MEMOH_SENTRY_BUNDLE_DEFINES = Object.freeze({
  __SENTRY_DEBUG__: "false",
  __SENTRY_TRACING__: "false",
});

export function createMemohSentryBundleDefines(options) {
  const release = typeof options?.release === "string" ? options.release.trim() : "";
  if (release.length === 0) {
    return { ...MEMOH_SENTRY_BUNDLE_DEFINES };
  }
  return {
    ...MEMOH_SENTRY_BUNDLE_DEFINES,
    __SENTRY_RELEASE__: JSON.stringify(release),
  };
}
