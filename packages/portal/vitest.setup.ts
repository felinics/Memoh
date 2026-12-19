import { ensurePortalLocaleLoaded } from '#shared/i18n';

await Promise.all([
  ensurePortalLocaleLoaded('en-US'),
  ensurePortalLocaleLoaded('zh-CN'),
  ensurePortalLocaleLoaded('ja-JP'),
]);
