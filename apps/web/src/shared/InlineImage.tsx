import { useState, type ComponentPropsWithoutRef } from 'react'

type Dimensions = { width: number; height: number }

// Virtualized messages remount before lazy images decode. Retain dimensions
// only, and avoid holding base64 attachments or large URLs in memory.
const dimensions = new Map<string, Dimensions>()

type InlineImageProps = ComponentPropsWithoutRef<'img'> & { src: string; maxHeight: number }

export function InlineImage({ src, maxHeight, style, onLoad, ...props }: InlineImageProps) {
  const [loaded, setLoaded] = useState<string>()
  const size = dimensions.get(src)
  // Reserve space for an unseen image, then let the image size itself.
  const ratio = size ? size.width / size.height : 3 / 2
  return (
    <img
      {...props}
      src={src}
      loading="lazy"
      decoding="async"
      style={{
        maxHeight,
        ...(loaded !== src && {
          width: Math.min(size?.width ?? Infinity, maxHeight * ratio),
          aspectRatio: String(ratio),
        }),
        ...style,
      }}
      onLoad={(event) => {
        const { naturalWidth: width, naturalHeight: height } = event.currentTarget
        if (width && height && src.length < 2048 && !src.startsWith('data:')) {
          dimensions.set(src, { width, height })
          if (dimensions.size > 128) dimensions.delete(dimensions.keys().next().value!)
        }
        setLoaded(src)
        onLoad?.(event)
      }}
    />
  )
}
