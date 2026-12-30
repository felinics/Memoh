import { Spinner } from '@memohai/ui'
import { CircleCheck, CircleX, Info, TriangleAlert, X } from 'lucide-react'
import { Toaster } from 'sonner'
import { useMessages } from '@/infra/i18n'
import { useTheme } from '@/shared/theme'
import './memoh-toast.css'

export function MemohToaster() {
  const { resolved } = useTheme()
  const m = useMessages()

  return (
    <Toaster
      theme={resolved}
      position="top-right"
      expand
      gap={8}
      visibleToasts={4}
      closeButton
      className="memoh-toaster"
      icons={{
        success: <CircleCheck size={16} strokeWidth={1.75} aria-hidden="true" />,
        error: <CircleX size={16} strokeWidth={1.75} aria-hidden="true" />,
        warning: <TriangleAlert size={16} strokeWidth={1.75} aria-hidden="true" />,
        info: <Info size={16} strokeWidth={1.75} aria-hidden="true" />,
        loading: <Spinner aria-hidden />,
        close: <X size={14} strokeWidth={1.75} aria-hidden="true" />,
      }}
      toastOptions={{
        unstyled: true,
        closeButtonAriaLabel: m.common_close(),
        classNames: {
          toast: 'memoh-toast',
          icon: 'memoh-toast__icon',
          content: 'memoh-toast__content',
          title: 'memoh-toast__title',
          description: 'memoh-toast__description',
          actionButton: 'memoh-toast__action',
          cancelButton: 'memoh-toast__cancel',
          closeButton: 'memoh-toast__close',
        },
      }}
    />
  )
}
