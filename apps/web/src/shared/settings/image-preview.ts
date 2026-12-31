// Only a scaled preview crosses the presentation bridge. The original Blob
// stays in the shared upload/download flow, including for animated images.
export async function previewImage(blob: Blob, avatar = false) {
  return (await previewImageUrl(blob, avatar)).split(',')[1] ?? ''
}

export async function previewImageUrl(blob: Blob, avatar: boolean) {
  const image = await createImageBitmap(blob)
  try {
    const side = Math.min(image.width, image.height)
    const width = avatar ? side : image.width
    const height = avatar ? side : image.height
    const scale = Math.min(1, (avatar ? 192 : 1440) / Math.max(width, height))
    const canvas = document.createElement('canvas')
    canvas.width = Math.max(1, Math.round(width * scale))
    canvas.height = Math.max(1, Math.round(height * scale))
    const context = canvas.getContext('2d')
    if (!context) throw new Error('Image preview unavailable')
    if (avatar) {
      const radius = canvas.width / 2
      context.arc(radius, radius, radius, 0, 2 * Math.PI)
      context.clip()
    }
    context.drawImage(image, (image.width - width) / 2, (image.height - height) / 2,
      width, height, 0, 0, canvas.width, canvas.height)
    return canvas.toDataURL('image/webp', 0.92)
  } finally {
    image.close()
  }
}
