import { useState, type ReactNode } from 'react'
import {
  useModelsQuery,
  useProvidersQuery,
  useServerCapabilitiesQuery,
} from '@/data'
import type { Edition } from '@/editions'
import { useMessages } from '@/infra/i18n'
import { useSettingsPages } from '@/shared/routing'
import { SettingsSearchList } from '@/shared/settings/SettingsSearchList'
import { searchSettings, type SearchResult, type SearchSection } from './settings-search'

interface Props {
  edition: Edition
  sections: readonly SearchSection[]
  onSelect: (result: SearchResult) => void
  mobile?: boolean
  children: ReactNode
}

export function useSettingsSearch(
  edition: Edition,
  sections: readonly SearchSection[],
  query: string,
  mobileOverride?: boolean,
) {
  const m = useMessages()
  const detectedMobile = useSettingsPages()
  const mobile = mobileOverride ?? detectedMobile
  const searching = Boolean(query.trim())
  const options = edition.useSearchOptions(searching && sections.some(s => s.id === 'team'))
  const capabilities = useServerCapabilitiesQuery({ enabled: searching })
  const providers = useProvidersQuery({ enabled: searching })
  const models = useModelsQuery({ enabled: searching })

  return searching ? searchSettings(query, m, {
    sections, edition, mobile, ...options,
    managedTitleModel: capabilities.data?.managedTitleModel === true,
    cloudRuntime: capabilities.data?.cloudRuntime === true,
    providers: providers.data ?? [],
    models: models.data ?? [],
  }) : []
}

export function SettingsSearch({ edition, sections, onSelect, mobile = false, children }: Props) {
  const [query, setQuery] = useState('')
  const results = useSettingsSearch(edition, sections, query, mobile)

  return (
    <SettingsSearchList
      mobile={mobile}
      query={query}
      onQueryChange={setQuery}
      results={results}
      onSelect={onSelect}
    >
      {children}
    </SettingsSearchList>
  )
}
