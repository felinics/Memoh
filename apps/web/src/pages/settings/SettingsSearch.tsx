import { useState, type ReactNode } from 'react'
import { useModelsQuery, useProvidersQuery } from '@/data'
import { useMessages } from '@/infra/i18n'
import { SettingsSearchList } from '@/shared/settings/SettingsSearchList'
import { searchSettings, type SearchResult, type SearchSection } from './settings-search'

interface Props {
  sections: readonly SearchSection[]
  onSelect: (result: SearchResult) => void
  mobile?: boolean
  children: ReactNode
}

function useSettingsSearch(
  sections: readonly SearchSection[],
  query: string,
  mobile: boolean,
) {
  const m = useMessages()
  const searching = Boolean(query.trim())
  const providers = useProvidersQuery({ enabled: searching })
  const models = useModelsQuery({ enabled: searching })

  return searching ? searchSettings(query, m, {
    sections, mobile,
    providers: providers.data ?? [],
    models: models.data ?? [],
  }) : []
}

export function SettingsSearch({ sections, onSelect, mobile = false, children }: Props) {
  const [query, setQuery] = useState('')
  const results = useSettingsSearch(sections, query, mobile)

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
