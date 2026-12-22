import type { IconProps } from '../types'

export function Elevenlabs({ size = '1em', width, height, ...props }: IconProps) {
  return (
    <svg
      xmlns="http://www.w3.org/2000/svg"
      width={width ?? size}
      height={height ?? size}
      viewBox="172 129 156 242"
      fill="none"
      {...props}
    >
      <path d="M314 355H271V145H314V355Z" fill="currentColor"/>
  <path d="M229 355H186V145H229V355Z" fill="currentColor"/>
    </svg>
  )
}
