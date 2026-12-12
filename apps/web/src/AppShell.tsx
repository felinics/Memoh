import { AppShellFrame, useCoreSettingsGroups } from '@memoh/portal';

export function OssAppShell() {
  const coreGroups = useCoreSettingsGroups();
  return <AppShellFrame settingsGroups={coreGroups} />;
}
