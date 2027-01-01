import { createContext, useCallback, useContext, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { ImageLightboxDialog, type LightboxMediaItem } from '@/shared/dialog/ImageLightboxDialog'

export interface MediaGalleryContextValue {
  readonly openMedia: (target: LightboxMediaItem) => void
}

const MediaGalleryContext = createContext<MediaGalleryContextValue | null>(null)

interface GalleryDialogState {
  readonly open: boolean
  readonly activeSrc: string | null
  readonly fallbackTarget: LightboxMediaItem | null
  readonly snapshotItems: readonly LightboxMediaItem[]
}

export interface MediaGalleryProviderProps {
  readonly getItems: () => readonly LightboxMediaItem[]
  readonly children: ReactNode
}

export function MediaGalleryProvider({ getItems, children }: MediaGalleryProviderProps) {
  const getItemsRef = useRef(getItems)
  useLayoutEffect(() => {
    getItemsRef.current = getItems
  })

  const [dialogState, setDialogState] = useState<GalleryDialogState>({
    open: false,
    activeSrc: null,
    fallbackTarget: null,
    snapshotItems: [],
  })

  const openMedia = useCallback((target: LightboxMediaItem) => {
    setDialogState({
      open: true,
      activeSrc: target.src,
      fallbackTarget: target,
      snapshotItems: getItemsRef.current(),
    })
  }, [])

  const contextValue = useMemo<MediaGalleryContextValue>(() => ({ openMedia }), [openMedia])

  const matchedIndex = dialogState.open && dialogState.activeSrc
    ? dialogState.snapshotItems.findIndex((item) => item.src === dialogState.activeSrc)
    : -1

  const activeItems: readonly LightboxMediaItem[] =
    matchedIndex >= 0
      ? dialogState.snapshotItems
      : dialogState.fallbackTarget
        ? [dialogState.fallbackTarget]
        : dialogState.snapshotItems
  const activeIndex = matchedIndex >= 0 ? matchedIndex : 0

  const handleOpenChange = useCallback((nextOpen: boolean) => {
    setDialogState((prev) => ({
      ...prev,
      open: nextOpen,
    }))
  }, [])

  const handleActiveIndexChange = useCallback((nextIndex: number) => {
    setDialogState((prev) => {
      const matched = prev.snapshotItems.some((item) => item.src === prev.activeSrc)
      const current = !matched && prev.fallbackTarget ? [prev.fallbackTarget] : prev.snapshotItems
      const nextItem = current[nextIndex]
      if (!nextItem) return prev
      return {
        ...prev,
        activeSrc: nextItem.src,
        fallbackTarget: nextItem,
      }
    })
  }, [])

  return (
    <MediaGalleryContext.Provider value={contextValue}>
      {children}
      <ImageLightboxDialog
        open={dialogState.open}
        onOpenChange={handleOpenChange}
        items={activeItems}
        activeIndex={activeIndex}
        onActiveIndexChange={handleActiveIndexChange}
      />
    </MediaGalleryContext.Provider>
  )
}

export function useMediaGallery(): MediaGalleryContextValue | null {
  return useContext(MediaGalleryContext)
}
