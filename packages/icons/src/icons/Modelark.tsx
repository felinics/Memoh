import type { IconProps } from '../types'

export function Modelark({ size = '1em', width, height, ...props }: IconProps) {
  return (
    <svg
      xmlns="http://www.w3.org/2000/svg"
      width={width ?? size}
      height={height ?? size}
      viewBox="0 0 24 24"
      {...props}
    >
      <path d="M4 18.5V5.5h3.2l4.8 6.4 4.8-6.4H20v13h-3.4V11l-4.6 6-4.6-6v7.5H4z" fill="currentColor"/>
    </svg>
  )
}
