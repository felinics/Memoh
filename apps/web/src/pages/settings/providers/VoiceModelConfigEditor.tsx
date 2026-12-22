import {
  Button,
  Collapse,
  DialogFooter,
  FieldStack,
  Input,
  NumberField,
  SearchableSelect,
  SecretInput,
  Switch,
  Textarea,
  cn,
  type SearchableSelectOption,
} from '@memohai/ui'
import { ChevronRight, Play } from 'lucide-react'
import { useEffect, useRef, useState, type ChangeEvent } from 'react'
import { toast } from 'sonner'
import { apiErrorCorrelation } from '@/data'
import { type Messages, useMessages } from '@/infra/i18n'
import { pickSettingsFiles } from '@/infra/native-documents'
import { useNativeSchema } from '@/shared/schema-field/native-schema'
import { NativePanel, settings } from '@/shared/settings/native-panel'
import type { mediaEditor } from './MediaModelList'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'

export interface AudioFieldSpec {
  readonly key: string
  readonly type?: string
  readonly title?: string
  readonly description?: string
  readonly required?: boolean
  readonly advanced?: boolean
  readonly enum?: readonly string[]
  readonly example?: unknown
  readonly order?: number
}

export interface AudioConfigSchemaSpec {
  readonly fields?: readonly Partial<AudioFieldSpec>[]
}

export interface VoiceModelConfigEditorProps {
  readonly native?: ReturnType<typeof mediaEditor>
  readonly config: Record<string, unknown>
  readonly schema: AudioConfigSchemaSpec | null
  readonly mode: 'synthesis' | 'transcription'
  readonly onTest: (
    payload: string | File,
    config: Record<string, unknown>,
  ) => Promise<Blob | { readonly text?: string; readonly language?: string }>
  readonly onSave: (config: Record<string, unknown>) => Promise<void>
}

const MAX_TEST_TEXT_LEN = 500

function isWideField(field: AudioFieldSpec): boolean {
  if (field.type === 'secret') return true
  const key = field.key.toLowerCase()
  if (
    key.includes('url')
    || key.includes('endpoint')
    || key.includes('key')
    || key.includes('token')
    || key.includes('path')
    || key.includes('uri')
  ) {
    return true
  }
  return (field.description ?? '').length > 80
}

function fieldPlaceholder(field: AudioFieldSpec): string {
  return field.example !== undefined && field.example !== null ? String(field.example) : ''
}

function enumPlaceholder(field: AudioFieldSpec, m: Messages): string {
  if (field.key === 'voice') return m.speech_fields_voicePlaceholder()
  if (field.key === 'format') return m.speech_fields_formatPlaceholder()
  return field.title || field.key
}

interface AudioFieldsGridProps {
  readonly fields: readonly AudioFieldSpec[]
  readonly values: Record<string, unknown>
  readonly idPrefix: string
  readonly onUpdate: (key: string, value: unknown) => void
}

function AudioFieldsGrid({ fields, values, idPrefix, onUpdate }: AudioFieldsGridProps) {
  const m = useMessages()
  return (
    <div className="grid gap-4 md:grid-cols-2">
      {fields.map((field) => {
        const label = field.title || field.key
        const fieldId = `${idPrefix}-${field.key}`
        const rawValue = values[field.key]
        const stringVal = rawValue === undefined || rawValue === null ? '' : String(rawValue)
        const numberVal =
          typeof rawValue === 'number' && Number.isFinite(rawValue) ? rawValue : null

        let control: React.ReactNode
        if (field.type === 'secret') {
          control = (
            <SecretInput
              id={fieldId}
              value={stringVal}
              placeholder={fieldPlaceholder(field)}
              aria-label={label}
              showLabel={m.common_showSecretField({ field: label })}
              hideLabel={m.common_hideSecretField({ field: label })}
              onChange={(nextVal) => onUpdate(field.key, nextVal)}
            />
          )
        } else if (field.type === 'bool' || field.type === 'boolean') {
          control = (
            <div className="pt-1">
              <Switch
                id={fieldId}
                checked={Boolean(rawValue)}
                aria-label={label}
                onCheckedChange={(checked) => onUpdate(field.key, checked)}
              />
            </div>
          )
        } else if (field.type === 'number' || field.type === 'integer') {
          control = (
            <NumberField
              id={fieldId}
              value={numberVal}
              placeholder={fieldPlaceholder(field)}
              showSteppers={false}
              format={{ useGrouping: false }}
              aria-label={label}
              onValueChange={(nextVal) => onUpdate(field.key, nextVal === null ? undefined : nextVal)}
            />
          )
        } else if (field.type === 'enum' && field.enum && field.enum.length > 0) {
          const options: SearchableSelectOption<string>[] = field.enum.map((opt) => ({
            value: opt,
            label: opt,
          }))
          control = (
            <SearchableSelect
              id={fieldId}
              value={stringVal}
              options={options}
              placeholder={enumPlaceholder(field, m)}
              searchPlaceholder={m.common_search()}
              emptyText={m.common_noData()}
              showGroupHeaders={false}
              aria-label={label}
              onValueChange={(nextVal) => onUpdate(field.key, nextVal)}
            />
          )
        } else {
          control = (
            <Input
              id={fieldId}
              type="text"
              value={stringVal}
              placeholder={fieldPlaceholder(field)}
              onChange={(event) => onUpdate(field.key, event.target.value)}
            />
          )
        }

        return (
          <FieldStack
            key={field.key}
            label={label}
            htmlFor={
              field.type === 'bool' || field.type === 'boolean' || field.type === 'enum'
                ? undefined
                : fieldId
            }
            help={field.description}
            className={isWideField(field) ? 'md:col-span-2' : undefined}
          >
            {control}
          </FieldStack>
        )
      })}
    </div>
  )
}

function useVoiceModel({
  config,
  schema,
  mode,
  onTest,
  onSave,
}: VoiceModelConfigEditorProps) {
  const m = useMessages()
  const orderedFields: AudioFieldSpec[] = (schema?.fields ?? [])
    .filter((field): field is AudioFieldSpec => typeof field.key === 'string' && field.key.length > 0)
    .sort((a, b) => (a.order ?? 0) - (b.order ?? 0))

  const basicFields = orderedFields.filter((field) => !field.advanced)
  const advancedFields = orderedFields.filter((field) => Boolean(field.advanced))

  const [configData, setConfigData] = useState<Record<string, unknown>>(() => ({ ...config }))
  const [showAdvanced, setShowAdvanced] = useState<boolean>(() =>
    advancedFields.some((field) => {
      const value = config[field.key]
      return value !== '' && value !== null && value !== undefined
    }),
  )
  const [saving, setSaving] = useState(false)
  const [testText, setTestText] = useState('')
  const [selectedFile, setSelectedFile] = useState<File | null>(null)
  const [testLoading, setTestLoading] = useState(false)
  const [testError, setTestError] = useState('')
  const [testErrorDetails, setTestErrorDetails] = useState<unknown>(undefined)
  const [audioUrl, setAudioUrl] = useState('')
  const [transcriptionText, setTranscriptionText] = useState('')
  const [transcriptionLanguage, setTranscriptionLanguage] = useState('')

  const audioUrlRef = useRef('')
  const mountedRef = useRef(true)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      if (audioUrlRef.current) {
        URL.revokeObjectURL(audioUrlRef.current)
        audioUrlRef.current = ''
      }
    }
  }, [])

  function revokeCurrentAudio() {
    if (audioUrlRef.current) {
      URL.revokeObjectURL(audioUrlRef.current)
      audioUrlRef.current = ''
    }
    setAudioUrl('')
  }

  function buildConfig(): Record<string, unknown> {
    const out: Record<string, unknown> = {}
    for (const [key, value] of Object.entries(configData)) {
      if (value === '' || value === null || value === undefined) continue
      out[key] = value
    }
    return out
  }

  function setField(key: string, value: unknown) {
    setConfigData((prev) => ({ ...prev, [key]: value }))
  }

  async function handleSave() {
    if (saving) return
    setSaving(true)
    try {
      await onSave(buildConfig())
    } finally {
      if (mountedRef.current) {
        setSaving(false)
      }
    }
  }

  async function handleTest() {
    if (mode === 'synthesis' && !testText.trim()) return
    if (mode === 'transcription' && !selectedFile) return

    setTestLoading(true)
    setTestError('')
    setTestErrorDetails(undefined)
    revokeCurrentAudio()
    setTranscriptionText('')
    setTranscriptionLanguage('')

    try {
      const result = await onTest(
        mode === 'synthesis' ? testText : (selectedFile as File),
        buildConfig(),
      )
      if (!mountedRef.current) return

      if (mode === 'synthesis') {
        const blob = result as Blob
        const nextUrl = URL.createObjectURL(blob)
        audioUrlRef.current = nextUrl
        setAudioUrl(nextUrl)
      } else {
        const payload = result as { readonly text?: string; readonly language?: string }
        setTranscriptionText(payload.text ?? '')
        setTranscriptionLanguage(payload.language ?? '')
      }
    } catch (error) {
      if (!mountedRef.current) return
      const fallback =
        mode === 'transcription' ? m.transcription_test_failed() : m.speech_test_failed()
      const view = formatLocalizedApiError(error, fallback)
      setTestError(view.message)
      setTestErrorDetails(apiErrorCorrelation(error))
      toastApiError(error, fallback)
    } finally {
      if (mountedRef.current) {
        setTestLoading(false)
      }
    }
  }

  function handleFileChange(event: ChangeEvent<HTMLInputElement>) {
    const file = event.target.files?.[0] ?? null
    setSelectedFile(file)
  }

  const testDisabled =
    testLoading
    || (mode === 'synthesis'
      ? !testText.trim() || testText.length > MAX_TEST_TEXT_LEN
      : !selectedFile)

  return {
    m, basicFields, advancedFields, configData, showAdvanced, setShowAdvanced, mode, setField,
    saving, handleSave, testText, setTestText, selectedFile, setSelectedFile, testLoading, testError,
    testErrorDetails, audioUrl, transcriptionText, transcriptionLanguage,
    handleTest, handleFileChange, testDisabled,
  }
}

function NativeVoiceEditor({ editor, state }: {
  editor: ReturnType<typeof mediaEditor>
  state: ReturnType<typeof useVoiceModel>
}) {
  const { m, mode, basicFields, advancedFields, testLoading, saving, configData, setField, showAdvanced } = state
  const transcription = mode === 'transcription'
  const [picking, setPicking] = useState(false)
  const [player, setPlayer] = useState<HTMLAudioElement | null>(null)
  const [playing, setPlaying] = useState(false)
  const disabled = saving || editor.remove.disabled || picking || testLoading
  const basic = useNativeSchema(basicFields, configData, setField, disabled)
  const advanced = useNativeSchema(advancedFields, configData, setField, disabled)
  async function chooseAudio() {
    setPicking(true)
    try {
      const { files } = await pickSettingsFiles({ limit: 1, type: 'audio/*' })
      if (files[0]) state.setSelectedFile(files[0])
    } catch {
      toast.error(m.bots_files_readFailed())
    } finally {
      setPicking(false)
    }
  }
  function togglePlayback() {
    if (!player) return
    if (player.paused) void player.play().catch(() => toast.error(m.speech_test_failed()))
    else player.pause()
  }

  return (
    <>
      {state.audioUrl && (
        <audio
          hidden autoPlay src={state.audioUrl} ref={setPlayer} onLoadStart={() => setPlaying(false)}
          onPlay={() => setPlaying(true)} onPause={() => setPlaying(false)} onEnded={() => setPlaying(false)}
        />
      )}
      <NativePanel
        name={editor.name} title={editor.title}
        onBack={() => { if (!saving && !editor.remove.disabled) editor.onBack() }} loading={disabled}
        groups={[
          settings.group(undefined,
            ...basic,
            !basic.length && !advanced.length && settings.info(transcription ? m.transcription_noCapabilities() : m.speech_noCapabilities()),
            advanced.length > 0 && settings.toggle('advanced',
              transcription ? m.transcription_advanced_title() : m.speech_advanced_title(),
              showAdvanced, state.setShowAdvanced, {
                description: transcription ? m.transcription_advanced_description() : m.speech_advanced_description(),
              })),
          showAdvanced && settings.group(undefined, ...advanced),
          settings.group(transcription ? m.transcription_test_title() : m.speech_test_title(),
            transcription ? settings.action('choose', m.transcription_test_chooseAudio(), chooseAudio,
              { disabled, description: state.selectedFile?.name })
              : settings.field('text', m.speech_test_placeholder(), state.testText, state.setTestText,
                { disabled, format: 'multiline', maxLength: MAX_TEST_TEXT_LEN }),
            settings.action('test', transcription ? m.transcription_test_run() : m.speech_test_generate(), state.handleTest,
              { disabled: disabled || state.testDisabled, description: state.testError }),
            Boolean(state.audioUrl) && settings.action('play', playing ? m.speech_test_pause() : m.speech_test_play(), togglePlayback),
            Boolean(state.transcriptionText) && settings.copy(
              state.transcriptionLanguage || m.transcription_test_title(), state.transcriptionText)),
        ]}
        footer={[
          { id: 'save', label: m.provider_saveChanges(), tone: 'primary', disabled, run: state.handleSave },
          { ...editor.remove, disabled },
        ]}
      />
    </>
  )
}

export function VoiceModelConfigEditor(props: VoiceModelConfigEditorProps) {
  const state = useVoiceModel(props)
  if (props.native) return <NativeVoiceEditor editor={props.native} state={state} />
  const {
    m, basicFields, advancedFields, configData, showAdvanced, setShowAdvanced, mode, setField,
    saving, handleSave, testText, setTestText, selectedFile, testLoading, testError, testErrorDetails,
    audioUrl, transcriptionText, transcriptionLanguage, handleTest, handleFileChange, testDisabled,
  } = state
  return (
    <div className="space-y-5">
      {basicFields.length > 0 && (
        <AudioFieldsGrid
          fields={basicFields}
          values={configData}
          idPrefix={`${mode}-field`}
          onUpdate={setField}
        />
      )}

      {basicFields.length === 0 && advancedFields.length === 0 && (
        <p className="text-[12.5px] text-ink-3">
          {mode === 'transcription' ? m.transcription_noCapabilities() : m.speech_noCapabilities()}
        </p>
      )}

      {advancedFields.length > 0 && (
        <div>
          <button
            type="button"
            onClick={() => setShowAdvanced((prev) => !prev)}
            className="inline-flex items-center gap-1.5 text-[12.5px] font-medium text-ink-2 outline-none hover:text-ink focus-visible:rounded-sm focus-visible:ring-2 focus-visible:ring-accent"
          >
            <ChevronRight
              size={14}
              strokeWidth={1.75}
              className={cn('transition-transform duration-150', showAdvanced && 'rotate-90')}
              aria-hidden="true"
            />
            {mode === 'transcription'
              ? m.transcription_advanced_title()
              : m.speech_advanced_title()}
          </button>

          <Collapse open={showAdvanced}>
            <div className="mt-3 space-y-4">
              <p className="text-[12.5px] leading-relaxed text-ink-3">
                {mode === 'transcription'
                  ? m.transcription_advanced_description()
                  : m.speech_advanced_description()}
              </p>
              <AudioFieldsGrid
                fields={advancedFields}
                values={configData}
                idPrefix={`${mode}-advanced-field`}
                onUpdate={setField}
              />
            </div>
          </Collapse>
        </div>
      )}

      <div className="space-y-3 border-t border-line pt-4">
        <p className="text-[13px] font-medium text-ink">
          {mode === 'transcription' ? m.transcription_test_title() : m.speech_test_title()}
        </p>

        {mode === 'synthesis' ? (
          <div className="relative">
            <Textarea
              value={testText}
              placeholder={m.speech_test_placeholder()}
              maxLength={MAX_TEST_TEXT_LEN}
              rows={2}
              className="resize-none pb-6"
              onChange={(event) => setTestText(event.target.value)}
            />
            <span className="pointer-events-none absolute right-2.5 bottom-2 text-[11.5px] text-ink-3 tabular-nums">
              {testText.length}/{MAX_TEST_TEXT_LEN}
            </span>
          </div>
        ) : (
          <div className="space-y-1.5">
            <Input
              type="file"
              aria-label={m.transcription_test_title()}
              accept="audio/*"
              onChange={handleFileChange}
            />
            {selectedFile && (
              <p className="truncate text-[12px] text-ink-3">{selectedFile.name}</p>
            )}
          </div>
        )}

        <div className="flex flex-wrap items-center gap-3">
          <Button
            type="button"
            variant="secondary"
            size="sm"
            loading={testLoading}
            disabled={testDisabled}
            leadingIcon={
              mode === 'synthesis' ? (
                <Play size={13} strokeWidth={1.75} aria-hidden="true" />
              ) : undefined
            }
            onClick={() => void handleTest()}
          >
            {mode === 'transcription' ? m.transcription_test_run() : m.speech_test_generate()}
          </Button>

          {testError && (
            <div className="min-w-0 flex-1 text-[12px] text-danger">
              <span>{testError}</span>
              <ErrorCorrelation error={testErrorDetails} compact className="mt-0.5" />
            </div>
          )}
        </div>

        {mode === 'synthesis' && audioUrl && (
          <div className="rounded-xl border border-line p-3">
            <audio autoPlay src={audioUrl} controls className="w-full" />
          </div>
        )}

        {mode === 'transcription' && transcriptionText && (
          <div className="space-y-1.5 rounded-xl border border-line p-3">
            <p className="text-[13.5px] leading-relaxed whitespace-pre-wrap break-words text-ink">
              {transcriptionText}
            </p>
            {transcriptionLanguage && (
              <p className="text-[12px] text-ink-3">{transcriptionLanguage}</p>
            )}
          </div>
        )}
      </div>

      <DialogFooter>
        <Button
          type="button"
          variant="primary"
          size="sm"
          loading={saving}
          onClick={() => void handleSave()}
        >
          {m.provider_saveChanges()}
        </Button>
      </DialogFooter>
    </div>
  )
}
