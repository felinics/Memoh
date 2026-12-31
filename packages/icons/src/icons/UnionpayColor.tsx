import type { IconProps } from '../types'

export function UnionpayColor({ size = '1em', width, height, ...props }: IconProps) {
  return (
    <svg
      xmlns="http://www.w3.org/2000/svg"
      width={width ?? size}
      height={height ?? size}
      viewBox="0 0 36 24"
      fill="none"
      {...props}
    >
      <path d="M4.2 1H14.8L10.6 23H3.5A3.5 3.5 0 0 1 .08 18.75L3.35 1.85A1 1 0 0 1 4.2 1Z" fill="#E21836"/><path d="M15.4 1H25.6L21.4 23H11.2L15.4 1Z" fill="#00447C"/><path d="M26.2 1H32.5A3.5 3.5 0 0 1 35.92 5.25L32.65 22.15A1 1 0 0 1 31.8 23H22L26.2 1Z" fill="#007B84"/><path d="M5.2 16.4H29.4L28.95 18.6H4.75L5.2 16.4Z" fill="#FFFFFF" fillOpacity="0.92"/>
    </svg>
  )
}
