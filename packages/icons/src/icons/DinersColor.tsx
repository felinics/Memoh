import type { IconProps } from '../types'

export function DinersColor({ size = '1em', width, height, ...props }: IconProps) {
  return (
    <svg
      xmlns="http://www.w3.org/2000/svg"
      width={width ?? size}
      height={height ?? size}
      viewBox="0 0 28 20"
      fill="none"
      {...props}
    >
      <path d="M10 0.5H18A9.5 9.5 0 0 1 18 19.5H10A9.5 9.5 0 0 1 10 0.5Z" fill="#0079BE"/><circle cx="10.2" cy="10" r="7" fill="#FFFFFF"/><path d="M8.9 5.05A5.1 5.1 0 0 0 8.9 14.95V5.05ZM11.5 5.05V14.95A5.1 5.1 0 0 0 11.5 5.05Z" fill="#0079BE"/>
    </svg>
  )
}
