// A real border reserves space even when transparent, leaving a strip outside a hovered child.
export function cardFrame(bordered: boolean) {
  return bordered
    ? 'rounded-card bg-surface inset-ring inset-ring-line'
    : 'rounded-card bg-surface inset-ring inset-ring-card-border';
}
