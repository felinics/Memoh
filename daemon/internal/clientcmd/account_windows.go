package clientcmd

import "golang.org/x/sys/windows"

// PersonalAccount accepts a filtered interactive token, not administrator or
// system privileges. A logon task must use the same principal as setup.
func PersonalAccount() bool {
	token := windows.GetCurrentProcessToken()
	groups, err := token.GetTokenGroups()
	if err != nil || token.IsElevated() {
		return false
	}
	interactive := false
	for _, g := range groups.AllGroups() {
		if g.Attributes&windows.SE_GROUP_ENABLED == 0 {
			continue
		}
		if g.Sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) || g.Sid.IsWellKnown(windows.WinServiceSid) {
			return false
		}
		if g.Sid.IsWellKnown(windows.WinInteractiveSid) {
			interactive = true
		}
	}
	return interactive
}
