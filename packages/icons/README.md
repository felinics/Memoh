# Memoh Icon Layer Standard

Brand icons are exported from `@memohai/icon`; handwritten UI icons are exported from `@memohai/icon/ui` (`src/ui/index.ts`), which is never overwritten by the brand icon generator.

## Responsibilities

| Layer | Owns | Does Not Own |
| --- | --- | --- |
| Icon layer | SVG geometry, default orientation, optical center, visual weight, source & license | Menu row height, icon slots, spacing, behavior |
| UI layer | Slot size & centering, size scale, status colors, interaction motion | Per-icon size/rotation/offset overrides |
| App layer | Picking semantic icons, labels, and states | Fixing SVG geometry or duplicating icons |

`@memohai/icon` does not depend on UI or app code.

## Naming & Calibration

- Name UI icons semantically (`ConnectorIcon`, `UploadIcon`, `SettingsIcon`), without call-site prefixes.
- Use a `0 0 24 24` viewBox, 1.75 stroke width, round linecap/linejoin, and `currentColor`.
- Adjust optical centering inside the icon definition rather than at call sites.
