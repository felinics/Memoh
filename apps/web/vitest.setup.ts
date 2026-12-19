import { ensurePortalLocaleLoaded } from '@memoh/portal';

await Promise.all([
  ensurePortalLocaleLoaded('en-US'),
  ensurePortalLocaleLoaded('zh-CN'),
  ensurePortalLocaleLoaded('ja-JP'),
]);
