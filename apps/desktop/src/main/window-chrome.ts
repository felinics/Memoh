import type { BrowserWindowConstructorOptions } from 'electron'

export function macWindowChromeOptions(
  platform: NodeJS.Platform,
  tabbingIdentifier: string,
): Partial<BrowserWindowConstructorOptions> {
  if (platform !== 'darwin') return {}
  return {
    titleBarStyle: 'hidden',
    // On macOS 26 (Tahoe) with Electron 42, the 3 traffic lights are 14px circles spanning
    // 60px total width (x..x+60, y..y+14). Placing them at { x: 16, y: 20 } satisfies:
    // 1. Vertical center 20 + 7 = 27px strictly aligned with the 54px top bar & 36px buttons (9 + 18 = 27px),
    // 2. Horizontally centered inside the 92px macOS compact rail (16 + 60 + 16 = 92px, cx = 46px).
    trafficLightPosition: { x: 16, y: 20 },
    tabbingIdentifier,
  }
}
