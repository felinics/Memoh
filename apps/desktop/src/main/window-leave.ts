import { dialog, MessageChannelMain, type BrowserWindow } from 'electron'
import { resolveMainLocale } from './desktop-locale'

// Query the renderer only on exit. A missing reply must not silently discard
// work or leave a hung renderer in control of the quit command.
async function hasPendingChanges(window: BrowserWindow): Promise<boolean> {
  const { port1, port2 } = new MessageChannelMain()
  let timer: ReturnType<typeof setTimeout> | undefined
  try {
    return await new Promise<boolean>((resolve) => {
      timer = setTimeout(() => resolve(true), 3000)
      port1.once('message', ({ data }) => resolve(data !== false))
      port1.start()
      window.webContents.postMessage('desktop:check-pending-changes', null, [port2])
    })
  } catch (error) {
    console.warn('failed to check pending changes before quit', error)
    return true
  } finally {
    clearTimeout(timer)
    port1.close()
  }
}

export function confirmDiscardChanges(window: BrowserWindow): boolean {
  const locale = resolveMainLocale()
  const [message, cancel, discard] = locale === 'zh'
    ? ['未发送的消息、附件或未保存的更改可能会丢失。要继续吗？', '取消', '放弃并继续']
    : locale === 'ja'
      ? ['未送信のメッセージや添付ファイル、未保存の変更が失われる可能性があります。続行しますか？', 'キャンセル', '破棄して続行']
      : ['Unsent messages, attachments, or unsaved changes may be lost. Continue?', 'Cancel', 'Discard and continue']
  if (window.isMinimized()) window.restore()
  if (!window.isVisible()) window.show()
  return dialog.showMessageBoxSync(window, {
    type: 'warning', message, buttons: [cancel, discard], defaultId: 0, cancelId: 0,
  }) === 1
}

let checking = false

// Quit and Restart to Update can race. Only the first request can proceed.
export async function confirmWindowLeave(window: BrowserWindow | null): Promise<boolean> {
  if (checking) return false
  if (!window || window.isDestroyed() || window.webContents.isCrashed()) return true
  checking = true
  try {
    return !await hasPendingChanges(window) || window.isDestroyed() || confirmDiscardChanges(window)
  } finally {
    checking = false
  }
}
