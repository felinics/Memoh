import type { IconProps } from '../types'

export function MastercardColor({ size = '1em', width, height, ...props }: IconProps) {
  return (
    <svg
      xmlns="http://www.w3.org/2000/svg"
      width={width ?? size}
      height={height ?? size}
      viewBox="2.5 5.5 19 13"
      fill="none"
      {...props}
    >
      <circle cx="9" cy="12" r="6.5" fill="#EB001B"/><circle cx="15" cy="12" r="6.5" fill="#F79E1B"/><path d="M12 6.896A6.483 6.483 0 0 1 14.5 12 6.483 6.483 0 0 1 12 17.104 6.483 6.483 0 0 1 9.5 12 6.483 6.483 0 0 1 12 6.896Z" fill="#FF5F00"/>
    </svg>
  )
}
