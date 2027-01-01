import { extractApiError } from '@memoh/api-sdk'
import type { Messages } from '@/infra/i18n'

type Field = 'name' | 'baseUrl' | 'apiKey' | 'modelId' | 'modelName' | 'contextWindow' | 'maxOutputTokens'

export type FieldErrors = Readonly<Partial<Record<Field, string>>>

export function matchFieldErrors(error: unknown, m: Messages): FieldErrors {
  const api = extractApiError(error)
  if (!api) return {}
  if (api.code === 'llmrequests.provider_name_conflict') return { name: m.errors_provider_name_taken() }
  const errors: Partial<Record<Field, string>> = {}
  for (const { field, code } of api.fieldViolations) {
    const model = /(^|\.)(models|model_overrides|extra_model_ids)\b/.test(field)
    switch (`${model ? 'model.' : ''}${field.split('.').at(-1)}:${code}`) {
      case 'display_name:required':
        errors.name = m.provider_nameRequired()
        break
      case 'display_name:max_length':
        errors.name = m.provider_nameTooLong()
        break
      case 'display_name:invalid_format':
        errors.name = m.provider_nameInvalid()
        break
      case 'base_url:required':
        errors.baseUrl = m.provider_urlNeedsKey()
        break
      case 'base_url:invalid_format':
        errors.baseUrl = m.provider_urlInvalid()
        break
      case 'api_key:invalid_format':
        errors.apiKey = m.provider_apiKeyInvalid()
        break
      case 'model.id:required':
        errors.modelId = m.models_modelIdRequired()
        break
      case 'model.id:invalid_format':
      case 'model.extra_model_ids:invalid_format':
      case 'model.extra_model_ids:invalid_characters':
      case 'model.extra_model_ids:max_length':
        errors.modelId = m.models_modelIdInvalid()
        break
      case 'model.display_name:max_length':
        errors.modelName = m.provider_nameTooLong()
        break
      case 'model.display_name:invalid_format':
        errors.modelName = m.provider_nameInvalid()
        break
      case 'model.context_window:min_value':
        errors.contextWindow = m.models_contextWindowMin()
        break
      case 'model.max_output_tokens:min_value':
        errors.maxOutputTokens = m.models_maxOutputTokensMin()
        break
      case 'model.max_output_tokens:max_value':
        errors.maxOutputTokens = m.models_maxOutputTokensTooLarge()
        break
      default:
    }
  }
  return errors
}
