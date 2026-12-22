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
  readonly items?: readonly LightboxMediaItem[]
  readonly getItems?: () => readonly LightboxMediaItem[]
  readonly children: ReactNode
}

export function MediaGalleryProvider({ items, getItems, children }: MediaGalleryProviderProps) {
  const getItemsRef = useRef(getItems)
  const itemsRef = useRef(items)
  useLayoutEffect(() => {
    getItemsRef.current = getItems
    itemsRef.current = items
  })

  const [dialogState, setDialogState] = useState<GalleryDialogState>({
    open: false,
    activeSrc: null,
    fallbackTarget: null,
    snapshotItems: [],
  })

  const openMedia = useCallback((target: LightboxMediaItem) => {
    const resolved = getItemsRef.current ? getItemsRef.current() : (itemsRef.current ?? [])
    setDialogState({
      open: true,
      activeSrc: target.src,
      fallbackTarget: target,
      snapshotItems: resolved,
    })
  }, [])

  const contextValue = useMemo<MediaGalleryContextValue>(() => ({ openMedia }), [openMedia])

  const effectiveItems = dialogState.open
    ? (items ?? dialogState.snapshotItems)
    : dialogState.snapshotItems

  const matchedIndex = dialogState.open && dialogState.activeSrc
    ? effectiveItems.findIndex((item) => item.src === dialogState.activeSrc)
    : -1

  const activeItems: readonly LightboxMediaItem[] =
    matchedIndex >= 0
      ? effectiveItems
      : dialogState.fallbackTarget
        ? [dialogState.fallbackTarget]
        : effectiveItems
  const activeIndex = matchedIndex >= 0 ? matchedIndex : 0

  const handleOpenChange = useCallback((nextOpen: boolean) => {
    setDialogState((prev) => ({
      ...prev,
      open: nextOpen,
    }))
  }, [])

  const handleActiveIndexChange = useCallback((nextIndex: number) => {
    setDialogState((prev) => {
      const list = itemsRef.current ?? prev.snapshotItems
      const matched = prev.activeSrc ? list.findIndex((item) => item.src === prev.activeSrc) : -1
      const current = matched >= 0 ? list : prev.fallbackTarget ? [prev.fallbackTarget] : list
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
