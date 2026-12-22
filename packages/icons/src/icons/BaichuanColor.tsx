import { useId } from 'react'
import type { IconProps } from '../types'

export function BaichuanColor({ size = '1em', width, height, ...props }: IconProps) {
  const uid = useId()
  return (
    <svg
      xmlns="http://www.w3.org/2000/svg"
      width={width ?? size}
      height={height ?? size}
      viewBox="0 0 24 24"
      {...props}
    >
      <defs><linearGradient id={`${uid}-lobe-icons-baichuan-fill`} x1="17.764%" x2="100%" y1="8.678%" y2="91.322%"><stop offset="0%" stopColor="#FEC13E"></stop><stop offset="100%" stopColor="#FF6933"></stop></linearGradient></defs><path d="M7.333 2h-3.2l-2 4.333V17.8L0 22h5.2l2.028-4.2L7.333 2zm7.334 0h-5.2v20h5.2V2zM16.8 7.733H22V22h-5.2V7.733zM22 2h-5.2v4.133H22V2z" fill={`url(#${uid}-lobe-icons-baichuan-fill)`} fillRule="nonzero"></path>
    </svg>
  )
}
