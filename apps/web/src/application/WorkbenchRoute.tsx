import { Outlet, useRouteContext } from '@tanstack/react-router'
import { AppShell } from './AppShell'

export function WorkbenchRoute() {
  const { edition } = useRouteContext({ from: '__root__' })
  return (
    <AppShell edition={edition}>
      <Outlet />
    </AppShell>
  )
}
