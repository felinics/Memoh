//go:build linux || darwin

package clientcmd

import "os"

// PersonalAccount requires the same unprivileged user for setup and startup.
func PersonalAccount() bool {
	return os.Geteuid() != 0 && os.Geteuid() == os.Getuid() && os.Getegid() == os.Getgid()
}
