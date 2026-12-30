import type { RequestedSkillSelection } from '@memohai/core/chat-engine'
import type { ComponentProps } from 'react'
import { useMessages } from '@/infra/i18n'
import { pickNativeFiles } from '@/infra/native-documents'
import { toastApiError } from '@/shared/feedback/toast-error'
import type { useComposerAttachments } from '../composer/useComposerAttachments'
import type { useVoiceInput } from '../composer/useVoiceInput'
import { IosComposer } from './IosComposer'
import { useIosComposerMenus, type MenuProps } from './IosComposerMenus'
import type { SlashCommandItem } from './SlashCommandPopover'
import { getModelEffortChoices } from './useChatModelSelection'

type Bridge = ComponentProps<typeof IosComposer>

interface Props extends MenuProps, Omit<Bridge, 'menus' | 'controls'> {
  controls: Omit<Bridge['controls'], 'items' | 'commands'>
  attachments: ReturnType<typeof useComposerAttachments>
  skills: readonly RequestedSkillSelection[]
  onRemoveSkill: (name: string) => void
  slashItems: readonly SlashCommandItem[]
  onSlash: (item: SlashCommandItem) => void
  voice: ReturnType<typeof useVoiceInput>
}

// The object URL belongs to WKWebView. Cross the bridge only for an explicit
// preview, with a bounded image instead of the original attachment.
async function previewImage(url: string) {
  const image = new Image()
  image.src = url
  await image.decode()
  const canvas = document.createElement('canvas')
  const scale = Math.min(1, 1600 / Math.max(image.naturalWidth, image.naturalHeight))
  canvas.width = Math.max(1, Math.round(image.naturalWidth * scale))
  canvas.height = Math.max(1, Math.round(image.naturalHeight * scale))
  const context = canvas.getContext('2d')
  if (!context) throw new Error('Image preview unavailable')
  context.drawImage(image, 0, 0, canvas.width, canvas.height)
  return canvas.toDataURL('image/png').split(',')[1]
}

export function IosChatInput(props: Props) {
  const m = useMessages()
  const { plugin, editorRef, draft, controls, attachments, skills, slashItems, voice, modelSelection, onFailure } = props
  const { menus, openPanel, choose, dialogs, hasTools } = useIosComposerMenus(props)
  const { activeModel } = modelSelection
  const files = attachments.attachments
  const items = [
    ...files.map(file => ({ id: file.id, label: file.name, image: file.isImage, icon: file.isImage ? 'photo' : 'paperclip' })),
    ...skills.map(skill => ({ id: 'skill:' + skill.name, label: skill.display_name?.trim() || skill.name, icon: 'sparkles' })),
  ]
  const commands = slashItems.map(item => ({ id: item.id, label: item.label, detail: item.description }))

  async function selectFile(source: string) {
    const editor = editorRef.current
    if (!editor || controls.inputDisabled) return
    try {
      if (source === 'camera' || source === 'photos' || source === 'files') {
        const selected = await pickNativeFiles({ source, limit: Number.MAX_SAFE_INTEGER })
        if (editor.isConnected && selected.files.length) attachments.addFiles(selected.files, 'upload')
      } else {
        const file = files.find(item => item.id === source && item.isImage)
        if (!file?.objectUrl) return
        const data = await previewImage(file.objectUrl)
        if (editor.isConnected) editor.command('preview', data)
      }
    } catch (error) {
      if (editor.isConnected) toastApiError(error, m.bots_files_readFailed())
    }
  }

  const onAction: Bridge['onAction'] = (action, value) => {
    switch (action) {
      case 'openPanel': return openPanel(value)
      case 'choose': return choose(value)
      case 'pick':
      case 'preview': return void selectFile(value)
      case 'remove':
        if (value.startsWith('skill:')) {
          if (!props.workspaceDisabled) props.onRemoveSkill(value.slice(6))
        } else attachments.removeAttachment(value)
        return
      case 'slash': {
        const item = slashItems.find(entry => entry.id === value)
        if (item) props.onSlash(item)
        return
      }
      case 'selectModel':
        if (!controls.modelDisabled && modelSelection.models.some(model => model.id === value)) modelSelection.selectModel(value)
        return
      case 'effort':
        if (!controls.modelDisabled && activeModel && getModelEffortChoices(activeModel).includes(value)) {
          modelSelection.selectModelAndEffort(activeModel.id, value)
        }
        return
      case 'confirmVoice':
        if (controls.recording && !controls.recording.busy) voice.stop()
        return
      case 'cancelVoice': return voice.cancel()
      default: return props.onAction(action, value)
    }
  }

  return (
    <>
      <IosComposer
        plugin={plugin}
        editorRef={editorRef}
        draft={draft}
        controls={{ ...controls, toolsLabel: hasTools ? controls.toolsLabel : undefined, items, commands }}
        menus={menus}
        onAction={onAction}
        onFailure={onFailure}
      />
      {dialogs}
    </>
  )
}
