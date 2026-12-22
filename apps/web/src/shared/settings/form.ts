// Settings controls describe the value and the edit, never the platform widget.
// IDs are stable for the lifetime of an editor, including across conditional rows.
export interface SettingsOption {
  label: string
  value: string
  disabled?: boolean
  description?: string
  group?: string
  groupLabel?: string
  trailing?: string
  keywords?: readonly string[]
}

export interface RowBase {
  label: string
  description?: string
  target?: string
  disabled?: boolean
}

export interface TextField extends RowBase {
  type: 'field'
  id: string
  value: string
  hint?: string
  format?: 'password' | 'email' | 'url'
  maxLength?: number
  error?: string
  onChange: (text: string) => void
}

export interface ChoiceField extends RowBase {
  type: 'choice'
  id: string
  value: string
  options: readonly SettingsOption[]
  hint?: string
  search?: { placeholder: string; empty: string }
  error?: string
  onChange: (selected: string) => void
}

export interface ToggleField extends RowBase {
  type: 'toggle'
  id: string
  checked: boolean
  onChange: (checked: boolean) => void
}

export interface SettingsAction extends RowBase {
  id: string
  type: 'action'
  tone?: 'danger' | 'primary' | 'link' | 'normal'
  selected?: boolean
  value?: string
  confirm?: { title: string; description: string; label?: string }
  run: () => void
}

export interface FormNote {
  type: 'info'
  label: string
}

export type FormInput = TextField | ChoiceField
export type FormControl = FormInput | ToggleField | FormNote
export type ControlProps<T> = Omit<T, 'id' | 'type' | 'label' | 'onChange' | 'run' | 'value' | 'checked' | 'options'>
type Optional<T> = T | false | null | undefined

type Columns = 'narrow-start' | 'narrow-end' | 'equal'
export type FormRow = FormControl | { columns: Columns; controls: readonly FormControl[] }

function present<T>(value: Optional<T>): value is T {
  return Boolean(value)
}

export const form = {
  section(...rows: Optional<FormRow>[]): FormRow[] {
    return rows.filter(present)
  },
  row(columns: Columns, ...controls: Optional<FormControl>[]): FormRow {
    return { columns, controls: controls.filter(present) }
  },
  info(label: string): FormNote {
    return { type: 'info', label }
  },
  action(id: string, label: string, run: () => void, extra?: ControlProps<SettingsAction> & { value?: string }): SettingsAction {
    return { type: 'action', id, label, run, ...extra }
  },
  field(
    id: string, label: string, value: string, onChange: TextField['onChange'], extra?: ControlProps<TextField>,
  ): TextField {
    return { type: 'field', id, label, value, onChange, ...extra }
  },
  toggle(
    id: string, label: string, checked: boolean, onChange: ToggleField['onChange'], extra?: ControlProps<ToggleField>,
  ): ToggleField {
    return { type: 'toggle', id, label, checked, onChange, ...extra }
  },
  choice<T extends string>(
    id: string, label: string, value: string, options: readonly (SettingsOption & { value: T })[],
    onChange: (value: T) => void, extra?: ControlProps<ChoiceField>,
  ): ChoiceField {
    return {
      type: 'choice', id, label, value, options, ...extra,
      onChange(next) {
        const match = options.find(option => option.value === next && !option.disabled)
        if (match) onChange(match.value)
      },
    }
  },
}
