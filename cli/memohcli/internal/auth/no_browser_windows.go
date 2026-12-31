//go:build windows

package auth

import "os"

// Windows regular file modes do not encode ACL ownership, so fail closed for
// non-TTY stderr redirection and require an interactive console outside CI.
func isPrivateRegularStderrFile(_ *os.File) bool {
	return false
}
